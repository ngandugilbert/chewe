# Chewe

**A personal AI assistant that remembers you, works with any model, and runs on your own machine.**

```
you      remind me to send the invoice to Mwila on Friday, and draft it now
chewe    Drafted it in invoices/mwila-december.md (same rate as November).
         I'll remind you Friday at 9:00.
```

## Install

**Linux / macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.ps1 | iex
```

Then run:

```sh
chewe chat
```

The first run asks for a provider, an API key and a model. That's all the setup there is.

## Why Chewe

- **It remembers.** Chewe learns your preferences, people and projects, and learns from your corrections. Everything it knows sits in `USER.md`, a file you can read and edit. `/profile` shows it.
- **Conversations don't run out of room.** It takes notes on older messages, so one conversation can go on for weeks without losing what matters.
- **Any model.** Anthropic, OpenAI, Gemini, OpenRouter, Groq, Mistral, DeepSeek, GitHub Copilot, Ollama, LM Studio and more. Switch with `/model`. If one provider goes down, Chewe falls back to the next.
- **Terminal, Slack and Discord.** The same assistant, with the same memory, wherever you chat. `/connect` sets it up.
- **It does things.** It works with files, fetches web pages, runs commands, schedules tasks, and uses Agent Skills and Claude Code / Codex / Cursor plugins (MCP servers included).
- **Safe by default.** Risky actions are checked against what *you* asked for, and anything unclear is put to you as a question. Commands never see your API keys.
- **Your data stays yours.** It's a single program with no cloud service. Your data lives in a SQLite file and plain Markdown files.

## Useful commands

| Command | What it does |
|---|---|
| `/` | List every command |
| `/model` | Switch model |
| `/connect` | Add Slack or Discord |
| `/profile` | See what Chewe knows about you |
| `/permissions` | Choose what it may do without asking |
| `/skills`, `/plugins` | Add abilities |

## Keep it running

Run `chewe serve` on a machine that stays on, or install it as a Linux service:

```sh
curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh -s -- --service
```

A Docker image is also available: `ghcr.io/ngandugilbert/chewe`.

To update, run `chewe update`. Chewe tells you when a new version is out.

## More

[IMPLEMENTATION.md](IMPLEMENTATION.md) covers the details: architecture, memory, every command and setting, permissions, channels and deployment. Builds are on the [releases page](https://github.com/ngandugilbert/chewe/releases). To build from source, run `go build -o chewe ./cmd/chewe`.
