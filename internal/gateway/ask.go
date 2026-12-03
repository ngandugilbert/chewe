package gateway

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/tools"
)

// AskTimeout is how long a question waits for the owner.
var AskTimeout = 30 * time.Minute

// chatAsker puts questions to the owner in the chat a turn came from.
type chatAsker struct {
	g      *Gateway
	to     channel.Target
	key    string // the chat's session key
	userID string // only this person's reply counts
}

// pendingAsk is a question waiting for the owner's reply in a chat.
type pendingAsk struct {
	userID  string
	options []tools.Option
	answer  chan string
}

// askerFor returns an asker for an owner's turn in this chat.
func (g *Gateway) askerFor(in channel.Inbound) tools.Asker {
	return &chatAsker{g: g, to: channel.TargetOf(in), key: sessionKey(in), userID: in.UserID}
}

// Ask implements tools.Asker.
func (a *chatAsker) Ask(ctx context.Context, q tools.Question) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, AskTimeout)
	defer cancel()
	ch := a.g.channel(a.to.Channel)
	if ch == nil {
		return "", tools.ErrNoAnswer
	}
	if native, ok := ch.(channel.Asker); ok {
		ans, err := native.Ask(ctx, a.to, q)
		if err != nil || strings.TrimSpace(ans) == "" {
			return "", tools.ErrNoAnswer
		}
		return ans, nil
	}

	// One question per chat at a time; parallel tool calls wait their turn.
	lock := a.g.askLock(a.key)
	lock.Lock()
	defer lock.Unlock()

	p := &pendingAsk{userID: a.userID, options: q.Options, answer: make(chan string, 1)}
	a.g.askMu.Lock()
	a.g.asks[a.key] = p
	a.g.askMu.Unlock()
	defer func() {
		a.g.askMu.Lock()
		if a.g.asks[a.key] == p {
			delete(a.g.asks, a.key)
		}
		a.g.askMu.Unlock()
	}()

	a.g.reply(ctx, a.to, formatQuestion(q))
	select {
	case ans := <-p.answer:
		return ans, nil
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			a.g.reply(context.WithoutCancel(ctx), a.to, "(No answer, so I'll carry on without it.)")
		}
		return "", tools.ErrNoAnswer
	}
}

func (g *Gateway) askLock(key string) *sync.Mutex {
	g.askMu.Lock()
	defer g.askMu.Unlock()
	if g.askLocks == nil {
		g.askLocks = map[string]*sync.Mutex{}
	}
	if g.askLocks[key] == nil {
		g.askLocks[key] = &sync.Mutex{}
	}
	return g.askLocks[key]
}

// answerPending delivers a message as the answer to a waiting question.
// It reports false when no question from this person is waiting.
func (g *Gateway) answerPending(in channel.Inbound) bool {
	key := sessionKey(in)
	g.askMu.Lock()
	p := g.asks[key]
	if p == nil || p.userID != in.UserID {
		g.askMu.Unlock()
		return false
	}
	delete(g.asks, key)
	g.askMu.Unlock()
	ans := strings.TrimSpace(in.Text)
	if n, err := strconv.Atoi(strings.TrimSuffix(ans, ".")); err == nil && n >= 1 && n <= len(p.options) {
		ans = p.options[n-1].Label // "2" picks the second option
	}
	p.answer <- ans
	return true
}

// formatQuestion writes a question as a chat message.
func formatQuestion(q tools.Question) string {
	var b strings.Builder
	if q.Approval {
		b.WriteString("🔐 ")
	} else {
		b.WriteString("❓ ")
	}
	b.WriteString(q.Text)
	if q.Detail != "" {
		fmt.Fprintf(&b, "\n```\n%s\n```", q.Detail)
	}
	if len(q.Options) > 0 {
		b.WriteString("\n")
		for i, o := range q.Options {
			fmt.Fprintf(&b, "\n%d. %s", i+1, o.Label)
			if o.Description != "" {
				fmt.Fprintf(&b, " (%s)", o.Description)
			}
		}
		b.WriteString("\n\nReply with a number, or write your own answer.")
	}
	return b.String()
}
