// Package discord connects the assistant to Discord through the gateway
// websocket. It answers DMs and @mentions, shows typing, streams replies by
// editing its message, passes image attachments to the model, and reports
// reactions as feedback.
package discord

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/chewe-ai/chewe/internal/channel"
)

// Config for the Discord adapter.
type Config struct {
	Token string // bot token
}

// Adapter implements channel.Channel for Discord.
type Adapter struct {
	cfg Config
	s   *discordgo.Session
	log *slog.Logger
}

// New creates the adapter. The bot needs the Message Content privileged intent.
func New(cfg Config, log *slog.Logger) (*Adapter, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("discord: token is required")
	}
	s, err := discordgo.New("Bot " + cfg.Token)
	if err != nil {
		return nil, err
	}
	s.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages |
		discordgo.IntentMessageContent | discordgo.IntentsGuildMessageReactions | discordgo.IntentsDirectMessageReactions
	if log == nil {
		log = slog.Default()
	}
	return &Adapter{cfg: cfg, s: s, log: log}, nil
}

// Name implements channel.Channel.
func (a *Adapter) Name() string { return "discord" }

// MaxMessageLen implements channel.Channel.
func (a *Adapter) MaxMessageLen() int { return 1900 }

// Start implements channel.Channel.
func (a *Adapter) Start(ctx context.Context, h channel.Handler) error {
	remove1 := a.s.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		if s.State.User == nil {
			return
		}
		if in, ok := inbound(s.State.User.ID, m); ok {
			h.OnMessage(ctx, in)
		}
	})
	defer remove1()

	remove2 := a.s.AddHandler(func(s *discordgo.Session, r *discordgo.MessageReactionAdd) {
		if s.State.User == nil || r.UserID == s.State.User.ID {
			return
		}
		h.OnReaction(ctx, channel.Reaction{
			Channel: "discord", ChatID: r.ChannelID, MessageID: r.MessageID, UserID: r.UserID, Emoji: r.Emoji.Name,
		})
	})
	defer remove2()

	if err := a.s.Open(); err != nil {
		return fmt.Errorf("discord open: %w", err)
	}
	a.log.Info("discord connected", "bot", a.s.State.User.Username)
	<-ctx.Done()
	return a.s.Close()
}

// inbound turns a Discord message into one for the gateway; ok is false
// for messages from bots, including this one (me is its user id).
func inbound(me string, m *discordgo.MessageCreate) (in channel.Inbound, ok bool) {
	if m == nil || m.Message == nil || m.Author == nil || m.Author.Bot || m.Author.ID == me {
		return in, false
	}
	mentioned := m.GuildID == ""
	for _, u := range m.Mentions {
		if u != nil && u.ID == me {
			mentioned = true
		}
	}
	text := strings.NewReplacer("<@"+me+">", "", "<@!"+me+">", "").Replace(m.Content)
	in = channel.Inbound{
		Channel: "discord", ChatID: m.ChannelID, MessageID: m.ID,
		UserID: m.Author.ID, UserName: m.Author.Username, Text: strings.TrimSpace(text),
		IsDM: m.GuildID == "", Mentioned: mentioned,
	}
	for _, att := range m.Attachments {
		// Downloaded only if the gateway accepts the message.
		in.Attachments = append(in.Attachments, channel.Attachment{
			Name: att.Filename, MediaType: att.ContentType, Size: int64(att.Size),
			Fetch: channel.FetchURL(nil, att.URL, nil),
		})
	}
	return in, true
}

// Send implements channel.Channel.
func (a *Adapter) Send(ctx context.Context, to channel.Target, text string) (string, error) {
	msg := &discordgo.MessageSend{Content: text, AllowedMentions: &discordgo.MessageAllowedMentions{}}
	if to.ReplyTo != "" {
		msg.Reference = &discordgo.MessageReference{MessageID: to.ReplyTo, ChannelID: to.ChatID}
	}
	m, err := a.s.ChannelMessageSendComplex(to.ChatID, msg, discordgo.WithContext(ctx))
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// Edit implements channel.Editor.
func (a *Adapter) Edit(ctx context.Context, to channel.Target, messageID, text string) error {
	_, err := a.s.ChannelMessageEdit(to.ChatID, messageID, text, discordgo.WithContext(ctx))
	return err
}

// Typing implements channel.Typer.
func (a *Adapter) Typing(ctx context.Context, to channel.Target) error {
	return a.s.ChannelTyping(to.ChatID, discordgo.WithContext(ctx))
}

// Check verifies the token and describes the connection, e.g. "@chewe#1234".
func (a *Adapter) Check(ctx context.Context) (string, error) {
	u, err := a.s.User("@me", discordgo.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("discord rejected the token: %w", err)
	}
	return "@" + u.Username, nil
}

// SendFile implements channel.FileSender.
func (a *Adapter) SendFile(ctx context.Context, to channel.Target, f channel.OutFile, caption string) error {
	msg := &discordgo.MessageSend{
		Content:         caption,
		AllowedMentions: &discordgo.MessageAllowedMentions{},
		Files:           []*discordgo.File{{Name: f.Name, ContentType: f.MediaType, Reader: bytes.NewReader(f.Data)}},
	}
	_, err := a.s.ChannelMessageSendComplex(to.ChatID, msg, discordgo.WithContext(ctx))
	return err
}
