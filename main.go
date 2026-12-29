package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/bot"
	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/logstore"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
	"github.com/tomasmach/vespra/web"
)

// Close codes of the Discord gateway after which a new attempt cannot succeed.
const (
	discordInvalidToken      = 4004
	discordDisallowedIntents = 4014
)

func main() {
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFormat := flag.String("log-format", "text", "Log format: text or json")
	configPath := flag.String("config", "", "Path to config file")
	noDiscord := flag.Bool("no-discord", false, "Serve only the web UI, without Discord, replies or scheduled tasks. Editing a memory still calls the embedding model in the config. Needs --config")
	flag.Parse()
	if *noDiscord && *configPath == "" {
		slog.Error("--no-discord needs --config, so that it does not open the data of the real bot")
		os.Exit(1)
	}

	cfgPath := config.Resolve()
	if *configPath != "" {
		cfgPath = *configPath
	}

	cfgStore, err := config.NewStore(cfgPath)
	if err != nil {
		// setupLogger not yet called; write to stderr via default slog
		slog.Error("failed to load config", "error", err, "path", cfgPath)
		os.Exit(1)
	}

	cfg := cfgStore.Get()

	logsDBPath := filepath.Join(config.ResolveDataDir(cfg.Memory.DBPath), "logs.db")
	ls, err := logstore.Open(logsDBPath)
	if err != nil {
		slog.Error("failed to open log store", "error", err)
		os.Exit(1)
	}

	setupLogger(*logLevel, *logFormat, ls)
	slog.Info("config loaded", "path", cfgPath)
	slog.Info("log store opened", "path", logsDBPath)

	scheduleDBPath := filepath.Join(config.ResolveDataDir(cfg.Memory.DBPath), "schedule.db")
	scheduleStore, err := schedule.Open(scheduleDBPath)
	if err != nil {
		slog.Error("failed to open schedule store", "error", err)
		os.Exit(1)
	}

	llmClient := llm.New(cfgStore)

	// The default bot serves DMs and agents without their own token.
	defaultBot, err := bot.New(cfg.Bot.Token)
	if err != nil {
		slog.Error("failed to create default bot", "error", err)
		os.Exit(1)
	}

	agentsByServerID := make(map[string]*agent.AgentResources, len(cfg.Agents))
	bots := []*bot.Bot{defaultBot}
	agentsWithOwnBot := make(map[*bot.Bot]*config.AgentConfig)

	for i := range cfg.Agents {
		agentCfg := &cfg.Agents[i]
		dbPath := agentCfg.ResolveDBPath(cfg.Memory.DBPath)
		mem, err := memory.New(&config.MemoryConfig{DBPath: dbPath}, llmClient)
		if err != nil {
			slog.Error("failed to open memory store for agent", "agent", agentCfg.ID, "error", err)
			os.Exit(1)
		}

		session := defaultBot.Session()
		if agentCfg.Token != "" {
			b, err := bot.New(agentCfg.Token)
			if err != nil {
				slog.Error("failed to create bot for agent", "agent", agentCfg.ID, "error", err)
				os.Exit(1)
			}
			bots = append(bots, b)
			agentsWithOwnBot[b] = agentCfg
			session = b.Session()
		}

		agentsByServerID[agentCfg.ServerID] = &agent.AgentResources{
			Config:  agentCfg,
			Memory:  mem,
			Session: session,
		}
	}

	slog.Info("agents initialized", "count", len(agentsByServerID))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !*noDiscord {
		go llmClient.LookUpImageSupport(ctx)
	}

	router, err := agent.NewRouter(ctx, cfgStore, llmClient, defaultBot.Session(), agentsByServerID)
	if err != nil {
		slog.Error("failed to create router", "error", err)
		os.Exit(1)
	}

	router.SetScheduleStore(scheduleStore)

	for _, b := range bots {
		b.SetRouter(router)
	}

	// Create web server and wire ops before starting bots so that GuildCreate
	// events (which fire during session.Open) can register slash commands.
	webServer := web.New(cfgStore.Get().Web.Addr, cfgStore, cfgPath, router, ls)
	for _, b := range bots {
		b.SetOps(webServer)
	}

	if *noDiscord {
		bots = nil
	}
	started := 0
	for _, b := range bots {
		err := b.Start()
		if err == nil {
			started++
			continue
		}
		agentCfg := agentsWithOwnBot[b]
		if agentCfg == nil || !websocket.IsCloseError(err, discordInvalidToken, discordDisallowedIntents) {
			slog.Error("failed to start bot", "error", err)
			os.Exit(1)
		}
		slog.Error("Discord refused this agent's bot; it stays offline until its token is fixed and the bot restarts",
			"error", err, "agent", agentCfg.ID, "server_id", agentCfg.ServerID)
	}
	slog.Info("bots started", "count", started)

	schedulerCtx, schedulerCancel := context.WithCancel(ctx)
	defer schedulerCancel()
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		if !*noDiscord {
			scheduleStore.Run(schedulerCtx, router.FireTask)
		}
	}()

	if !*noDiscord {
		router.StartEmojiLearning()
	}
	webServer.StartStatusPoller(ctx)
	go func() {
		if err := webServer.Start(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("web server", "error", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh

	slog.Info("shutting down")
	schedulerCancel()
	<-schedulerDone
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	_ = webServer.Shutdown(shutCtx)
	var stopping sync.WaitGroup
	for _, b := range bots {
		stopping.Add(1)
		go func() {
			defer stopping.Done()
			if err := b.Stop(); err != nil {
				slog.Warn("failed to stop bot", "error", err)
			}
		}()
	}
	stopping.Wait()
	cancel()
	router.WaitForDrain()
	if err := scheduleStore.Close(); err != nil {
		slog.Warn("failed to close schedule store", "error", err)
	}
	if err := ls.Close(); err != nil {
		slog.Warn("failed to close log store", "error", err)
	}
	slog.Info("shutdown complete")
}

func setupLogger(level, format string, ls *logstore.Store) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: l}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	h = logstore.NewHandler(h, ls)
	slog.SetDefault(slog.New(h))
}
