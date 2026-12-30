<h1 align="center">Vespra</h1>

<p align="center">
  <strong>A Discord AI companion with persistent memory.</strong>
</p>

<p align="center">
  <a href="https://github.com/tomasmach/vespra/releases/latest"><img src="https://img.shields.io/github/v/release/tomasmach/vespra" alt="Latest release" /></a>
  <a href="https://github.com/tomasmach/vespra/actions/workflows/ci.yml"><img src="https://github.com/tomasmach/vespra/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/github/license/tomasmach/vespra" alt="MIT license" /></a>
</p>

<p align="center">
  <a href="#features">Features</a> •
  <a href="#quick-start">Quick Start</a> •
  <a href="#slash-commands">Slash Commands</a> •
  <a href="#configuration">Configuration</a> •
  <a href="#web-ui">Web UI</a> •
  <a href="#architecture">Architecture</a>
</p>

Vespra joins your Discord server as a member with its own personality. It remembers what people tell it, joins conversations when it has something to say, and can search the web, make images and set reminders. It is one Go program with SQLite storage, so you can run it on your own machine.

![Agent settings in the web UI](docs/web-ui.png)

---

## Features

- **Memory that lasts.** Facts about people and the server are saved during conversations and found again by meaning and by keywords. Each server has its own memory.
- **Knows when to talk.** In `smart` mode it answers people who talk to it and joins in on its own only now and then, when somebody asks the whole channel something it can help with. Every server, channel and thread can have its own [response mode](#response-modes).
- **Follows the channel.** Before it answers, it reads what people wrote since its last turn, the images from the last 30 messages and the reactions to its own messages.
- **Images.** It sees attached images and GIFs, generates and edits pictures through fal.ai, and remembers what a person or thing looks like for later pictures. Videos, and images when the main model cannot see them, need a [`vision_model`](#configuration).
- **Web.** It searches the web and reads public pages.
- **Reminders and recurring tasks.** "Remind me tomorrow at nine" or "post the weather every morning". Tasks survive a restart.
- **Discord native.** Polls, custom emoji whose meaning it learns from their pictures and use, search in the channel's history, threads and forum posts, slash commands.
- **Several servers, several personalities.** Each server can have its own soul file, model, language and even its own bot account.
- **Web UI.** Settings, personalities, memories, conversations and live logs in the browser.

---

## Quick Start

### 1. Create a Discord bot

In the [Discord Developer Portal](https://discord.com/developers/applications):

1. Create an application, open **Bot** and copy its token.
2. On the same page turn on **Message Content Intent**. Discord refuses the connection without it.
3. Invite the bot to your server with the scopes `bot` and `applications.commands` and these permissions: View Channels, Send Messages, Send Messages in Threads, Read Message History, Attach Files, Add Reactions, Create Polls.

### 2. Get the code and write a config

```bash
git clone https://github.com/tomasmach/vespra
cd vespra
```

You also need an [Experiential Labs](https://platform.experientiallabs.ai/api-keys) API key for the chat model and the embeddings. In the cloned folder create `config/config.toml`:

```toml
[bot]
token = "your-discord-bot-token"

[llm]
explabs_key = "your-explabs-key"
model = "deepseek-v4.1-flash-uncensored"
embedding_model = "text-embedding-3-small"
```

### 3. Run it

**From source.** You need Go 1.24+ and a C compiler, because `go-sqlite3` uses CGO.

```bash
make build
./vespra --config ./config/config.toml
```

Without `--config` the bot reads the path in `VESPRA_CONFIG`, then `~/.config/vespra/config.toml`. Add `--log-level debug` or `--log-format json` to change the logs.

**With Docker.** The bot reads `./config/config.toml` and keeps its data in `./data`. Before the first start, change `TZ` in `docker-compose.yml` to your time zone, which reminders use, and set `dns` to your own DNS server or remove it.

```bash
docker compose up -d --build
```

### 4. Set up your server

Run `/init` in your Discord server. It asks for the response mode, channels and language. Until a server is set up, the bot ignores its messages. Direct messages work without any setup.

---

## Slash Commands

They need the Manage Server permission by default, and only the person who runs one sees the reply.

| Command | What it does |
|---------|--------------|
| `/init` | Set up the bot for this server |
| `/mode` | Change the server's response mode |
| `/channel set`, `/channel remove` | Give a channel or thread its own response mode, or remove it |
| `/language` | Set the language the bot answers in; leave it empty to clear it |
| `/status` | Show the server's current settings |
| `/memory search`, `/memory forget` | Find a memory, or forget one by its ID |
| `/restart` | Restart the bot's conversations on this server |

---

## Response Modes

| Mode | Behavior |
|------|----------|
| `smart` | Responds like `mention`, goes on with a conversation without a mention, and on its own answers a question for the whole channel, at most once in 10 minutes |
| `mention` | Only responds when @mentioned, called by name, replied to, or in a DM |
| `all` | Responds to every message |
| `none` | Does not answer messages; scheduled tasks and slash commands still work |

The first mode that is set wins: channel → parent channel (for threads and forum posts) → agent → global default. The global default is `smart`.

---

## Configuration

You can change settings in the [web UI](#web-ui), with slash commands, or in `config.toml`. An edit made by hand in the file applies after a restart. These are the common settings; all keys are in [`config/config.go`](config/config.go).

```toml
[bot]
token = "..."                                    # default bot token (required)
soul_file = "~/.config/vespra/soul.md"           # personality for servers without their own

[llm]
explabs_key = "..."                              # or set EXPLABS_API_KEY (docker-compose.yml does not pass it on)
# openrouter_key = "..."                         # or set OPENROUTER_API_KEY (docker-compose.yml does not pass it on); for provider = "openrouter"
# provider = "openrouter"                        # explabs (default) | openrouter; for servers without their own provider
model = "deepseek-v4.1-flash-uncensored"
embedding_model = "text-embedding-3-small"
embedding_base_url = "https://api.openai.com/v1" # optional: embeddings straight from OpenAI
embedding_key = "..."                            # key for embedding_base_url, or set EMBEDDING_API_KEY
# vision_model = "..."                           # describes videos, and images when the main model cannot see them
# glm_key = "..."                                # for agents with provider = "glm" and for GLM web search
# glm_base_url = "..."                           # default https://open.bigmodel.cn/api/paas/v4; set it for a Z.AI key
# fireworks_key = "..."                          # for agents with provider = "fireworks"
request_timeout_seconds = 60

[memory]
db_path = "~/.local/share/vespra/vespra.db"      # memories from DMs; other data goes to the same folder

[agent]
history_limit = 20                               # messages kept in memory per channel
idle_timeout_minutes = 10                        # a quiet channel's conversation is dropped after this time
max_tool_iterations = 15                         # rounds of tool calls per answer

[response]
default_mode = "smart"                           # smart | mention | all | none

[tools.search]
provider = "brave"                               # brave | glm (default; uses llm.glm_key)
api_key = "..."                                  # Brave key, or set BRAVE_API_KEY

[tools.image]
api_key = "..."                                  # fal.ai key, or set FAL_API_KEY; turns on image generation
model = "fal-ai/flux/schnell"
edit_model = "fal-ai/nano-banana-2/edit"
timeout_seconds = 120

[web]
addr = "127.0.0.1:8080"                          # or set VESPRA_WEB_ADDR
allowed_hosts = []                               # extra names the web UI may be opened under

# One block per server. /init and the web UI write these for you.
[[agents]]
id = "my-server"                                 # must be unique
server_id = "123456789"
soul_file = "~/.config/vespra/souls/my-server.md"
response_mode = "mention"
language = "Czech"

[[agents.channels]]
id = "111222333"
response_mode = "none"                           # keep the bot silent in this channel

[[agents]]
id = "other-server"
server_id = "987654321"
response_mode = "all"
token = "..."                                    # its own bot account; needs a restart
model = "..."                                    # its own model
```

### Personality

A soul file is a markdown file with the bot's name, personality and tone. It starts the system prompt of every conversation on that server.

```markdown
You are Vespra, a thoughtful and curious AI companion on this Discord server.
You remember everything people tell you and bring it up naturally in conversation.
You are warm but not sycophantic. You never pretend to know things you don't.
```

The agent's `soul_file` is used first, then the global one, then the built-in default. With Docker, put the files in `./config` and write their path as `/config/soul.md`, or create them in the web UI.

---

## Web UI

Open `http://localhost:8080` on the machine the bot runs on.

- **Agents**: add, change and remove servers, their model, response mode and channel overrides
- **Souls**: write several personalities per server and switch between them; a running channel uses the new text after its idle timeout or `/restart`
- **Memories**: browse, search, edit and delete memories; browse and delete remembered images
- **Conversations and logs**: read what the bot was asked and what it did
- **Live Monitor**: see which channels are active right now
- **Settings**: the global soul, image generation and the raw `config.toml`, which is checked before it is saved

Most changes apply right away. A new or changed bot token, the default `memory.db_path` and the web address need a restart.

The web UI has no login, so by default only the bot's own machine can open it. To reach it from another computer:

- **SSH tunnel, no change of settings**: run `ssh -L 8080:127.0.0.1:8080 <machine>` and open `http://localhost:8080`.
- **Direct access**: set `[web] addr` to an address of the machine, for example `"192.168.1.10:8080"`, or to `":8080"` for all of them, and restart the bot. With `docker-compose.yml` set `VESPRA_WEB_BIND` in `.env` instead, for example `VESPRA_WEB_BIND=192.168.1.10`, and run `docker compose up -d`. Do this only on a network where you trust everyone with the bot's settings.
- **Under a name**: a machine name, domain or reverse proxy works after you add the name to `allowed_hosts` under `[web]`, for example `allowed_hosts = ["vespra.example.com"]`, and restart the bot. `localhost` and IP addresses work on any port without it.

---

## Architecture

Each active Discord channel has its own goroutine. When a message arrives, the bot checks the response mode, finds relevant memories, builds the system prompt from the soul file and those memories, and calls the model. The model can use [tools](#tools) in a loop until it answers.

| Package | Responsibility |
|---------|---------------|
| `agent` | Channel goroutines, conversation loop, routing of messages to agents |
| `bot` | Discord gateway, slash commands and the `/init` wizard |
| `config` | TOML loading, reloading, response mode resolution |
| `llm` | HTTP client for chat, vision and embeddings, with retries |
| `logstore` | SQLite store for the logs shown in the web UI |
| `memory` | SQLite store for memories, remembered images and conversations; hybrid search |
| `schedule` | SQLite store and timer for scheduled tasks |
| `soul` | Soul file resolution and the writing rules added to every prompt |
| `tools` | Tool registry and implementations |
| `web` | Embedded web UI and its REST API |

Chat, vision and embeddings go through the [Experiential Labs](https://platform.experientiallabs.ai) gateway by default, or through [OpenRouter](https://openrouter.ai) with `provider = "openrouter"` under `[llm]`. An agent can use another provider for chat with its own `provider` (`explabs`, `openrouter`, `glm`, `fireworks`) and `model`.

[`docs/behavior.md`](docs/behavior.md) describes behavior that is hard to see from the code.

### Memory

Memories are scoped to a server, and servers never share them. Each person's direct messages have their own scope, `DM:<user_id>`.

Search combines cosine similarity of embeddings with SQLite FTS5 keyword search and merges both lists with Reciprocal Rank Fusion. When the embedding takes longer than 5 seconds, only the keyword search runs. An answer gets the memories that fit the message plus a few about its author and the people tagged in it, at most `memory_recall_limit` under `[agent]` (default 8).

The history the bot answers from is kept only in memory. After a restart the bot reads the recent messages from Discord again.

What is stored on disk is deleted like this:

- **Memories and remembered images**: kept until somebody forgets them with `/memory forget`, by asking the bot or in the web UI, which is the only way to delete an image. The oldest image goes away on its own when a label gets its sixth. The text, embedding, keyword index and image file are deleted for good.
- **Conversations** in the web UI: for each time the bot answered, the messages it read as new, also those not addressed to it, its answer, and the names and results of its tools. When it searched or read the channel, the results hold other people's messages. The bot checks when it starts and every hour, and deletes those older than 30 days and all but the newest 10,000 of each database.
- **Logs**: the newest 10,000 or so entries of each server, without a time limit; entries that belong to no server count as one more. At any log level they can hold the text of messages and memories, for example the prompt of a generated image, a failed web search or the whole request when a model provider refuses it. With `--log-level debug`, which `docker-compose.yml` sets, they hold every request to a model.
- **Scheduled tasks**: the text of the task, until it is done or cancelled.
- **Emoji meanings**: a short meaning of each custom emoji that a model wrote from messages with it, without a time limit.

Conversations and logs can repeat the text of a memory, so a forgotten one can stay in conversations for up to 30 days and in the logs until newer entries push it out. The limits of conversations also apply to servers removed from the settings, unless their agent had its own `db_path`.

All data is in the folder of `memory.db_path`:

| File | Contents |
|------|----------|
| `vespra.db` | Memories and conversations from direct messages |
| `agents/<server_id>/memory.db` | Memories and conversations of one server, unless its agent sets `db_path` |
| `agents/<server_id>/media/visual/` | Remembered images of that server |
| `schedule.db` | Scheduled tasks |
| `logs.db` | Logs for the web UI |

### Tools

| Tool | Description |
|------|-------------|
| `memory_save`, `memory_recall`, `memory_forget` | Save, find and forget memories |
| `reply` | Send a message to the channel |
| `react` | Add an emoji reaction, Unicode or the server's custom emoji |
| `web_search` | Search the web with Brave or GLM; needs `llm.glm_key`, or `provider = "brave"` with a key |
| `web_fetch` | Read one public web page; available together with `web_search` |
| `generate_image` | Generate up to 3 images per turn, or edit attached, replied-to and recent images; needs a fal.ai key |
| `visual_memory_save`, `visual_memory_recall` | Save attached, replied-to or recent images as references and find them for `generate_image`; needs a fal.ai key |
| `search_messages` | Search the channel's whole history by author, mentioned person, time, content or attachment type, or read all of a time range for a recap (servers only) |
| `create_poll` | Post a Discord poll with 2-10 answers (servers only) |
| `schedule_task`, `list_tasks`, `cancel_task` | Create, list and cancel one-off or recurring tasks |

---

## Development

```bash
make build
make test
make dev      # web UI on a free local port, without Discord or API keys
```

Read [CONTRIBUTING.md](./CONTRIBUTING.md) before you send a PR and [GO_CODE_STYLE.md](./GO_CODE_STYLE.md) before you write code. Changes in each version are in the [releases](https://github.com/tomasmach/vespra/releases).

## License

[MIT](./LICENSE)
