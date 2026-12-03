package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

func msg(guild, author string, bot bool, content string, mentions ...string) *discordgo.MessageCreate {
	m := &discordgo.Message{ID: "m1", ChannelID: "c1", GuildID: guild, Content: content,
		Author: &discordgo.User{ID: author, Username: "name-" + author, Bot: bot}}
	for _, id := range mentions {
		m.Mentions = append(m.Mentions, &discordgo.User{ID: id})
	}
	return &discordgo.MessageCreate{Message: m}
}

func TestNewRequiresToken(t *testing.T) {
	if _, err := New(Config{}, nil); err == nil {
		t.Fatal("empty token accepted")
	}
}

func TestInboundDirectMessage(t *testing.T) {
	in, ok := inbound("BOT", msg("", "U1", false, "  hello  "))
	if !ok || !in.IsDM || !in.Mentioned || in.Text != "hello" || in.UserID != "U1" || in.UserName != "name-U1" || in.ChatID != "c1" || in.MessageID != "m1" {
		t.Fatalf("got %+v ok=%v", in, ok)
	}
}

func TestInboundGuildMentionIsStripped(t *testing.T) {
	in, ok := inbound("BOT", msg("g1", "U1", false, "<@BOT> what's up <@!BOT>", "BOT"))
	if !ok || in.IsDM || !in.Mentioned || in.Text != "what's up" {
		t.Fatalf("got %+v", in)
	}
	in, _ = inbound("BOT", msg("g1", "U1", false, "talking to <@U2>", "U2"))
	if in.Mentioned {
		t.Fatal("a guild message mentioning someone else isn't for us")
	}
}

func TestInboundIgnoresBots(t *testing.T) {
	for _, m := range []*discordgo.MessageCreate{
		msg("", "BOT", false, "my own echo"),
		msg("", "B2", true, "another bot"),
		{Message: &discordgo.Message{Content: "no author"}},
		nil,
	} {
		if _, ok := inbound("BOT", m); ok {
			t.Errorf("accepted %+v", m)
		}
	}
}

func TestInboundAttachments(t *testing.T) {
	m := msg("", "U1", false, "see file")
	m.Attachments = []*discordgo.MessageAttachment{{Filename: "a.png", ContentType: "image/png", Size: 3, URL: "https://cdn.example/a.png"}}
	in, _ := inbound("BOT", m)
	if len(in.Attachments) != 1 || in.Attachments[0].Name != "a.png" || in.Attachments[0].MediaType != "image/png" || in.Attachments[0].Fetch == nil {
		t.Fatalf("attachments: %+v", in.Attachments)
	}
}
