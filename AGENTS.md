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

Test critical user paths and high-risk logic through behavior, first at external boundaries (SQLite, HTTP). Skip getters, config file loading and experimental code, but test business logic inside config packages, such as `ResolveResponseMode`. A small hook in production code for dependency injection (`NewStoreFromConfig`, an unexported URL override field) is fine; mark it `// for testing`.

Run all tests with `make test`; `make test JUNIT=report.xml` also writes a JUnit report, e.g. `pr-preflight main --tests 'make test JUNIT={junit}'`.

Leave out `-count=1` unless you look for a flaky test: Go runs a test again by itself when its code or the files it reads change.

## Behavior to preserve

`docs/behavior.md` lists behavior the code does not explain. Before you change one of these areas, read its section there. Change a listed behavior only when the task asks for it, and update its line in the same PR.

| Area | Section |
|---|---|
| when the bot answers, `smart` mode, response mode order | Response mode |
| channel agents, history, backfill, reactions, the tool loop | Conversation and history |
| images, video, vision model, image generation, names, emoji | Images and names |
| splitting, tables, pings, replies, link previews | Discord output |
| memories, embeddings, reminders and scheduled tasks | Memory and scheduled tasks |
| DMs, reloading settings, tokens, the web server, `web_fetch` | Configuration and network |
| base URLs of GLM models | Z.AI (GLM) endpoints |
