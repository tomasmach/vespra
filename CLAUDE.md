# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build & Run

```bash
# Build
go build -tags sqlite_fts5 -o vespra .

# Run (config path resolution: VESPRA_CONFIG env → --config flag → ~/.config/vespra/config.toml)
./vespra --config ./config.toml

# CLI flags
./vespra --config /path/to/config.toml --log-level debug --log-format json
```

The project uses CGO (via `go-sqlite3`), so a C compiler is required. The `-tags sqlite_fts5` flag is required to enable SQLite FTS5 full-text search support.

## Architecture

Vespra is a Discord AI companion with persistent memory and a web management UI. Layers:

**`main.go`** — Wires everything together: config → LLM client → per-agent memory stores → bots → agent router → web server. Handles SIGTERM/SIGINT with 30s graceful drain.

**`config/`** — TOML config loading and a thread-safe `Store` wrapper (used everywhere for hot-reload). `ResolveResponseMode(serverID, channelID, parentID)` implements channel → parent channel (for threads and forum posts) → agent → global priority. `[[agents]]` array configures multiple Discord bots, each with their own `server_id`, optional `token`, `soul_file`, `db_path`, and per-channel overrides.

**`bot/`** — Thin `discordgo` wrapper. Ignores self/bot messages, routes everything else to the agent router, along with reactions to the bot's messages. Multiple bots can run simultaneously (one default + one per agent with a custom token).

**`agent/`** — Core conversation logic:
- `router.go`: maintains a map of per-channel goroutines. Spawns new agent or routes to existing; hot-loads newly configured agents from cfgStore without restart (custom-token agents require restart). `UnloadAgent(serverID)` evicts from cache when an agent is removed/updated.
- `agent.go`: per-channel conversation loop. Each turn: check response mode → recall memories → build system prompt (soul + memories + history) → call LLM → execute tool calls → send reply. History capped to `HistoryLimit`.

**`llm/`** — HTTP client for the Experiential Labs gateway (`https://api.experientiallabs.ai/api/v1`, key `llm.explabs_key` or `EXPLABS_API_KEY`) chat completions and embeddings. Retry logic: up to 3 attempts with exponential backoff; retries 5xx and 429 (rate limits)/timeouts, fails fast on other 4xx.

**`memory/`** — SQLite-backed persistent memory scoped by `server_id` (DMs use `"DM:<user_id>"`). Each agent gets its own DB file (derived from `db_path` or `agents/<server_id>/memory.db` under the default db dir):
- `store.go`: save/forget/load/list/update operations with WAL mode
- `search.go`: hybrid search (cosine similarity on embeddings + SQLite LIKE on content)
- `rrf.go`: Reciprocal Rank Fusion merges the two result sets

**`soul/`** — Loads personality system prompt. Resolution: per-agent soul file → global soul file → built-in default.

**`tools/`** — Registry of AI tools: `memory_save`, `memory_recall`, `memory_forget`, `reply`, `react`, `web_search` (disabled if no API key).

- `schedule_task`, `list_tasks`, `cancel_task` manage persistent reminders and recurring tasks in the current server and channel.
- `search_messages` searches the current channel's whole history through Discord's guild message search (author, mentions, time range, content, attachments). Server channels only; Discord has no search for DMs.
- `create_poll` posts a native Discord poll in the current channel (2-10 answers, 1-768 hours, default 24, optional multiselect). Server channels only, one poll per turn.

**`web/`** — Embedded HTTP management UI (`web/static/`). REST API:
- `GET/POST /api/config` — read/write raw TOML config (validates before applying, hot-reloads)
- `GET/DELETE/PATCH /api/memories` — browse/delete/edit memories by `server_id`
- `GET/POST/PUT/DELETE /api/agents` — CRUD for `[[agents]]` config entries
- `GET/PUT /api/agents/{id}/soul`, `GET/PUT /api/soul` — read/write soul files
- `GET /api/status`, `GET /api/events` (SSE) — live agent status

**`migrations/`** — Single SQL migration defining the `memories` and `embeddings` tables.

## Code Style

See [GO_CODE_STYLE.md](./GO_CODE_STYLE.md) for naming, error handling, logging, goroutine, and other Go conventions used in this project.

## Testing

Write tests for critical user paths and high-risk logic. Focus on behavior and outputs, not implementation details. Prioritize integration tests at external boundaries (SQLite, HTTP). Skip trivial getters, TOML parsing or config file loading, or experimental code. Do test business logic that lives inside config packages (e.g. priority resolution like `ResolveResponseMode`).

It is acceptable to add small test-infrastructure items to production code when they enable dependency injection without a major refactor (e.g. `NewStoreFromConfig` or an unexported URL override field). Mark such additions clearly with a comment like `// for testing`.

Run all tests:
```bash
go test -tags sqlite_fts5 ./...
```

## Z.AI (GLM) API

- The correct base URL for `glm-5` is `https://api.z.ai/api/coding/paas/v4` — this is the coding/agentic endpoint. Do NOT use `https://api.z.ai/api/paas/v4` (the standard endpoint) for `glm-5`.
- Vision models (`glm-4.6v`, `glm-4.6v-flash`) live at the standard endpoint `https://api.z.ai/api/paas/v4`, but currently vision is routed through the Experiential Labs gateway instead.

## Key Design Decisions

- One goroutine per active Discord channel; idle timeout after `IdleTimeoutMinutes`
- Scheduled tasks persist in `schedule.db`, run on the channel agent goroutine, and use local time; recurring tasks skip missed runs after restart. A task runs even in a channel with response mode `none`. Its turn gets `search_messages` (server channels), `list_tasks` and `cancel_task`, but not `schedule_task`.
- Conversation history is in-memory only (not persisted across restarts)
- At the start of every turn the agent loads from Discord the channel messages its history does not cover yet (up to `history_backfill_limit`) and adds them as lines, so a turn in a `mention` channel knows what people said since the bot's last turn. A message nobody addressed to the bot costs no LLM or Discord call, and the lines carry the text as it stands at the start of the turn, without messages deleted since. Messages from other bots and from ignored users are left out
- History lines start with the local time the message was sent (`[Dec 11 15:36]`) and name what a message carries besides text: `[image]`, `[video]`, `[gif]`, `[file: name]`, `[sticker: name]` and the text of a forwarded message
- The answer the bot sends after a web search stays in history; the raw search results do not
- Reactions from people on the bot's own messages are added to a running channel agent's history as a `[reaction]` user note, so the next turn sees them. A reaction never wakes an agent, calls the LLM or triggers a reply
- Images go straight to the main model when the gateway's `/models` list shows image input for it (cached per model); videos and text-only models get the `vision_model` description instead. The vision model also describes images in the background so history keeps their content without base64
- Every turn also gets the images and GIFs from the last 30 channel messages, each labelled with its time, author and text, so the bot sees every recent image without anyone replying to it. They go to the model as a separate message in front of the conversation and are not kept in history; a text-only main model gets the vision model's description of them, or nothing when `media_descriptions` is off. Videos from earlier messages are left out because a few of them push a request past OpenRouter's 30 MB media limit
- The model sees every message author and mentioned user as `Name (<@ID>)`, using the server nickname when Discord sends it, so it can ping people by writing the tag
- In server channels the system prompt lists up to 50 of the server's custom emoji as `<:name:id>` (`<a:name:id>` for animated), taken from the gateway state cache with a REST fallback and cached per agent for 10 minutes. The `react` tool accepts the same tags. Discord shows a tag whose animated flag does not match the emoji (`<:name:id>` for an animated one) as plain `:name:` text, so before a bot message goes out each tag of a server emoji is rewritten by its ID to that emoji's own tag, unless the fixed tags would push the message over 2000 characters
- Embeddings stored as little-endian float32 blobs in SQLite
- Bot messages suppress link previews; generated images still show because they are uploaded as attachments
- When fal refuses an image prompt and the safety checker is off, `generate_image` tries once more with Seedream 4.5 (`seedream/v4.5/text-to-image`, or `seedream/v4.5/edit` for edits), because Google's Nano Banana models refuse franchises such as Star Wars. fal reports such a refusal as HTTP 422 of type `content_policy_violation` or `no_media_generated`, and both count. With the safety checker on, or when Seedream refuses too, the bot says the generator refused the prompt
- `web_fetch` connects only to public internet addresses. It checks the IP of every connection, including redirects, so loopback, private, link-local and Tailscale (`100.64.0.0/10`) addresses are refused and the bot cannot read its own web UI or other local services
- Soft-delete only for memories (`forgotten=1` flag)
- Tool-call loop repeats until the LLM produces plain text (no tool calls), for at most `max_tool_iterations` rounds (default 15). A turn that uses them all without answering gets one more step that offers only the `reply` tool, so the bot answers from what it found instead of staying silent. A plain-text answer in that step is sent even after a status reply
- When one turn is longer than `history_limit`, history keeps the messages it answered and the answer it sent, without its tool calls and results
- Discord messages split at the 2000-char limit, after a line break or space so words stay whole. Discord has no tables, so the prompt forbids them and any markdown table outside a code block is sent as a list
- Bot messages may ping users but never @everyone, @here or roles. In a server channel the first part of an answer is a Discord reply to the triggering message only when other messages arrived after it; later parts, scheduled tasks and search results are plain messages
- Threads are treated as independent channels; a thread without its own override inherits its parent channel's response mode (forum posts are threads too)
- DMs are always served using the default bot session and default memory DB, without needing an `[[agents]]` entry
- Agents without custom tokens can be hot-loaded from config changes; custom-token agents require a restart to open a new Discord session
- Config writes use a temp-file-then-rename pattern with validation before overwriting
- Web server defaults to `:8080`; set `[web] addr` in config to change
