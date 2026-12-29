package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf16"

	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/tools"
)

func TestDispatchUnknownToolReturnsGuidance(t *testing.T) {
	r := tools.NewRegistry()
	result, err := r.Dispatch(context.Background(), "nonexistent_tool", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Dispatch() on unknown tool should not return an error, got: %v", err)
	}
	if !strings.Contains(result, "not available") {
		t.Errorf("result should contain %q, got: %q", "not available", result)
	}
}

func TestDefinitionsKeepOneOrder(t *testing.T) {
	noop := func(string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, noop, noop, &tools.WebSearchDeps{}, nil, 2)
	first := r.Definitions()
	for range 20 {
		for i, def := range r.Definitions() {
			if def.Function.Name != first[i].Function.Name {
				t.Fatalf("tool %d is %s, was %s in the previous request", i, def.Function.Name, first[i].Function.Name)
			}
		}
	}
}

func TestMemorySaveStoresWhatRecallFinds(t *testing.T) {
	ctx := context.Background()
	store := newToolTestStore(t)
	r := tools.NewMemoryOnlyRegistry(store, "server", 0, 10)
	for _, args := range []string{
		`{"content":"plain ID","user_id":"555"}`,
		`{"content":"tag","user_id":"<@555>"}`,
		`{"content":"nickname tag","user_id":"<@!555>"}`,
		`{"content":"name and tag","user_id":"Petr (<@555>)"}`,
		`{"content":"too important","user_id":"555","importance":10}`,
		`{"content":"negative","user_id":"555","importance":-3}`,
	} {
		if _, err := r.Dispatch(ctx, "memory_save", json.RawMessage(args)); err != nil {
			t.Fatal(err)
		}
	}
	result, err := r.Dispatch(ctx, "memory_save", json.RawMessage(`{"content":" ","user_id":"555"}`))
	if err != nil || !strings.Contains(result, "content is required") {
		t.Errorf("saving empty content = %q, %v", result, err)
	}

	rows, err := store.RecallByUser(ctx, "server", "555", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 {
		t.Errorf("recall found %d memories of the user, want 6", len(rows))
	}
	for _, row := range rows {
		if row.Importance < 0 || row.Importance > 1 {
			t.Errorf("%q has importance %v", row.Content, row.Importance)
		}
	}

	if _, err := r.Dispatch(ctx, "memory_save", json.RawMessage(`{"content":"Petr has a boat","user_id":"Petr"}`)); err != nil {
		t.Fatal(err)
	}
	named, _, err := store.List(ctx, memory.ListOptions{ServerID: "server", Query: "boat"})
	if err != nil || len(named) != 1 || named[0].UserID != "" {
		t.Errorf("memory saved with a name instead of an ID = %+v, %v, want it without a user", named, err)
	}
}

func TestMemoryForgetTakesTheIDFromRecall(t *testing.T) {
	ctx := context.Background()
	noop := func(string) error { return nil }
	r := tools.NewDefaultRegistry(newToolTestStore(t), "server", 0, 8, noop, noop, nil, nil, 2)
	dispatch := func(name, args string) string {
		t.Helper()
		result, err := r.Dispatch(ctx, name, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	dispatch("memory_save", `{"content":"Petr wants to be called captain","user_id":"555"}`)

	found := dispatch("memory_recall", `{"query":"captain"}`)
	id, rest, _ := strings.Cut(strings.TrimPrefix(found, "["), "] ")
	if rest != "(<@555>) Petr wants to be called captain\n" {
		t.Fatalf("memory_recall = %q", found)
	}
	dispatch("memory_forget", fmt.Sprintf(`{"memory_id":%q}`, id))
	if after := dispatch("memory_recall", `{"query":"captain"}`); after != "No memories found." {
		t.Errorf("memory_recall after memory_forget = %q", after)
	}
}

func utf16Units(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func TestSplitMessageCountsUTF16Units(t *testing.T) {
	for name, tt := range map[string]struct {
		msg       string
		wantParts int
	}{
		"short":           {"hello world", 1},
		"exactly 2000":    {strings.Repeat("x", 2000), 1},
		"ASCII":           {strings.Repeat("a", 4500), 3},
		"emoji":           {strings.Repeat("😀", 2500), 3},
		"ASCII and emoji": {strings.Repeat("a", 1500) + strings.Repeat("😀", 500), 2},
	} {
		parts := tools.SplitMessage(tt.msg, 2000)
		if len(parts) != tt.wantParts {
			t.Errorf("%s: got %d parts, want %d", name, len(parts), tt.wantParts)
		}
		for i, p := range parts {
			if utf16Units(p) > 2000 {
				t.Errorf("%s: part %d has %d UTF-16 units, exceeds limit of 2000", name, i, utf16Units(p))
			}
		}
		if strings.Join(parts, "") != tt.msg {
			t.Errorf("%s: SplitMessage() lost content", name)
		}
	}
}

func TestReplyToolSplitMessageCap(t *testing.T) {
	var sent []string
	send := func(content string) error {
		sent = append(sent, content)
		return nil
	}
	react := func(emoji string) error { return nil }

	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, nil, nil, 2)

	// Build a message that will produce 4 parts when split at 2000 chars.
	longContent := strings.Repeat("a", 7000)
	args, _ := json.Marshal(map[string]string{"content": longContent})
	_, err := r.Dispatch(context.Background(), "reply", args)
	if err != nil {
		t.Fatalf("Dispatch() returned unexpected error: %v", err)
	}
	if len(sent) != 2 {
		t.Errorf("expected 2 messages sent (SplitMessage cap), got %d", len(sent))
	}
}

func TestReplyToolRetrySendsOnlyTheMissingParts(t *testing.T) {
	content := strings.Repeat("a", 2000) + strings.Repeat("b", 2000) + strings.Repeat("c", 100)
	for name, retry := range map[string]string{"same text": content, "reworded text": "Sorry, once more."} {
		t.Run(name, func(t *testing.T) {
			var sent []string
			attempts := 0
			send := func(part string) error {
				attempts++
				if attempts == 2 || attempts == 3 {
					return fmt.Errorf("HTTP 500")
				}
				sent = append(sent, part)
				return nil
			}
			r := tools.NewReplyOnlyRegistry(send, func(string) error { return nil }, 3)
			for i, text := range []string{content, retry, retry} {
				args, _ := json.Marshal(map[string]string{"content": text})
				_, err := r.Dispatch(context.Background(), "reply", args)
				if failed := err != nil; failed != (i < 2) {
					t.Fatalf("call %d: error = %v", i+1, err)
				}
			}
			if len(sent) != 3 || strings.Join(sent, "") != content {
				t.Errorf("posted %d messages with %d characters, want each of the 3 parts once", len(sent), len(strings.Join(sent, "")))
			}
			if r.ReplyText != content || r.ReplyCount != 1 {
				t.Errorf("recorded reply has %d characters and count %d, want the whole posted reply once", len(r.ReplyText), r.ReplyCount)
			}
		})
	}
}

func TestReplyToolLimitsRepliesPerTurn(t *testing.T) {
	type call struct {
		fetchedBefore bool
		content       string
		wantResult    string
		wantSent      int // messages sent so far in the turn
	}
	const (
		replied     = "Replied."
		alreadySent = "Reply already sent in this turn. Do not send another reply."
	)
	for name, calls := range map[string][]call{
		"third reply is over the limit": {
			{false, "hello", replied, 1},
			{true, "the real answer", replied, 2},
			{false, "too many", "Reply limit reached for this turn.", 2},
		},
		"exact duplicate is not sent": {
			{false, "weather is nice", replied, 1},
			{false, "weather is nice", replied, 1},
			{true, "something else", replied, 2},
		},
		"reworded second reply is blocked": {
			{false, "The meniscus was treated in the same operation.", replied, 1},
			{false, "They treated the meniscus in the same operation.", alreadySent, 1},
		},
		"web_fetch before the first reply does not unlock a second": {
			{true, "The page says the shop opens at 9.", replied, 1},
			{false, "According to the page, the shop opens at 9.", alreadySent, 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sent := 0
			send := func(string) error { sent++; return nil }
			r := tools.NewDefaultRegistry(nil, "", 0, 0, send, func(string) error { return nil }, nil, nil, 2)
			for _, c := range calls {
				if c.fetchedBefore {
					r.WebFetchCalled = true
				}
				args, _ := json.Marshal(map[string]string{"content": c.content})
				result, err := r.Dispatch(context.Background(), "reply", args)
				if err != nil {
					t.Fatalf("reply %q: %v", c.content, err)
				}
				if result != c.wantResult || sent != c.wantSent {
					t.Errorf("reply %q = %q with %d sent, want %q with %d sent", c.content, result, sent, c.wantResult, c.wantSent)
				}
			}
			if !r.Replied {
				t.Error("Replied should be true after a sent reply")
			}
		})
	}
}

func TestReplyToolSendsMentionOnlyRepliesButDropsStageDirections(t *testing.T) {
	for content, wantSent := range map[string]bool{
		"<@288374356944617472>": true,
		"<@1> <@2>":             true,
		"<:pepe:123>":           true,
		"<IDLE/>":               false,
		"(staying silent)":      false,
		"[MLČÍM]":               false,
		"(mlčí) … (odchází)":    false,
		"[ticho (dál mlčím)]":   false,
		"(1) pivo, (2) víno, (3) limonáda (nealko)": true,
		"[Praha] 12 °C [slunečno]":                  true,
	} {
		var sent []string
		send := func(c string) error { sent = append(sent, c); return nil }
		r := tools.NewReplyOnlyRegistry(send, func(string) error { return nil }, 2)
		args, _ := json.Marshal(map[string]string{"content": content})
		if _, err := r.Dispatch(context.Background(), "reply", args); err != nil {
			t.Fatal(err)
		}
		if got := len(sent) == 1; got != wantSent {
			t.Errorf("reply %q sent = %v, want %v", content, got, wantSent)
		}
	}
}

func newSearchDeps(searchRunning *atomic.Bool) *tools.WebSearchDeps {
	return &tools.WebSearchDeps{
		DeliverResult:  func(string) {},
		Ctx:            context.Background(),
		SearchWg:       &sync.WaitGroup{},
		SearchRunning:  searchRunning,
		TimeoutSeconds: 5,
	}
}

func TestWebSearchCalledFlagSetOnSuccessfulCAS(t *testing.T) {
	var searchRunning atomic.Bool

	// A cancelled context stops the Brave request before it reaches the network.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	deps := newSearchDeps(&searchRunning)
	deps.Ctx = cancelledCtx
	deps.SearchProvider = "brave"
	deps.SearchAPIKey = "test-key"

	send := func(content string) error { return nil }
	react := func(emoji string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, deps, nil, 2)

	if r.WebSearchCalled {
		t.Fatal("WebSearchCalled should be false before any tool call")
	}

	result, err := r.Dispatch(context.Background(), "web_search", json.RawMessage(`{"query":"test query"}`))
	if err != nil {
		t.Fatalf("Dispatch() returned unexpected error: %v", err)
	}
	if !strings.Contains(result, "Web search started") {
		t.Errorf("unexpected result from successful web_search: %q", result)
	}

	if _, err := r.Dispatch(context.Background(), "reply", json.RawMessage(`{"content":"Searching..."}`)); err != nil {
		t.Fatalf("reply Dispatch() error: %v", err)
	}
	if !r.WebSearchCalled {
		t.Error("WebSearchCalled should stay true after a successful web_search call")
	}

	deps.SearchWg.Wait()
}

func TestWebSearchCalledFlagNotSetWhenAlreadyRunning(t *testing.T) {
	var searchRunning atomic.Bool
	searchRunning.Store(true)

	deps := newSearchDeps(&searchRunning)

	send := func(content string) error { return nil }
	react := func(emoji string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, deps, nil, 2)

	result, err := r.Dispatch(context.Background(), "web_search", json.RawMessage(`{"query":"concurrent query"}`))
	if err != nil {
		t.Fatalf("Dispatch() returned unexpected error: %v", err)
	}
	if !strings.Contains(result, "already running") {
		t.Errorf("expected 'already running' message, got %q", result)
	}

	if r.WebSearchCalled {
		t.Error("WebSearchCalled should be false when CAS fails (search already running)")
	}

	if !searchRunning.Load() {
		t.Error("SearchRunning should still be true after CAS failure")
	}
}

func TestWebSearchCalledFlagEmptyQueryReturnsEarly(t *testing.T) {
	var searchRunning atomic.Bool
	deps := newSearchDeps(&searchRunning)

	send := func(content string) error { return nil }
	react := func(emoji string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, deps, nil, 2)

	result, err := r.Dispatch(context.Background(), "web_search", json.RawMessage(`{"query":""}`))
	if err != nil {
		t.Fatalf("Dispatch() returned unexpected error: %v", err)
	}
	if !strings.Contains(result, "query is required") {
		t.Errorf("expected 'query is required' message, got %q", result)
	}
	if r.WebSearchCalled {
		t.Error("WebSearchCalled should be false when query is empty")
	}
	if searchRunning.Load() {
		t.Error("SearchRunning should not be set when query is empty")
	}
}

func TestReactToolSetsReactedFlag(t *testing.T) {
	send := func(content string) error { return nil }
	react := func(emoji string) error { return nil }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, nil, nil, 2)

	if r.Reacted {
		t.Fatal("Reacted should be false before any tool call")
	}

	result, err := r.Dispatch(context.Background(), "react", json.RawMessage(`{"emoji":"👍"}`))
	if err != nil {
		t.Fatalf("Dispatch() returned unexpected error: %v", err)
	}
	if result != "Reacted." {
		t.Errorf("expected %q, got %q", "Reacted.", result)
	}
	if !r.Reacted {
		t.Error("Reacted should be true after a successful react call")
	}
}

func TestReactToolDoesNotSetReactedOnError(t *testing.T) {
	send := func(content string) error { return nil }
	react := func(emoji string) error { return fmt.Errorf("discord error") }
	r := tools.NewDefaultRegistry(nil, "", 0, 0, send, react, nil, nil, 2)

	_, err := r.Dispatch(context.Background(), "react", json.RawMessage(`{"emoji":"👍"}`))
	if err == nil {
		t.Fatal("expected error from react tool")
	}
	if r.Reacted {
		t.Error("Reacted should remain false when react returns an error")
	}
}

func TestReactToolEmojiFormats(t *testing.T) {
	for emoji, want := range map[string]string{
		"<:fire:971088588706033684>": "fire:971088588706033684",
		"<a:wave:456>":               "wave:456",
		"👍":                          "👍",
	} {
		var got string
		react := func(emoji string) error { got = emoji; return nil }
		r := tools.NewDefaultRegistry(nil, "", 0, 0, func(string) error { return nil }, react, nil, nil, 2)
		args, _ := json.Marshal(map[string]string{"emoji": emoji})
		if _, err := r.Dispatch(context.Background(), "react", args); err != nil {
			t.Fatalf("react %q: %v", emoji, err)
		}
		if got != want {
			t.Errorf("react %q sent %q, want %q", emoji, got, want)
		}
	}
}
