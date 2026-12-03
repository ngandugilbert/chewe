package config

// Preset describes a well-known model provider so users can connect one by
// picking it from a list and pasting a key, without looking anything up.
type Preset struct {
	ID          string // provider name used in model refs
	Name        string // display name
	Type        string // anthropic | openai | copilot
	BaseURL     string
	EnvVar      string // where the API key is stored ("" = no key needed)
	KeyURL      string // where to create a key
	Description string
	// Provider tuning applied when connecting.
	MaxTokensParam  string
	ReasoningEffort bool
	// Local servers run on this machine and need no key.
	Local bool
	// Custom asks the user for a name and base URL.
	Custom bool
}

// Presets lists supported providers in display order.
var Presets = []Preset{
	{ID: "anthropic", Name: "Anthropic (Claude)", Type: "anthropic", EnvVar: "ANTHROPIC_API_KEY",
		KeyURL: "https://console.anthropic.com/settings/keys", Description: "Claude models"},
	{ID: "nvidia", Name: "NVIDIA", Type: "openai", BaseURL: "https://integrate.api.nvidia.com/v1", EnvVar: "NVIDIA_API_KEY",
		KeyURL: "https://build.nvidia.com/settings/api-keys", Description: "Nemotron, Llama, DeepSeek, Qwen and more on NVIDIA NIM", MaxTokensParam: "max_tokens"},
	{ID: "openai", Name: "OpenAI", Type: "openai", BaseURL: "https://api.openai.com/v1", EnvVar: "OPENAI_API_KEY",
		KeyURL: "https://platform.openai.com/api-keys", Description: "GPT and o-series models", ReasoningEffort: true},
	{ID: "openrouter", Name: "OpenRouter", Type: "openai", BaseURL: "https://openrouter.ai/api/v1", EnvVar: "OPENROUTER_API_KEY",
		KeyURL: "https://openrouter.ai/settings/keys", Description: "hundreds of models behind one key"},
	{ID: "github-copilot", Name: "GitHub Copilot", Type: "copilot", BaseURL: "https://api.githubcopilot.com", EnvVar: "GITHUB_COPILOT_TOKEN",
		KeyURL: "https://github.com/settings/personal-access-tokens/new", Description: "your Copilot subscription: Claude, GPT, Gemini and more"},
	{ID: "github", Name: "GitHub Models (Copilot)", Type: "openai", BaseURL: "https://models.github.ai/inference", EnvVar: "GITHUB_TOKEN",
		KeyURL: "https://github.com/settings/personal-access-tokens/new", Description: "GPT, Claude, Llama and more with a GitHub token (needs the models:read permission)", MaxTokensParam: "max_tokens"},
	{ID: "gemini", Name: "Google Gemini", Type: "openai", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", EnvVar: "GEMINI_API_KEY",
		KeyURL: "https://aistudio.google.com/apikey", Description: "Gemini models", MaxTokensParam: "max_tokens"},
	{ID: "groq", Name: "Groq", Type: "openai", BaseURL: "https://api.groq.com/openai/v1", EnvVar: "GROQ_API_KEY",
		KeyURL: "https://console.groq.com/keys", Description: "very fast open models", MaxTokensParam: "max_tokens"},
	{ID: "mistral", Name: "Mistral", Type: "openai", BaseURL: "https://api.mistral.ai/v1", EnvVar: "MISTRAL_API_KEY",
		KeyURL: "https://console.mistral.ai/api-keys", Description: "Mistral models", MaxTokensParam: "max_tokens"},
	{ID: "deepseek", Name: "DeepSeek", Type: "openai", BaseURL: "https://api.deepseek.com/v1", EnvVar: "DEEPSEEK_API_KEY",
		KeyURL: "https://platform.deepseek.com/api_keys", Description: "DeepSeek chat and reasoning models", MaxTokensParam: "max_tokens"},
	{ID: "together", Name: "Together AI", Type: "openai", BaseURL: "https://api.together.xyz/v1", EnvVar: "TOGETHER_API_KEY",
		KeyURL: "https://api.together.ai/settings/api-keys", Description: "open models at scale", MaxTokensParam: "max_tokens"},
	{ID: "ollama", Name: "Ollama (local)", Type: "openai", BaseURL: "http://localhost:11434/v1",
		Description: "models running on this computer", MaxTokensParam: "max_tokens", Local: true},
	{ID: "lmstudio", Name: "LM Studio (local)", Type: "openai", BaseURL: "http://localhost:1234/v1",
		Description: "models running on this computer", MaxTokensParam: "max_tokens", Local: true},
	{ID: "custom", Name: "Other OpenAI-compatible API", Type: "openai",
		Description: "any server that speaks the OpenAI chat API", MaxTokensParam: "max_tokens", Custom: true},
}

// PresetByID finds a preset.
func PresetByID(id string) (Preset, bool) {
	for _, p := range Presets {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}
