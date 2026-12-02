# Chewe

A personal AI assistant that lives in your chat apps, works with any model, and keeps learning how to help you better.

## Quick start

```sh
go build -o chewe ./cmd/chewe
chewe chat
```

That's all. On first run `chewe chat` creates `~/.chewe/chewe.yaml` (or uses
`./chewe.yaml` if present) and walks you through setup:

1. **Pick a provider**: Anthropic, NVIDIA, OpenAI, OpenRouter, Gemini, Groq,
   Mistral, DeepSeek, Together, Ollama, LM Studio, or any OpenAI-compatible
   server. Paste a key; it is verified, then stored in `.env` next to the
   config (the config only references `${NAME}`).
2. **Pick a model** from the list fetched live from your providers. Type to
   search, e.g. `llama 70b`.
3. Optionally **connect Slack or Discord** with `/connect`. It starts right
   away; no restart is needed.

Type `/` in the chat to see every command. All changes are saved to the
config file and keep its comments. `chewe serve` runs the messaging channels
without the terminal, e.g. on a server.

## Architecture

Four layers, each depending only on the one below it:

```
 channel layer   Slack · Discord · terminal        internal/channel/*
      │          gateway: access, sessions,        internal/gateway
      │          commands, scheduler, heartbeat
 AI layer        persona, memory, recall,          internal/brain
      │          skills, continuous learning
 harness layer   agent loop, tools, policy,        internal/harness, internal/tools
      │          compaction, lanes, transcripts    internal/store
 provider layer  neutral types, router             internal/llm
                 Anthropic · any OpenAI-compatible internal/provider/*
```

**Provider layer.** Everything above speaks `llm.Message`/`llm.Request`; no vendor type leaks out. Models are addressed as `provider/model` or an alias (`smart`, `fast`). The router retries transient errors with backoff (honouring `Retry-After`), walks a fallback chain across providers on outages or refusals, and opens a per-provider circuit breaker after repeated failures. When a retry discards streamed text it emits a `reset` event so channels clear the partial output. Adding a provider means implementing one interface: `Stream(ctx, req, onEvent) (*Response, error)`.

**Harness layer.** Runs the loop: build request → stream → run tool calls in parallel (per-call timeout, panic recovery, schema-strict args) → feed results back. Every message is persisted as it happens. A crash mid-turn is repaired on the next turn (missing tool results get synthetic error results), malformed tool JSON is sanitised before storage. History is append-only, so prompt caches stay valid. Long conversations are compacted into a summary at a clean turn boundary. Lanes run each conversation in order while conversations run in parallel, and messages that arrive while the agent is busy are merged into one turn.

**AI layer.** The agent's identity and instructions are plain files in its workspace (`SOUL.md`, `AGENTS.md`, `USER.md`, `HEARTBEAT.md`, `skills/*/SKILL.md`), editable by you and by the agent. Long-term memory (facts, preferences, lessons, notes) lives in SQLite with full-text search. Relevant memories are recalled into each turn, and preferences and lessons sit in the cached system prompt. The **learner** reviews each conversation once it goes quiet, together with your 👍/👎 reactions. From that it adds, corrects or retires memories, writes lessons ("when X, do Y") from corrections, and saves reusable procedures as new skills. Strangers never see your memories, profile or owner-only tools.

**Channel layer.** Adapters implement `Start`/`Send` (plus optional typing, live edits, raw deltas). The gateway handles access (owner list; strangers get a pairing code you approve), group behaviour (answer when mentioned), chat commands, streaming replies by editing one message, reconnecting with backoff, scheduled tasks the agent creates itself, and an optional heartbeat that checks in only when something needs you.

## Talking while it works

You don't have to wait for a reply to finish:

| Key | While it is replying |
|---|---|
| `enter` | queue a follow-up; it is sent when the reply finishes (several queued messages go together) |
| `ctrl+s` / `ctrl+enter` | **send now**: cut the reply short and answer this (plus anything queued) right away |
| `↑` (empty input) | take the last queued follow-up back to edit it |
| `esc` | stop; queued follow-ups return to the input, unsent |

A reply that is cut short stays on screen, and the assistant remembers what
it had said so far, so "no, I meant…" works as you would expect.

## Attachments

Send files the way each place expects: drop them into a Slack or Discord
message, or in the terminal:

| How | In the terminal |
|---|---|
| drag files onto the window | their paths are pasted, and they are attached |
| `/attach` | browse folders and pick a file (`/attach <path>` attaches directly) |
| `alt+v` or `/paste` | attach a screenshot or files copied to the clipboard |
| `backspace` (empty input) | remove the last attachment |

Attachments show as chips above the input and go with your next message; a
message can be just files. Follow-ups queued while it replies keep their own
files.

What the assistant gets:

- **Images** are downscaled to what vision models use (1568 px on the longest side) and sent as images.
- **PDFs** are sent natively to models that read them (Anthropic), and as extracted text to the rest.
- **Text and code** are inlined.
- **Other files** are saved and described, so tools can work on them.

Everything is kept in the workspace under `attachments/<date>/`. Files are
only downloaded from people allowed to talk to the assistant (up to 25 MB).

The assistant can send files back with its `send_file` tool, as a real
attachment on Slack and Discord. In the terminal it shows you the path.

## Chat commands

In the terminal, type `/` to open the command palette.

| Setup | |
|---|---|
| `/login [provider]` | connect an AI provider (key is verified) |
| `/model [provider/model]` | pick the default model from the providers' live lists |
| `/providers`, `/logout` | see / disconnect providers |
| `/connect [slack\|discord]` | connect a messaging channel (guided, live) |
| `/channels`, `/disconnect` | see / stop channels |
| `/pending`, `/approve <code>` | let people who asked talk to your assistant |
| `/attach [path]`, `/paste` | attach files or a clipboard screenshot |

These also work in every channel: `/new` `/stop` `/status` `/model <ref>`
`/remember <text>` `/memories [query]` `/forget <id>` `/jobs` `/cancel <id>`.
Use the `!` prefix on Slack, which reserves `/`.

## Setting up channels

- **Slack**: create an app with Socket Mode on. Add bot scopes `chat:write`, `app_mentions:read`, `im:history`, `im:read`, `reactions:read`, `files:read` and `files:write` (for attachments), and subscribe to events `app_mention`, `message.im`, `reaction_added`. Put the `xoxb-` and `xapp-` tokens in env vars and your member ID in `owners`.
- **Discord**: create a bot, turn on the *Message Content* intent, and invite it with Send Messages and Read Message History. Put the token in an env var and your user ID in `owners`.

## Development

```sh
go test ./...
go vet ./...
```
