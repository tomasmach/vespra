package agent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

type typingCounter struct {
	http.RoundTripper
	count atomic.Int32
}

func (c *typingCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/typing") {
		c.count.Add(1)
	}
	return c.RoundTripper.RoundTrip(req)
}

// The reported case: the bot answered, and while the model went on to add a
// reaction, Discord showed the bot typing again.
func TestBotDoesNotShowAsTypingAfterItsAnswer(t *testing.T) {
	oldRefresh := typingRefresh
	typingRefresh = 20 * time.Millisecond
	t.Cleanup(func() { typingRefresh = oldRefresh })

	for name, tc := range map[string]struct {
		steps  []string
		typing bool
	}{
		"answer":                        {[]string{toolStep("", "reply", `{"content":"Padesát."}`)}, false},
		"answer and a look into memory": {[]string{toolStep("", "reply", `{"content":"Padesát."}`), toolStep("", "memory_recall", `{"query":"pivo"}`)}, false},
		"status message and a search":   {[]string{toolStep("", "reply", `{"content":"Mrknu."}`, "memory_recall", `{"query":"pivo"}`)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newContextTestAgent(t, config.ModeMention, `{"data":[]}`, nil)
			typing := &typingCounter{RoundTripper: a.resources.Session.Client.Transport}
			a.resources.Session.Client.Transport = typing

			var requests, during atomic.Int32
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if n := int(requests.Add(1)); n <= len(tc.steps) {
					fmt.Fprintf(w, `{"choices":[{"message":%s}]}`, tc.steps[n-1])
					return
				}
				time.Sleep(50 * time.Millisecond) // a refresh sent just before the answer may still arrive
				before := typing.count.Load()
				time.Sleep(200 * time.Millisecond)
				during.Store(typing.count.Load() - before)
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":""}}]}`)
			}))
			t.Cleanup(gateway.Close)
			a.llm = llm.New(config.NewStoreFromConfig(&config.Config{LLM: config.LLMConfig{BaseURL: gateway.URL, Model: "main-model", RequestTimeoutSeconds: 2}}))

			sayInChannel(a, 100, "<@bot> kolik stojí pivo?")
			if got := during.Load() > 0; got != tc.typing {
				t.Errorf("typing sent %d times while the turn went on, want typing = %v", during.Load(), tc.typing)
			}
		})
	}
}
