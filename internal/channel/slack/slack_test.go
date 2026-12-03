package slack

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/chewe-ai/chewe/internal/channel"
)

type recorder struct {
	mu        sync.Mutex
	messages  []channel.Inbound
	reactions []channel.Reaction
}

func (r *recorder) OnMessage(_ context.Context, in channel.Inbound) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, in)
}

func (r *recorder) OnReaction(_ context.Context, x channel.Reaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reactions = append(r.reactions, x)
}

func testAdapter(t *testing.T, apiURL string) *Adapter {
	t.Helper()
	a, err := New(Config{BotToken: "xoxb-test", AppToken: "xapp-test"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if apiURL != "" {
		a.api = slack.New("xoxb-test", slack.OptionAPIURL(apiURL+"/"))
	}
	a.botID = "UBOT"
	return a
}

func event(inner any) socketmode.Event {
	return socketmode.Event{Type: socketmode.EventTypeEventsAPI, Data: slackevents.EventsAPIEvent{
		Type: slackevents.CallbackEvent, InnerEvent: slackevents.EventsAPIInnerEvent{Data: inner},
	}}
}

func TestNewRequiresBothTokens(t *testing.T) {
	if _, err := New(Config{BotToken: "xoxb"}, nil); err == nil {
		t.Fatal("missing app token accepted")
	}
}

func TestDispatchDirectMessage(t *testing.T) {
	a, rec := testAdapter(t, ""), &recorder{}
	a.dispatch(context.Background(), nil, event(&slackevents.MessageEvent{
		Type: "message", User: "UOWNER", Channel: "D123", ChannelType: "im", TimeStamp: "1.1",
		Text: "hi <@UBOT> see <https://example.com|example> &amp; 1 &lt; 2",
	}), rec)
	if len(rec.messages) != 1 {
		t.Fatalf("got %d messages", len(rec.messages))
	}
	in := rec.messages[0]
	if !in.IsDM || !in.Mentioned || in.UserID != "UOWNER" || in.ChatID != "D123" || in.MessageID != "1.1" {
		t.Fatalf("wrong inbound: %+v", in)
	}
	if in.Text != "hi  see https://example.com & 1 < 2" {
		t.Fatalf("text not cleaned: %q", in.Text)
	}
}

func TestDispatchIgnoresBotsEditsAndChannelChatter(t *testing.T) {
	a, rec := testAdapter(t, ""), &recorder{}
	for _, ev := range []*slackevents.MessageEvent{
		{User: "UOWNER", Channel: "D1", ChannelType: "im", BotID: "B1", Text: "from a bot"},
		{User: "UBOT", Channel: "D1", ChannelType: "im", Text: "my own message"},
		{User: "UOWNER", Channel: "D1", ChannelType: "im", SubType: "message_changed", Text: "edited"},
		{User: "", Channel: "D1", ChannelType: "im", Text: "no user"},
		{User: "UOWNER", Channel: "C1", ChannelType: "channel", Text: "not to us"}, // arrives as app_mention instead
	} {
		a.dispatch(context.Background(), nil, event(ev), rec)
	}
	a.dispatch(context.Background(), nil, event(&slackevents.AppMentionEvent{User: "UBOT", Channel: "C1", Text: "self"}), rec)
	if len(rec.messages) != 0 {
		t.Fatalf("should ignore all, got %+v", rec.messages)
	}
}

func TestDispatchMentionStartsThread(t *testing.T) {
	a, rec := testAdapter(t, ""), &recorder{}
	a.dispatch(context.Background(), nil, event(&slackevents.AppMentionEvent{
		User: "UOWNER", Channel: "C1", TimeStamp: "5.5", Text: "<@UBOT> summarize",
	}), rec)
	a.dispatch(context.Background(), nil, event(&slackevents.AppMentionEvent{
		User: "UOWNER", Channel: "C1", TimeStamp: "6.6", ThreadTimeStamp: "5.5", Text: "<@UBOT> more",
	}), rec)
	if len(rec.messages) != 2 {
		t.Fatalf("got %d messages", len(rec.messages))
	}
	if m := rec.messages[0]; m.ThreadID != "5.5" || m.IsDM || !m.Mentioned || m.Text != "summarize" {
		t.Fatalf("new mention: %+v", m)
	}
	if m := rec.messages[1]; m.ThreadID != "5.5" {
		t.Fatalf("mention in thread must stay in it: %+v", m)
	}
}

func TestDispatchReactionsOnlyOnOurMessages(t *testing.T) {
	a, rec := testAdapter(t, ""), &recorder{}
	mine := &slackevents.ReactionAddedEvent{User: "UOWNER", ItemUser: "UBOT", Reaction: "+1",
		Item: slackevents.Item{Type: "message", Channel: "D1", Timestamp: "9.9"}}
	other := &slackevents.ReactionAddedEvent{User: "UOWNER", ItemUser: "USOMEONE", Reaction: "+1",
		Item: slackevents.Item{Type: "message", Channel: "D1", Timestamp: "9.8"}}
	a.dispatch(context.Background(), nil, event(mine), rec)
	a.dispatch(context.Background(), nil, event(other), rec)
	if len(rec.reactions) != 1 || rec.reactions[0] != (channel.Reaction{Channel: "slack", ChatID: "D1", MessageID: "9.9", UserID: "UOWNER", Emoji: "+1"}) {
		t.Fatalf("reactions: %+v", rec.reactions)
	}
}

func TestAttachmentsCarryBotToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("file-bytes"))
	}))
	defer srv.Close()
	a := testAdapter(t, "")
	atts := a.files([]slack.File{{Name: "a.txt", Mimetype: "text/plain", Size: 10, URLPrivateDownload: srv.URL + "/a"}, {Name: "no-url"}})
	if len(atts) != 1 || atts[0].Name != "a.txt" {
		t.Fatalf("attachments: %+v", atts)
	}
	data, err := atts[0].Fetch(context.Background())
	if err != nil || string(data) != "file-bytes" || gotAuth != "Bearer xoxb-test" {
		t.Fatalf("fetch: %q %v auth=%q", data, err, gotAuth)
	}
}

func TestSendAndEditInThread(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		calls[r.URL.Path] = r.Form
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": r.Form.Get("channel"), "ts": "42.0"})
	}))
	defer srv.Close()
	a := testAdapter(t, srv.URL)
	to := channel.Target{Channel: "slack", ChatID: "C1", ThreadID: "5.5"}
	ts, err := a.Send(context.Background(), to, "hello")
	if err != nil || ts != "42.0" {
		t.Fatalf("send: %q %v", ts, err)
	}
	if f := calls["/chat.postMessage"]; f.Get("channel") != "C1" || f.Get("text") != "hello" || f.Get("thread_ts") != "5.5" {
		t.Fatalf("postMessage form: %v", f)
	}
	if err := a.Edit(context.Background(), to, "42.0", "hello again"); err != nil {
		t.Fatal(err)
	}
	if f := calls["/chat.update"]; f.Get("ts") != "42.0" || f.Get("text") != "hello again" {
		t.Fatalf("update form: %v", f)
	}
}
