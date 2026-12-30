package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
)

const (
	spamWindow    = 30 * time.Second
	spamThreshold = 10
	spamCooldown  = 60 * time.Minute
)

type spamRecord struct {
	timestamps   []time.Time
	blockedUntil time.Time
}

// ChannelStatus describes the current state of an active channel agent.
type ChannelStatus struct {
	ChannelID  string    `json:"channel_id"`
	ServerID   string    `json:"server_id"`
	LastActive time.Time `json:"last_active"`
	QueueDepth int       `json:"queue_depth"`
}

// AgentResources holds the config, memory store, and Discord session for a configured agent.
type AgentResources struct {
	Config  *config.AgentConfig
	Memory  *memory.Store
	Session *discordgo.Session

	emojiMu        sync.Mutex
	emojis         []*discordgo.Emoji
	emojiMeanings  map[string]memory.EmojiMeaning
	emojiFetchedAt time.Time
}

// customSession is the Discord session opened at startup for an agent with its
// own token.
type customSession struct {
	serverID string
	token    string
	session  *discordgo.Session
}

// Router manages per-channel ChannelAgents.
type Router struct {
	mu               sync.Mutex
	agents           map[string]*ChannelAgent // keyed by channelID
	ctx              context.Context
	cfgStore         *config.Store
	appliedCfg       *config.Config // config agentsByServerID was built from
	globalDBPath     string         // memory.db_path at startup; a new one needs a restart
	llm              *llm.Client
	defaultSession   *discordgo.Session
	agentsByServerID map[string]*AgentResources
	customSessions   []customSession
	scheduleStore    *schedule.Store
	dmMemory         *memory.Store
	images           *imageCache          // shared by all channel agents
	stores           map[string]openStore // open memory stores by database path
	wg               sync.WaitGroup
	spamMap          map[string]*spamRecord // key: "serverID:userID", protected by mu
	learningServer   string                 // whose emoji are being learned, ended by cancelLearning
	cancelLearning   context.CancelFunc
}

type openStore struct {
	mem  *memory.Store
	file os.FileInfo
}

// NewRouter creates a new Router. Returns an error if the DM memory store cannot be opened,
// since a nil DM store would silently discard all direct messages.
func NewRouter(ctx context.Context, cfgStore *config.Store, llmClient *llm.Client, defaultSession *discordgo.Session, agentsByServerID map[string]*AgentResources) (*Router, error) {
	cfg := cfgStore.Get()
	r := &Router{
		agents:           make(map[string]*ChannelAgent),
		ctx:              ctx,
		cfgStore:         cfgStore,
		appliedCfg:       cfg,
		globalDBPath:     cfg.Memory.DBPath,
		llm:              llmClient,
		defaultSession:   defaultSession,
		agentsByServerID: agentsByServerID,
		images:           &imageCache{},
		stores:           make(map[string]openStore),
		spamMap:          make(map[string]*spamRecord),
	}
	for serverID, res := range agentsByServerID {
		if res.Config != nil && res.Config.Token != "" && res.Session != nil {
			r.customSessions = append(r.customSessions, customSession{serverID: serverID, token: res.Config.Token, session: res.Session})
		}
		if res.Config != nil && res.Memory != nil {
			r.keepStore(res.Config.ResolveDBPath(cfg.Memory.DBPath), res.Memory)
		}
	}
	dmMem, err := r.memoryStore(config.ExpandPath(cfg.Memory.DBPath))
	if err != nil {
		return nil, fmt.Errorf("open DM memory store: %w", err)
	}
	r.dmMemory = dmMem
	r.openRemovedServers()
	return r, nil
}

// openRemovedServers opens the databases of servers the config no longer has,
// because old conversations are deleted only from open ones.
func (r *Router) openRemovedServers() {
	paths, err := filepath.Glob(filepath.Join(config.ResolveDataDir(r.globalDBPath), "agents", "*", "memory.db"))
	if err != nil {
		slog.Warn("failed to look for memory stores of removed servers", "error", err)
		return
	}
	for _, path := range paths {
		if _, err := r.memoryStore(path); err != nil {
			slog.Warn("failed to open memory store of a removed server", "error", err, "path", path)
		}
	}
}

// memoryStore returns the store already open for the database at path, or opens
// one when there is none or the file was deleted or replaced since. The store of
// a replaced file stays open because running channel agents may still use it.
// Must be called with r.mu held.
func (r *Router) memoryStore(path string) (*memory.Store, error) {
	if open, ok := r.stores[path]; ok {
		if file, err := os.Stat(path); err == nil && os.SameFile(open.file, file) {
			return open.mem, nil
		}
	}
	mem, err := memory.New(&config.MemoryConfig{DBPath: path}, r.llm)
	if err != nil {
		return nil, err
	}
	r.keepStore(path, mem)
	return mem, nil
}

func (r *Router) keepStore(path string, mem *memory.Store) {
	file, err := os.Stat(path)
	if err != nil {
		slog.Warn("memory store will not be reused after a reload", "error", err)
		return
	}
	r.stores[path] = openStore{mem: mem, file: file}
}

// Route delivers a message to the appropriate channel agent, spawning one if needed.
// s is the session that received the message; with several bots in a server only the
// one its agent uses handles it.
func (r *Router) Route(s *discordgo.Session, msg *discordgo.MessageCreate) {
	channelID := msg.ChannelID
	serverID := msg.GuildID
	if serverID == "" {
		serverID = "DM:" + msg.Author.ID
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyConfig()

	resources, ok := r.agentsByServerID[serverID]
	if !ok {
		resources = r.loadAgent(serverID)
		if resources == nil {
			return // unconfigured server, silently ignore
		}
	}
	if resources.Session != s {
		return
	}

	if resources.Config != nil && slices.Contains(resources.Config.IgnoreUsers, msg.Author.ID) {
		return
	}

	// Count only messages directed at the bot toward the spam limit. The limit is
	// meant to stop rapid bot-pinging, not normal channel chatter in smart/all modes.
	// A channel with mode none gets no answers, so nothing counts there.
	// An active block still drops every message from the user.
	blocked, justBlocked := r.checkSpam(serverID, msg.Author.ID, r.shouldCheckSpam(msg, serverID, resources))
	if blocked {
		if justBlocked && resources.Session != nil {
			go resources.Session.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
				Content:         fmt.Sprintf("<@%s> You've been sending too many messages. I'll be back in %s.", msg.Author.ID, spamCooldown),
				AllowedMentions: safeMentions(),
			})
		}
		return
	}

	queued := queuedMessage{MessageCreate: msg, arrivedAt: time.Now()}
	if agent, ok := r.agents[channelID]; ok {
		select {
		case agent.msgCh <- queued:
			return
		default:
			// buffer full or agent gone — respawn
			slog.Warn("agent buffer full or gone, respawning", "channel_id", channelID)
			delete(r.agents, channelID)
		}
	}
	r.channelAgent(channelID, serverID, resources).msgCh <- queued // guaranteed to succeed (buffer just created, size 100)
}

// RouteReaction records a reaction to one of the bot's own messages in the
// running channel agent's history. It never spawns an agent, so a reaction
// alone costs no LLM call. s is the session that received the event; with
// several bots in a channel only the one owning the agent records it.
func (r *Router) RouteReaction(s *discordgo.Session, reaction *discordgo.MessageReactionAdd) {
	r.mu.Lock()
	r.applyConfig()
	agent, ok := r.agents[reaction.ChannelID]
	r.mu.Unlock()
	if !ok || agent.resources.Session != s {
		return
	}
	if cfg := agent.resources.Config; cfg != nil && slices.Contains(cfg.IgnoreUsers, reaction.UserID) {
		return
	}

	msg, err := s.ChannelMessage(reaction.ChannelID, reaction.MessageID)
	if err != nil {
		slog.Warn("failed to fetch reacted message", "channel_id", reaction.ChannelID, "error", err)
		return
	}
	if msg.Author == nil || msg.Author.ID != s.State.User.ID {
		return
	}
	user := reactionUser(s, reaction)
	if user == nil || user.Bot {
		return
	}

	name := user.DisplayName()
	if reaction.Member != nil && reaction.Member.Nick != "" {
		name = reaction.Member.Nick
	}
	note := reactionNote{
		userLabel: name + " (<@" + user.ID + ">)",
		emoji:     reactionEmoji(reaction.Emoji),
		snippet:   reactionSnippet(msg.Content),
	}
	select {
	case agent.reactionCh <- note:
	default:
		slog.Warn("reaction buffer full, dropping", "channel_id", reaction.ChannelID)
	}
}

// reactionUser returns who reacted. DM reactions carry no member, so the user
// is fetched instead.
func reactionUser(s *discordgo.Session, reaction *discordgo.MessageReactionAdd) *discordgo.User {
	if reaction.Member != nil && reaction.Member.User != nil {
		return reaction.Member.User
	}
	u, err := s.User(reaction.UserID)
	if err != nil {
		slog.Warn("failed to fetch reacting user", "user_id", reaction.UserID, "error", err)
		return nil
	}
	return u
}

// channelAgent returns the active agent for channelID, spawning one if needed.
// Must be called with r.mu held.
func (r *Router) channelAgent(channelID, serverID string, resources *AgentResources) *ChannelAgent {
	if a, ok := r.agents[channelID]; ok {
		return a
	}
	agentCtx, stopAgent := context.WithCancel(r.ctx)
	// shutdown lets a running turn finish; only a restart aborts it
	turnCtx, abortTurn := context.WithCancel(context.WithoutCancel(r.ctx))
	a := newChannelAgent(channelID, serverID, r.cfgStore, r.llm, r.images, resources)
	a.scheduleStore = r.scheduleStore
	a.lastActive.Store(time.Now().UnixNano())
	a.cancel = func() {
		stopAgent()
		abortTurn()
	}
	r.agents[channelID] = a
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer a.cancel()
		a.run(agentCtx, turnCtx)
		r.mu.Lock()
		if r.agents[channelID] == a {
			delete(r.agents, channelID)
		}
		r.mu.Unlock()
	}()
	return a
}

// SetScheduleStore gives channel agents the store behind the schedule tools.
func (r *Router) SetScheduleStore(store *schedule.Store) {
	r.scheduleStore = store
}

// FireTask hands a due task to its channel agent. It returns false when the
// config no longer has the task's server, so the task should be dropped. An agent
// that cannot run now keeps its tasks: a recurring one waits for its next run, a
// one-shot one is retried.
func (r *Router) FireTask(ctx context.Context, task schedule.Task) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	r.applyConfig()
	resources := r.agentsByServerID[task.ServerID]
	if resources == nil {
		resources = r.loadAgent(task.ServerID)
		if resources == nil && r.appliedCfg.AgentByServerID(task.ServerID) != nil {
			slog.Warn("postponing task, its agent cannot run now", "server_id", task.ServerID, "task_id", task.ID)
			return true
		}
		if resources == nil {
			slog.Warn("dropping task for unavailable agent", "server_id", task.ServerID, "task_id", task.ID)
			return false
		}
	}
	if s := resources.Session; s != nil && s.State.User == nil {
		slog.Warn("postponing task, its bot is not connected to Discord", "server_id", task.ServerID, "task_id", task.ID)
		return true
	}
	a := r.channelAgent(task.ChannelID, task.ServerID, resources)
	select {
	case a.taskCh <- task:
		return true
	case <-ctx.Done():
		return false
	}
}

// MemoryForServer returns the memory store for a configured server, or nil if not configured.
func (r *Router) MemoryForServer(serverID string) *memory.Store {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyConfig()
	if res, ok := r.agentsByServerID[serverID]; ok {
		return res.Memory
	}
	if res := r.loadAgent(serverID); res != nil {
		return res.Memory
	}
	return nil
}

// sessionFor returns the Discord session agent a uses, or nil when its token
// was added after startup and needs a restart. An agent whose token was replaced
// keeps the session it started with, so it does not go silent until then.
func (r *Router) sessionFor(a *config.AgentConfig) *discordgo.Session {
	if a.Token == "" {
		return r.defaultSession
	}
	for _, s := range r.customSessions {
		if s.token == a.Token {
			return s.session
		}
	}
	for _, s := range r.customSessions {
		if s.serverID == a.ServerID {
			slog.Warn("agent has a new token; restart required to use it", "agent", a.ID)
			return s.session
		}
	}
	return nil
}

// applyConfig reloads every loaded agent when the config changed since the last
// call. Must be called with r.mu held.
func (r *Router) applyConfig() {
	cfg := r.cfgStore.Get()
	if cfg == r.appliedCfg {
		return
	}
	r.appliedCfg = cfg
	for serverID := range r.agentsByServerID {
		if !strings.HasPrefix(serverID, "DM:") {
			r.loadAgent(serverID)
		}
	}
}

// loadAgent makes agentsByServerID match the current config for one server and
// returns its resources, or nil when the config has no usable agent for it. An
// agent that is already loaded keeps its Discord session when its new token needs
// a restart.
// DM server IDs (prefixed with "DM:") use the global default config and the default
// memory store, so DMs are always served without requiring explicit configuration.
// Must be called with r.mu held.
func (r *Router) loadAgent(serverID string) *AgentResources {
	cfg := r.cfgStore.Get()

	if strings.HasPrefix(serverID, "DM:") {
		res := &AgentResources{Config: &config.AgentConfig{}, Memory: r.dmMemory, Session: r.defaultSession}
		r.agentsByServerID[serverID] = res
		slog.Info("created DM agent resources", "server_id", serverID)
		return res
	}

	old := r.agentsByServerID[serverID]
	delete(r.agentsByServerID, serverID)
	defer func() {
		if old != nil && !old.sameForChannels(r.agentsByServerID[serverID]) {
			r.detachChannels(serverID)
		}
	}()
	a := cfg.AgentByServerID(serverID)
	if a == nil {
		return nil
	}
	session := r.sessionFor(a)
	switch {
	case old != nil && old.Config.Token == a.Token:
		session = old.Session
	case session != nil || a.Token == "":
	case old != nil:
		slog.Warn("agent has a new token; restart required to use it", "agent", a.ID, "server_id", serverID)
		session = old.Session
	default:
		slog.Warn("agent has custom token and was added after startup; restart required", "agent", a.ID, "server_id", serverID)
		return nil
	}
	mem, err := r.memoryStore(a.ResolveDBPath(r.globalDBPath))
	if err != nil {
		slog.Error("failed to open memory store for agent", "agent", a.ID, "server_id", serverID, "error", err)
		return nil
	}
	res := &AgentResources{Config: a, Memory: mem, Session: session}
	r.agentsByServerID[serverID] = res
	slog.Info("loaded agent from config", "agent", a.ID, "server_id", serverID)
	return res
}

// sameForChannels reports whether channel agents running on res can go on after
// the agent was reloaded as other. The rest of the config they read live.
func (res *AgentResources) sameForChannels(other *AgentResources) bool {
	return other != nil && res.Session == other.Session && res.Memory == other.Memory &&
		slices.Equal(res.Config.IgnoreUsers, other.Config.IgnoreUsers)
}

// detachChannels makes the next message in each channel of a server start a new
// channel agent. The running ones get no more messages, finish what they have
// and exit when idle. Must be called with r.mu held.
func (r *Router) detachChannels(serverID string) {
	r.stopLearning(serverID)
	for channelID, a := range r.agents {
		if a.serverID == serverID {
			delete(r.agents, channelID)
		}
	}
}

// UnloadAgent applies the current config to a server's agent and drops the
// agent when the config no longer has it.
func (r *Router) UnloadAgent(serverID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadAgent(serverID)
}

// RestartAgent stops all active channel agents of the given server, so its
// channels start fresh with the current config on the next incoming message.
func (r *Router) RestartAgent(serverID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLearning(serverID)
	for channelID, a := range r.agents {
		if a.serverID == serverID {
			a.cancel()
			delete(r.agents, channelID)
		}
	}
	r.loadAgent(serverID)
}

// Status returns a snapshot of all active channel agents.
func (r *Router) Status() []ChannelStatus {
	r.mu.Lock()
	defer r.mu.Unlock()

	statuses := make([]ChannelStatus, 0, len(r.agents))
	for _, a := range r.agents {
		statuses = append(statuses, ChannelStatus{
			ChannelID:  a.channelID,
			ServerID:   a.serverID,
			LastActive: time.Unix(0, a.lastActive.Load()),
			QueueDepth: len(a.msgCh),
		})
	}
	return statuses
}

// checkSpam checks whether a user on a server is sending too many messages.
// Must be called with r.mu held.
// Returns (blocked, justBlocked): blocked=true means the message should be dropped;
// justBlocked=true means this call is what triggered the block (send a notification).
// When count is false the message is only checked against an active block.
func (r *Router) checkSpam(serverID, userID string, count bool) (blocked bool, justBlocked bool) {
	key := serverID + ":" + userID
	now := time.Now()

	rec, ok := r.spamMap[key]
	if !ok {
		rec = &spamRecord{}
		r.spamMap[key] = rec
	}

	if now.Before(rec.blockedUntil) {
		return true, false
	}
	if !count {
		return false, false
	}

	cutoff := now.Add(-spamWindow)
	i := 0
	for i < len(rec.timestamps) && rec.timestamps[i].Before(cutoff) {
		i++
	}
	rec.timestamps = append(rec.timestamps[i:], now)

	if len(rec.timestamps) >= spamThreshold {
		rec.blockedUntil = now.Add(spamCooldown)
		rec.timestamps = rec.timestamps[:0]
		slog.Warn("spam block applied", "server_id", serverID, "user_id", userID)
		return true, true
	}

	return false, false
}

func (r *Router) shouldCheckSpam(msg *discordgo.MessageCreate, serverID string, resources *AgentResources) bool {
	var parentID string
	if resources.Session != nil && resources.Session.State != nil {
		if ch, err := resources.Session.State.Channel(msg.ChannelID); err == nil && ch.IsThread() {
			parentID = ch.ParentID
		}
	}
	if r.cfgStore.Get().ResolveResponseMode(serverID, msg.ChannelID, parentID) == config.ModeNone {
		return false
	}
	if msg.GuildID == "" {
		return true
	}
	if resources.Session == nil || resources.Session.State == nil || resources.Session.State.User == nil {
		return false
	}
	bot := resources.Session.State.User
	return isAddressedToBot(msg, bot.ID, bot.Username)
}

// WaitForDrain waits for all active agents to finish, up to 30 seconds.
func (r *Router) WaitForDrain() {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		slog.Warn("drain timeout: some agents did not finish within 30s")
	}
}
