<h1 align="center">Vespra</h1>

<p align="center">
  <strong>A Discord AI companion with persistent memory.</strong>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/language-Go-00ADD8" />
</p>

<p align="center">
  <a href="#how-it-works">How It Works</a> •
  <a href="#quick-start">Quick Start</a> •
  <a href="#architecture">Architecture</a> •
  <a href="#tech-stack">Tech Stack</a>
</p>

---

## How It Works

Vespra runs one goroutine per active Discord channel. When a message arrives, the bot checks the configured response mode, recalls relevant memories via hybrid search, builds a system prompt from the agent's soul file and recalled memories, then calls an LLM through the [Experiential Labs](https://platform.experientiallabs.ai) gateway. The LLM can invoke tools — saving or recalling memories, reacting to messages, searching the web — in a loop until it produces a plain text reply.

Conversation history lives in memory per channel goroutine and is not persisted across restarts. In a `mention` channel the bot answers only when it is addressed, but before each answer it reads what people wrote since its last one, so a short follow-up like "how much?" is answered with the conversation before it in view. When people react to the bot's messages in an active channel, the reactions are added to that history so the next reply knows how earlier ones landed; a reaction alone never makes the bot reply. Memories are different: they survive restarts, are scoped per server, and are stored in SQLite with vector embeddings for semantic recall. Each server gets its own database file and can have its own personality via a `soul.md` file.

DMs are handled automatically by the default bot using a synthetic server ID (`DM:<user_id>`), giving each user an isolated memory space without any extra config.

---

## Quick Start

### Prerequisites

- **Go** 1.24+ with CGO enabled (a C compiler is required for `go-sqlite3`)
- A Discord bot token
- An [Experiential Labs](https://platform.experientiallabs.ai/api-keys) API key

### Build

```bash
git clone https://github.com/tomasmach/vespra
cd vespra
go build -tags sqlite_fts5 -o vespra .
```

### Minimal Config

Create `config.toml`:

```toml
[bot]
token = "your-discord-bot-token"

[llm]
explabs_key = "your-explabs-key"                 # or set EXPLABS_API_KEY
model = "deepseek-v4.1-flash-uncensored"
embedding_model = "text-embedding-3-small"

[memory]
db_path = "~/.local/share/vespra/vespra.db"

[response]
default_mode = "mention"
```

### Run

```bash
# Config path resolution: --config flag → VESPRA_CONFIG env → ~/.config/vespra/config.toml
./vespra --config ./config.toml

# With debug logging
./vespra --config ./config.toml --log-level debug --log-format json
```

---

## Architecture

| Package | Responsibility |
|---------|---------------|
| `agent` | Per-channel goroutines; conversation loop; tool dispatch |
| `bot` | Discord gateway; ignores self/bot messages; routes to agent router; slash commands and the `/init` wizard |
| `config` | TOML loading; thread-safe hot-reload; response mode resolution |
| `llm` | Experiential Labs gateway HTTP client; retry logic (3 attempts, exponential backoff, for chat up to 10 seconds when the provider asks with `Retry-After`; one more request when a successful chat response carries an error or is cut off) |
| `logstore` | SQLite store for the logs shown in the web UI |
| `memory` | SQLite store; hybrid search; RRF merging; WAL mode |
| `schedule` | SQLite store and timer for scheduled tasks |
| `soul` | Soul file resolution: per-agent → global → built-in default |
| `tools` | Tool registry and implementations, see [Tools](#tools) |
| `web` | Embedded management UI; REST API for config, memories, agents, soul, status |

---

## Memory

Memories are stored in SQLite with vector embeddings for semantic recall. Each agent gets its own database file.

**Schema:**

```sql
CREATE TABLE memories (
    id          TEXT PRIMARY KEY,
    content     TEXT NOT NULL,
    importance  REAL DEFAULT 0.5,
    server_id   TEXT NOT NULL,
    user_id     TEXT,
    channel_id  TEXT,
    created_at  DATETIME NOT NULL,
    updated_at  DATETIME NOT NULL,
    forgotten   INTEGER DEFAULT 0
);

CREATE TABLE embeddings (
    memory_id   TEXT PRIMARY KEY REFERENCES memories(id) ON DELETE CASCADE,
    vector      BLOB NOT NULL   -- float32 array, little-endian
);
```

**Scoping:** Memories are scoped to `server_id`. DMs use `"DM:<user_id>"` as a synthetic server ID. Servers never share memories.

**Recall:** Hybrid search combining cosine similarity on embeddings and SQLite FTS5 keyword search on content (`LIKE` when FTS5 is unavailable), merged via Reciprocal Rank Fusion (`k=60`). When the embedding takes longer than 5 seconds, only the keyword search runs. Forgotten memories are excluded.

**Soft-delete:** `memory_forget` sets `forgotten=1`. Memories remain in the database indefinitely.

---

## Tools

| Tool | Description |
|------|-------------|
| `memory_save` | Save a fact or observation, tagged with user and importance score |
| `memory_recall` | Search memories by query string, returns top-N matches |
| `memory_forget` | Soft-delete a memory (excluded from future searches) |
| `reply` | Send a text message to the channel |
| `react` | Add an emoji reaction to a message (Unicode or the server's custom emoji) |
| `web_search` | Search the web via Brave or GLM (disabled without `llm.glm_key`, or `provider = "brave"` with a key) |
| `web_fetch` | Read one public web page (available together with `web_search`) |
| `generate_image` | Generate images from prompts or edit attached/replied-to images via fal.ai |
| `visual_memory_save`, `visual_memory_recall` | Save and find reference images for `generate_image` |
| `search_messages` | Search the current channel's whole history by author, mentioned person, time range, content or attachment type (server channels only) |
| `create_poll` | Post a native Discord poll with 2-10 answers, optional duration (default 24 hours) and multiselect (server channels only) |
| `schedule_task`, `list_tasks`, `cancel_task` | Create, list and cancel one-off or recurring tasks |

---

## Configuration

Common `config.toml` settings (all keys are in `config/config.go`):

```toml
[bot]
token = "..."                                    # default bot token (required)
soul_file = "~/.config/vespra/soul.md"       # global personality fallback

[llm]
explabs_key = "..."                              # or set EXPLABS_API_KEY
model = "deepseek-v4.1-flash-uncensored"
embedding_model = "text-embedding-3-small"
embedding_base_url = "https://api.openai.com/v1"  # optional: embeddings straight from OpenAI
embedding_key = "..."                            # key for embedding_base_url, or set EMBEDDING_API_KEY
request_timeout_seconds = 60

[memory]
db_path = "~/.local/share/vespra/vespra.db"  # default DB; agents can override

[agent]
history_limit = 20          # messages kept in-memory per channel
idle_timeout_minutes = 10   # goroutine shuts down after this idle period
max_tool_iterations = 15    # max tool-call cycles per turn; a turn that has not answered by then gets one more step with only the reply tool

[response]
default_mode = "smart"      # smart | mention | all | none

[tools.search]
provider = "brave"          # brave | glm (default; uses llm.glm_key)
api_key = "..."             # Brave key, or set BRAVE_API_KEY

[tools.image]
api_key = "..."             # optional; enables fal.ai image generation/editing
model = "fal-ai/flux/schnell"
edit_model = "fal-ai/nano-banana-2/edit"
timeout_seconds = 120       # image generation/editing timeout

[web]
addr = "127.0.0.1:8080"     # management UI address (default 127.0.0.1:8080, this machine only), or set VESPRA_WEB_ADDR
allowed_hosts = []          # names to open the web UI under besides localhost, IP addresses and the name in addr

# Per-server agents (optional; multiple allowed)
[[agents]]
id = "my-server"            # must be unique; the web UI addresses agents by it
server_id = "123456789"
soul_file = "~/.config/vespra/souls/my-server.md"
response_mode = "mention"
db_path = "~/.local/share/vespra/my-server.db"   # optional

[[agents.channels]]
id = "111222333"
response_mode = "none"      # silence bot in this channel

[[agents]]
id = "other-server"
server_id = "987654321"
response_mode = "all"
token = "..."               # custom bot token (requires restart to apply)
```

**Response mode resolution:** channel override → parent channel override (threads and forum posts) → agent override → global default.

| Mode | Behavior |
|------|----------|
| `smart` | AI decides whether the message warrants a response; messages for another person are skipped |
| `mention` | Only responds when @mentioned, called by name, replied to, or in a DM |
| `all` | Responds to every message |
| `none` | Bot does not answer messages; scheduled tasks and slash commands still work |

### soul.md

A markdown file defining the bot's name, personality, and tone. It becomes the system prompt prefix for all conversations on that server.

```markdown
You are Vespra, a thoughtful and curious AI companion on this Discord server.
You remember everything people tell you and bring it up naturally in conversation.
You are warm but not sycophantic. You never pretend to know things you don't.
```

Resolution order: per-agent `soul_file` → global `soul_file` → built-in default.

---

## Web UI

Vespra ships an embedded HTTP management UI accessible at `http://localhost:8080`, by default only from the machine the bot runs on. To open it from another computer:

- **SSH tunnel, no change of settings** — run `ssh -L 8080:127.0.0.1:8080 <machine>` and open `http://localhost:8080`
- **Direct access** — set `[web] addr` to an address of the machine, for example `"192.168.1.10:8080"`, or to `":8080"` for all of them, and restart the bot. With `docker-compose.yml` set `VESPRA_WEB_BIND` in `.env` instead, for example `VESPRA_WEB_BIND=192.168.1.10`, and run `docker compose up -d`. Do this only on a network where you trust everyone with the bot's settings
- **Under a name** — a machine name, domain or reverse proxy works after you add the name to `allowed_hosts` under `[web]`, for example `allowed_hosts = ["vespra.example.com"]`, and restart the bot. `localhost` and IP addresses work on any port without it

It provides:

- **Config editor** — read and write the raw TOML config; changes are validated before applying and hot-reloaded. A new or changed bot token, the default `memory.db_path` and the web address need a restart
- **Memory browser** — browse, search, edit, and delete memories by server
- **Agent manager** — CRUD for `[[agents]]` config entries; view live agent status
- **Soul editor** — read and write soul files per agent or globally; a running channel uses the new text after its idle timeout or `/restart`
- **Live status** — SSE stream of agent activity

---

## Tech Stack

| Layer | Technology |
|-------|-----------|
| Language | **Go** |
| Discord | `github.com/bwmarrin/discordgo` |
| LLM | Experiential Labs gateway (chat completions + embeddings) via HTTP |
| Database | SQLite via `github.com/mattn/go-sqlite3` (CGO) |
| Vector search | Cosine similarity in Go; embeddings as float32 blobs in SQLite |
| Config | TOML via `github.com/BurntSushi/toml` |
| Web | Embedded static UI; stdlib `net/http` |

---

## Contributing

Read [CONTRIBUTING.md](./CONTRIBUTING.md) before sending a PR, and [GO_CODE_STYLE.md](./GO_CODE_STYLE.md) before writing any code.
