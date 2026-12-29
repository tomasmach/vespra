package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tomasmach/vespra/config"
)

func TestResolveResponseMode(t *testing.T) {
	cfg := &config.Config{
		Response: config.ResponseConfig{DefaultMode: "smart"},
		Agents: []config.AgentConfig{
			{
				ServerID:     "server1",
				ResponseMode: "all",
				Channels: []config.ChannelConfig{
					{ID: "chan1", ResponseMode: "none"},
					{ID: "thread1", ResponseMode: "mention"},
					{ID: "forum1", ResponseMode: "smart"},
					{ID: "chan5"},
				},
			},
		},
	}

	tests := []struct {
		name      string
		serverID  string
		channelID string
		parentID  string
		want      string
	}{
		{"channel override wins", "server1", "chan1", "", "none"},
		{"agent-level default", "server1", "chan2", "", "all"},
		{"channel entry without mode uses agent default", "server1", "chan5", "", "all"},
		{"global default for unknown server", "server2", "chan3", "", "smart"},
		{"global default when no agent config", "", "chan4", "", "smart"},
		{"thread inherits parent override", "server1", "thread2", "chan1", "none"},
		{"thread override beats parent override", "server1", "thread1", "chan1", "mention"},
		{"forum post inherits forum override", "server1", "post1", "forum1", "smart"},
		{"thread of channel without override uses agent default", "server1", "thread3", "chan2", "all"},
		{"thread on unknown server uses global default", "server2", "thread4", "chan1", "smart"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cfg.ResolveResponseMode(tt.serverID, tt.channelID, tt.parentID)
			if got != tt.want {
				t.Errorf("ResolveResponseMode(%q, %q, %q) = %q, want %q",
					tt.serverID, tt.channelID, tt.parentID, got, tt.want)
			}
		})
	}
}

func loadConfig(t *testing.T, content string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	return cfg
}

func TestLoadVESPRA_DB_PATHEnvOverride(t *testing.T) {
	const minimalTOML = `
[bot]
token = "test-token"

[llm]
explabs_key = "test-key"

[memory]
db_path = "/original/path/memory.db"
`
	wantDBPath := "/override/path/memory.db"
	t.Setenv("VESPRA_DB_PATH", wantDBPath)

	cfg := loadConfig(t, minimalTOML)
	if cfg.Memory.DBPath != wantDBPath {
		t.Errorf("Memory.DBPath = %q, want %q (VESPRA_DB_PATH override not applied)", cfg.Memory.DBPath, wantDBPath)
	}
}

func TestLoadImageEditModelDefaultAndAgentOverride(t *testing.T) {
	cfg := loadConfig(t, `
[bot]
token = "test-token"

[llm]
explabs_key = "test-key"

[[agents]]
id = "agent-1"
server_id = "server-1"

[agents.image]
edit_model = "custom/edit-model"
`)
	if cfg.Tools.Image.EditModel != "fal-ai/nano-banana-2/edit" {
		t.Errorf("Tools.Image.EditModel = %q, want default fal-ai/nano-banana-2/edit", cfg.Tools.Image.EditModel)
	}
	if cfg.Agents[0].Image.EditModel != "custom/edit-model" {
		t.Errorf("Agents[0].Image.EditModel = %q, want custom/edit-model", cfg.Agents[0].Image.EditModel)
	}
}

func TestResolveLanguage(t *testing.T) {
	cfg := &config.Config{
		Agents: []config.AgentConfig{
			{
				ServerID: "server1",
				Language: "Czech",
			},
			{
				ServerID: "server2",
			},
		},
	}

	tests := []struct {
		name      string
		serverID  string
		channelID string
		want      string
	}{
		{"agent-level language", "server1", "chan1", "Czech"},
		{"unknown server returns empty", "server3", "chan1", ""},
		{"agent with no language returns empty", "server2", "chan1", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cfg.ResolveLanguage(tt.serverID, tt.channelID)
			if got != tt.want {
				t.Errorf("ResolveLanguage(%q, %q) = %q, want %q",
					tt.serverID, tt.channelID, got, tt.want)
			}
		})
	}
}

// Configs saved before the move to the Experiential Labs gateway still carry
// provider = "openrouter"; without its key the bot must keep starting.
func TestLoadMapsOpenRouterProviderToGateway(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	for openRouterKey, want := range map[string]string{"": "explabs", "sk-or": "openrouter"} {
		cfg := loadConfig(t, `
[bot]
token = "test-token"

[llm]
openrouter_key = "`+openRouterKey+`"
explabs_key = "test-key"

[[agents]]
id = "agent-1"
server_id = "server-1"
provider = "openrouter"
model = "claude-haiku-5.5"
`)
		if got := cfg.Agents[0].Provider; got != want {
			t.Errorf("openrouter_key %q: Agents[0].Provider = %q, want %q", openRouterKey, got, want)
		}
	}
}

func TestWebUIListensOnlyLocallyUnlessConfigured(t *testing.T) {
	const minimalTOML = `
[bot]
token = "test-token"

[llm]
explabs_key = "test-key"
`
	for _, tt := range []struct {
		name, toml, env, want string
	}{
		{"default", "", "", "127.0.0.1:8080"},
		{"config", "[web]\naddr = \":9090\"\n", "", ":9090"},
		{"environment beats config", "[web]\naddr = \":9090\"\n", "192.168.1.10:8080", "192.168.1.10:8080"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VESPRA_WEB_ADDR", tt.env)
			if got := loadConfig(t, minimalTOML+tt.toml).Web.Addr; got != tt.want {
				t.Errorf("Web.Addr = %q, want %q", got, tt.want)
			}
		})
	}
}
