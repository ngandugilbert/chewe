// Package slack connects the assistant to Slack over Socket Mode (no public
// URL needed). It answers DMs and @mentions, replies in threads, streams
// replies by editing its message, and reports reactions as feedback.
package slack

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/chewe-ai/chewe/internal/channel"
)

// Config for the Slack adapter.
type Config struct {
	BotToken string // xoxb-...
	AppToken string // xapp-... (Socket Mode)
}

// Adapter implements channel.Channel for Slack.
type Adapter struct {
	cfg   Config
	api   *slack.Client
	botID string
	log   *slog.Logger
}

// New creates the adapter.
func New(cfg Config, log *slog.Logger) (*Adapter, error) {
	if cfg.BotToken == "" || cfg.AppToken == "" {
		return nil, fmt.Errorf("slack: bot_token and app_token are required")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Adapter{cfg: cfg, api: slack.New(cfg.BotToken, slack.OptionAppLevelToken(cfg.AppToken)), log: log}, nil
}

// Name implements channel.Channel.
func (a *Adapter) Name() string { return "slack" }

// MaxMessageLen implements channel.Channel. Slack allows more, but long
// messages are truncated in the UI; keep them readable.
func (a *Adapter) MaxMessageLen() int { return 3800 }

// Start implements channel.Channel.
func (a *Adapter) Start(ctx context.Context, h channel.Handler) error {
	auth, err := a.api.AuthTestContext(ctx)
	if err != nil {
		return fmt.Errorf("slack auth: %w", err)
	}
	a.botID = auth.UserID
	a.log.Info("slack connected", "team", auth.Team, "bot", auth.User)

	client := socketmode.New(a.api)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt, ok := <-client.Events:
				if !ok {
					return
				}
				a.dispatch(ctx, client, evt, h)
			}
		}
	}()
	return client.RunContext(ctx)
}

func (a *Adapter) dispatch(ctx context.Context, client *socketmode.Client, evt socketmode.Event, h channel.Handler) {
	if evt.Type != socketmode.EventTypeEventsAPI {
		return
	}
	api, ok := evt.Data.(slackevents.EventsAPIEvent)
	if !ok {
		return
	}
	if evt.Request != nil {
		_ = client.Ack(*evt.Request) // a lost ack is retried by Slack
	}
	if api.Type != slackevents.CallbackEvent {
		return
	}
	switch ev := api.InnerEvent.Data.(type) {
	case *slackevents.MessageEvent:
		// Channel messages arrive as app_mention; here we take DMs only.
		if (ev.SubType != "" && ev.SubType != "file_share") || ev.BotID != "" || ev.User == "" || ev.User == a.botID {
			return
		}
		if !ev.IsIM() && !ev.IsMpIM() {
			return
		}
		h.OnMessage(ctx, channel.Inbound{
			Channel: "slack", ChatID: ev.Channel, ThreadID: ev.ThreadTimeStamp, MessageID: ev.TimeStamp,
			UserID: ev.User, Text: a.clean(ev.Text), IsDM: ev.IsIM(), Mentioned: ev.IsIM() || strings.Contains(ev.Text, "<@"+a.botID+">"),
			Attachments: a.attachments(ev.Message),
		})
	case *slackevents.AppMentionEvent:
		if ev.BotID != "" || ev.User == a.botID {
			return
		}
		thread := ev.ThreadTimeStamp
		if thread == "" {
			thread = ev.TimeStamp // start a thread under the mention
		}
		h.OnMessage(ctx, channel.Inbound{
			Channel: "slack", ChatID: ev.Channel, ThreadID: thread, MessageID: ev.TimeStamp,
			UserID: ev.User, Text: a.clean(ev.Text), Mentioned: true,
			Attachments: a.files(ev.Files),
		})
	case *slackevents.ReactionAddedEvent:
		if ev.ItemUser != a.botID || ev.Item.Type != "message" {
			return
		}
		h.OnReaction(ctx, channel.Reaction{
			Channel: "slack", ChatID: ev.Item.Channel, MessageID: ev.Item.Timestamp, UserID: ev.User, Emoji: ev.Reaction,
		})
	}
}

var link = regexp.MustCompile(`<(https?://[^|>]+)(?:\|[^>]*)?>`)

func (a *Adapter) clean(text string) string {
	text = strings.ReplaceAll(text, "<@"+a.botID+">", "")
	text = link.ReplaceAllString(text, "$1") // <https://x|label> -> https://x
	text = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(text)
	return strings.TrimSpace(text)
}

// Send implements channel.Channel.
func (a *Adapter) Send(ctx context.Context, to channel.Target, text string) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if to.ThreadID != "" {
		opts = append(opts, slack.MsgOptionTS(to.ThreadID))
	}
	_, ts, err := a.api.PostMessageContext(ctx, to.ChatID, opts...)
	return ts, err
}

// Edit implements channel.Editor.
func (a *Adapter) Edit(ctx context.Context, to channel.Target, messageID, text string) error {
	_, _, _, err := a.api.UpdateMessageContext(ctx, to.ChatID, messageID, slack.MsgOptionText(text, false))
	return err
}

// Check verifies the tokens and describes the connection, e.g. "@chewe in Acme".
func (a *Adapter) Check(ctx context.Context) (string, error) {
	r, err := a.api.AuthTestContext(ctx)
	if err != nil {
		return "", fmt.Errorf("slack rejected the bot token: %w", err)
	}
	return "@" + r.User + " in " + r.Team, nil
}

func (a *Adapter) attachments(m *slack.Msg) []channel.Attachment {
	if m == nil {
		return nil
	}
	return a.files(m.Files)
}

// files describes shared files; they are downloaded (with the bot token,
// scope files:read) only if the gateway accepts the message.
func (a *Adapter) files(fs []slack.File) []channel.Attachment {
	var out []channel.Attachment
	for _, f := range fs {
		url := f.URLPrivateDownload
		if url == "" {
			url = f.URLPrivate
		}
		if url == "" {
			continue
		}
		out = append(out, channel.Attachment{
			Name: f.Name, MediaType: f.Mimetype, Size: int64(f.Size),
			Fetch: channel.FetchURL(nil, url, http.Header{"Authorization": {"Bearer " + a.cfg.BotToken}}),
		})
	}
	return out
}

// SendFile implements channel.FileSender (scope files:write).
func (a *Adapter) SendFile(ctx context.Context, to channel.Target, f channel.OutFile, caption string) error {
	_, err := a.api.UploadFileContext(ctx, slack.UploadFileParameters{
		Reader: bytes.NewReader(f.Data), FileSize: len(f.Data), Filename: f.Name, Title: f.Name,
		InitialComment: caption, Channel: to.ChatID, ThreadTimestamp: to.ThreadID,
	})
	return err
}
