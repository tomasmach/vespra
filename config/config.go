// Package config handles TOML configuration loading and path resolution.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// Response mode constants.
const (
	ModeNone    = "none"
	ModeSmart   = "smart"
	ModeMention = "mention"
	ModeAll     = "all"
)

// ValidModes is the set of valid response mode values.
var ValidModes = map[string]bool{
	ModeSmart:   true,
	ModeMention: true,
	ModeAll:     true,
	ModeNone:    true,
}

type Config struct {
	Bot      BotConfig
	LLM      LLMConfig
	Memory   MemoryConfig
	Agent    TurnConfig `toml:"agent"`
	Response ResponseConfig
	Tools    ToolsConfig
	Web      WebConfig
	Agents   []AgentConfig `toml:"agents"`
}

type WebConfig struct {
	Addr         string   `toml:"addr"`          // default "127.0.0.1:8080"
	AllowedHosts []string `toml:"allowed_hosts"` // names the web UI may be opened under besides localhost, IP addresses and the name in addr
}

type BotConfig struct {
	Token    string `toml:"token" json:"-"`
	SoulFile string `toml:"soul_file"`
}

type LLMConfig struct {
	Provider              string `toml:"provider"` // "explabs" (default) | "openrouter"; for agents without their own, vision and embeddings
	ExplabsKey            string `toml:"explabs_key" json:"-"`
	OpenRouterKey         string `toml:"openrouter_key" json:"-"`
	GLMKey                string `toml:"glm_key" json:"-"`
	GLMBaseURL            string `toml:"glm_base_url" json:"-"`
	FireworksKey          string `toml:"fireworks_key" json:"-"`
	FireworksBaseURL      string `toml:"fireworks_base_url" json:"-"`
	Model                 string `toml:"model"`
	VisionModel           string `toml:"vision_model"`
	VisionBaseURL         string `toml:"vision_base_url" json:"-"`
	EmbeddingModel        string `toml:"embedding_model"`
	RequestTimeoutSeconds int    `toml:"request_timeout_seconds"`
	BaseURL               string `toml:"base_url" json:"-"`
	EmbeddingBaseURL      string `toml:"embedding_base_url" json:"-"`
	EmbeddingKey          string `toml:"embedding_key" json:"-"`
	MediaDescriptions     *bool  `toml:"media_descriptions"` // nil = enabled when vision_model set
	MaxTokens             int    `toml:"max_tokens"`         // includes reasoning tokens
	ReasoningEffort       string `toml:"reasoning_effort"`   // "" = model default
}

type MemoryConfig struct {
	DBPath string `toml:"db_path"`
}

type TurnConfig struct {
	HistoryLimit             int     `toml:"history_limit"`
	IdleTimeoutMinutes       int     `toml:"idle_timeout_minutes"`
	MaxToolIterations        int     `toml:"max_tool_iterations"`
	HistoryBackfillLimit     int     `toml:"history_backfill_limit"`
	MemoryExtractionInterval int     `toml:"memory_extraction_interval"` // -1 to disable
	CoalesceDisabled         bool    `toml:"coalesce_disabled"`
	CoalesceDebounceMs       int     `toml:"coalesce_debounce_ms"`
	CoalesceMaxWaitMs        int     `toml:"coalesce_max_wait_ms"`
	MemoryRecallLimit        int     `toml:"memory_recall_limit"`
	MemoryDedupThreshold     float64 `toml:"memory_dedup_threshold"`
	MemoryRecallThreshold    float64 `toml:"memory_recall_threshold"`
	SendRateLimit            int     `toml:"send_rate_limit"`
	SendRateWindowSeconds    int     `toml:"send_rate_window_seconds"`
	MaxReplyParts            int     `toml:"max_reply_parts"`
}

type ResponseConfig struct {
	DefaultMode string `toml:"default_mode"`
}

type ToolsConfig struct {
	WebTimeoutSeconds int          `toml:"web_timeout_seconds"`
	Search            SearchConfig `toml:"search"`
	Image             ImageConfig  `toml:"image"`
}

type ImageConfig struct {
	APIKey              string `toml:"api_key" json:"-"`
	Model               string `toml:"model"`
	EditModel           string `toml:"edit_model"`
	Resolution          string `toml:"resolution"`
	EnableSafetyChecker *bool  `toml:"enable_safety_checker"`
	TimeoutSeconds      int    `toml:"timeout_seconds"`
}

type SearchConfig struct {
	Provider string `toml:"provider"` // "brave" | "glm" (default)
	APIKey   string `toml:"api_key" json:"-"`
	Timeout  int    `toml:"timeout_seconds"` // default 30
}

type AgentConfig struct {
	ID           string           `toml:"id" json:"id"`
	ServerID     string           `toml:"server_id" json:"server_id"`
	Token        string           `toml:"token,omitempty" json:"-"`
	SoulFile     string           `toml:"soul_file,omitempty" json:"soul_file,omitempty"`
	DBPath       string           `toml:"db_path,omitempty" json:"db_path,omitempty"`
	ResponseMode string           `toml:"response_mode,omitempty" json:"response_mode,omitempty"`
	Language     string           `toml:"language,omitempty" json:"language,omitempty"`
	Provider     string           `toml:"provider,omitempty" json:"provider,omitempty"` // "explabs" | "openrouter" | "glm" | "fireworks" | "" (inherit global)
	Model        string           `toml:"model,omitempty" json:"model,omitempty"`       // model name override; "" = use global
	IgnoreUsers  []string         `toml:"ignore_users,omitempty" json:"ignore_users,omitempty"`
	Channels     []ChannelConfig  `toml:"channels,omitempty" json:"channels,omitempty"`
	Image        AgentImageConfig `toml:"image,omitempty" json:"image,omitempty"`
}

// AgentImageConfig holds per-agent image generation overrides.
// Non-zero fields override the global [tools.image] settings.
type AgentImageConfig struct {
	APIKey              string `toml:"api_key,omitempty" json:"-"`
	Model               string `toml:"model,omitempty" json:"model,omitempty"`
	EditModel           string `toml:"edit_model,omitempty" json:"edit_model,omitempty"`
	Resolution          string `toml:"resolution,omitempty" json:"resolution,omitempty"`
	EnableSafetyChecker *bool  `toml:"enable_safety_checker" json:"enable_safety_checker,omitempty"`
}

// ResolveDBPath returns the DB path for this agent.
// If db_path is set, it expands and returns it.
// Otherwise derives: ResolveDataDir(defaultDBPath)/agents/<server_id>/memory.db
func (a *AgentConfig) ResolveDBPath(defaultDBPath string) string {
	if a.DBPath != "" {
		return ExpandPath(a.DBPath)
	}
	return filepath.Join(ResolveDataDir(defaultDBPath), "agents", a.ServerID, "memory.db")
}

type ChannelConfig struct {
	ID           string `toml:"id" json:"id"`
	ResponseMode string `toml:"response_mode,omitempty" json:"response_mode,omitempty"`
}

// ResolveDataDir returns the directory that should contain all DB files.
// If dbPath is set, it returns the directory of that file.
// Otherwise it returns ~/.local/share/vespra.
func ResolveDataDir(dbPath string) string {
	if dbPath != "" {
		return filepath.Dir(ExpandPath(dbPath))
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "vespra")
}

// ExpandPath expands environment variables and ~ in a file path.
func ExpandPath(path string) string {
	path = os.ExpandEnv(path)
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, path[2:])
	}
	return path
}

func Load(path string) (*Config, error) {
	var cfg Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	// Env var overrides applied after TOML decode; priority: env var > config file.
	if v := os.Getenv("VESPRA_DB_PATH"); v != "" {
		cfg.Memory.DBPath = v
		slog.Info("db path overridden by env var", "VESPRA_DB_PATH", v)
	}
	if v := os.Getenv("VESPRA_WEB_ADDR"); v != "" {
		cfg.Web.Addr = v
		slog.Info("web address overridden by env var", "VESPRA_WEB_ADDR", v)
	}
	if v := os.Getenv("EXPLABS_API_KEY"); v != "" {
		cfg.LLM.ExplabsKey = v
		slog.Info("explabs api key overridden by env var", "EXPLABS_API_KEY", "***")
	}
	if v := os.Getenv("OPENROUTER_API_KEY"); v != "" {
		cfg.LLM.OpenRouterKey = v
		slog.Info("openrouter api key overridden by env var", "OPENROUTER_API_KEY", "***")
	}
	if v := os.Getenv("EMBEDDING_API_KEY"); v != "" {
		cfg.LLM.EmbeddingKey = v
		slog.Info("embedding api key overridden by env var", "EMBEDDING_API_KEY", "***")
	}
	if v := os.Getenv("FAL_API_KEY"); v != "" {
		cfg.Tools.Image.APIKey = v
		slog.Info("fal api key overridden by env var", "FAL_API_KEY", "***")
	}
	if v := os.Getenv("BRAVE_API_KEY"); v != "" {
		cfg.Tools.Search.APIKey = v
		slog.Info("brave api key overridden by env var", "BRAVE_API_KEY", "***")
		if cfg.Tools.Search.Provider == "" || cfg.Tools.Search.Provider == "glm" {
			cfg.Tools.Search.Provider = "brave"
		}
	}

	if cfg.Memory.DBPath == "" {
		cfg.Memory.DBPath = filepath.Join(ResolveDataDir(""), "vespra.db")
	}
	if cfg.Web.Addr == "" {
		cfg.Web.Addr = "127.0.0.1:8080"
	}
	if cfg.LLM.GLMBaseURL == "" {
		cfg.LLM.GLMBaseURL = "https://open.bigmodel.cn/api/paas/v4"
	}
	if cfg.LLM.FireworksBaseURL == "" {
		cfg.LLM.FireworksBaseURL = "https://api.fireworks.ai/inference/v1"
	}
	if cfg.LLM.RequestTimeoutSeconds == 0 {
		cfg.LLM.RequestTimeoutSeconds = 60
	}
	if cfg.Agent.HistoryLimit <= 0 {
		cfg.Agent.HistoryLimit = 20
	}
	if cfg.Agent.IdleTimeoutMinutes <= 0 {
		cfg.Agent.IdleTimeoutMinutes = 10
	}
	if cfg.Agent.MaxToolIterations <= 0 {
		cfg.Agent.MaxToolIterations = 15
	}
	if cfg.Agent.HistoryBackfillLimit <= 0 {
		cfg.Agent.HistoryBackfillLimit = 50
	}
	if cfg.Agent.MemoryExtractionInterval == 0 {
		cfg.Agent.MemoryExtractionInterval = 5
	}
	if cfg.Agent.CoalesceDebounceMs == 0 {
		cfg.Agent.CoalesceDebounceMs = 1500
	}
	if cfg.Agent.CoalesceMaxWaitMs == 0 {
		cfg.Agent.CoalesceMaxWaitMs = 5000
	}
	if cfg.Agent.MemoryRecallLimit <= 0 {
		cfg.Agent.MemoryRecallLimit = 15
	}
	if cfg.Agent.MemoryDedupThreshold <= 0 {
		cfg.Agent.MemoryDedupThreshold = 0.85
	}
	if cfg.Agent.MemoryRecallThreshold <= 0 {
		cfg.Agent.MemoryRecallThreshold = 0.35
	}
	if cfg.Agent.SendRateLimit <= 0 {
		cfg.Agent.SendRateLimit = 4
	}
	if cfg.Agent.SendRateWindowSeconds <= 0 {
		cfg.Agent.SendRateWindowSeconds = 60
	}
	if cfg.Agent.MaxReplyParts <= 0 {
		cfg.Agent.MaxReplyParts = 2
	}
	if cfg.LLM.MaxTokens <= 0 {
		cfg.LLM.MaxTokens = 8192
	}
	if cfg.Tools.WebTimeoutSeconds <= 0 {
		cfg.Tools.WebTimeoutSeconds = 120
	}
	if cfg.Tools.Search.Provider == "" {
		cfg.Tools.Search.Provider = "glm"
	}
	if cfg.Tools.Image.Model == "" {
		cfg.Tools.Image.Model = "fal-ai/flux/schnell"
	}
	if cfg.Tools.Image.EditModel == "" {
		cfg.Tools.Image.EditModel = "fal-ai/nano-banana-2/edit"
	}
	if cfg.Tools.Image.Resolution == "" {
		cfg.Tools.Image.Resolution = "1K"
	}
	if cfg.Tools.Image.TimeoutSeconds <= 0 {
		cfg.Tools.Image.TimeoutSeconds = 120
	}
	if cfg.Response.DefaultMode == "" {
		cfg.Response.DefaultMode = ModeSmart
	}

	if cfg.Bot.Token == "" {
		return nil, fmt.Errorf("bot.token is required")
	}
	switch cfg.LLM.Provider {
	case "", "explabs":
		if cfg.LLM.ExplabsKey == "" && cfg.LLM.GLMKey == "" && cfg.LLM.FireworksKey == "" {
			return nil, fmt.Errorf("llm.explabs_key (or EXPLABS_API_KEY), llm.glm_key, llm.fireworks_key, or llm.provider = \"openrouter\" with llm.openrouter_key is required")
		}
	case "openrouter":
		if cfg.LLM.OpenRouterKey == "" {
			return nil, fmt.Errorf("llm.provider is openrouter but llm.openrouter_key (or OPENROUTER_API_KEY) is not configured")
		}
	default:
		return nil, fmt.Errorf("llm.provider %q is invalid (must be explabs or openrouter)", cfg.LLM.Provider)
	}

	if !ValidModes[cfg.Response.DefaultMode] {
		return nil, fmt.Errorf("response.default_mode %q is invalid (must be smart, mention, all, or none)", cfg.Response.DefaultMode)
	}
	switch cfg.LLM.ReasoningEffort {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
	default:
		return nil, fmt.Errorf("llm.reasoning_effort %q is invalid (must be none, minimal, low, medium, high, or xhigh)", cfg.LLM.ReasoningEffort)
	}
	// Agents saved while OpenRouter was the only gateway, on a bot that no longer has its key.
	for i := range cfg.Agents {
		if cfg.Agents[i].Provider == "openrouter" && cfg.LLM.OpenRouterKey == "" {
			cfg.Agents[i].Provider = "explabs"
		}
	}
	validProviders := map[string]bool{"explabs": true, "openrouter": true, "glm": true, "fireworks": true}
	for _, agent := range cfg.Agents {
		if agent.ServerID == "" {
			return nil, fmt.Errorf("agent %q: server_id is required", agent.ID)
		}
		if agent.ResponseMode != "" && !ValidModes[agent.ResponseMode] {
			return nil, fmt.Errorf("agent %s response_mode %q is invalid (must be smart, mention, all, or none)", agent.ID, agent.ResponseMode)
		}
		if agent.Provider != "" && !validProviders[agent.Provider] {
			return nil, fmt.Errorf("agent %s provider %q is invalid (must be explabs, openrouter, glm, or fireworks)", agent.ID, agent.Provider)
		}
		if agent.Provider == "glm" && cfg.LLM.GLMKey == "" {
			return nil, fmt.Errorf("agent %s uses provider %q but llm.glm_key is not configured", agent.ID, agent.Provider)
		}
		if agent.Provider == "fireworks" && cfg.LLM.FireworksKey == "" {
			return nil, fmt.Errorf("agent %s uses provider %q but llm.fireworks_key is not configured", agent.ID, agent.Provider)
		}
		for _, ch := range agent.Channels {
			if ch.ResponseMode != "" && !ValidModes[ch.ResponseMode] {
				return nil, fmt.Errorf("agent %s channel %s response_mode %q is invalid (must be smart, mention, all, or none)", agent.ID, ch.ID, ch.ResponseMode)
			}
		}
	}

	if !cfg.Agent.CoalesceDisabled {
		if cfg.Agent.CoalesceDebounceMs < 0 {
			return nil, fmt.Errorf("agent.coalesce_debounce_ms (%d) must not be negative", cfg.Agent.CoalesceDebounceMs)
		}
		if cfg.Agent.CoalesceMaxWaitMs < 0 {
			return nil, fmt.Errorf("agent.coalesce_max_wait_ms (%d) must not be negative", cfg.Agent.CoalesceMaxWaitMs)
		}
		if cfg.Agent.CoalesceDebounceMs > cfg.Agent.CoalesceMaxWaitMs {
			return nil, fmt.Errorf("agent.coalesce_debounce_ms (%d) must not exceed coalesce_max_wait_ms (%d)",
				cfg.Agent.CoalesceDebounceMs, cfg.Agent.CoalesceMaxWaitMs)
		}
	}

	return &cfg, nil
}

// Resolve returns the config file path from VESPRA_CONFIG env var,
// falling back to ~/.config/vespra/config.toml.
// The --config CLI flag is handled separately in main.go.
func Resolve() string {
	path := os.Getenv("VESPRA_CONFIG")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "vespra", "config.toml")
	}
	path = os.ExpandEnv(path)
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

type Store struct {
	mu   sync.RWMutex
	cfg  *Config
	path string
}

// NewStoreFromConfig creates a Store from a pre-built Config (for testing).
func NewStoreFromConfig(cfg *Config) *Store {
	return &Store{cfg: cfg}
}

func NewStore(path string) (*Store, error) {
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}
	return &Store{cfg: cfg, path: path}, nil
}

func (s *Store) Get() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Reload reads the config file again. When nothing in it changed, it keeps and
// returns the current Config, so the router does not reload every server.
func (s *Store) Reload() (*Config, error) {
	cfg, err := Load(s.path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reflect.DeepEqual(cfg, s.cfg) {
		s.cfg = cfg
	}
	return s.cfg, nil
}

// AgentByServerID returns the agent configured for a server, or nil if there is none.
func (cfg *Config) AgentByServerID(serverID string) *AgentConfig {
	for i := range cfg.Agents {
		if cfg.Agents[i].ServerID == serverID {
			return &cfg.Agents[i]
		}
	}
	return nil
}

// ResolveResponseMode returns the effective response mode for a server/channel pair.
// parentID is the parent channel of a thread or forum post, empty otherwise.
// Priority: channel-level > parent channel-level > agent-level > global default.
func (cfg *Config) ResolveResponseMode(serverID, channelID, parentID string) string {
	if agent := cfg.AgentByServerID(serverID); agent != nil {
		for _, id := range []string{channelID, parentID} {
			if id == "" {
				continue
			}
			for _, ch := range agent.Channels {
				if ch.ID == id && ch.ResponseMode != "" {
					return ch.ResponseMode
				}
			}
		}
		if agent.ResponseMode != "" {
			return agent.ResponseMode
		}
	}
	return cfg.Response.DefaultMode
}

// ResolveLanguage returns the configured language for a server.
// Priority: agent-level > "" (no language override).
func (cfg *Config) ResolveLanguage(serverID, channelID string) string {
	if agent := cfg.AgentByServerID(serverID); agent != nil {
		return agent.Language
	}
	return ""
}
