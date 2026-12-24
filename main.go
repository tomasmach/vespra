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

	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/bot"
	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/logstore"
	"github.com/tomasmach/vespra/memory"
	"github.com/tomasmach/vespra/schedule"
	"github.com/tomasmach/vespra/web"
)

func main() {
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFormat := flag.String("log-format", "text", "Log format: text or json")
	configPath := flag.String("config", "", "Path to config file")
	flag.Parse()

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

	// Build per-agent resources
	agentsByServerID := make(map[string]*agent.AgentResources, len(cfg.Agents))
	var customBots []*bot.Bot // bots with their own tokens (need separate stop)

	for i := range cfg.Agents {
		agentCfg := &cfg.Agents[i]
		dbPath := agentCfg.ResolveDBPath(cfg.Memory.DBPath)
		mem, err := memory.New(&config.MemoryConfig{DBPath: dbPath}, llmClient)
		if err != nil {
			slog.Error("failed to open memory store for agent", "agent", agentCfg.ID, "error", err)
			os.Exit(1)
		}

		agentsByServerID[agentCfg.ServerID] = &agent.AgentResources{
			Config:  agentCfg,
			Memory:  mem,
			Session: nil, // filled in below
		}

		if agentCfg.Token != "" {
			b, err := bot.New(agentCfg.Token)
			if err != nil {
				slog.Error("failed to create bot for agent", "agent", agentCfg.ID, "error", err)
				os.Exit(1)
			}
			customBots = append(customBots, b)
			agentsByServerID[agentCfg.ServerID].Session = b.Session()
		}
	}

	slog.Info("agents initialized", "count", len(agentsByServerID))

	// Start default bot (handles DMs + agents without custom tokens)
	defaultBot, err := bot.New(cfg.Bot.Token)
	if err != nil {
		slog.Error("failed to create default bot", "error", err)
		os.Exit(1)
	}

	// Fill nil sessions with the default bot's session
	for serverID, res := range agentsByServerID {
		if res.Session == nil {
			agentsByServerID[serverID].Session = defaultBot.Session()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go llmClient.LookUpImageSupport(ctx)

	router, err := agent.NewRouter(ctx, cfgStore, llmClient, defaultBot.Session(), agentsByServerID)
	if err != nil {
		slog.Error("failed to create router", "error", err)
		os.Exit(1)
	}

	router.SetScheduleStore(scheduleStore)

	// Wire router to all bots
	defaultBot.SetRouter(router)
	for _, b := range customBots {
		b.SetRouter(router)
	}

	// Create web server and wire ops before starting bots so that GuildCreate
	// events (which fire during session.Open) can register slash commands.
	webAddr := cfgStore.Get().Web.Addr
	webServer := web.New(webAddr, cfgStore, cfgPath, router, ls)
	defaultBot.SetOps(webServer)
	for _, b := range customBots {
		b.SetOps(webServer)
	}

	// Start all bots
	if err := defaultBot.Start(); err != nil {
		slog.Error("failed to start default bot", "error", err)
		os.Exit(1)
	}
	slog.Info("default bot started")

	for _, b := range customBots {
		if err := b.Start(); err != nil {
			slog.Error("failed to start custom bot", "error", err)
			os.Exit(1)
		}
	}
	if len(customBots) > 0 {
		slog.Info("custom bots started", "count", len(customBots))
	}

	schedulerCtx, schedulerCancel := context.WithCancel(ctx)
	defer schedulerCancel()
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		scheduleStore.Run(schedulerCtx, router.FireTask)
	}()

	webServer.StartStatusPoller(ctx)
	go func() {
		if err := webServer.Start(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("web server", "error", err)
		}
	}()
	slog.Info("web server started", "addr", webAddr)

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
	for _, b := range append(customBots, defaultBot) {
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
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: l}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	if ls != nil {
		h = logstore.NewHandler(h, ls)
	}
	slog.SetDefault(slog.New(h))
}
