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

**Harness layer.** Runs the loop: build request → stream → run tool calls in parallel (per-call timeout, panic recovery, schema-strict args) → feed results back. Every message is persisted as it happens. A crash mid-turn is repaired on the next turn (missing tool results get synthetic error results), malformed tool JSON is sanitised before storage. History is append-only, so prompt caches stay valid. Long conversations stay inside the context window with observational memory (below). Lanes run each conversation in order while conversations run in parallel, and messages that arrive while the agent is busy are merged into one turn.

**AI layer.** What the assistant knows lives in two places, and each thing goes in exactly one:

| Where | What | Edited by |
|---|---|---|
| `USER.md` | your profile: Basics, Work, People, Preferences. Read with every message, so it stays a short summary | the assistant as it learns, and you |
| `SOUL.md` | the assistant's persona and voice | the assistant, only when you ask it to change |
| `AGENTS.md` | your standing instructions to it | you (the assistant only when asked) |
| `HEARTBEAT.md` | what it checks on each heartbeat | you, or the assistant when you ask |
| memory (SQLite, full-text search) | everything more specific: project and people details, events, decisions, follow-ups, and lessons ("when X, do Y") | the assistant |

The assistant edits the files section by section with its `profile_update` tool. Each file is capped at 8,000 characters, and previous versions are kept in `workspace/.history/`. It won't save a memory that repeats your profile. Relevant memories are recalled into each turn.

The **learner** reviews each conversation once it goes quiet, together with your 👍/👎 reactions. It updates your profile, adds, corrects or retires memories, writes lessons from corrections, and saves reusable procedures as skills. Once a day, when anything changed, it also **consolidates**: essentials that ended up in memory move into your profile, duplicates are merged, and contradictions resolve in favour of the newest information. `/profile` shows what it knows about you (`/profile soul` its persona). Strangers never see your profile, memories or owner-only tools.

**Channel layer.** Adapters implement `Start`/`Send` (plus optional typing, live edits, raw deltas). The gateway handles access (owner list; strangers get a pairing code you approve), group behaviour (answer when mentioned), chat commands, streaming replies by editing one message, reconnecting with backoff, scheduled tasks the agent creates itself, and an optional heartbeat that checks in only when something needs you.

## Long conversations

A conversation can run for weeks without outgrowing the model's context
window. Chewe keeps it the way a person keeps notes:

```
 system prompt   soul, profile, instructions, lessons   (stable, cached)
 observations    dated notes on the earlier conversation (grows at the end)
 recent messages word for word
 your message
```

- **Observer.** After a turn, once about 6k tokens of new messages have
  piled up, a background model writes dated notes on them, marked 🔴
  critical (facts, decisions, promises, deadlines, open requests,
  corrections), 🟡 useful context and 🟢 minor, with relative dates resolved
  ("Friday (meaning 2026-12-11)") and the task in progress. Nothing waits for it.
- **Activation.** When recent messages pass 30k tokens, the notes take their
  place, keeping the newest ~6k tokens word for word and always cutting
  between turns. This needs no model call. Only when the background work has
  fallen behind (past 36k tokens) does a turn wait for the observer.
- **Reflector.** When the notes pass 40k tokens they are rewritten shorter:
  related notes merged, the current state kept where things changed,
  finished work condensed to a line. A rewrite that isn't shorter is discarded.
- **Safety net.** If a provider still says a request is too long, Chewe
  observes everything before the current turn, trims large tool output,
  and retries once.

The full transcript is always kept (`/resume`, `/fork` and the learner read
it); only the model's view is condensed. The notes stay with their
conversation: `/new` starts clean, and `/fork` carries over the notes that
lie wholly before the fork point. What should outlive a conversation moves to
your profile and memories through the learner. It reviews long or busy
conversations in chunks, so none of it is skipped. When your profile nears its
size limit, the learner condenses it and moves the details to memory, instead
of dropping new information.

### Setting it up: `/memory`

Type `/memory` in the terminal for a menu. Every change applies right away
and is saved to the config.

| Command | |
|---|---|
| `/memory status` | how memory is set up, with warnings if something won't fit, and this conversation's notes: how much is word for word, how much is notes, and the task in progress |
| `/memory model [provider/model\|chat]` | the model that writes notes, condenses them and learns about you. Without a model, the providers' live lists open to search, as with `/model`; `chat` uses the chat model. A fast, inexpensive model with 128k+ context works best |
| `/memory budget [fit\|large\|standard\|medium\|small\|tiny\|custom]` | how much of the context window a conversation uses. `fit` sizes it to your chat model's context window; the presets match 200k, 128k (default), 64k, 32k and 8–16k windows; `custom` sets each number |
| `/memory learning [on\|off]` | turn learning on or off; without an argument, also set how long a conversation must be quiet before it is reviewed, and whether skills are saved |

The same settings live in the config, under `agent.background_model`,
`memory:` (`observe_at_tokens`, `reflect_at_tokens`, `buffer_every_tokens`,
`keep_recent_tokens`) and `learning:`.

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

## Conversations

Every chat (the terminal, a Slack DM or thread, a Discord channel) keeps
its conversations. Starting a new one never loses the old one, and what the
assistant has learned about you is shared by all of them.

| Command | |
|---|---|
| `/new` | start a fresh conversation |
| `/resume [search]` | go back to an earlier one: a searchable list, most recent first, with what you last said |
| `/fork` | branch off a copy and carry on there; the original stays as it is. Pick one of your messages to start again from just before it, with that message back in the input to edit |
| `/rename [title]` | conversations are named automatically from how they start; this changes the name |
| `/delete [search]` | delete one, after confirming |

The terminal opens where you left off, showing the conversation so far,
and the footer shows which conversation you are in. Switching while a reply
is being written stops it; anything you had queued goes back into the input.
On Slack and Discord, `!conversations` lists them by number for `!resume 2`.

## Themes

Type `/theme` to pick one. Moving through the list previews each theme
live; enter keeps it and esc goes back. Your choice is saved (`ui.theme` in
the config), and `CHEWE_THEME=<name>` overrides it for a single run.

| Theme | |
|---|---|
| `auto` (default) | follows your terminal: Chewe on dark backgrounds, Chewe Light on light ones |
| `chewe`, `chewe-light`, `mono` | use your terminal's own background |
| `midnight`, `dracula`, `nord`, `gruvbox`, `tokyo-night`, `catppuccin`, `rose-pine` | dark, and repaint the terminal background |
| `solarized-light`, `paper` | light, and repaint the terminal background |

A theme colours everything: the banner, messages, tool activity, dialogs,
the input box, and rendered markdown (headings, links, code). Themes that
repaint the background restore your terminal's colours when you quit. Every
theme is tested for readable contrast.

## Chat commands

In the terminal, type `/` to open the command palette. `/help` lists every
command and key, and `/help <command>` explains one, with examples.

| Setup | |
|---|---|
| `/login [provider]` | connect an AI provider (key is verified) |
| `/model [provider/model]` | pick the default model from the providers' live lists |
| `/providers`, `/logout` | see / disconnect providers |
| `/connect [slack\|discord]` | connect a messaging channel (guided, live) |
| `/channels`, `/disconnect` | see / stop channels |
| `/pending`, `/approve <code>` | let people who asked talk to your assistant |
| `/attach [path]`, `/paste` | attach files or a clipboard screenshot |
| `/memory [status\|model\|budget\|learning]` | set up memory: the memory model, context budget and learning |
| `/theme [name]` | change the colour theme, with live preview |

These also work in every channel: `/new` `/conversations` `/resume <n>`
`/fork` `/rename <title>` `/delete [n]` `/stop` `/status` `/model <ref>`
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
