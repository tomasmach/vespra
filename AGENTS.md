# Vespra

Vespra is a Discord AI companion with persistent memory and a web management UI, written in Go. `README.md` describes the packages, common configuration, memory and tools; `GO_CODE_STYLE.md` has the code conventions. This file has the commands and the behavior you would not guess from the code. `CLAUDE.md` only imports it.

## Build and run

```bash
make build
./vespra --config ./config.toml --log-level debug
```

When you call `go` directly, always pass `-trimpath -tags sqlite_fts5`, for example `go test -trimpath -tags sqlite_fts5 ./agent`. With `-trimpath` a new worktree or copy reuses the compiled packages and most test results of the others; without it everything in this repo compiles and tests again. Without `-tags sqlite_fts5` a new database falls back to `LIKE` search with only a warning, and a database already opened by a build with the tag fails to open (`no such module: fts5`), so the bot does not start. The build uses CGO (`go-sqlite3`), so it needs a C compiler. The config path is `--config` when given, otherwise `VESPRA_CONFIG`, otherwise `~/.config/vespra/config.toml`.

To check a change in the running web UI without a token, run `make dev`: it prints a free local address and keeps its config and data in `.dev/` of the worktree, so several copies run side by side. The bot does not connect to Discord or answer messages there. Never start the bot with the default config or data folder; they belong to the real bot.

## Testing

Write tests for critical user paths and high-risk logic. Focus on behavior and outputs, not implementation details. Prioritize integration tests at external boundaries (SQLite, HTTP). Skip trivial getters, TOML parsing or config file loading, or experimental code. Do test business logic that lives inside config packages (e.g. priority resolution like `ResolveResponseMode`).

It is acceptable to add small test-infrastructure items to production code when they enable dependency injection without a major refactor (e.g. `NewStoreFromConfig` or an unexported URL override field). Mark such additions clearly with a comment like `// for testing`.

Run all tests:
```bash
make test
make test JUNIT=report.xml   # also writes a JUnit report, e.g. pr-preflight main --tests 'make test JUNIT={junit}'
```

Leave out `-count=1` unless you look for a flaky test: Go runs a test again by itself when its code or the files it reads change.

## Behavior to preserve

Change one of these only when the task asks for it, and update the line here in the same PR.

- Response mode is resolved in the order channel, parent channel (threads and forum posts), agent, global (`ResolveResponseMode`).
- In `smart` mode a message for another person gets no turn, so it costs no LLM or embedding request: it mentions somebody else (a Discord reply that pings its author counts) or starts with `@Name` of someone else. It still gets a turn when it mentions the bot, its role, name or nickname, replies to the bot, or is the first message after the bot posted something or its channel agent started. The next turn reads skipped messages with the other channel messages

### Conversation and history

- One goroutine per active Discord channel; idle timeout after `IdleTimeoutMinutes`, put off while messages or tasks wait, or a memory extraction, web search or image generation is still running
- Threads are treated as independent channels; a thread without its own override inherits its parent channel's response mode (forum posts are threads too)
- Conversation history is in-memory only (not persisted across restarts)
- At the start of every turn the agent loads from Discord the channel messages its history does not cover yet (up to `history_backfill_limit`) and adds them as lines, so a turn in a `mention` channel knows what people said since the bot's last turn. A message nobody addressed to the bot costs no LLM or Discord call, and the lines carry the text as it stands at the start of the turn, without messages deleted since. Messages from other bots and from ignored users are left out
- History lines start with the local time the message was sent (`[Dec 11 15:36]`) and name what a message carries besides text: `[image]`, `[video]`, `[gif]`, `[file: name]`, `[sticker: name]` and the text of a forwarded message. An image in a format models do not take, such as SVG or HEIC, is a `[file: name]` too: only PNG, JPEG, GIF and WebP go to the model, decided by the bytes of the file
- The answer the bot sends after a web search stays in history; the raw search results do not
- When one turn is longer than `history_limit`, history keeps the messages it answered and the answer it sent, without its tool calls and results
- Reactions from people on the bot's own messages are added to a running channel agent's history as a `[reaction]` user note, so the next turn sees them. A reaction never wakes an agent, calls the LLM or triggers a reply
- Tool-call loop repeats until the LLM produces plain text (no tool calls), for at most `max_tool_iterations` rounds (default 15). A turn that uses them all without answering gets one more step that offers only the `reply` tool, so the bot answers from what it found instead of staying silent. A plain-text answer in that step is sent even after a status reply

### Images and names

- Images go straight to the main model when the gateway's `/models` list shows image input for it (cached per model, a failed lookup for one minute); videos and text-only models get the `vision_model` description instead. The vision model also describes images in the background so history keeps their content without base64. The turn that saw the image does not wait for that description, which is added to the message in history at the start of a later turn; that later turn waits for it only when it does not show the model the image again
- When the provider of the main model refuses a request with images (HTTP 400, 413 or 422), the request goes once more without them, so one bad image does not silence the channel
- Every turn also gets the images and GIFs from the last 30 channel messages, each labelled with its time, author and text, so the bot sees every recent image without anyone replying to it. They go to the model as a separate message in front of the conversation and are not kept in history; a text-only main model gets the vision model's description of them, or nothing when `media_descriptions` is off. Videos from earlier messages are left out because a few of them push a request past OpenRouter's 30 MB media limit. The message list comes from Discord every turn, but a downloaded PNG, JPEG, GIF or WebP stays in memory, so later turns do not download it again. All channels share 64 MB for this and the least recently used images go first
- The model sees every message author and mentioned user as `Name (<@ID>)`, using the server nickname when Discord sends it, so it can ping people by writing the tag
- In server channels the system prompt lists up to 50 of the server's custom emoji as `<:name:id>` (`<a:name:id>` for animated), taken from the gateway state cache with a REST fallback and cached per agent for 10 minutes. The `react` tool accepts the same tags. Discord shows a tag whose animated flag does not match the emoji (`<:name:id>` for an animated one) as plain `:name:` text, so before a bot message goes out each tag of a server emoji is rewritten by its ID to that emoji's own tag, unless the fixed tags would push the message over 2000 characters
- When fal refuses an image prompt and the safety checker is off, `generate_image` tries once more with Seedream 4.5 (`seedream/v4.5/text-to-image`, or `seedream/v4.5/edit` for edits), because Google's Nano Banana models refuse franchises such as Star Wars. fal reports such a refusal as HTTP 422 of type `content_policy_violation` or `no_media_generated`, and both count. With the safety checker on, or when Seedream refuses too, the bot says the generator refused the prompt

### Discord output

- Discord messages split at the 2000-char limit, after a line break or space so words stay whole. Discord has no tables, so the prompt forbids them and any markdown table outside a code block is sent as a list
- Bot messages may ping users but never @everyone, @here or roles. In a server channel the first part of an answer is a Discord reply to the triggering message only when other messages arrived after it; later parts, scheduled tasks and search results are plain messages
- Bot messages suppress link previews; generated images still show because they are uploaded as attachments

### Memory and scheduled tasks

- Embeddings stored as little-endian float32 blobs in SQLite
- Soft-delete only for memories (`forgotten=1` flag)
- Scheduled tasks persist in `schedule.db`, run on the channel agent goroutine, and use local time; recurring tasks skip missed runs after restart. A one-shot task is deleted as soon as its message is sent, otherwise when its turn ends; when a model call failed or a restart aborted the turn before anything was sent, it runs again 10 minutes after it fired. A task runs even in a channel with response mode `none`. Its turn gets `search_messages` (server channels), `list_tasks` and `cancel_task`, but not `schedule_task`.

### Configuration and network

- DMs are always served using the default bot session and default memory DB, without needing an `[[agents]]` entry
- Agents without custom tokens can be hot-loaded from config changes. A custom-token agent is reloaded after a settings change too and keeps the Discord session opened at startup; only a new or changed token needs a restart
- A saved config applies to every loaded server on its next event. A changed `ignore_users`, `db_path` or bot connection makes the server's channels start over from recent Discord messages. An agent whose token changed keeps its current session until a restart, and a changed global `memory.db_path` needs a restart
- Config writes use a temp-file-then-rename pattern with validation before overwriting
- Web server defaults to `:8080`; set `[web] addr` in config to change
- `web_fetch` connects only to public internet addresses. It checks the IP of every connection, including redirects, so loopback, private, link-local and Tailscale (`100.64.0.0/10`) addresses are refused and the bot cannot read its own web UI or other local services

### Z.AI (GLM) endpoints

- The correct base URL for `glm-5` is `https://api.z.ai/api/coding/paas/v4` — this is the coding/agentic endpoint. Do NOT use `https://api.z.ai/api/paas/v4` (the standard endpoint) for `glm-5`.
- Vision models (`glm-4.6v`, `glm-4.6v-flash`) live at the standard endpoint `https://api.z.ai/api/paas/v4`, but currently vision is routed through the Experiential Labs gateway instead.
