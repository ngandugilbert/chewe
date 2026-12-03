package tui

import (
	"context"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Control is what the interface can change while the assistant runs:
// providers, models and channels. The app implements it; every change is
// applied live and saved to the config so it survives restarts.
type Control interface {
	// Providers lists providers that can be connected, with their status.
	Providers() []ProviderInfo
	// Login validates credentials, connects the provider and saves it.
	Login(ctx context.Context, req LoginRequest) (LoginResult, error)
	// Logout disconnects a provider and forgets its key.
	Logout(name string) error

	// Models lists models from one connected provider, or all when provider is "".
	Models(ctx context.Context, provider string) ([]ModelOption, error)
	// Model describes the current default model for display ("" when none).
	Model() string
	// SetModel makes ref ("provider/model" or an alias) the default.
	SetModel(ref string) error

	// Channels lists messaging platforms and their status.
	Channels() []ChannelInfo
	// ConnectChannel validates credentials, saves them and starts the channel.
	ConnectChannel(ctx context.Context, id string, fields map[string]string) (string, error)
	// DisconnectChannel stops a channel and disables it in the config.
	DisconnectChannel(id string) error

	// Conversations in the terminal chat, most recent first.
	Conversations(ctx context.Context) ([]ConversationInfo, error)
	// Conversation is the active conversation: its title and everything said.
	Conversation(ctx context.Context) (title string, msgs []TranscriptMessage, err error)
	// NewConversation starts a fresh one; the current one can be resumed.
	NewConversation(ctx context.Context) error
	// ResumeConversation makes conversation id active.
	ResumeConversation(ctx context.Context, id string) error
	// ForkConversation copies the active conversation into a new one and
	// switches to it. With before > 0 it keeps only the messages before
	// that one and returns its text, to edit and send again.
	ForkConversation(ctx context.Context, before int64) (resend string, err error)
	// RenameConversation titles a conversation ("" = the active one).
	RenameConversation(ctx context.Context, id, title string) error
	// DeleteConversation deletes a conversation ("" = the active one).
	DeleteConversation(ctx context.Context, id string) error

	// Memory describes how memory is set up, and the active conversation's notes.
	Memory(ctx context.Context) (MemoryInfo, error)
	// SetMemoryModel picks the model that writes notes, condenses them and
	// learns ("" = the chat model).
	SetMemoryModel(ref string) error
	// SetMemoryBudget sets how much of the context window a conversation uses.
	SetMemoryBudget(b MemoryBudget) error
	// SetLearning turns learning on or off and tunes it.
	SetLearning(l LearningSettings) error

	// SetTheme saves the interface theme ("auto" or a theme id).
	SetTheme(id string) error

	// ExtensionCommands lists the slash commands skills and plugins add.
	ExtensionCommands() []ExtensionCommand

	// StartBrowserLogin begins signing in to a provider in the browser
	// (providers with BrowserLogin set).
	StartBrowserLogin(ctx context.Context, provider string) (BrowserLogin, error)
	// CompleteSignIn finishes a waiting sign-in with the address the
	// browser ended on.
	CompleteSignIn(ctx context.Context, pasted string) error
	// StartGitHubLogin connects GitHub Copilot (providers with GitHubLogin set).
	StartGitHubLogin(ctx context.Context, req GitHubLoginRequest) (GitHubLogin, error)

	// ConfigPath is the file changes are saved to.
	ConfigPath() string
}

// ExtensionCommand is a slash command from a skill or plugin.
type ExtensionCommand struct {
	Name string // without the slash, e.g. "weekly-review" or "git:commit"
	Args string // argument hint
	Desc string
}

// ProviderInfo describes a provider preset and whether it is connected.
type ProviderInfo struct {
	ID, Name, Description string
	KeyURL                string // where to create a key
	NeedsKey              bool
	Custom                bool // asks for a name and base URL
	BaseURL               string
	Connected             bool
	// BrowserLogin: the provider can also be signed in to in the browser.
	BrowserLogin bool
	// GitHubLogin: the provider connects through a GitHub account.
	GitHubLogin bool
	// DeviceReady: a GitHub OAuth app is set up for the device sign-in.
	DeviceReady bool
}

// BrowserLogin is a provider sign-in waiting for the browser.
type BrowserLogin struct {
	URL string
	// Listening is false when the browser can't come back on its own and
	// the owner must paste the address it ends on.
	Listening bool
	// Wait blocks until the sign-in finishes and the provider is connected.
	Wait func(ctx context.Context) (LoginResult, error)
}

// LoginRequest connects a provider.
type LoginRequest struct {
	Preset  string
	Name    string // custom providers only
	BaseURL string // custom providers, or to override a preset's
	APIKey  string
}

// LoginResult reports a successful login.
type LoginResult struct {
	Provider string
	Models   int // number of models the provider offers (0 = unknown)
}

// ModelOption is one selectable model.
type ModelOption struct {
	Ref    string // provider/model
	Name   string // display name, if the provider gives one
	Detail string // e.g. context window or owner
}

// ChannelInfo describes a messaging platform.
type ChannelInfo struct {
	ID, Name    string
	Connected   bool
	Description string
	Fields      []Field // what ConnectChannel needs
	Help        string  // setup instructions shown above the form
}

// Field is one input in a form.
type Field struct {
	Key, Label, Hint string
	Secret           bool
	Optional         bool
	Default          string
}

// ConversationInfo describes one conversation.
type ConversationInfo struct {
	ID, Short, Title string
	Preview          string // the last thing you said
	Prompts          int    // messages you sent
	Updated          time.Time
	Active           bool
	Forked           bool
}

// TranscriptMessage is one stored message.
type TranscriptMessage struct {
	ID      int64
	Message llm.Message
	At      time.Time
}

// MemoryBudget is how much of the context window a conversation uses, in
// (estimated) tokens.
type MemoryBudget struct {
	ObserveAt   int // recent messages above this are replaced by notes
	ReflectAt   int // notes above this are condensed
	BufferEvery int // notes are written in the background every this many new tokens (-1 = only when needed)
	KeepRecent  int // newest messages always kept word for word
}

// LearningSettings control the learning loop.
type LearningSettings struct {
	Enabled     bool
	IdleMinutes int // a conversation is reviewed once quiet this long
	Skills      bool
}

// MemoryInfo describes the memory setup.
type MemoryInfo struct {
	Model       string // memory model as configured ("" = the chat model)
	Resolved    string // what the memory model resolves to, for display
	ChatModel   string
	ModelWindow int // context window of the memory model in tokens (0 = unknown)
	ChatWindow  int // context window of the chat model (0 = unknown)
	Budget      MemoryBudget
	Learning    LearningSettings
	Memories    int // saved long-term memories
	ProfileSize int // characters in USER.md
	ProfileMax  int
	// The active conversation.
	Conversation ConversationMemory
}

// ConversationMemory is one conversation's notes.
type ConversationMemory struct {
	LiveTokens    int // messages still in context word for word
	NoteTokens    int
	NoteBlocks    int
	Reflections   int
	PendingBlocks int // notes written ahead, not yet in use
	Task          string
}
