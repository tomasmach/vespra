package web_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/web"
)

func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	return newTestServerWithAgents(t, "")
}

// newTestServerWithAgents creates a test server with pre-seeded agents written
// directly to the config TOML, bypassing handleCreateAgent validation.
func newTestServerWithAgents(t *testing.T, agentsTOML string) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	base := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n"
	if err := os.WriteFile(cfgPath, []byte(base+agentsTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := web.New(":0", store, cfgPath, &agent.Router{}, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, dir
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

	resp, err := http.Get(ts.URL + "/api/visual-memories?server_id=srv1&q=alice")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		VisualMemories []memory.VisualMemoryRow `json:"visual_memories"`
		Total          int                      `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list visual memories: expected 200, got %d", resp.StatusCode)
	}
	if list.Total != 1 || len(list.VisualMemories) != 1 || list.VisualMemories[0].ID != result.ID {
		t.Fatalf("unexpected visual memory list: %+v", list)
	}

	resp, err = http.Get(ts.URL + "/api/visual-memories/" + result.ID + "/image?server_id=srv1")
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

	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/visual-memories/"+result.ID+"?server_id=srv1", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete visual memory: expected 204, got %d", resp.StatusCode)
	}
	if _, err := mem.GetVisual(t.Context(), "srv1", result.ID); !errors.Is(err, memory.ErrMemoryNotFound) {
		t.Fatalf("expected deleted visual memory to be hidden, got %v", err)
	}
}

func TestAgentSoulDirTraversal(t *testing.T) {
	// Inject an agent whose ID is "../evil" directly in TOML, bypassing
	// handleCreateAgent's HTTP-layer validation.
	agentsTOML := "\n[[agents]]\nid = \"../evil\"\nserver_id = \"999\"\n"
	ts, _ := newTestServerWithAgents(t, agentsTOML)

	// GET /api/agents/..%2Fevil/souls — agentSoulDir must return "" and the
	// handler must respond with 400 rather than listing or creating files.
	resp, err := http.Get(ts.URL + "/api/agents/..%2Fevil/souls")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal id: expected 400, got %d", resp.StatusCode)
	}
}

func TestAgentSoulDirUnicode(t *testing.T) {
	ts, _ := newTestServer(t)

	// Create an agent with a Unicode + space ID via the HTTP API.
	// handleCreateAgent now accepts Unicode IDs up to 128 runes.
	body := `{"id":"Čeština agent","server_id":"777888999"}`
	resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create unicode agent: expected 201, got %d", resp.StatusCode)
	}

	// GET /api/agents/<percent-encoded id>/souls — agentSoulDir must return a
	// non-empty path, so the handler responds with 200.
	resp, err = http.Get(ts.URL + "/api/agents/" + url.PathEscape("Čeština agent") + "/souls")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unicode agent souls list: expected 200, got %d", resp.StatusCode)
	}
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
		{"unicode id accepted", "Čeština agent", "100000004", http.StatusCreated},
		{"exactly 128 runes accepted", maxID, "100000005", http.StatusCreated},
		{"129 runes rejected", longID, "100000006", http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			body := `{"id":` + jsonString(tc.id) + `,"server_id":"` + tc.serverID + `"}`
			resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("id=%q: expected %d, got %d", tc.id, tc.want, resp.StatusCode)
			}
		})
	}
}

// jsonString encodes s as a JSON string literal.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestHandleCreateAgentDefaultsToNoneResponseMode(t *testing.T) {
	ts, _ := newTestServer(t)

	resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(`{"id":"default-none","server_id":"424242"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent: expected 201, got %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/agents")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list agents: expected 200, got %d", resp.StatusCode)
	}

	var agents []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got, _ := agents[0]["response_mode"].(string); got != "none" {
		t.Fatalf("response_mode = %q, want %q", got, "none")
	}
}

func TestHandleCreateAgentExplicitResponseModeNotOverwritten(t *testing.T) {
	ts, _ := newTestServer(t)

	resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(`{"id":"explicit-mode","server_id":"424242","response_mode":"all"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent: expected 201, got %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/agents")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var agents []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got, _ := agents[0]["response_mode"].(string); got != "all" {
		t.Fatalf("response_mode = %q, want %q", got, "all")
	}
}

func TestAgentSoulLibrary(t *testing.T) {
	ts, _ := newTestServer(t)

	// Create an agent first.
	agentBody := `{"id":"test-agent","server_id":"111222333"}`
	resp, err := http.Post(ts.URL+"/api/agents", "application/json", strings.NewReader(agentBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent: got %d", resp.StatusCode)
	}

	// List souls — should be empty.
	resp, err = http.Get(ts.URL + "/api/agents/test-agent/souls")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list souls: got %d: %s", resp.StatusCode, data)
	}
	var listResp map[string]any
	if err := json.Unmarshal(data, &listResp); err != nil {
		t.Fatal(err)
	}
	souls := listResp["souls"].([]any)
	if len(souls) != 0 {
		t.Fatalf("expected 0 souls, got %d", len(souls))
	}

	// Create a soul.
	resp, err = http.Post(ts.URL+"/api/agents/test-agent/souls", "application/json",
		strings.NewReader(`{"name":"friendly","content":"You are friendly."}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create soul: got %d", resp.StatusCode)
	}

	// Duplicate create should conflict.
	resp, err = http.Post(ts.URL+"/api/agents/test-agent/souls", "application/json",
		strings.NewReader(`{"name":"friendly","content":"duplicate"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate soul: expected 409, got %d", resp.StatusCode)
	}

	// Invalid name should be rejected.
	resp, err = http.Post(ts.URL+"/api/agents/test-agent/souls", "application/json",
		strings.NewReader(`{"name":"../evil","content":""}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid name: expected 400, got %d", resp.StatusCode)
	}

	// List souls — should have one.
	resp, err = http.Get(ts.URL + "/api/agents/test-agent/souls")
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	json.Unmarshal(data, &listResp)
	souls = listResp["souls"].([]any)
	if len(souls) != 1 {
		t.Fatalf("expected 1 soul, got %d", len(souls))
	}
	soul := souls[0].(map[string]any)
	if soul["name"] != "friendly" {
		t.Fatalf("expected name=friendly, got %v", soul["name"])
	}
	if soul["active"].(bool) {
		t.Fatal("soul should not be active yet")
	}

	// Get soul content.
	resp, err = http.Get(ts.URL + "/api/agents/test-agent/souls/friendly")
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get soul: got %d", resp.StatusCode)
	}
	var getResp map[string]any
	json.Unmarshal(data, &getResp)
	if getResp["content"] != "You are friendly." {
		t.Fatalf("unexpected content: %v", getResp["content"])
	}

	// Update soul content.
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/agents/test-agent/souls/friendly",
		strings.NewReader(`{"content":"You are very friendly."}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("update soul: got %d", resp.StatusCode)
	}

	// Activate soul.
	resp, err = http.Post(ts.URL+"/api/agents/test-agent/souls/friendly/activate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("activate soul: got %d", resp.StatusCode)
	}

	// List should now show active=true.
	resp, err = http.Get(ts.URL + "/api/agents/test-agent/souls")
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	json.Unmarshal(data, &listResp)
	souls = listResp["souls"].([]any)
	soul = souls[0].(map[string]any)
	if !soul["active"].(bool) {
		t.Fatal("soul should be active after activate")
	}

	// Delete soul.
	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/api/agents/test-agent/souls/friendly", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete soul: got %d", resp.StatusCode)
	}

	// List should be empty again.
	resp, err = http.Get(ts.URL + "/api/agents/test-agent/souls")
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	json.Unmarshal(data, &listResp)
	souls = listResp["souls"].([]any)
	if len(souls) != 0 {
		t.Fatalf("expected 0 souls after delete, got %d", len(souls))
	}
}

func newTestWebServer(t *testing.T) *web.Server {
	t.Helper()
	return newTestWebServerWithAgents(t, "")
}

func newTestWebServerWithAgents(t *testing.T, agentsTOML string) *web.Server {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	base := "[bot]\ntoken=\"x\"\n[llm]\nexplabs_key=\"test\"\n"
	if err := os.WriteFile(cfgPath, []byte(base+agentsTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := config.NewStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	return web.New(":0", store, cfgPath, &agent.Router{}, nil)
}

func TestUpdateAgentPreservesChannels(t *testing.T) {
	agentsTOML := "\n[[agents]]\nid = \"chan-agent\"\nserver_id = \"111\"\n[[agents.channels]]\nid = \"999\"\nresponse_mode = \"all\"\n"
	ts, _ := newTestServerWithAgents(t, agentsTOML)

	// Update the agent without sending channels (simulates the dashboard saving image settings).
	body := `{"server_id":"111","response_mode":"mention","language":"","provider":"","model":"","db_path":"","ignore_users":[],"image":{}}`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/agents/chan-agent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("update agent: expected 204, got %d", resp.StatusCode)
	}

	// Channel config must survive the update.
	resp, err = http.Get(ts.URL + "/api/agents")
	if err != nil {
		t.Fatal(err)
	}
	var agents []map[string]any
	json.NewDecoder(resp.Body).Decode(&agents)
	resp.Body.Close()
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	channels, ok := agents[0]["channels"].([]any)
	if !ok || len(channels) == 0 {
		t.Fatal("channel config was wiped by update without channels field")
	}
}

func TestUpsertAgent(t *testing.T) {
	t.Run("valid input creates agent", func(t *testing.T) {
		srv := newTestWebServer(t)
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

	t.Run("empty ID returns error", func(t *testing.T) {
		srv := newTestWebServer(t)
		err := srv.UpsertAgent(config.AgentConfig{ID: "", ServerID: "111"})
		if err == nil {
			t.Fatal("expected error for empty ID, got nil")
		}
	})

	t.Run("empty server_id returns error", func(t *testing.T) {
		srv := newTestWebServer(t)
		err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: ""})
		if err == nil {
			t.Fatal("expected error for empty server_id, got nil")
		}
	})

	t.Run("duplicate ID returns error", func(t *testing.T) {
		srv := newTestWebServer(t)
		input := config.AgentConfig{ID: "dup-agent", ServerID: "111"}
		if err := srv.UpsertAgent(input); err != nil {
			t.Fatalf("first UpsertAgent: unexpected error: %v", err)
		}
		// Second upsert with same ID but different server_id.
		err := srv.UpsertAgent(config.AgentConfig{ID: "dup-agent", ServerID: "222"})
		if err == nil {
			t.Fatal("expected error for duplicate ID, got nil")
		}
	})

	t.Run("duplicate server_id returns error", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent-a", ServerID: "999"}); err != nil {
			t.Fatalf("first UpsertAgent: unexpected error: %v", err)
		}
		// Second upsert with different ID but same server_id.
		err := srv.UpsertAgent(config.AgentConfig{ID: "agent-b", ServerID: "999"})
		if err == nil {
			t.Fatal("expected error for duplicate server_id, got nil")
		}
	})

	t.Run("empty response_mode defaults to none", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent-none", ServerID: "555"}); err != nil {
			t.Fatalf("UpsertAgent: unexpected error: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if cfg.Agents[0].ResponseMode != "none" {
			t.Errorf("response_mode = %q, want %q", cfg.Agents[0].ResponseMode, "none")
		}
	})
}

func TestUpdateAgentMode(t *testing.T) {
	t.Run("updates mode on existing agent", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100", ResponseMode: "none"}); err != nil {
			t.Fatalf("setup UpsertAgent: %v", err)
		}
		if err := srv.UpdateAgentMode("100", "all"); err != nil {
			t.Fatalf("UpdateAgentMode: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if cfg.Agents[0].ResponseMode != "all" {
			t.Errorf("response_mode = %q, want %q", cfg.Agents[0].ResponseMode, "all")
		}
	})

	t.Run("auto-creates agent when none exists", func(t *testing.T) {
		srv := newTestWebServer(t)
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
				srv := newTestWebServer(t)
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

func TestUpdateAgentChannel(t *testing.T) {
	t.Run("add channel override to existing agent", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", "all"); err != nil {
			t.Fatalf("UpdateAgentChannel: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents[0].Channels) != 1 {
			t.Fatalf("expected 1 channel, got %d", len(cfg.Agents[0].Channels))
		}
		ch := cfg.Agents[0].Channels[0]
		if ch.ID != "chan-1" || ch.ResponseMode != "all" {
			t.Errorf("channel = {%q, %q}, want {%q, %q}", ch.ID, ch.ResponseMode, "chan-1", "all")
		}
	})

	t.Run("add second channel override keeps both", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", "all"); err != nil {
			t.Fatalf("add chan-1: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-2", "mention"); err != nil {
			t.Fatalf("add chan-2: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents[0].Channels) != 2 {
			t.Fatalf("expected 2 channels, got %d", len(cfg.Agents[0].Channels))
		}
	})

	t.Run("update existing channel override", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", "all"); err != nil {
			t.Fatalf("initial add: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", "none"); err != nil {
			t.Fatalf("update: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents[0].Channels) != 1 {
			t.Fatalf("expected 1 channel, got %d", len(cfg.Agents[0].Channels))
		}
		if cfg.Agents[0].Channels[0].ResponseMode != "none" {
			t.Errorf("response_mode = %q, want %q", cfg.Agents[0].Channels[0].ResponseMode, "none")
		}
	})

	t.Run("remove channel override with empty mode", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpsertAgent(config.AgentConfig{ID: "agent1", ServerID: "100"}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", "all"); err != nil {
			t.Fatalf("add: %v", err)
		}
		if err := srv.UpdateAgentChannel("100", "chan-1", ""); err != nil {
			t.Fatalf("remove: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents[0].Channels) != 0 {
			t.Fatalf("expected 0 channels after removal, got %d", len(cfg.Agents[0].Channels))
		}
	})

	t.Run("remove from non-existent agent returns error", func(t *testing.T) {
		srv := newTestWebServer(t)
		err := srv.UpdateAgentChannel("no-such-server", "chan-1", "")
		if err == nil {
			t.Fatal("expected error when removing channel from non-existent agent, got nil")
		}
	})

	t.Run("add channel to non-existent agent auto-creates", func(t *testing.T) {
		srv := newTestWebServer(t)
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
		srv := newTestWebServer(t)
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

	t.Run("auto-creates agent when none exists", func(t *testing.T) {
		srv := newTestWebServer(t)
		if err := srv.UpdateAgentLanguage("200", "en"); err != nil {
			t.Fatalf("UpdateAgentLanguage: %v", err)
		}
		cfg := srv.CfgStore().Get()
		if len(cfg.Agents) != 1 {
			t.Fatalf("expected 1 agent after auto-create, got %d", len(cfg.Agents))
		}
		if cfg.Agents[0].ServerID != "200" {
			t.Errorf("server_id = %q, want %q", cfg.Agents[0].ServerID, "200")
		}
		if cfg.Agents[0].Language != "en" {
			t.Errorf("language = %q, want %q", cfg.Agents[0].Language, "en")
		}
	})

	t.Run("clear language by setting empty string", func(t *testing.T) {
		srv := newTestWebServer(t)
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
