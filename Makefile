# -trimpath lets all worktrees and copies on a machine share compiled packages and most test results.
GO_FLAGS := -trimpath -tags sqlite_fts5
GOTESTSUM := go run gotest.tools/gotestsum@v1.13.0

.PHONY: build test dev

build:
	go build $(GO_FLAGS) -o vespra .

# JUNIT=report.xml also writes a JUnit report.
test:
	$(if $(JUNIT),$(GOTESTSUM) --junitfile $(JUNIT) --,go test) $(GO_FLAGS) ./...

# Serves the web UI on a free local port, without Discord and with its own data in .dev/.
dev:
	@mkdir -p .dev
	@test -f .dev/config.toml || cp config/dev.toml .dev/config.toml
	go build $(GO_FLAGS) -o .dev/vespra .
	env -u VESPRA_DB_PATH -u VESPRA_WEB_ADDR .dev/vespra --no-discord --config .dev/config.toml
