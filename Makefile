# -trimpath lets all worktrees and copies on a machine share compiled packages and most test results.
GO_FLAGS := -trimpath -tags sqlite_fts5
GOTESTSUM := go run gotest.tools/gotestsum@v1.13.0

.PHONY: build test

build:
	go build $(GO_FLAGS) -o vespra .

# JUNIT=report.xml also writes a JUnit report.
test:
	$(if $(JUNIT),$(GOTESTSUM) --junitfile $(JUNIT) --,go test) $(GO_FLAGS) ./...
