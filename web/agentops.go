package web

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tomasmach/vespra/config"
)

// UpsertAgent creates a new agent config entry for the given server.
// Returns an error if an agent with the same ID or server_id already exists.
// If input.ResponseMode is empty, it defaults to "none" (explicit channel allowlisting).
func (s *Server) UpsertAgent(input config.AgentConfig) error {
	if input.ID == "" {
		return fmt.Errorf("id is required")
	}
	if !validAgentID(input.ID) {
		return fmt.Errorf("invalid agent id: must not contain slashes or null bytes")
	}
	if input.ServerID == "" {
		return fmt.Errorf("server_id is required")
	}
	if input.ResponseMode == "" {
		input.ResponseMode = config.ModeNone
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	cfg, err := s.cfgStore.Reload()
	if err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	if findAgentIndex(cfg.Agents, input.ID) != -1 {
		return fmt.Errorf("agent id already exists")
	}
	if findAgentByServerID(cfg.Agents, input.ServerID) != -1 {
		return fmt.Errorf("server_id already configured")
	}

	newAgents := append(slices.Clone(cfg.Agents), input)
	return s.writeAgents(newAgents)
}

// updateServerAgent applies mutate to the agent matching serverID and saves the config.
// If the server has no agent, it adds one with response mode "none", or fails when create is false.
func (s *Server) updateServerAgent(serverID string, create bool, mutate func(*config.AgentConfig)) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	cfg, err := s.cfgStore.Reload()
	if err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	agents := slices.Clone(cfg.Agents)
	idx := findAgentByServerID(agents, serverID)
	isNew := idx == -1
	if isNew {
		if !create {
			return fmt.Errorf("no agent configured for this server")
		}
		idx = len(agents)
		agents = append(agents, config.AgentConfig{
			ID:           serverID,
			ServerID:     serverID,
			ResponseMode: config.ModeNone,
			Provider:     defaultProvider(cfg.LLM),
		})
	}
	mutate(&agents[idx])
	if err := s.writeAgents(agents); err != nil {
		return err
	}
	if !isNew {
		s.router.UnloadAgent(serverID)
	}
	return nil
}

// defaultProvider returns the provider a new agent needs when no gateway is
// configured, or "" to use the gateway.
func defaultProvider(llm config.LLMConfig) string {
	switch {
	case llm.ExplabsKey != "" || llm.BaseURL != "" || llm.Provider == "openrouter":
		return ""
	case llm.FireworksKey != "" && (llm.GLMKey == "" || strings.Contains(llm.Model, "fireworks")):
		return "fireworks"
	default:
		return "glm"
	}
}

// UpdateAgentMode updates the response_mode for the agent matching serverID.
// Creates a new agent entry if none exists for the server (auto-upsert).
func (s *Server) UpdateAgentMode(serverID, mode string) error {
	return s.updateServerAgent(serverID, true, func(a *config.AgentConfig) { a.ResponseMode = mode })
}

// UpdateAgentChannel adds or removes a per-channel response mode override.
// If mode is empty, the channel override is removed. Otherwise it is set.
// Creates a new agent entry if none exists for the server (auto-upsert).
func (s *Server) UpdateAgentChannel(serverID, channelID, mode string) error {
	sameChannel := func(c config.ChannelConfig) bool { return c.ID == channelID }
	return s.updateServerAgent(serverID, mode != "", func(a *config.AgentConfig) {
		a.Channels = slices.Clone(a.Channels)
		if mode == "" {
			a.Channels = slices.DeleteFunc(a.Channels, sameChannel)
		} else if i := slices.IndexFunc(a.Channels, sameChannel); i != -1 {
			a.Channels[i].ResponseMode = mode
		} else {
			a.Channels = append(a.Channels, config.ChannelConfig{ID: channelID, ResponseMode: mode})
		}
	})
}

// UpdateAgentLanguage updates the language for the agent matching serverID.
// Creates a new agent entry if none exists for the server (auto-upsert).
func (s *Server) UpdateAgentLanguage(serverID, language string) error {
	return s.updateServerAgent(serverID, true, func(a *config.AgentConfig) { a.Language = language })
}

// findAgentByServerID returns the index of the agent with the given server_id, or -1 if not found.
func findAgentByServerID(agents []config.AgentConfig, serverID string) int {
	return slices.IndexFunc(agents, func(a config.AgentConfig) bool { return a.ServerID == serverID })
}

// CfgStore returns the config store (used by bot slash commands for read-only access).
func (s *Server) CfgStore() *config.Store {
	return s.cfgStore
}
