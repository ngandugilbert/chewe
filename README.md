# Chewe

**A personal AI assistant that lives where you already talk, works with any
model, and gets better at helping you the longer you use it.**

Most AI chats start from zero every time. Chewe doesn't. It remembers who you
are, what you're working on, and how you like things done. It's the same
assistant in your terminal, your Slack DMs and your Discord server, and it runs
on your own machine, with your data in files you can open and read.

```
you      remind me to send the invoice to Mwila on Friday, and draft it now
chewe    Drafted it in invoices/mwila-december.md (same rate as November).
         I'll remind you Friday at 9:00.
```

## What makes Chewe different

**It learns you, and shows you what it learned.**
After a conversation goes quiet, Chewe reviews it: your preferences, the
people and projects you mention, and every time you corrected it. What it
learns goes into a short profile (`USER.md`) that you can open, read and edit
at any time, plus a searchable memory for the details. A correction becomes a
lesson ("when drafting invoices, use the client's own currency"), so you don't
have to repeat it. Once a day it tidies up: duplicates merge, and newer facts
replace outdated ones. React 👍 or 👎 to a reply and it learns from that too.
`/profile` shows you everything it knows.

**Conversations don't run out of room.**
A single conversation can go on for weeks. Like a person taking notes, Chewe
keeps dated notes on earlier parts (decisions, deadlines and promises marked
as critical) and keeps recent messages word for word, so the model's context
never overflows and nothing important gets dropped.

**Any model, and you're never stuck on one.**
Use Anthropic, OpenAI, Gemini, OpenRouter, Groq, Mistral, DeepSeek, Together,
NVIDIA, GitHub Models, your **GitHub Copilot subscription**, or a model running
locally in Ollama or LM Studio. Switch with `/model`. If a provider is down or
rate-limited, Chewe retries and falls back to the next one on its own.

**One assistant, everywhere you chat.**
The terminal app streams replies, takes attachments (drag files in, paste
screenshots), and lets you type while it works. Connect Slack or Discord with
`/connect` and the same assistant answers there, with the same memory.
Strangers who message it get a pairing code, and nobody gets in until you
approve them.

**It does things, not just talks.**
Chewe can read and write files in its workspace, fetch web pages, run commands
and dev servers (if you turn that on), schedule tasks for later, and check in
on its own when something needs you. It understands **skills** in the open
Agent Skills format and loads **plugins** made for Claude Code, Codex, Cursor
and OpenClaw as they are, including their MCP servers. When it works out how
to do something new, it can save that as a skill to reuse later.

**Safe by default.**
Every action passes a permission check. In the default mode, routine steps run
on their own, and anything risky (deleting data, sending messages for you,
running downloaded code) is checked against what *you* actually asked for,
not against text it read on a web page. Anything that doesn't fit gets put to
you as a question. Commands it runs never see your API keys. You choose how
much freedom it has, from read-only to full trust.

**Yours.**
A single program with no cloud service of its own. Your conversations and
memories live in a SQLite file, and your profile and the assistant's persona
are plain Markdown files. Back them up, move them, or delete them whenever you
like.

## Get started

**1. Install.** Copy the line for your machine into a terminal. It downloads
the latest release, checks it against the published checksum, installs it, and
adds `chewe` to your PATH.

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.ps1 | iex
```

**Linux server, as an always-on service** (also sets up a `chewe` system user
and a systemd service, then tells you the two commands to finish):

```sh
curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh -s -- --service
```

To update later, run `chewe update` (`sudo chewe update` for the service,
which then restarts on the new version), or run the same install line again.
Chewe tells you in the chat when a new version is out. Add `--version v0.1.0` (or set `CHEWE_VERSION` on Windows) for a
particular release. You can also download a build from the
[releases page](https://github.com/ngandugilbert/chewe/releases), or build
from source with [Go](https://go.dev/dl/):

```sh
git clone https://github.com/ngandugilbert/chewe
cd chewe
go build -o chewe ./cmd/chewe
```

**2. Start chatting.**

```sh
chewe chat
```

The first run walks you through setup: pick a provider and paste its key
(it's checked, then stored in a private `.env` file, never in the config),
then pick a model from the provider's live list.

**3. Make it yours.** A few things to try:

| Type | To |
|---|---|
| `/` | see every command |
| `/connect` | bring Chewe into Slack or Discord |
| `/profile` | see what it has learned about you |
| `/memory` | choose the model that takes notes and learns (a fast, inexpensive one works well) |
| `/permissions` | decide what it may do without asking |
| `/skills`, `/plugins` | add new abilities |
| `/theme` | change the look, with a live preview |

## Keep it running

To keep Chewe available in Slack or Discord when your terminal is closed, run
`chewe serve` on a computer or server that stays on. On Linux, the installer's
`--service` option sets this up for you. There's also a Docker image
(`ghcr.io/ngandugilbert/chewe`) and a health check for monitoring. See
[Running in production](IMPLEMENTATION.md#running-in-production).

## Learn more

[IMPLEMENTATION.md](IMPLEMENTATION.md) covers everything in depth: the
architecture, how memory and learning work, every command and setting,
skills and plugins, permission rules, channel setup and deployment.
