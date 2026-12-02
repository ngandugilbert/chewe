package tui

import "context"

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

	// ConfigPath is the file changes are saved to.
	ConfigPath() string
}

// ProviderInfo describes a provider preset and whether it is connected.
type ProviderInfo struct {
	ID, Name, Description string
	KeyURL                string // where to create a key
	NeedsKey              bool
	Custom                bool // asks for a name and base URL
	BaseURL               string
	Connected             bool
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
