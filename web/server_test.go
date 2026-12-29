package web_test

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/web"
)

func newTestServer(t *testing.T, agentsTOML string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestWebServer(t, agentsTOML).Handler())
	t.Cleanup(ts.Close)
	return ts
}

func newTestServerWithVisualMemory(t *testing.T, serverID string) (*httptest.Server, *memory.Store) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgText := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\nembedding_model=\"test-embed\"\nbase_url=\"http://127.0.0.1\"\n[memory]\ndb_path=\"" + filepath.ToSlash(filepath.Join(dir, "dm.db")) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgStore, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	llmClient := llm.New(cfgStore)
	mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(dir, "agent.db")}, llmClient)
	if err != nil {
		t.Fatal(err)
	}
	router, err := agent.NewRouter(t.Context(), cfgStore, llmClient, &discordgo.Session{}, map[string]*agent.AgentResources{
		serverID: {Config: &config.AgentConfig{ServerID: serverID}, Memory: mem, Session: &discordgo.Session{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := web.New(":0", cfgStore, cfgPath, router, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mem
}

func TestVisualMemoryEndpointsListThumbnailAndDelete(t *testing.T) {
	ts, mem := newTestServerWithVisualMemory(t, "srv1")
	result, err := mem.SaveVisual(t.Context(), memory.VisualSaveOptions{
		Label:       "Alice",
		Description: "Alice in a red jacket",
		ServerID:    "srv1",
		ContentType: "image/png",
		Data:        []byte("png-data"),
	})
	if err != nil {
		t.Fatalf("SaveVisual() error: %v", err)
	}

	var list struct {
		VisualMemories []memory.VisualMemoryRow `json:"visual_memories"`
		Total          int                      `json:"total"`
	}
	if err := json.Unmarshal(callAPI(t, "GET", ts.URL+"/api/visual-memories?server_id=srv1&q=alice", "", http.StatusOK), &list); err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 || len(list.VisualMemories) != 1 || list.VisualMemories[0].ID != result.ID {
		t.Fatalf("unexpected visual memory list: %+v", list)
	}

	resp, err := http.Get(ts.URL + "/api/visual-memories/" + result.ID + "/image?server_id=srv1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("thumbnail: expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("expected image/png content type, got %q", ct)
	}
	if string(body) != "png-data" {
		t.Fatalf("unexpected thumbnail body %q", body)
	}

	callAPI(t, "DELETE", ts.URL+"/api/visual-memories/"+result.ID+"?server_id=srv1", "", http.StatusNoContent)
	if _, err := mem.GetVisual(t.Context(), "srv1", result.ID); !errors.Is(err, memory.ErrMemoryNotFound) {
		t.Fatalf("expected deleted visual memory to be hidden, got %v", err)
	}
}

func TestAgentSoulDirTraversal(t *testing.T) {
	// Inject an agent whose ID is "../evil" directly in TOML, bypassing
	// handleCreateAgent's HTTP-layer validation.
	agentsTOML := "\n[[agents]]\nid = \"../evil\"\nserver_id = \"999\"\n"
	ts := newTestServer(t, agentsTOML)

	// GET /api/agents/..%2Fevil/souls — the handler must respond
	// with 400 rather than listing or creating files.
	callAPI(t, "GET", ts.URL+"/api/agents/..%2Fevil/souls", "", http.StatusBadRequest)
}

func TestAgentSoulDirUnicode(t *testing.T) {
	ts := newTestServer(t, "")

	// Create an agent with a Unicode + space ID via the HTTP API.
	callAPI(t, "POST", ts.URL+"/api/agents", `{"id":"Čeština agent","server_id":"777888999"}`, http.StatusCreated)

	// GET /api/agents/<percent-encoded id>/souls — a Unicode id is a
	// valid soul directory, so the handler responds with 200.
	callAPI(t, "GET", ts.URL+"/api/agents/"+url.PathEscape("Čeština agent")+"/souls", "", http.StatusOK)
}

func TestHandleCreateAgentIDValidation(t *testing.T) {
	// 129-rune ID (one over the 128-rune limit).
	longID := strings.Repeat("x", 129)
	// Exactly 128 runes — must be accepted.
	maxID := strings.Repeat("x", 128)

	tests := []struct {
		name     string
		id       string
		serverID string
		want     int
	}{
		{"dot rejected", ".", "100000001", http.StatusBadRequest},
		{"dotdot rejected", "..", "100000002", http.StatusBadRequest},
		{"slash in id rejected", "foo/bar", "100000003", http.StatusBadRequest},
		{"exactly 128 runes accepted", maxID, "100000005", http.StatusCreated},
		{"129 runes rejected", longID, "100000006", http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t, "")
			body := `{"id":` + jsonString(tc.id) + `,"server_id":"` + tc.serverID + `"}`
			callAPI(t, "POST", ts.URL+"/api/agents", body, tc.want)
		})
	}
}

// jsonString encodes s as a JSON string literal.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestHandleCreateAgentResponseMode(t *testing.T) {
	for modeField, want := range map[string]string{"": "none", `,"response_mode":"all"`: "all"} {
		ts := newTestServer(t, "")

		callAPI(t, "POST", ts.URL+"/api/agents", `{"id":"new-agent","server_id":"424242"`+modeField+`}`, http.StatusCreated)

		var agents []map[string]any
		if err := json.Unmarshal(callAPI(t, "GET", ts.URL+"/api/agents", "", http.StatusOK), &agents); err != nil {
			t.Fatal(err)
		}
		if len(agents) != 1 {
			t.Fatalf("expected 1 agent, got %d", len(agents))
		}
		if got, _ := agents[0]["response_mode"].(string); got != want {
			t.Fatalf("response_mode = %q, want %q", got, want)
		}
	}
}

// callAPI sends a JSON request, fails unless it returns wantStatus, and returns the body.
func callAPI(t *testing.T, method, url, body string, wantStatus int) []byte {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: got %d, want %d: %s", method, url, resp.StatusCode, wantStatus, data)
	}
	return data
}

func TestAgentSoulLibrary(t *testing.T) {
	ts := newTestServer(t, "")
	souls := ts.URL + "/api/agents/test-agent/souls"
	wantSouls := func(want string) {
		t.Helper()
		var list struct {
			Souls []struct {
				Name   string
				Active bool
			}
		}
		if err := json.Unmarshal(callAPI(t, "GET", souls, "", http.StatusOK), &list); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(list.Souls); got != want || list.Souls == nil {
			t.Fatalf("souls = %s, want %s", got, want)
		}
	}

	callAPI(t, "POST", ts.URL+"/api/agents", `{"id":"test-agent","server_id":"111222333"}`, http.StatusCreated)
	wantSouls("[]")

	callAPI(t, "POST", souls, `{"name":"friendly","content":"You are friendly."}`, http.StatusCreated)
	callAPI(t, "POST", souls, `{"name":"friendly","content":"duplicate"}`, http.StatusConflict)
	callAPI(t, "POST", souls, `{"name":"../evil","content":""}`, http.StatusBadRequest)
	wantSouls("[{friendly false}]")

	var got struct{ Content string }
	if err := json.Unmarshal(callAPI(t, "GET", souls+"/friendly", "", http.StatusOK), &got); err != nil {
		t.Fatal(err)
	}
	if got.Content != "You are friendly." {
		t.Fatalf("unexpected content: %q", got.Content)
	}

	callAPI(t, "PUT", souls+"/friendly", `{"content":"You are very friendly."}`, http.StatusNoContent)
	callAPI(t, "POST", souls+"/friendly/activate", "", http.StatusNoContent)
	wantSouls("[{friendly true}]")

	callAPI(t, "DELETE", souls+"/friendly", "", http.StatusNoContent)
	wantSouls("[]")
}

func newTestWebServer(t *testing.T, agentsTOML string) *web.Server {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	base := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n[memory]\ndb_path=\"" + filepath.ToSlash(filepath.Join(dir, "dm.db")) + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(base+agentsTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	return web.New(":0", store, cfgPath, newTestRouter(t, store), nil)
}

func newTestRouter(t *testing.T, store *config.Store) *agent.Router {
	t.Helper()
	router, err := agent.NewRouter(t.Context(), store, llm.New(store), &discordgo.Session{}, map[string]*agent.AgentResources{})
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func TestAgentWritesKeepTokensAndImageKeys(t *testing.T) {
	entry := func(id, server string) string {
		return fmt.Sprintf("[[agents]]\n%sserver_id = %q\ntoken = \"token-%s\"\n[agents.image]\napi_key = \"key-%s\"\n", id, server, server, server)
	}
	keyless := "[[agents]]\nserver_id = \"300\"\n"
	for name, agentsTOML := range map[string]string{
		"with id":    entry("id = \"a\"\n", "100") + entry("id = \"b\"\n", "200") + "[[agents]]\nid = \"c\"\nserver_id = \"300\"\n",
		"without id": entry("", "100") + entry("", "200") + keyless,
		"mixed":      entry("", "100") + entry("id = \"b\"\n", "200") + keyless,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestWebServer(t, agentsTOML)
			if err := srv.UpdateAgentMode("100", "all"); err != nil {
				t.Fatalf("UpdateAgentMode: %v", err)
			}
			if err := srv.UpdateAgentChannel("300", "chan-1", "all"); err != nil {
				t.Fatalf("UpdateAgentChannel: %v", err)
			}
			got := map[string][2]string{}
			for _, a := range srv.CfgStore().Get().Agents {
				got[a.ServerID] = [2]string{a.Token, a.Image.APIKey}
			}
			want := map[string][2]string{"100": {"token-100", "key-100"}, "200": {"token-200", "key-200"}, "300": {}}
			if !maps.Equal(got, want) {
				t.Errorf("token and image key per server = %v, want %v", got, want)
			}
		})
	}
}

func TestUpdateAgentPreservesChannels(t *testing.T) {
	agentsTOML := "\n[[agents]]\nid = \"chan-agent\"\nserver_id = \"111\"\n[[agents.channels]]\nid = \"999\"\nresponse_mode = \"all\"\n"
	ts := newTestServer(t, agentsTOML)

	// Update the agent without sending channels (simulates the dashboard saving image settings).
	body := `{"server_id":"111","response_mode":"mention","language":"","provider":"","model":"","db_path":"","ignore_users":[],"image":{}}`
	callAPI(t, "PUT", ts.URL+"/api/agents/chan-agent", body, http.StatusNoContent)

	// Channel config must survive the update.
	var agents []map[string]any
	if err := json.Unmarshal(callAPI(t, "GET", ts.URL+"/api/agents", "", http.StatusOK), &agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	channels, ok := agents[0]["channels"].([]any)
	if !ok || len(channels) == 0 {
		t.Fatal("channel config was wiped by update without channels field")
	}
}

func TestAgentAPIStoresTokenAndImageKeyWithoutReturningThem(t *testing.T) {
	srv := newTestWebServer(t, "")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	want := func(token, key string) {
		t.Helper()
		if a := srv.CfgStore().Get().Agents[0]; a.Token != token || a.Image.APIKey != key {
			t.Errorf("token = %q, image key = %q, want %q and %q", a.Token, a.Image.APIKey, token, key)
		}
	}

	callAPI(t, "POST", ts.URL+"/api/agents", `{"id":"a","server_id":"100","token":"secret-1","image":{"api_key":"secret-2"}}`, http.StatusCreated)
	want("secret-1", "secret-2")
	callAPI(t, "PUT", ts.URL+"/api/agents/a", `{"server_id":"100","image":{}}`, http.StatusNoContent)
	want("secret-1", "secret-2")
	callAPI(t, "PUT", ts.URL+"/api/agents/a", `{"server_id":"100","token":"secret-3","image":{"api_key":"secret-4"}}`, http.StatusNoContent)
	want("secret-3", "secret-4")

	if list := callAPI(t, "GET", ts.URL+"/api/agents", "", http.StatusOK); strings.Contains(string(list), "secret") {
		t.Error("the agent list contains a token or an image key")
	}
}

func TestUpdateAgentRejectsBadSettings(t *testing.T) {
	ts := newTestServer(t, "[[agents]]\nid = \"a\"\nserver_id = \"100\"\n[[agents]]\nid = \"b\"\nserver_id = \"200\"\n")

	callAPI(t, "PUT", ts.URL+"/api/agents/b", `{"server_id":"100"}`, http.StatusConflict)

	callAPI(t, "PUT", ts.URL+"/api/agents/b", `{"server_id":"200","provider":"openrouter"}`, http.StatusBadRequest)
	body := callAPI(t, "PUT", ts.URL+"/api/agents/b", `{"server_id":"200","provider":"glm"}`, http.StatusBadRequest)
	if !strings.Contains(string(body), "glm_key is not configured") {
		t.Errorf("error %q does not say what is wrong", body)
	}

	callAPI(t, "PUT", ts.URL+"/api/agents/b", `{"server_id":"300"}`, http.StatusNoContent)
}

func TestUpdateAgentPreservesImageResolution(t *testing.T) {
	srv := newTestWebServer(t, "[[agents]]\nid = \"a\"\nserver_id = \"111\"\n[agents.image]\nresolution = \"4K\"\n")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	callAPI(t, "PUT", ts.URL+"/api/agents/a", `{"server_id":"111","image":{"model":"m"}}`, http.StatusNoContent)

	if got := srv.CfgStore().Get().Agents[0].Image.Resolution; got != "4K" {
		t.Errorf("resolution = %q, want %q", got, "4K")
	}
}

func TestAgentWritesKeepManualConfigEdits(t *testing.T) {
	dir := t.TempDir()
	base := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n[memory]\ndb_path=\"" + filepath.ToSlash(filepath.Join(dir, "dm.db")) + "\"\n[[agents]]\nid=\"a\"\nserver_id=\"100\"\n"
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := web.New(":0", store, cfgPath, newTestRouter(t, store), nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	edited := base + "language=\"cs\"\n[[agents]]\nid=\"b\"\nserver_id=\"200\"\n"
	if err := os.WriteFile(cfgPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.UpdateAgentMode("100", "all"); err != nil {
		t.Fatalf("UpdateAgentMode: %v", err)
	}
	agents := store.Get().Agents
	if len(agents) != 2 || agents[0].Language != "cs" || agents[0].ResponseMode != "all" {
		t.Fatalf("after UpdateAgentMode: agents = %+v", agents)
	}

	if err := os.WriteFile(cfgPath, []byte(strings.Replace(edited, `"cs"`, `"sk"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	var listed []config.AgentConfig
	if err := json.Unmarshal(callAPI(t, "GET", ts.URL+"/api/agents", "", http.StatusOK), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Language != "sk" {
		t.Fatalf("GET after a manual edit: agents = %+v", listed)
	}

	callAPI(t, "DELETE", ts.URL+"/api/agents/a", "", http.StatusNoContent)
	if agents := store.Get().Agents; len(agents) != 1 || agents[0].ID != "b" {
		t.Fatalf("after DELETE: agents = %+v", agents)
	}
}

func TestConfigSaveKeepsFileMode(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := web.New(":0", store, cfgPath, &agent.Router{}, nil).UpdateAgentMode("100", "all"); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := stat.Mode().Perm(); got != 0o600 {
		t.Errorf("config file mode = %o, want 600", got)
	}
}

func TestWebUIAnswersOnlyUnderKnownHostNames(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgText := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n[memory]\ndb_path=\"" + filepath.ToSlash(filepath.Join(dir, "dm.db")) + "\"\n[web]\nallowed_hosts=[\"Vespra.example\"]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	handler := web.New("bot-machine:8080", store, cfgPath, newTestRouter(t, store), nil).Handler()

	for host, want := range map[string]int{
		"localhost:8080":          http.StatusOK,
		"localhost:9000":          http.StatusOK,
		"127.0.0.1:8080":          http.StatusOK,
		"[::1]:8080":              http.StatusOK,
		"[::1]":                   http.StatusOK,
		"100.64.0.7:8080":         http.StatusOK,
		"bot-machine:8080":        http.StatusOK,
		"vespra.example":          http.StatusOK,
		"VESPRA.example.:443":     http.StatusOK,
		"other.example:8080":      http.StatusForbidden,
		"sub.vespra.example":      http.StatusForbidden,
		"localhost.other.example": http.StatusForbidden,
		"127.0.0.1.other.example": http.StatusForbidden,
		"":                        http.StatusForbidden,
	} {
		for _, path := range []string{"/", "/api/config", "/api/agents"} {
			r := httptest.NewRequest("GET", path, nil)
			r.Host = host
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("GET %s for host %q: status = %d, want %d", path, host, w.Code, want)
			}
		}
	}
}

func TestCrossSiteWritesAreRefused(t *testing.T) {
	ts := newTestServer(t, "")
	for _, tc := range []struct {
		name, fetchSite, origin string
		want                    int
	}{
		{"curl", "", "", http.StatusOK},
		{"web UI", "same-origin", ts.URL, http.StatusOK},
		{"web UI over plain HTTP", "", ts.URL, http.StatusOK},
		{"other site", "cross-site", "https://other.example", http.StatusForbidden},
		{"other port on the same host", "same-site", "http://127.0.0.1:1", http.StatusForbidden},
		{"other site over plain HTTP", "", "https://other.example", http.StatusForbidden},
		{"sandboxed page", "", "null", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest("PUT", ts.URL+"/api/soul", strings.NewReader(`{"content":"x"}`))
			if err != nil {
				t.Fatal(err)
			}
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestUpsertAgent(t *testing.T) {
	t.Run("valid input creates agent", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		input := config.AgentConfig{ID: "my-agent", ServerID: "111222333", ResponseMode: "all"}
		if err := srv.UpsertAgent(input); err != nil {
			t.Fatalf("UpsertAgent: unexpected error: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents) != 1 {
			t.Fatalf("expected 1 agent, got %d", len(cfg.Agents))
		}
		if cfg.Agents[0].ID != "my-agent" {
			t.Errorf("id = %q, want %q", cfg.Agents[0].ID, "my-agent")
		}
		if cfg.Agents[0].ServerID != "111222333" {
			t.Errorf("server_id = %q, want %q", cfg.Agents[0].ServerID, "111222333")
		}
		if cfg.Agents[0].ResponseMode != "all" {
			t.Errorf("response_mode = %q, want %q", cfg.Agents[0].ResponseMode, "all")
		}
	})

	for name, input := range map[string]config.AgentConfig{
		"empty ID":            {ServerID: "111"},
		"empty server_id":     {ID: "agent1"},
		"duplicate ID":        {ID: "taken", ServerID: "222"},
		"duplicate server_id": {ID: "other", ServerID: "999"},
	} {
		t.Run(name+" returns error", func(t *testing.T) {
			srv := newTestWebServer(t, "")
			if err := srv.UpsertAgent(config.AgentConfig{ID: "taken", ServerID: "999"}); err != nil {
				t.Fatalf("setup UpsertAgent: %v", err)
			}
			if err := srv.UpsertAgent(input); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestUpdateAgentMode(t *testing.T) {
	t.Run("auto-creates agent when none exists", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		if err := srv.UpdateAgentMode("200", "mention"); err != nil {
			t.Fatalf("UpdateAgentMode: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents) != 1 {
			t.Fatalf("expected 1 agent after auto-create, got %d", len(cfg.Agents))
		}
		if cfg.Agents[0].ServerID != "200" {
			t.Errorf("server_id = %q, want %q", cfg.Agents[0].ServerID, "200")
		}
		if cfg.Agents[0].ResponseMode != "mention" {
			t.Errorf("response_mode = %q, want %q", cfg.Agents[0].ResponseMode, "mention")
		}
	})

	t.Run("mode value is set correctly", func(t *testing.T) {
		for _, mode := range []string{"smart", "mention", "all", "none"} {
			mode := mode
			before := "all"
			if mode == before {
				before = "none"
			}
			t.Run(mode, func(t *testing.T) {
				srv := newTestWebServer(t, "")
				if err := srv.UpsertAgent(config.AgentConfig{ID: "a", ServerID: "300", ResponseMode: before}); err != nil {
					t.Fatalf("setup: %v", err)
				}
				if err := srv.UpdateAgentMode("300", mode); err != nil {
					t.Fatalf("UpdateAgentMode(%q): %v", mode, err)
				}
				cfg := srv.CfgStore().Get()
				if cfg.Agents[0].ResponseMode != mode {
					t.Errorf("response_mode = %q, want %q", cfg.Agents[0].ResponseMode, mode)
				}
			})
		}
	})
}

func TestAutoCreatedAgentUsesConfiguredProvider(t *testing.T) {
	t.Setenv("EXPLABS_API_KEY", "")
	for llmTOML, want := range map[string]string{
		"explabs_key=\"k\"\nglm_key=\"k\"": "",
		"glm_key=\"k\"":                    "glm",
		"fireworks_key=\"k\"":              "fireworks",
		"glm_key=\"k\"\nfireworks_key=\"k\"\nmodel=\"accounts/fireworks/models/m\"": "fireworks",
		"glm_key=\"k\"\nbase_url=\"http://127.0.0.1\"":                              "",
		"glm_key=\"k\"\nopenrouter_key=\"k\"\nprovider=\"openrouter\"":              "",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[bot]\ntoken=\"x\"\n[llm]\n"+llmTOML+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		store, err := config.NewStore(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := web.New(":0", store, cfgPath, &agent.Router{}, nil).UpdateAgentMode("100", "all"); err != nil {
			t.Fatal(err)
		}
		if got := store.Get().Agents[0].Provider; got != want {
			t.Errorf("[llm] %q: provider = %q, want %q", llmTOML, got, want)
		}
	}
}

func TestUpdateAgentChannel(t *testing.T) {
	t.Run("adds, updates and removes overrides on existing agent", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		for _, step := range []struct {
			channel, mode string
			want          []config.ChannelConfig
		}{
			{"chan-1", "all", []config.ChannelConfig{{ID: "chan-1", ResponseMode: "all"}}},
			{"chan-2", "mention", []config.ChannelConfig{{ID: "chan-1", ResponseMode: "all"}, {ID: "chan-2", ResponseMode: "mention"}}},
			{"chan-1", "none", []config.ChannelConfig{{ID: "chan-1", ResponseMode: "none"}, {ID: "chan-2", ResponseMode: "mention"}}},
			{"chan-1", "", []config.ChannelConfig{{ID: "chan-2", ResponseMode: "mention"}}},
		} {
			if err := srv.UpdateAgentChannel("100", step.channel, step.mode); err != nil {
				t.Fatalf("UpdateAgentChannel(%q, %q): %v", step.channel, step.mode, err)
			}
			if got := srv.CfgStore().Get().Agents[0].Channels; !slices.Equal(got, step.want) {
				t.Fatalf("after (%q, %q): channels = %v, want %v", step.channel, step.mode, got, step.want)
			}
		}
	})

	t.Run("remove from non-existent agent returns error", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		err := srv.UpdateAgentChannel("no-such-server", "chan-1", "")
		if err == nil {
			t.Fatal("expected error when removing channel from non-existent agent, got nil")
		}
	})

	t.Run("add channel to non-existent agent auto-creates", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		if err := srv.UpdateAgentChannel("300", "chan-1", "all"); err != nil {
			t.Fatalf("UpdateAgentChannel: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents) != 1 {
			t.Fatalf("expected 1 agent after auto-create, got %d", len(cfg.Agents))
		}
		if len(cfg.Agents[0].Channels) != 1 {
			t.Fatalf("expected 1 channel on auto-created agent, got %d", len(cfg.Agents[0].Channels))
		}
		if cfg.Agents[0].Channels[0].ResponseMode != "all" {
			t.Errorf("channel response_mode = %q, want %q", cfg.Agents[0].Channels[0].ResponseMode, "all")
		}
	})
}

func TestUpdateAgentLanguage(t *testing.T) {
	t.Run("updates language on existing agent", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentLanguage("100", "cs"); err != nil {
			t.Fatalf("UpdateAgentLanguage: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if cfg.Agents[0].Language != "cs" {
			t.Errorf("language = %q, want %q", cfg.Agents[0].Language, "cs")
		}
	})

	t.Run("clear language by setting empty string", func(t *testing.T) {
		srv := newTestWebServer(t, "")
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100", Language: "de"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentLanguage("100", ""); err != nil {
			t.Fatalf("UpdateAgentLanguage: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if cfg.Agents[0].Language != "" {
			t.Errorf("language = %q, want empty", cfg.Agents[0].Language)
		}
	})
}

func getWithHeaders(t *testing.T, url string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" && resp.StatusCode == http.StatusOK {
		if body, err = gzip.NewReader(resp.Body); err != nil {
			t.Fatal(err)
		}
	}
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(data)
}

func TestStaticFilesRevalidateWithETag(t *testing.T) {
	ts := newTestServer(t, "")
	for _, path := range []string{"/", "/js/app.js", "/agents/some-agent/logs"} {
		_, plain := getWithHeaders(t, ts.URL+path, map[string]string{"Accept-Encoding": "identity"})
		for _, encoding := range []string{"identity", "gzip"} {
			t.Run(path+" "+encoding, func(t *testing.T) {
				resp, body := getWithHeaders(t, ts.URL+path, map[string]string{"Accept-Encoding": encoding})
				if compressed := resp.Header.Get("Content-Encoding") == "gzip"; compressed != (encoding == "gzip") {
					t.Errorf("Content-Encoding = %q", resp.Header.Get("Content-Encoding"))
				}
				if resp.Header.Get("Vary") != "Accept-Encoding" {
					t.Errorf("Vary = %q", resp.Header.Get("Vary"))
				}
				if body == "" || body != plain {
					t.Errorf("body differs from the plain file (%d and %d bytes)", len(body), len(plain))
				}

				etag := resp.Header.Get("ETag")
				resp, body = getWithHeaders(t, ts.URL+path, map[string]string{"Accept-Encoding": encoding, "If-None-Match": etag})
				if resp.StatusCode != http.StatusNotModified || body != "" {
					t.Errorf("revalidation with %q: status %d, %d bytes", etag, resp.StatusCode, len(body))
				}
				resp, _ = getWithHeaders(t, ts.URL+path, map[string]string{"Accept-Encoding": encoding, "If-None-Match": `W/"outdated"`})
				if resp.StatusCode != http.StatusOK {
					t.Errorf("revalidation of an outdated file: status %d", resp.StatusCode)
				}
			})
		}
	}
}
