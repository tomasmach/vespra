package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
)

func newTestRouter(t *testing.T) *Router {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		Response: config.ResponseConfig{DefaultMode: "all"},
		Agent: config.TurnConfig{
			HistoryLimit:       20,
			IdleTimeoutMinutes: 10,
			MaxToolIterations:  10,
		},
		Memory: config.MemoryConfig{DBPath: filepath.Join(dir, "test.db")},
	}
	cfgStore := config.NewStoreFromConfig(cfg)
	llmClient := llm.New(cfgStore)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	r, err := NewRouter(ctx, cfgStore, llmClient, nil, make(map[string]*AgentResources))
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return r
}

func fakeMsg(guildID, channelID, userID string) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{
		Message: &discordgo.Message{
			ID:        "msg-" + userID,
			ChannelID: channelID,
			GuildID:   guildID,
			Content:   "hello",
			Author:    &discordgo.User{ID: userID, Bot: false},
		},
	}
}

func fakeMsgWithContent(guildID, channelID, userID, content string) *discordgo.MessageCreate {
	msg := fakeMsg(guildID, channelID, userID)
	msg.Content = content
	return msg
}

func newTestDiscordSession(botID, botName string) *discordgo.Session {
	state := discordgo.NewState()
	state.User = &discordgo.User{ID: botID, Username: botName}
	return &discordgo.Session{
		State: state,
	}
}

func TestRouteIgnoresUnknownServer(t *testing.T) {
	r := newTestRouter(t)
	// guild1 is not in agentsByServerID and not in config.Agents,
	// so Route should silently return without panicking or creating an agent.
	r.Route(nil, fakeMsg("guild1", "chan1", "user1"))

	if len(r.Status()) != 0 {
		t.Error("expected no agent for unconfigured server, but found one in Status()")
	}
}

func TestUnloadAgentEvictsFromCache(t *testing.T) {
	r := newTestRouter(t)
	registerFakeAgent(t, r, "srv1", nil)

	r.UnloadAgent("srv1")

	r.mu.Lock()
	_, exists := r.agentsByServerID["srv1"]
	r.mu.Unlock()

	if exists {
		t.Error("UnloadAgent() should remove server from agentsByServerID")
	}
}

func TestReloadReusesStoreUntilItsFileIsReplaced(t *testing.T) {
	r := newTestRouter(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.db"), filepath.Join(dir, "second.db")
	reload := func(path string) *memory.Store {
		t.Helper()
		cfg := *r.cfgStore.Get()
		cfg.Agents = []config.AgentConfig{{ID: "agent1", ServerID: "srv1", DBPath: path}}
		r.cfgStore = config.NewStoreFromConfig(&cfg)
		r.UnloadAgent("srv1")
		mem := r.MemoryForServer("srv1")
		if mem == nil {
			t.Fatal("agent has no memory store")
		}
		return mem
	}

	mem := reload(first)
	if reload(first) != mem {
		t.Error("reload opened a second store on the same database")
	}
	if reload(second) == mem {
		t.Error("changed db_path kept the old store")
	}
	if reload(r.cfgStore.Get().Memory.DBPath) != r.dmMemory {
		t.Error("agent on the default path does not share the DM store")
	}
	for _, name := range []string{first, first + "-wal", first + "-shm"} {
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if reload(first) == mem {
		t.Error("reload kept writing to a deleted database file")
	}
	if _, err := os.Stat(first); err != nil {
		t.Errorf("reload did not create the database again: %v", err)
	}
}

func registerFakeAgent(t *testing.T, r *Router, serverID string, ignoreUsers []string) {
	t.Helper()
	r.mu.Lock()
	r.agentsByServerID[serverID] = &AgentResources{
		Config:  &config.AgentConfig{IgnoreUsers: ignoreUsers},
		Memory:  nil,
		Session: nil,
	}
	r.mu.Unlock()
}

func TestRouteHandlesMessageOnceWithTwoBotsInServer(t *testing.T) {
	r := newTestRouter(t)
	custom, other := newTestDiscordSession("custom", "Custom"), newTestDiscordSession("default", "Vespra")
	msgCh := make(chan queuedMessage, 100)
	r.mu.Lock()
	r.agentsByServerID["srv1"] = &AgentResources{Config: &config.AgentConfig{}, Session: custom}
	r.agents["chan1"] = &ChannelAgent{channelID: "chan1", serverID: "srv1", msgCh: msgCh}
	r.mu.Unlock()

	r.Route(other, fakeMsg("srv1", "chan1", "user1"))
	r.Route(custom, fakeMsg("srv1", "chan1", "user1"))

	if len(msgCh) != 1 {
		t.Errorf("message queued %d times, want once", len(msgCh))
	}
}

func TestSpamBlockAfterThreshold(t *testing.T) {
	r := newTestRouter(t)

	// Call checkSpam spamThreshold-1 times — should not be blocked yet.
	r.mu.Lock()
	for i := 0; i < spamThreshold-1; i++ {
		blocked, _ := r.checkSpam("srv1", "user1", true)
		if blocked {
			r.mu.Unlock()
			t.Fatalf("user blocked early at call %d", i+1)
		}
	}

	// The threshold-th call triggers the block.
	blocked, justBlocked := r.checkSpam("srv1", "user1", true)
	r.mu.Unlock()

	if !blocked {
		t.Error("user should be blocked after reaching threshold")
	}
	if !justBlocked {
		t.Error("justBlocked should be true on the triggering call")
	}

	// Subsequent call should return blocked but not justBlocked.
	r.mu.Lock()
	blocked2, justBlocked2 := r.checkSpam("srv1", "user1", true)
	r.mu.Unlock()

	if !blocked2 {
		t.Error("user should remain blocked")
	}
	if justBlocked2 {
		t.Error("justBlocked should be false for subsequent blocked calls")
	}
}

func TestSpamBlockExpires(t *testing.T) {
	r := newTestRouter(t)

	// Manually set an expired block.
	r.mu.Lock()
	r.spamMap["srv1:user1"] = &spamRecord{
		blockedUntil: time.Now().Add(-1 * time.Second),
	}
	blocked, _ := r.checkSpam("srv1", "user1", true)
	r.mu.Unlock()

	if blocked {
		t.Error("expired block should not still block the user")
	}
}

func TestRouteDoesNotSpamBlockUnaddressedGuildMessages(t *testing.T) {
	r := newTestRouter(t)

	r.mu.Lock()
	r.agentsByServerID["srv1"] = &AgentResources{
		Config:  &config.AgentConfig{},
		Memory:  nil,
		Session: newTestDiscordSession("bot1", "Vespra"),
	}
	r.agents["chan1"] = &ChannelAgent{
		channelID: "chan1",
		serverID:  "srv1",
		msgCh:     make(chan queuedMessage, 100),
		cancel:    func() {},
	}
	r.mu.Unlock()

	for i := 0; i < spamThreshold+1; i++ {
		r.Route(r.agentsByServerID["srv1"].Session, fakeMsgWithContent("srv1", "chan1", "user1", "random channel chatter"))
	}

	r.mu.Lock()
	rec, exists := r.spamMap["srv1:user1"]
	r.mu.Unlock()

	if exists && rec.blockedUntil.After(time.Now()) {
		t.Error("unaddressed guild messages should not trigger a spam block")
	}
	if exists && len(rec.timestamps) != 0 {
		t.Errorf("unaddressed guild messages should not be counted as spam, got %d timestamps", len(rec.timestamps))
	}
}

func TestRouteDoesNotSpamBlockInSilencedChannel(t *testing.T) {
	r := newTestRouter(t)
	r.cfgStore.Get().Agents = []config.AgentConfig{{ServerID: "srv1", ResponseMode: config.ModeNone}}
	session := newTestDiscordSession("bot1", "Vespra")
	r.mu.Lock()
	r.agentsByServerID["srv1"] = &AgentResources{Config: &config.AgentConfig{}, Session: session}
	r.agents["chan1"] = &ChannelAgent{channelID: "chan1", serverID: "srv1", msgCh: make(chan queuedMessage, 100)}
	r.mu.Unlock()

	for range spamThreshold {
		r.Route(session, fakeMsgWithContent("srv1", "chan1", "user1", "<@bot1> hi"))
	}

	if rec := r.spamMap["srv1:user1"]; rec != nil && rec.blockedUntil.After(time.Now()) {
		t.Error("user was blocked for messages in a channel where the bot is silent")
	}
}

func TestRouteDropsUnaddressedMessagesDuringSpamBlock(t *testing.T) {
	r := newTestRouter(t)

	msgCh := make(chan queuedMessage, 100)
	r.mu.Lock()
	r.agentsByServerID["srv1"] = &AgentResources{
		Config:  &config.AgentConfig{},
		Memory:  nil,
		Session: newTestDiscordSession("bot1", "Vespra"),
	}
	r.agents["chan1"] = &ChannelAgent{
		channelID: "chan1",
		serverID:  "srv1",
		msgCh:     msgCh,
		cancel:    func() {},
	}
	r.spamMap["srv1:user1"] = &spamRecord{blockedUntil: time.Now().Add(spamCooldown)}
	r.mu.Unlock()

	r.Route(r.agentsByServerID["srv1"].Session, fakeMsgWithContent("srv1", "chan1", "user1", "random channel chatter"))

	if len(msgCh) != 0 {
		t.Errorf("blocked user's unaddressed message should be dropped, got %d queued", len(msgCh))
	}
}

func TestRestartAgentEvictsChannelAgents(t *testing.T) {
	r := newTestRouter(t)
	registerFakeAgent(t, r, "srv1", nil)

	// Add two fake channel agents for srv1 directly to r.agents.
	cancel1 := func() {}
	cancel2 := func() {}

	r.mu.Lock()
	r.agents["chan1"] = &ChannelAgent{channelID: "chan1", serverID: "srv1", msgCh: make(chan queuedMessage, 100), cancel: cancel1}
	r.agents["chan2"] = &ChannelAgent{channelID: "chan2", serverID: "srv1", msgCh: make(chan queuedMessage, 100), cancel: cancel2}
	r.mu.Unlock()

	r.RestartAgent("srv1")

	r.mu.Lock()
	_, exists1 := r.agents["chan1"]
	_, exists2 := r.agents["chan2"]
	_, cached := r.agentsByServerID["srv1"]
	r.mu.Unlock()

	if exists1 {
		t.Error("RestartAgent() should remove chan1 from agents map")
	}
	if exists2 {
		t.Error("RestartAgent() should remove chan2 from agents map")
	}
	if cached {
		t.Error("RestartAgent() should remove server from agentsByServerID")
	}
}

// writeAgentsConfig saves a config with the given [[agents]] section to path.
func writeAgentsConfig(t *testing.T, path, agents string) {
	t.Helper()
	base := fmt.Sprintf("[bot]\ntoken=\"default\"\n[llm]\nexplabs_key=\"k\"\n[memory]\ndb_path=%q\n", filepath.Join(filepath.Dir(path), "vespra.db"))
	if err := os.WriteFile(path, []byte(base+agents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReloadedAgentKeepsSession(t *testing.T) {
	const plain = "[[agents]]\nid=\"a\"\nserver_id=\"srv1\"\n"
	const custom = plain + "token=\"custom\"\n"
	for _, tc := range []struct {
		name    string
		loaded  string
		saved   string
		restart bool
		want    string
	}{
		{"setting changed", plain, plain + "language=\"Czech\"\n", false, "default"},
		{"restarted", custom, custom, true, "custom"},
		{"token added", plain, custom, false, "default"},
		{"token removed", custom, plain, false, "default"},
		{"agent deleted", plain, "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeAgentsConfig(t, path, tc.loaded)
			cfgStore, err := config.NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			sessions := map[string]*discordgo.Session{
				"custom":  newTestDiscordSession("custom", "Custom"),
				"default": newTestDiscordSession("default", "Vespra"),
			}
			agentCfg := &cfgStore.Get().Agents[0]
			session := sessions["default"]
			if agentCfg.Token != "" {
				session = sessions["custom"]
			}
			r, err := NewRouter(t.Context(), cfgStore, llm.New(cfgStore), sessions["default"], map[string]*AgentResources{
				"srv1": {Config: agentCfg, Session: session},
			})
			if err != nil {
				t.Fatal(err)
			}

			writeAgentsConfig(t, path, tc.saved)
			cfg, err := cfgStore.Reload()
			if err != nil {
				t.Fatal(err)
			}
			if tc.restart {
				r.RestartAgent("srv1")
			} else {
				r.UnloadAgent("srv1")
			}

			if tc.want == "" {
				if r.MemoryForServer("srv1") != nil {
					t.Error("deleted agent is still served")
				}
				return
			}
			res := r.agentsByServerID["srv1"]
			if res == nil {
				t.Fatal("agent is no longer served")
			}
			if res.Session != sessions[tc.want] {
				t.Errorf("agent uses the session of %q, want %q", res.Session.State.User.ID, tc.want)
			}
			if res.Config != &cfg.Agents[0] {
				t.Error("agent does not use the saved settings")
			}
		})
	}
}

func TestSavedConfigAppliesToRunningChannels(t *testing.T) {
	const loaded = "[[agents]]\nid=\"a\"\nserver_id=\"srv1\"\n"
	for _, tc := range []struct {
		name        string
		agents      string
		globalDB    string
		wantServed  bool
		wantRunning bool
	}{
		{"mode changed", loaded + "response_mode=\"mention\"\n", "vespra.db", true, true},
		{"global database moved", loaded, "moved/vespra.db", true, true},
		{"user ignored", loaded + "ignore_users=[\"user1\"]\n", "vespra.db", true, false},
		{"server removed", "", "vespra.db", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeAgentsConfig(t, path, loaded)
			cfgStore, err := config.NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			session := newTestDiscordSession("bot1", "Vespra")
			r, err := NewRouter(t.Context(), cfgStore, llm.New(cfgStore), session, map[string]*AgentResources{})
			if err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			running := &ChannelAgent{channelID: "chan1", serverID: "srv1", resources: r.loadAgent("srv1"), msgCh: make(chan queuedMessage, 100)}
			r.agents["chan1"] = running
			r.mu.Unlock()

			writeAgentsConfig(t, path, tc.agents)
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(string(saved), "vespra.db", tc.globalDB, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := cfgStore.Reload(); err != nil {
				t.Fatal(err)
			}
			r.Route(session, fakeMsg("srv1", "chan1", "user1"))

			if queued := len(running.msgCh) == 1; queued != tc.wantRunning {
				t.Errorf("message reached the running channel agent = %v, want %v", queued, tc.wantRunning)
			}
			if _, ok := r.agents["chan1"]; ok != tc.wantRunning {
				t.Errorf("channel agent still registered = %v, want %v", ok, tc.wantRunning)
			}
			if served := r.MemoryForServer("srv1") != nil; served != tc.wantServed {
				t.Errorf("server served = %v, want %v", served, tc.wantServed)
			}
		})
	}
}

func TestIgnoreUserDropsMessage(t *testing.T) {
	r := newTestRouter(t)
	registerFakeAgent(t, r, "srv1", []string{"ignored-user"})

	r.Route(nil, fakeMsg("srv1", "chan1", "ignored-user"))

	// No agent should have been spawned for the ignored user.
	r.mu.Lock()
	_, exists := r.agents["chan1"]
	r.mu.Unlock()
	if exists {
		t.Error("ignored user message should not spawn an agent")
	}
}

func TestCustomTokenAgentSurvivesSettingsChange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	for _, tc := range []struct {
		name   string
		change func(r *Router, cfg *config.Config)
	}{
		{"settings saved", func(r *Router, _ *config.Config) { r.UnloadAgent("srv1") }},
		{"agent restarted", func(r *Router, _ *config.Config) { r.RestartAgent("srv1") }},
		{"token replaced", func(r *Router, cfg *config.Config) {
			cfg.Agents[0].Token = "new-token"
			r.UnloadAgent("srv1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{
				Response: config.ResponseConfig{DefaultMode: config.ModeNone},
				Agent:    config.TurnConfig{HistoryLimit: 20, IdleTimeoutMinutes: 10},
				Memory:   config.MemoryConfig{DBPath: filepath.Join(dir, "test.db")},
				LLM:      config.LLMConfig{BaseURL: srv.URL, RequestTimeoutSeconds: 5},
				Agents:   []config.AgentConfig{{ID: "a1", ServerID: "srv1", Token: "own-token", DBPath: filepath.Join(dir, "a1.db")}},
			}
			own, err := discordgo.New("Bot own-token")
			if err != nil {
				t.Fatal(err)
			}
			own.State.User = &discordgo.User{ID: "bot", Username: "Vespra"}
			own.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}}
			cfgStore := config.NewStoreFromConfig(cfg)
			ctx, cancel := context.WithCancel(context.Background())
			startConfig := cfg.Agents[0]
			r, err := NewRouter(ctx, cfgStore, llm.New(cfgStore), nil, map[string]*AgentResources{"srv1": {Config: &startConfig, Session: own}})
			if err != nil {
				t.Fatal(err)
			}
			defer r.WaitForDrain()
			defer cancel()

			tc.change(r, cfg)
			r.Route(own, fakeMsg("srv1", "chan1", "user1"))

			r.mu.Lock()
			agent := r.agents["chan1"]
			r.mu.Unlock()
			if agent == nil {
				t.Fatal("the bot ignores messages")
			}
			if agent.resources.Session != own {
				t.Error("the bot answers through another Discord session")
			}
			delete(r.agentsByServerID, "srv1")
			if !r.FireTask(ctx, schedule.Task{ServerID: "srv1", ChannelID: "chan1"}) {
				t.Error("a due scheduled task is dropped")
			}
		})
	}
}

func TestFireTaskKeepsTaskWhenMemoryStoreCannotOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeAgentsConfig(t, path, "[[agents]]\nid=\"a\"\nserver_id=\"srv1\"\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "agents"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgStore, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRouter(t.Context(), cfgStore, llm.New(cfgStore), newTestDiscordSession("bot1", "Vespra"), map[string]*AgentResources{})
	if err != nil {
		t.Fatal(err)
	}
	if !r.FireTask(t.Context(), schedule.Task{ID: 1, ServerID: "srv1", ChannelID: "chan1"}) {
		t.Error("task of a configured server was dropped")
	}
	if r.FireTask(t.Context(), schedule.Task{ID: 2, ServerID: "removed", ChannelID: "chan1"}) {
		t.Error("task of a removed server was kept")
	}
}

type scheduledTaskTransport struct {
	baseURL string
}

func (t scheduledTaskTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	redirected := req.Clone(req.Context())
	urlCopy := *req.URL
	base, err := url.Parse(t.baseURL)
	if err != nil {
		return nil, err
	}
	urlCopy.Scheme, urlCopy.Host = base.Scheme, base.Host
	redirected.URL = &urlCopy
	return http.DefaultTransport.RoundTrip(redirected)
}

func fakeDiscordSession(t *testing.T, baseURL string) *discordgo.Session {
	t.Helper()
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "bot", Username: "Vespra"}
	session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: baseURL}, Timeout: 2 * time.Second}
	return session
}

func TestRunningTurnSurvivesShutdownButNotRestart(t *testing.T) {
	shutDown := func(_ *Router, shutdown context.CancelFunc) { shutdown() }
	restart := func(r *Router, _ context.CancelFunc) { r.RestartAgent("DM:user1") }
	for _, tc := range []struct {
		name   string
		stop   func(r *Router, shutdown context.CancelFunc)
		search bool
		posts  []string
	}{
		{"shutdown", shutDown, false, []string{"done"}},
		{"restart", restart, false, nil},
		{"shutdown during a web search", shutDown, true, []string{"done"}},
		{"restart during a web search", restart, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked, answer := make(chan struct{}), make(chan struct{})
			var chats atomic.Int32
			var mu sync.Mutex
			var posts []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/chat/completions"):
					isSearch := strings.HasPrefix(req.URL.Path, "/glm")
					if tc.search && chats.Add(1) == 1 {
						fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"searching","tool_calls":[{"id":"s1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"tram\"}"}}]}}]}`)
						return
					}
					if isSearch == tc.search {
						close(asked)
						<-answer
					}
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages"):
					var message discordgo.MessageSend
					if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
						t.Error(err)
					}
					mu.Lock()
					posts = append(posts, message.Content)
					mu.Unlock()
					fmt.Fprint(w, `{"id":"reply"}`)
				case strings.HasSuffix(req.URL.Path, "/messages"):
					fmt.Fprint(w, `[]`)
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()
			cfgStore := config.NewStoreFromConfig(&config.Config{
				LLM:      config.LLMConfig{BaseURL: srv.URL, Model: "test", RequestTimeoutSeconds: 5, GLMKey: "key", GLMBaseURL: srv.URL + "/glm"},
				Agent:    config.TurnConfig{HistoryLimit: 20, IdleTimeoutMinutes: 10, MaxToolIterations: 5, MaxReplyParts: 2, SendRateLimit: 20, SendRateWindowSeconds: 60, CoalesceDisabled: true},
				Response: config.ResponseConfig{DefaultMode: "all"},
				Tools:    config.ToolsConfig{WebTimeoutSeconds: 5},
				Memory:   config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")},
			})
			session, err := discordgo.New("Bot fake")
			if err != nil {
				t.Fatal(err)
			}
			session.State.User = &discordgo.User{ID: "bot", Username: "Vespra"}
			session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
			ctx, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			router, err := NewRouter(ctx, cfgStore, llm.New(cfgStore), session, map[string]*AgentResources{})
			if err != nil {
				t.Fatal(err)
			}
			router.Route(session, fakeMsg("", "channel1", "user1"))
			<-asked
			tc.stop(router, shutdown)
			time.AfterFunc(100*time.Millisecond, func() { close(answer) })
			router.WaitForDrain()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(posts, tc.posts) {
				t.Errorf("posted %q, want %q", posts, tc.posts)
			}
		})
	}
}

func TestSentReminderIsDeletedBeforeTheTurnEnds(t *testing.T) {
	r := newTestRouter(t)
	r.scheduleStore = openTestScheduleStore(t)
	task, err := r.scheduleStore.Create(context.Background(), "server", "channel", "user", "tram", time.Now().Add(time.Hour).Format("2006-01-02 15:04"), "")
	if err != nil {
		t.Fatal(err)
	}
	var chats atomic.Int32
	pendingAfterSend := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/chat/completions"):
			if chats.Add(1) == 1 {
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Tram leaves.\"}"}}]}}]}`)
				return
			}
			pending, err := r.scheduleStore.Exists(context.Background(), task.ID)
			if err != nil {
				t.Error(err)
			}
			pendingAfterSend <- pending
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":""}}]}`)
		case strings.HasSuffix(req.URL.Path, "/embeddings"):
			fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2]}]}`)
		case req.Method == http.MethodGet:
			fmt.Fprint(w, `[]`)
		default:
			fmt.Fprint(w, `{"id":"reply"}`)
		}
	}))
	defer srv.Close()
	cfg := r.cfgStore.Get()
	cfg.LLM = config.LLMConfig{BaseURL: srv.URL, Model: "test", RequestTimeoutSeconds: 5}
	cfg.Agent.MaxReplyParts = 2
	session, err := discordgo.New("Bot fake")
	if err != nil {
		t.Fatal(err)
	}
	session.State.User = &discordgo.User{ID: "bot", Username: "Vespra"}
	session.Client = &http.Client{Transport: scheduledTaskTransport{baseURL: srv.URL}, Timeout: 2 * time.Second}
	a := newChannelAgent("channel", "server", r.cfgStore, r.llm, &imageCache{}, &AgentResources{Memory: r.dmMemory, Session: session})
	a.scheduleStore = r.scheduleStore

	a.handleScheduledTask(context.Background(), task)

	select {
	case pending := <-pendingAfterSend:
		if pending {
			t.Error("a sent reminder is still stored while its turn goes on, so a kill would send it again")
		}
	default:
		t.Fatal("the model was not asked again after the reply")
	}
}

func TestScheduledTaskRunsOnChannelAgent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  string
		dm    bool
		batch bool
	}{
		{"smart", config.ModeSmart, false, false},
		{"mention batch", config.ModeMention, false, true},
		{"dm", config.ModeMention, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var chats []struct {
				Messages []llm.Message        `json:"messages"`
				Tools    []llm.ToolDefinition `json:"tools"`
			}
			var sentChannels []string
			replies := make(chan struct{}, 4)
			backfilled := false
			future := time.Now().Add(time.Hour).Format("2006-01-02 15:04")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(req.URL.Path, "/embeddings"):
					fmt.Fprint(w, `{"data":[{"embedding":[0.1,0.2]}]}`)
				case strings.HasSuffix(req.URL.Path, "/chat/completions"):
					var chat struct {
						Messages []llm.Message        `json:"messages"`
						Tools    []llm.ToolDefinition `json:"tools"`
					}
					if err := json.NewDecoder(req.Body).Decode(&chat); err != nil {
						t.Error(err)
					}
					mu.Lock()
					chats = append(chats, chat)
					call := len(chats)
					mu.Unlock()
					if call == 2 {
						args, err := json.Marshal(map[string]string{"prompt": "another reminder", "at": future})
						if err != nil {
							t.Error(err)
						}
						json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "schedule", Type: "function", Function: llm.FunctionCall{Name: "schedule_task", Arguments: string(args)}}}}}}})
					} else {
						fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Tram reminder sent."}}]}`)
					}
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/messages"):
					mu.Lock()
					backfilled = true
					mu.Unlock()
					fmt.Fprint(w, `[{"id":"older","content":"earlier conversation","author":{"id":"user1","username":"alice"}}]`)
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages"):
					mu.Lock()
					sentChannels = append(sentChannels, req.URL.Path)
					mu.Unlock()
					fmt.Fprint(w, `{"id":"reply","content":"Tram reminder sent."}`)
					replies <- struct{}{}
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer srv.Close()
			cfg := &config.Config{
				LLM:      config.LLMConfig{BaseURL: srv.URL, Model: "test", RequestTimeoutSeconds: 2},
				Agent:    config.TurnConfig{HistoryLimit: 20, HistoryBackfillLimit: 2, IdleTimeoutMinutes: 10, MaxToolIterations: 5, MaxReplyParts: 2, MemoryRecallLimit: 5, SendRateLimit: 20, SendRateWindowSeconds: 60, CoalesceDisabled: !tc.batch, CoalesceDebounceMs: 20, CoalesceMaxWaitMs: 50},
				Response: config.ResponseConfig{DefaultMode: tc.mode},
				Memory:   config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")},
				Agents:   []config.AgentConfig{{ServerID: "server1", Language: "Czech"}},
			}
			cfgStore := config.NewStoreFromConfig(cfg)
			session := fakeDiscordSession(t, srv.URL)
			ctx, cancel := context.WithCancel(context.Background())
			router, err := NewRouter(ctx, cfgStore, llm.New(cfgStore), session, map[string]*AgentResources{})
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			defer func() { cancel(); router.WaitForDrain() }()
			store, err := schedule.Open(filepath.Join(t.TempDir(), "schedule.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			router.SetScheduleStore(store)
			serverID := "server1"
			if tc.dm {
				serverID = "DM:user1"
			}
			task, err := store.Create(context.Background(), serverID, "channel1", "user1", "Remind <@user1> that their tram leaves at 16:06", future, "")
			if err != nil {
				t.Fatal(err)
			}
			task.NextRun = time.Now().Add(10 * time.Minute) // a retried one-shot keeps its original time
			if !router.FireTask(ctx, task) {
				t.Fatal("task was dropped")
			}
			select {
			case <-replies:
			case <-time.After(3 * time.Second):
				t.Fatal("scheduled turn did not reply")
			}
			message := fakeMsgWithContent("server1", "channel1", "user1", "<@bot> follow up")
			if tc.dm {
				message.GuildID = ""
			}
			if tc.batch {
				router.Route(session, fakeMsgWithContent("server1", "channel1", "first-user", "<@bot> first message"))
				message.Author.ID = "last-user"
				message.Content = "ok"
			}
			router.Route(session, message)
			select {
			case <-replies:
			case <-time.After(3 * time.Second):
				t.Fatal("follow-up turn did not reply")
			}
			cancel()
			router.WaitForDrain()
			mu.Lock()
			defer mu.Unlock()
			if !backfilled || len(chats) != 3 {
				t.Fatalf("backfill %v, chat count %d", backfilled, len(chats))
			}
			if len(sentChannels) != 2 {
				t.Fatalf("sent to %v", sentChannels)
			}
			for _, channel := range sentChannels {
				if !strings.Contains(channel, "/channels/channel1/messages") {
					t.Errorf("wrong channel %s", channel)
				}
			}
			offers := func(chat int, name string) bool {
				return slices.ContainsFunc(chats[chat].Tools, func(def llm.ToolDefinition) bool { return def.Function.Name == name })
			}
			if offers(0, "schedule_task") || offers(0, "react") || !offers(0, "list_tasks") || !offers(0, "cancel_task") {
				t.Errorf("scheduled turn tools: %+v", chats[0].Tools)
			}
			if offers(0, "search_messages") == tc.dm {
				t.Errorf("scheduled turn offers search_messages: %v, dm: %v", offers(0, "search_messages"), tc.dm)
			}
			if offers(2, "search_messages") == tc.dm {
				t.Errorf("follow-up turn offers search_messages: %v, dm: %v", offers(2, "search_messages"), tc.dm)
			}
			if !strings.Contains(chats[0].Messages[0].Content, "Current date and time:") || !strings.Contains(chats[0].Messages[0].Content, "UTC") {
				t.Error("system prompt lacks local clock")
			}
			if !tc.dm && !strings.Contains(chats[0].Messages[0].Content, "Always respond in Czech") {
				t.Error("scheduled turn lost language")
			}
			var followUpContext strings.Builder
			for _, message := range chats[1].Messages {
				followUpContext.WriteString(message.Content)
			}
			for _, want := range []string{"earlier conversation", "Scheduled task created by <@user1>", task.At, task.Prompt, "Tram reminder sent."} {
				if !strings.Contains(followUpContext.String(), want) {
					t.Errorf("follow-up missing %q", want)
				}
			}
			pending, err := store.List(context.Background(), serverID)
			if err != nil || len(pending) != 1 {
				t.Fatalf("normal turn did not create task: %+v, %v", pending, err)
			}
			wantAuthor := "user1"
			if tc.batch {
				wantAuthor = "first-user"
			}
			if pending[0].UserID != wantAuthor || pending[0].ChannelID != "channel1" {
				t.Errorf("creator/channel: %+v", pending[0])
			}
		})
	}
}

func TestFireTaskDropsRemovedAgent(t *testing.T) {
	r := newTestRouter(t)
	if r.FireTask(context.Background(), schedule.Task{ServerID: "removed", ChannelID: "channel"}) {
		t.Error("task for a server without an agent was accepted")
	}
	if len(r.Status()) != 0 {
		t.Error("spawned an agent for removed server")
	}
}

// A task runs even in a channel with mode none, because a user scheduled it
// explicitly, and it may search history and then reply although
// max_tool_iterations is lower than that needs.
func TestScheduledTaskSearchesHistoryInDisabledChannel(t *testing.T) {
	var mu sync.Mutex
	var chats int
	var searched bool
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/guilds/server/messages/search"):
			searched = true
			fmt.Fprint(w, `{"total_results":1,"messages":[[{"id":"m1","channel_id":"channel","timestamp":"2026-10-20T14:03:00Z","content":"grilovačka v sobotu","author":{"id":"1","username":"alice"}}]]}`)
		case strings.HasSuffix(req.URL.Path, "/chat/completions"):
			chats++
			switch chats {
			case 1:
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"s1","type":"function","function":{"name":"search_messages","arguments":"{\"content\":\"grilovačka\"}"}}]}}]}`)
			case 2:
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"r1","type":"function","function":{"name":"reply","arguments":"{\"content\":\"Tento týden: grilovačka v sobotu.\"}"}}]}}]}`)
			default:
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":""}}]}`)
			}
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/channels/channel/messages"):
			var body struct {
				Content string `json:"content"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			sent = append(sent, body.Content)
			fmt.Fprint(w, `{"id":"reply"}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/messages"):
			fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	cfgStore := config.NewStoreFromConfig(&config.Config{
		LLM:      config.LLMConfig{BaseURL: srv.URL, Model: "test", RequestTimeoutSeconds: 2},
		Agent:    config.TurnConfig{HistoryLimit: 20, MaxToolIterations: 1, MaxReplyParts: 2},
		Response: config.ResponseConfig{DefaultMode: config.ModeNone},
	})
	client := llm.New(cfgStore)
	mem, err := memory.New(&config.MemoryConfig{DBPath: filepath.Join(t.TempDir(), "memory.db")}, client)
	if err != nil {
		t.Fatal(err)
	}
	session := fakeDiscordSession(t, srv.URL)
	a := newChannelAgent("channel", "server", cfgStore, client, &imageCache{}, &AgentResources{Memory: mem, Session: session})
	a.scheduleStore = openTestScheduleStore(t)
	task, err := a.scheduleStore.Create(context.Background(), "server", "channel", "user", "recap this week", time.Now().Add(time.Hour).Format("2006-01-02 15:04"), "")
	if err != nil {
		t.Fatal(err)
	}
	a.handleScheduledTask(context.Background(), task)
	mu.Lock()
	defer mu.Unlock()
	if !searched || len(sent) != 1 || sent[0] != "Tento týden: grilovačka v sobotu." {
		t.Errorf("searched %v, sent %q", searched, sent)
	}
	if exists, err := a.scheduleStore.Exists(context.Background(), task.ID); err != nil || exists {
		t.Errorf("finished one-shot task kept: %v, %v", exists, err)
	}
}

func TestScheduledTaskCancelledInQueueDoesNotRun(t *testing.T) {
	r := newTestRouter(t)
	// nil resources: running the turn would panic, so returning early is the proof.
	a := newChannelAgent("channel", "server", r.cfgStore, r.llm, &imageCache{}, nil)
	a.scheduleStore = openTestScheduleStore(t)
	task, err := a.scheduleStore.Create(context.Background(), "server", "channel", "user", "daily news", "", "0 8 * * *")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.scheduleStore.Cancel(context.Background(), "server", task.ID); err != nil {
		t.Fatal(err)
	}
	a.handleScheduledTask(context.Background(), task)
}

func openTestScheduleStore(t *testing.T) *schedule.Store {
	t.Helper()
	store, err := schedule.Open(filepath.Join(t.TempDir(), "schedule.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestTaskWaitsWhileItsBotIsNotConnected(t *testing.T) {
	r := newTestRouter(t)
	session, err := discordgo.New("Bot refused-token")
	if err != nil {
		t.Fatal(err)
	}
	r.agentsByServerID["srv1"] = &AgentResources{Config: &config.AgentConfig{ServerID: "srv1"}, Memory: r.dmMemory, Session: session}

	if !r.FireTask(context.Background(), schedule.Task{ServerID: "srv1", ChannelID: "chan1", Prompt: "tea"}) {
		t.Error("the task is dropped")
	}
	if len(r.agents) != 0 {
		t.Error("a channel agent started without a connection to Discord")
	}
}

func TestNewRouterDeletesOldConversationsOfRemovedServers(t *testing.T) {
	dir := t.TempDir()
	cfgStore := config.NewStoreFromConfig(&config.Config{Memory: config.MemoryConfig{DBPath: filepath.Join(dir, "vespra.db")}})
	client := llm.New(cfgStore)
	path := filepath.Join(dir, "agents", "removed", "memory.db")
	mem, err := memory.New(&config.MemoryConfig{DBPath: path}, client)
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.LogConversation(t.Context(), "channel", "hello", "", "hi"); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE conversations SET ts = ?`, time.Now().UTC().AddDate(0, 0, -31)); err != nil {
		t.Fatal(err)
	}

	if _, err := NewRouter(t.Context(), cfgStore, client, nil, map[string]*AgentResources{}); err != nil {
		t.Fatal(err)
	}

	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM conversations`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d old conversations left, %v", left, err)
	}
}
