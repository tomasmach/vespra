package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

func TestBraveSearchAsksWorldwideInTheChosenLanguage(t *testing.T) {
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		fmt.Fprint(w, `{"web":{"results":[{"title":"Pivo &amp; ceny","url":"https://example.com/?a=1&b=2","description":"Stojí 50 korun.","age":"2 days ago","extra_snippets":["Včera 45.","Loni 40.","Předloni 35."]}]}}`)
	}))
	defer srv.Close()

	got, err := (&braveClient{apiKey: "key", baseURL: srv.URL}).searchToMarkdown(context.Background(), "cena piva", "cs", 10)
	if err != nil {
		t.Fatal(err)
	}
	if query.Get("q") != "cena piva" || query.Get("country") != "ALL" || query.Get("search_lang") != "cs" || query.Has("mkt") {
		t.Errorf("asked Brave for %v", query)
	}
	want := "1. Pivo & ceny (2 days ago)\nhttps://example.com/?a=1&b=2\nStojí 50 korun.\nVčera 45.\nLoni 40.\n\n"
	if got != want {
		t.Errorf("results = %q, want %q", got, want)
	}
}

// The channel answers nobody while a search runs, so a search that hangs holds
// the turn for one timeout, however many searches the model asks for.
func TestHangingSearchesHoldTheTurnForOneTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}))
	defer srv.Close()
	client := llm.New(config.NewStoreFromConfig(&config.Config{LLM: config.LLMConfig{GLMKey: "key", GLMBaseURL: srv.URL, RequestTimeoutSeconds: 10}}))
	reg := NewDefaultRegistry(nil, "", 0, 0, nil, nil, &WebSearchDeps{LLM: client, TimeoutSeconds: 1}, nil, 1)
	calls := make([]llm.ToolCall, 2*maxParallelRequests+1)
	for i := range calls {
		calls[i].Function = llm.FunctionCall{Name: ToolNameWebSearch, Arguments: `{"query":"pivo"}`}
	}

	started := time.Now()
	for range 2 {
		for _, result := range reg.StartWebRequests(context.Background(), calls) {
			if _, err := result(); err == nil {
				t.Error("a search that hangs returned no error")
			}
		}
	}
	if took := time.Since(started); took > 1900*time.Millisecond {
		t.Errorf("searches held the turn for %v, want one timeout of 1 s", took)
	}
}
