# Chewe: how it works

The full reference: every command, setting and moving part. New to Chewe?
Start with the [README](README.md).

## Quick start

```sh
go build -o chewe ./cmd/chewe
chewe chat
```

That's all. On first run `chewe chat` creates `~/.chewe/chewe.yaml` (or uses
`./chewe.yaml` if present) and walks you through setup:

1. **Pick a provider**: Anthropic, GitHub Copilot, NVIDIA, OpenAI, OpenRouter, GitHub Models, Gemini, Groq,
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
      │          skills, plugins, MCP tools,       internal/skills, internal/plugins,
      │          continuous learning               internal/mcp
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

## Skills and plugins

**Skills** are folders with a `SKILL.md`: front matter with a `name` and a
`description` saying when to use it, then the instructions, optionally with
`scripts/`, `references/` and `assets/`. This is the open
[Agent Skills](https://agentskills.io) format, so skills written for other
agents work unchanged. The assistant sees each skill's name and description,
loads one with its `skill_load` tool when a task matches, and reads the
skill's other files only when the instructions point to them. You can also run
a skill yourself as `/<name> [request]`.

Skills are found in, highest precedence first:

| Where | |
|---|---|
| `workspace/skills/` | yours: the ones you install, write, or the assistant learns |
| `~/.agents/skills/` | shared with other agents (`skills.shared: false` turns it off) |
| `skills.dirs` in the config | any extra folders |
| plugins | `/<plugin>:<skill>` |

A skill whose requirements aren't met here (`os`, or OpenClaw's
`metadata.openclaw.requires` with `bins`, `anyBins` and `env`) is listed but
not offered. `disable-model-invocation: true` makes a skill run only when
you type it; `user-invocable: false` hides it from the slash commands.

| Command | |
|---|---|
| `/skills` | list skills and their status |
| `/skills show <name>` | what it does, where it is, its files |
| `/skills install <source>` | copy skills from a folder, `owner/repo[/folder]` or a git URL into your workspace |
| `/skills remove <name>` | delete one of your workspace skills (a copy goes to `.history/skills/`) |
| `/skills enable\|disable <name>` | turn any skill on or off |

**Plugins** bundle skills, slash commands and MCP servers. Plugins built for
Claude Code (`.claude-plugin/plugin.json`), Codex, Cursor and OpenClaw
(`openclaw.plugin.json`) load as they are; Chewe's own manifest is
`.chewe-plugin/plugin.json`, and every field in it is optional.

- `skills/<name>/SKILL.md` become `/<plugin>:<name>` and join the catalog.
- `commands/*.md` become `/<plugin>:<name>` (sub-folders add `:segments`;
  the bare `/<name>` works when only one plugin has it). `$ARGUMENTS`, `$1`…`$9`,
  `argument-hint` and `${CLAUDE_PLUGIN_ROOT}` work as in Claude Code.
- `.mcp.json` (or `mcpServers` in the manifest) starts MCP servers, over stdio
  or streamable HTTP, and their tools become the assistant's, named
  `<plugin>__<tool>`. They are owner-only. `${CLAUDE_PLUGIN_ROOT}`,
  `${CLAUDE_PLUGIN_DATA}` (a folder kept across updates) and `${ENV_VAR}`
  are filled in. `plugins.mcp_servers: false` keeps them all off.
- Hooks, subagents, LSP servers and output styles have no equivalent in
  Chewe; `/plugins info` lists them as not used rather than dropping them
  silently. Commands' ``!`command` `` lines are not run automatically: the
  assistant is asked to run them with its shell tool.

| Command | |
|---|---|
| `/plugins` | list installed plugins |
| `/plugins info <name>` | what it adds, where it came from, its MCP servers and their status |
| `/plugins install <source> [--link]` | from a folder, `owner/repo[/folder][#ref]`, a git URL, or `name@marketplace`; `--link` uses a local folder in place, for plugin development |
| `/plugins uninstall <name>` | remove it (its data folder is kept) |
| `/plugins enable\|disable <name>` | its skills, commands and tools come and go together |
| `/plugins update [name]` | fetch the latest version (all when no name); a version that doesn't load is not installed |
| `/plugins reload` | re-read plugins from disk and restart their servers |
| `/plugins marketplace add\|list\|remove\|update` | plugin catalogs in Claude Code's `marketplace.json` format, e.g. `anthropics/claude-plugins-official` |
| `/plugins browse [marketplace] [search]` | what you can install; `/plugins install <name>` finds it when one marketplace lists it |

**Signing in to MCP servers.** When a plugin's HTTP server answers that it
needs authorization, `/plugins` shows it as *needs sign-in* and
`/plugins login <plugin> [server]` signs in with the MCP authorization
spec: the server's protected resource metadata and its authorization
server's metadata are discovered, chewe registers itself when the server
allows it (or uses `"oauth": {"clientId", "clientSecret", "callbackPort",
"scopes"}` from `.mcp.json`), and the sign-in uses PKCE and the server's
resource indicator. Tokens are kept in `<data_dir>/oauth.json` (readable only
by you), renewed with their refresh token, and the server's tools appear as
soon as you approve. `/plugins logout <plugin>` forgets the token.

The browser returns to a callback server on this computer. When it can't
(chewe runs on another machine, or the port is blocked), copy the address
the browser ended on, even if the page didn't load, and send
`/auth <address>`. `/auth` alone lists the sign-ins that are waiting.

Installing needs `git` for repositories. Plugins live in
`<data_dir>/plugins/` (`plugins.dir`), with what's installed and enabled in
`state.json` there. Skills and plugins are managed only by the owner, and
work from Slack and Discord too (`!skills`, `!plugins`, `!<skill>`).

## Permissions and questions

Every tool call passes a permission check first. What runs without asking
depends on the mode (`/permissions mode <mode>`, or `permissions.mode` in the
config):

| Mode | |
|---|---|
| `readonly` | only looks things up and keeps its own notes (memory, profile, schedules); refuses the rest |
| `ask` | asks before writing files, running commands or using plugin tools |
| `auto` (default) | reads, notes and workspace writes run; commands and plugin tools are checked by the background model against what you asked for, and you are asked only when it finds the step risky or not asked for |
| `trust` | runs everything |

The automatic check sees only your own recent messages and the call itself,
never tool output, so text in a web page or file can't talk it into
approving something. It asks you about things like deleting data, force
pushes, sending messages or private data out, piping downloads into a shell,
changing system settings or deploying. When there's nobody to ask (scheduled
tasks, heartbeats), a call that needs approval is refused and the assistant
says what it wanted to do.

Rules fine-tune the mode, in `permissions.allow`, `ask` and `deny` or with
`/permissions allow|ask|deny <rule>`; deny beats ask beats allow:

| Rule | Matches |
|---|---|
| `shell(git status)` | exactly that command |
| `shell(npm run *)` | commands starting with `npm run ` (`shell(npm run:*)` works too) |
| `workspace_write(notes/**)` | files under `notes/` (`*` stays in one folder) |
| `web_fetch(domain:github.com)` | the domain and its subdomains |
| `github__*` | every tool of the github plugin |

A command chained with `&&`, `;` or `|` runs unasked only when every part is
allowed, and a deny rule catches any part. Allow rules never vouch for a
command that runs another one inside it (`$(…)`, backticks, `<(…)`, or
PowerShell's `(…)` and `@(…)`) or that writes a file with `>`; those go
through the mode's check instead. Redirects to the null device or another
stream (`2>&1`, `>/dev/null`, `>$null`) are fine.

Commands the assistant runs, and MCP servers, start without chewe's own
credentials: every variable the config reads a key or token from (`${…}`) and
everything setup saved to `.env` is removed from their environment, so a
prompt-injected `env` can't print them. Give an MCP server a key through its
own `env` block. `web_fetch` refuses private, loopback, link-local, CGNAT
(Tailscale) and other non-public addresses. A prompt offers *Allow* (once),
*Always allow* (saves a rule like `shell(npm run *)`) and *Deny*, or you can
type what to do instead, which goes back to the assistant. People other than
the owner only ever get tools that look things up.

**Questions.** The assistant can stop and ask you something with its
`ask_user` tool, with choices when they're clear, and carries on with your
answer. In the terminal questions and permission prompts open as a dialog
(arrows or 1-9 to choose, or type an answer). In Slack and Discord they
arrive as a numbered message: reply with the number or in your own words. A
question waits up to 30 minutes.

**Provider sign-in.** `/login openrouter` offers *Sign in with the browser*:
you approve on OpenRouter's site and it hands chewe an API key, saved like
a pasted one, with the same pasted-address fallback. Claude (Pro/Max) and
ChatGPT subscriptions can't be used this way: their sign-ins are only for
the providers' own apps, so those providers connect with an API key.

**GitHub Copilot.** `/login github-copilot` uses your Copilot subscription
(Free, Pro, Pro+, Business or Enterprise) with three ways in:

- *Sign in with GitHub*: chewe shows a code (and opens github.com/login/device);
  enter it, approve, and it finishes on its own. *GitHub Enterprise* asks for
  your company's GitHub address first. This needs a GitHub OAuth app with
  Device Flow enabled: chewe's own when it ships one, or yours via
  `CHEWE_GITHUB_CLIENT_ID` or `providers.github-copilot.client_id`.
- *Use my GitHub CLI login*: takes the token `gh` is signed in with.
- *Paste a token*: a fine-grained token with the *Copilot Requests* permission.

Each checks that the account has Copilot and finds its Copilot API (which
differs by plan and for Enterprise). The token is kept in `.env` as
`GITHUB_COPILOT_TOKEN`. `/model` lists the account's models. Claude models are
called through Copilot's Anthropic Messages API, GPT-5 and later through the
Responses API, and the rest through Chat Completions, as Copilot's model list
says. Requests that only continue after tool results, and the assistant's
own background calls (notes, titles, permission checks), are marked as
agent-initiated, which is how Copilot clients tell them from your own
messages.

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
| `/skills`, `/plugins` | skills and plugins (see [Skills and plugins](#skills-and-plugins)) |
| `/permissions [mode\|allow\|ask\|deny\|remove]` | what runs without asking (see [Permissions](#permissions-and-questions)) |
| `/auth [address]` | finish a sign-in whose browser couldn't come back |
| `/theme [name]` | change the colour theme, with live preview |

These also work in every channel: `/new` `/conversations` `/resume <n>`
`/fork` `/rename <title>` `/delete [n]` `/stop` `/status` `/model <ref>`
`/remember <text>` `/memories [query]` `/forget <id>` `/jobs` `/cancel <id>`
`/skills` `/plugins` `/permissions` `/auth`, and every skill and plugin command.
Use the `!` prefix on Slack, which reserves `/`.

## Setting up channels

- **Slack**: create an app with Socket Mode on. Add bot scopes `chat:write`, `app_mentions:read`, `im:history`, `im:read`, `reactions:read`, `files:read` and `files:write` (for attachments), and subscribe to events `app_mention`, `message.im`, `reaction_added`. Put the `xoxb-` and `xapp-` tokens in env vars and your member ID in `owners`.
- **Discord**: create a bot, turn on the *Message Content* intent, and invite it with Send Messages and Read Message History. Put the token in an env var and your user ID in `owners`.

## Running in production

`chewe serve` runs the Slack and Discord channels without a terminal. Put
`chewe.yaml` and `.env` (mode 600) in one folder with `data_dir` pointing
at it, and run it under a supervisor that restarts it:

- **systemd**: `install.sh --service` installs the binary to
  `/usr/local/bin`, creates a `chewe` system user with its data in
  `/var/lib/chewe`, and installs and enables `deploy/chewe.service`, a
  hardened unit (read-only system, writes only to `/var/lib/chewe`). You then
  set it up once with `sudo -u chewe -H chewe -config /var/lib/chewe/chewe.yaml chat`
  and `sudo systemctl start chewe`. `sudo chewe update` (or running the
  installer again) updates the binary and restarts the service. The unit file also lists the manual steps.
- **Docker**: `docker run -d --restart unless-stopped -v chewe-data:/data
  ghcr.io/<owner>/chewe` reads `/data/chewe.yaml`; set `data_dir: /data`.
- **Binaries** for Linux, macOS and Windows (amd64, arm64) are attached to
  each GitHub release, built by `.goreleaser.yaml` when a `v*` tag is pushed.
- **Updates**: `chewe update` downloads the newest release for this machine,
  checks it against the release's `checksums.txt` and replaces the binary
  (`chewe update v0.1.0` installs a particular version; `-check` only looks).
  Stable builds are offered stable releases; pre-release builds are offered
  pre-releases too. Chewe also reads the releases feed once a day and says
  when a new version is out: in the chat, with `chewe version`, and in the
  `chewe serve` log. `update_check: false` or `CHEWE_NO_UPDATE_CHECK=1`
  turns that off.

For monitoring, set `health_addr: 127.0.0.1:8080`: `GET /healthz` returns the
version, uptime and each channel's state, with status 200 when all are
connected and 503 while one is reconnecting. `log_format: json` writes
structured logs for a collector.

Before letting anyone else talk to it, keep `tools.allow_dangerous` off (no
shell) unless you need it, keep the permission mode at `auto` or `ask`, and
approve people one by one with `chewe pair approve`. Back up `data_dir`: the
SQLite database holds conversations and memories, `workspace/` the profile
and skills.

## Development

```sh
go test ./...
go vet ./...
```

CI (`.github/workflows/ci.yml`) checks formatting, `go vet`, `go mod tidy`
and `govulncheck`, runs the tests on Linux, Windows and macOS, and runs them
again with the race detector.
