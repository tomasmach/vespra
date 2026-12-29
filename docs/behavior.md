# Behavior to preserve

Change one of these only when the task asks for it, and update the line here in the same PR.

## Response mode

- Response mode is resolved in the order channel, parent channel (threads and forum posts), agent, global (`ResolveResponseMode`).
- In `smart` mode a message for another person gets no turn, so it costs no LLM or embedding request: it mentions somebody else (a Discord reply that pings its author counts) or starts with `@Name` of someone else. It still gets a turn when it mentions the bot, its role, name or nickname, replies to the bot, or is the first message after the bot posted something or its channel agent started. The next turn reads skipped messages with the other channel messages

## Conversation and history

- One goroutine per active Discord channel; idle timeout after `IdleTimeoutMinutes`, put off while messages or tasks wait, or a memory extraction or image generation is still running
- Threads are treated as independent channels; a thread without its own override inherits its parent channel's response mode (forum posts are threads too)
- Conversation history is in-memory only (not persisted across restarts)
- At the start of every turn the agent loads from Discord the channel messages its history does not cover yet (up to `history_backfill_limit`) and adds them as lines, so a turn in a `mention` channel knows what people said since the bot's last turn. A message nobody addressed to the bot costs no LLM or Discord call, and the lines carry the text as it stands at the start of the turn, without messages deleted since. Messages from other bots and from ignored users are left out
- History lines start with the local time the message was sent (`[Dec 11 15:36]`) and name what a message carries besides text: `[image]`, `[video]`, `[gif]`, `[file: name]`, `[sticker: name]` and the text of a forwarded message. An image in a format models do not take, such as SVG or HEIC, is a `[file: name]` too: only PNG, JPEG, GIF and WebP go to the model, decided by the bytes of the file
- The instructions start with everything that stays the same between turns; the time, the memories and the smart mode instruction come last. Providers reuse a prompt only up to the first difference. Claude reuses only what a request marks, so requests for Claude models mark the end of that fixed part and the last text of the request
- `web_search` returns its results in the same turn, so the bot answers once, with its personality, memories and other tools. The channel waits meanwhile: all web requests of one round share one search timeout, and after a search that timed out the turn starts no other
- The model gets the bot's own messages from earlier turns, also when somebody replies to one, without custom emoji and without the leading tag of the person they answer, because it repeats both in every new message. A message of nothing but emoji stays, history itself keeps the original text, and so do the messages of the running turn, because the `reply` tool recognizes only an exact repeat
- When one turn is longer than `history_limit`, history keeps the messages it answered and the answer it sent, without its tool calls and results
- Reactions from people on the bot's own messages are added to a running channel agent's history as a `[reaction]` user note, so the next turn sees them. A reaction never wakes an agent, calls the LLM or triggers a reply
- Tool-call loop repeats until the LLM produces plain text (no tool calls), for at most `max_tool_iterations` rounds (default 15). A turn that uses them all without answering gets one more step that offers only the `reply` tool, so the bot answers from what it found instead of staying silent. A turn ends only when the model has seen the results of its tools and its text was posted or the model was told it was not:
  - Text without a tool call is the answer, also in `smart` mode. After a reply it is posted only when a tool returned something to read or failed since that reply; other text is dropped and does not enter history or the conversation log. The `reply` tool posts at most three messages per turn, and the answer after them still goes out
  - Text next to a tool call is not posted at once and the model is told so. It is posted when the turn ends without any other answer, and dropped when the model call after it fails. Several lines next to tools that only did something (`memory_save`, `react`) and succeeded are the answer and end the turn. In `smart` mode without anyone addressing the bot neither applies: the model answers in the next step or stays silent. In every mode, text next to a call in the last step after all rounds are used up, or next to a started image, is posted
  - An answer that Discord refused does not enter history; when it stood next to a tool call, history keeps it with a note that it was not posted

## Images and names

- Images go straight to the main model when the gateway's `/models` list shows image input for it (cached per model, a failed lookup for one minute); videos and text-only models get the `vision_model` description instead. The vision model also describes images in the background so history keeps their content without base64. The turn that saw the image does not wait for that description, which is added to the message in history at the start of a later turn; that later turn waits for it only when it does not show the model the image again
- When the provider of the main model refuses a request with images (HTTP 400, 413 or 422), the request goes once more without them, so one bad image does not silence the channel
- Every turn also gets the images and GIFs from the last 30 channel messages, each labelled with its time, author and text, so the bot sees every recent image without anyone replying to it. They go to the model as a separate message in front of the conversation and are not kept in history; a text-only main model gets the vision model's description of them, or nothing when `media_descriptions` is off. Videos from earlier messages are left out because a few of them push a request past OpenRouter's 30 MB media limit. The message list comes from Discord every turn, but a downloaded PNG, JPEG, GIF or WebP stays in memory, so later turns do not download it again. All channels share 64 MB for this and the least recently used images go first
- The model sees every message author and mentioned user as `Name (<@ID>)`, using the server nickname when Discord sends it, so it can ping people by writing the tag
- In server channels the system prompt lists all of the server's custom emoji by name, as `:name:`, taken from the gateway state cache with a REST fallback and cached per agent for 10 minutes. Before a text or a reaction goes out, each name or tag outside code is replaced by the tag of the server's emoji with that ID, otherwise with that name; a text is split into messages after that. Other names and tags stay as written. Discord shows a tag as plain `:name:` text when its animated flag is wrong or the bot may not use the emoji, such as one for Twitch subscribers only: an emoji limited to roles counts only when the bot has one of them
- When fal refuses an image prompt and the safety checker is off, `generate_image` tries once more with Seedream 4.5 (`seedream/v4.5/text-to-image`, or `seedream/v4.5/edit` for edits), because Google's Nano Banana models refuse franchises such as Star Wars. fal reports such a refusal as HTTP 422 of type `content_policy_violation` or `no_media_generated`, and both count. With the safety checker on, or when Seedream refuses too, the bot says the generator refused the prompt

## Discord output

- Discord messages split at the 2000-char limit, after a line break or space so words stay whole. Discord has no tables, so the prompt forbids them and any markdown table outside a code block is sent as a list
- Bot messages may ping users but never @everyone, @here or roles. In a server channel the first part of an answer is a Discord reply only when messages from other people followed the one it answers in the same batch, or any message arrived while the bot was answering; later parts and scheduled tasks are plain messages. When several messages are answered together, the Discord reply and the `react` tool go to the last one addressed to the bot
- A message over the limit of `send_rate_limit` per `send_rate_window_seconds` waits for its turn and is never dropped; a bot that is shutting down sends it at once. A shutdown waits at most 30 seconds for answers in progress and for waiting messages; what is not finished by then is lost
- Bot messages suppress link previews; generated images still show because they are uploaded as attachments

## Memory and scheduled tasks

- Embeddings stored as little-endian float32 blobs in SQLite
- Soft-delete only for memories (`forgotten=1` flag)
- Scheduled tasks persist in `schedule.db`, run on the channel agent goroutine, and use local time; recurring tasks skip missed runs after restart. A one-shot task is deleted as soon as its message is sent, otherwise when its turn ends; when a model call or the post failed or a restart aborted the turn before anything was sent, it runs again 10 minutes after it fired. When Discord refuses the post for good (any 4xx except 401 and 429: no right to write, deleted channel, locked thread), the task is deleted. A task runs even in a channel with response mode `none`. Its turn gets `search_messages` (server channels), `list_tasks` and `cancel_task`, but not `schedule_task` or `react`.

## Configuration and network

- `[llm] provider` (`explabs` or `openrouter`) says where chat of agents without their own `provider`, chat in DMs, media descriptions and embeddings go; `embedding_base_url` and `vision_base_url` still win, and `base_url` replaces only the Experiential Labs address. Model names differ between the two: `claude-haiku-5.5` on Experiential Labs, `anthropic/claude-haiku-5.5` on OpenRouter. With OpenRouter as the default provider `vision_model` needs its OpenRouter name too, and so does `embedding_model` when `embedding_base_url` is not set. An agent with `provider = "openrouter"` in the file uses Experiential Labs when `openrouter_key` is not set, because configs from before the move to Experiential Labs still say so. The agent form in the web UI refuses to save it without the key; the editor of the whole `config.toml` saves it, and the agent then silently uses Experiential Labs with the OpenRouter model name
- DMs are always served using the default bot session and default memory DB, without needing an `[[agents]]` entry
- Agents without custom tokens can be hot-loaded from config changes. A custom-token agent is reloaded after a settings change too and keeps the Discord session opened at startup; only a new or changed token needs a restart. When Discord refuses an agent's own bot at startup (invalid token or disallowed intents), only that bot stays offline and its tasks wait; any other failure to start a bot ends the program
- A saved config applies to every loaded server on its next event. A changed `ignore_users`, `db_path` or bot connection makes the server's channels start over from recent Discord messages. An agent whose token changed keeps its current session until a restart, and a changed global `memory.db_path` needs a restart
- Config writes use a temp-file-then-rename pattern with validation before overwriting
- Web server defaults to `127.0.0.1:8080`, so only the machine the bot runs on reaches it; `VESPRA_WEB_ADDR` or `[web] addr` in config changes it. In Docker the bot listens on all addresses of the container and `docker-compose.yml` publishes the port on `127.0.0.1`, or on `VESPRA_WEB_BIND`
- The web server answers only requests whose `Host` is `localhost`, an IP address, the name in its address or one of `[web] allowed_hosts`; any port is fine, so SSH tunnels work. Everything else gets 403
- `web_fetch` connects only to public internet addresses. It checks the IP of every connection, including redirects, so loopback, private, link-local and Tailscale (`100.64.0.0/10`) addresses are refused and the bot cannot read its own web UI or other local services

## Z.AI (GLM) endpoints

- The correct base URL for `glm-5` is `https://api.z.ai/api/coding/paas/v4` — this is the coding/agentic endpoint. Do NOT use `https://api.z.ai/api/paas/v4` (the standard endpoint) for `glm-5`.
- Vision models (`glm-4.6v`, `glm-4.6v-flash`) live at the standard endpoint `https://api.z.ai/api/paas/v4`, but currently vision is routed through the Experiential Labs gateway instead.
