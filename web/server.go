package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tomasmach/vespra/agent"
	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/logstore"
	"github.com/tomasmach/vespra/memory"
)

//go:embed static
var staticFiles embed.FS

type Server struct {
	cfgStore   *config.Store
	cfgPath    string
	router     *agent.Router
	logStore   *logstore.Store
	sseSubs    []chan string
	ssesMu     sync.Mutex
	writeMu    sync.Mutex // guards config file writes
	httpServer *http.Server
	shutdown   <-chan struct{} // closed when Shutdown starts
}

func New(addr string, cfgStore *config.Store, cfgPath string, router *agent.Router, logStore *logstore.Store) *Server {
	s := &Server{
		cfgStore: cfgStore,
		cfgPath:  absPath(cfgPath),
		router:   router,
		logStore: logStore,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/config", s.handlePostConfig)
	mux.HandleFunc("GET /api/memories", compressed(s.handleListMemories))
	mux.HandleFunc("DELETE /api/memories/{id}", s.handleDeleteMemory)
	mux.HandleFunc("PATCH /api/memories/{id}", s.handlePatchMemory)
	mux.HandleFunc("GET /api/visual-memories", compressed(s.handleListVisualMemories))
	mux.HandleFunc("GET /api/visual-memories/{id}/image", s.handleGetVisualMemoryImage)
	mux.HandleFunc("DELETE /api/visual-memories/{id}", s.handleDeleteVisualMemory)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/events", s.handleSSE)
	mux.HandleFunc("GET /api/agents", s.handleListAgents)
	mux.HandleFunc("POST /api/agents", s.handleCreateAgent)
	mux.HandleFunc("PUT /api/agents/{id}", s.handleUpdateAgent)
	mux.HandleFunc("DELETE /api/agents/{id}", s.handleDeleteAgent)
	mux.HandleFunc("GET /api/agents/{id}/soul", s.handleGetAgentSoul)
	mux.HandleFunc("PUT /api/agents/{id}/soul", s.handlePutAgentSoul)
	mux.HandleFunc("GET /api/agents/{id}/souls", s.handleListAgentSouls)
	mux.HandleFunc("POST /api/agents/{id}/souls", s.handleCreateAgentSoul)
	mux.HandleFunc("GET /api/agents/{id}/souls/{name}", s.handleGetAgentSoulByName)
	mux.HandleFunc("PUT /api/agents/{id}/souls/{name}", s.handlePutAgentSoulByName)
	mux.HandleFunc("DELETE /api/agents/{id}/souls/{name}", s.handleDeleteAgentSoulByName)
	mux.HandleFunc("POST /api/agents/{id}/souls/{name}/activate", s.handleActivateAgentSoul)
	mux.HandleFunc("POST /api/agents/{id}/restart", s.handleRestartAgent)
	mux.HandleFunc("GET /api/agents/{id}/logs", compressed(s.handleGetAgentLogs))
	mux.HandleFunc("GET /api/agents/{id}/conversations", compressed(s.handleGetAgentConversations))
	mux.HandleFunc("GET /api/soul", s.handleGetGlobalSoul)
	mux.HandleFunc("PUT /api/soul", s.handlePutGlobalSoul)
	mux.HandleFunc("GET /api/config/image", s.handleGetImageConfig)
	mux.HandleFunc("PUT /api/config/image", s.handlePutImageConfig)
	mux.HandleFunc("/api/", http.NotFound)
	mux.HandleFunc("/", compressed(serveStatic))

	s.httpServer = &http.Server{
		Addr:    addr,
		Handler: s.refuseUnknownHosts(refuseCrossSiteWrites(mux)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.shutdown = ctx.Done()
	s.httpServer.RegisterOnShutdown(cancel)
	return s
}

// refuseUnknownHosts answers 403 to requests for a host name the web UI is not
// known under.
func (s *Server) refuseUnknownHosts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isKnownHost(hostName(r.Host)) {
			http.Error(w, "unknown host name: open the web UI under localhost or an IP address, or add the name to allowed_hosts under [web] in config.toml and restart the bot", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isKnownHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || host == "localhost" {
		return true
	}
	sameHost := func(name string) bool { return name != "" && hostName(name) == host }
	return sameHost(s.httpServer.Addr) || slices.ContainsFunc(s.cfgStore.Get().Web.AllowedHosts, sameHost)
}

// hostName returns the host of a Host header or listen address in lower case,
// without the port, the brackets of an IPv6 address and a final dot.
func hostName(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// refuseCrossSiteWrites answers 403 to state-changing requests that a browser
// sends on behalf of another site. Clients that send neither Sec-Fetch-Site nor
// Origin, such as curl, are not browsers and pass.
func refuseCrossSiteWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && isCrossSite(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isCrossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		// Browsers leave Sec-Fetch-Site out on plain HTTP to anything but localhost.
		origin := r.Header.Get("Origin")
		if origin == "" {
			return false
		}
		u, err := url.Parse(origin)
		return err != nil || u.Host != r.Host
	default:
		return true
	}
}

// absPath returns path as an absolute path, or unchanged when the working
// directory is unknown.
func absPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

// serveStatic serves an embedded file, or index.html for the client-side routes of the UI.
// The ETag is weak because the compressed and the plain body share it.
func serveStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	content, err := staticFiles.ReadFile("static/" + name)
	if err != nil {
		name = "index.html"
		content, err = staticFiles.ReadFile("static/index.html")
	}
	if err != nil {
		slog.Error("read static file", "error", err)
		http.Error(w, "failed to read static file", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`W/"%x"`, sha256.Sum256(content)))
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(content))
}

// compressed gzips the body next writes when the client accepts it. It buffers
// output, so it must not wrap a streaming handler such as handleSSE.
func compressed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Header.Get("Range") != "" || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		gw := &gzipResponseWriter{ResponseWriter: w}
		next(gw, r)
		if gw.gzip != nil {
			gw.gzip.Close()
		}
	}
}

// gzipResponseWriter starts the gzip stream with the first body byte, so a
// response without a body (304, HEAD) stays empty.
type gzipResponseWriter struct {
	http.ResponseWriter
	gzip *gzip.Writer
}

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if w.gzip == nil {
		w.gzip = gzip.NewWriter(w.ResponseWriter)
	}
	return w.gzip.Write(data)
}

func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		return err
	}
	slog.Info("web server started", "addr", listener.Addr().String())
	return s.httpServer.Serve(listener)
}

// Handler returns the underlying HTTP handler (for testing).
func (s *Server) Handler() http.Handler {
	return s.httpServer.Handler
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) StartStatusPoller(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				event, err := s.statusEvent()
				if err != nil {
					slog.Error("marshal status", "error", err)
					continue
				}
				s.broadcast(event)
			}
		}
	}()
}

func (s *Server) statusEvent() (string, error) {
	data, err := json.Marshal(s.router.Status())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("event: status\ndata: %s\n\n", data), nil
}

func (s *Server) subscribe() chan string {
	ch := make(chan string, 16)
	s.ssesMu.Lock()
	s.sseSubs = append(s.sseSubs, ch)
	s.ssesMu.Unlock()
	return ch
}

func (s *Server) unsubscribe(ch chan string) {
	s.ssesMu.Lock()
	defer s.ssesMu.Unlock()
	s.sseSubs = slices.DeleteFunc(s.sseSubs, func(sub chan string) bool {
		return sub == ch
	})
}

func (s *Server) broadcast(msg string) {
	s.ssesMu.Lock()
	defer s.ssesMu.Unlock()
	for _, ch := range s.sseSubs {
		select {
		case ch <- msg:
		default:
			// drop slow subscriber
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(s.cfgPath)
	if err != nil {
		slog.Error("read config file", "error", err)
		http.Error(w, "failed to read config", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Write(data)
}

func (s *Server) handlePostConfig(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "config is larger than 1 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	if err := s.replaceConfigFile(body); err != nil {
		if errors.Is(err, errInvalidConfig) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slog.Error("write config file", "error", err)
		http.Error(w, "failed to write config", http.StatusInternalServerError)
		return
	}
	if err := s.reloadConfig(); err != nil {
		slog.Error("reload config", "error", err)
		http.Error(w, fmt.Sprintf("reload failed: %v", err), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// memoryForRequest extracts the server_id query param and looks up the memory store.
// Returns nil, "", false and writes the appropriate HTTP error if not found.
func (s *Server) memoryForRequest(w http.ResponseWriter, r *http.Request) (*memory.Store, string, bool) {
	serverID := r.URL.Query().Get("server_id")
	if serverID == "" {
		http.Error(w, "server_id is required", http.StatusBadRequest)
		return nil, "", false
	}
	mem := s.router.MemoryForServer(serverID)
	if mem == nil {
		http.Error(w, "server not configured", http.StatusNotFound)
		return nil, "", false
	}
	return mem, serverID, true
}

func (s *Server) handleListMemories(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}

	opts := memory.ListOptions{
		ServerID: serverID,
		UserID:   r.URL.Query().Get("user_id"),
		Query:    r.URL.Query().Get("q"),
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		opts.Limit, _ = strconv.Atoi(v)
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		opts.Offset, _ = strconv.Atoi(v)
	}

	rows, total, err := mem.List(r.Context(), opts)
	if err != nil {
		slog.Error("list memories", "error", err)
		http.Error(w, "failed to list memories", http.StatusInternalServerError)
		return
	}

	if rows == nil {
		rows = []memory.MemoryRow{}
	}

	writeJSON(w, map[string]any{
		"memories": rows,
		"total":    total,
	})
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}

	id := r.PathValue("id")
	if err := mem.Forget(r.Context(), serverID, id); err != nil {
		if errors.Is(err, memory.ErrMemoryNotFound) {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		slog.Error("forget memory", "error", err, "id", id)
		http.Error(w, "failed to delete memory", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePatchMemory(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}

	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	id := r.PathValue("id")
	if err := mem.UpdateContent(r.Context(), id, serverID, body.Content); err != nil {
		if errors.Is(err, memory.ErrMemoryNotFound) {
			http.Error(w, "memory not found", http.StatusNotFound)
			return
		}
		slog.Error("update memory content", "error", err, "id", id)
		http.Error(w, "failed to update memory", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListVisualMemories(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}

	opts := memory.VisualListOptions{
		ServerID: serverID,
		UserID:   r.URL.Query().Get("user_id"),
		Query:    r.URL.Query().Get("q"),
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		opts.Limit, _ = strconv.Atoi(v)
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		opts.Offset, _ = strconv.Atoi(v)
	}

	rows, total, err := mem.ListVisual(r.Context(), opts)
	if err != nil {
		slog.Error("list visual memories", "error", err)
		http.Error(w, "failed to list visual memories", http.StatusInternalServerError)
		return
	}
	if rows == nil {
		rows = []memory.VisualMemoryRow{}
	}

	writeJSON(w, map[string]any{
		"visual_memories": rows,
		"total":           total,
	})
}

func (s *Server) handleGetVisualMemoryImage(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}

	row, err := mem.GetVisual(r.Context(), serverID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, memory.ErrMemoryNotFound) {
			http.Error(w, "visual memory not found", http.StatusNotFound)
			return
		}
		slog.Error("get visual memory", "error", err)
		http.Error(w, "failed to get visual memory", http.StatusInternalServerError)
		return
	}
	f, err := os.Open(row.FilePath)
	if err != nil {
		slog.Error("open visual memory file", "error", err, "id", row.ID)
		http.Error(w, "failed to open visual memory image", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		slog.Error("stat visual memory file", "error", err, "id", row.ID)
		http.Error(w, "failed to read visual memory image", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", row.ContentType)
	http.ServeContent(w, r, filepath.Base(row.FilePath), stat.ModTime(), f)
}

func (s *Server) handleDeleteVisualMemory(w http.ResponseWriter, r *http.Request) {
	mem, serverID, ok := s.memoryForRequest(w, r)
	if !ok {
		return
	}
	if err := mem.ForgetVisual(r.Context(), serverID, r.PathValue("id")); err != nil {
		if errors.Is(err, memory.ErrMemoryNotFound) {
			http.Error(w, "visual memory not found", http.StatusNotFound)
			return
		}
		slog.Error("forget visual memory", "error", err)
		http.Error(w, "failed to delete visual memory", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"agents": s.router.Status(),
		"config": s.cfgStore.Get(),
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	status, err := s.statusEvent()
	if err != nil {
		slog.Error("marshal status", "error", err)
		http.Error(w, "failed to read status", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.subscribe()
	defer s.unsubscribe(ch)

	fmt.Fprint(w, status)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdown:
			return
		case msg := <-ch:
			fmt.Fprint(w, msg)
			flusher.Flush()
		}
	}
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	// The web UI saves the whole agent it got here, so an old copy would undo
	// edits made by hand in the file.
	s.writeMu.Lock()
	_, err := s.cfgStore.Reload()
	s.writeMu.Unlock()
	if err != nil {
		slog.Warn("config file is invalid, listing agents loaded before", "error", err)
	}
	cfg := s.cfgStore.Get()
	type agentImageView struct {
		HasAPIKey           bool   `json:"has_api_key"`
		Model               string `json:"model,omitempty"`
		EditModel           string `json:"edit_model,omitempty"`
		EnableSafetyChecker *bool  `json:"enable_safety_checker,omitempty"`
	}
	type agentView struct {
		ID           string                 `json:"id"`
		ServerID     string                 `json:"server_id"`
		HasToken     bool                   `json:"has_token"`
		SoulFile     string                 `json:"soul_file,omitempty"`
		DBPath       string                 `json:"db_path,omitempty"`
		ResponseMode string                 `json:"response_mode,omitempty"`
		Language     string                 `json:"language,omitempty"`
		Provider     string                 `json:"provider,omitempty"`
		Model        string                 `json:"model,omitempty"`
		Channels     []config.ChannelConfig `json:"channels,omitempty"`
		IgnoreUsers  []string               `json:"ignore_users,omitempty"`
		Image        agentImageView         `json:"image"`
	}
	views := make([]agentView, len(cfg.Agents))
	for i, a := range cfg.Agents {
		views[i] = agentView{
			ID:           a.ID,
			ServerID:     a.ServerID,
			HasToken:     a.Token != "",
			SoulFile:     a.SoulFile,
			DBPath:       a.DBPath,
			ResponseMode: a.ResponseMode,
			Language:     a.Language,
			Provider:     a.Provider,
			Model:        a.Model,
			Channels:     a.Channels,
			IgnoreUsers:  a.IgnoreUsers,
			Image: agentImageView{
				HasAPIKey:           a.Image.APIKey != "",
				Model:               a.Image.Model,
				EditModel:           a.Image.EditModel,
				EnableSafetyChecker: a.Image.EnableSafetyChecker,
			},
		}
	}
	writeJSON(w, views)
}

// decodeAgent reads an agent from a JSON request body, including the bot token
// and image key that config.AgentConfig leaves out of JSON.
func decodeAgent(r *http.Request) (config.AgentConfig, error) {
	var input struct {
		config.AgentConfig
		Token string `json:"token"`
		Image struct {
			config.AgentImageConfig
			APIKey string `json:"api_key"`
		} `json:"image"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		return config.AgentConfig{}, err
	}
	a := input.AgentConfig
	a.Token = input.Token
	a.Image = input.Image.AgentImageConfig
	a.Image.APIKey = input.Image.APIKey
	return a, nil
}

// Note: tokenless agents are hot-loaded on the next incoming message via loadAgent.
// Agents with custom tokens require a restart to open a new Discord session.
func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	input, err := decodeAgent(r)
	if err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	if err := s.UpsertAgent(input); err != nil {
		// Map known validation/conflict errors to appropriate HTTP status codes.
		msg := err.Error()
		switch msg {
		case "id is required", "invalid agent id: must not contain slashes or null bytes", "server_id is required":
			http.Error(w, msg, http.StatusBadRequest)
		case "agent id already exists", "server_id already configured":
			http.Error(w, msg, http.StatusConflict)
		default:
			respondSaveAgentError(w, err)
		}
		return
	}

	w.WriteHeader(http.StatusCreated)
}

// respondSaveAgentError tells the client why the agent was not saved: 400 for
// settings the config validation refuses, 500 for anything else.
func respondSaveAgentError(w http.ResponseWriter, err error) {
	if errors.Is(err, errInvalidConfig) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	slog.Error("write agents", "error", err)
	http.Error(w, fmt.Sprintf("failed to save agent: %v", err), http.StatusInternalServerError)
}

func (s *Server) handleUpdateAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	input, err := decodeAgent(r)
	if err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	oldServerID := cfg.Agents[idx].ServerID
	if input.ServerID != oldServerID && findAgentByServerID(cfg.Agents, input.ServerID) != -1 {
		http.Error(w, "server_id already configured", http.StatusConflict)
		return
	}

	newAgents := slices.Clone(cfg.Agents)
	if input.Token == "" {
		input.Token = newAgents[idx].Token // preserve existing token if not updated
	}
	if input.Image.APIKey == "" {
		input.Image.APIKey = newAgents[idx].Image.APIKey // preserve existing image API key if not updated
	}
	if input.Image.Resolution == "" {
		input.Image.Resolution = newAgents[idx].Image.Resolution
	}
	if input.Channels == nil {
		input.Channels = newAgents[idx].Channels // preserve channel overrides if not provided in update
	}
	input.ID = id // ensure ID unchanged
	newAgents[idx] = input

	if err := s.writeAgents(newAgents); err != nil {
		respondSaveAgentError(w, err)
		return
	}
	s.router.UnloadAgent(oldServerID)
	if input.ServerID != oldServerID {
		s.router.UnloadAgent(input.ServerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	serverID := cfg.Agents[idx].ServerID

	newAgents := slices.Delete(slices.Clone(cfg.Agents), idx, idx+1)

	if err := s.writeAgents(newAgents); err != nil {
		slog.Error("write agents", "error", err)
		http.Error(w, "failed to save agent", http.StatusInternalServerError)
		return
	}

	s.router.UnloadAgent(serverID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRestartAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	a := cfg.Agents[idx]
	slog.Info("restart agent", "agent_id", id)
	s.router.RestartAgent(a.ServerID)
	writeJSON(w, map[string]any{
		"discord_session_restarted": a.Token == "",
	})
}

// findAgentIndex returns the index of the agent with the given ID, or -1 if not found.
func findAgentIndex(agents []config.AgentConfig, id string) int {
	return slices.IndexFunc(agents, func(a config.AgentConfig) bool { return a.ID == id })
}

// agentServerID resolves an agent ID to its server_id from config.
func (s *Server) agentServerID(id string) (string, bool) {
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		return "", false
	}
	return cfg.Agents[idx].ServerID, true
}

// queryInt parses a query parameter as an integer, returning defaultVal
// when the parameter is absent or invalid.
func queryInt(r *http.Request, key string, defaultVal, minVal int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minVal {
		return defaultVal
	}
	return n
}

func (s *Server) handleGetAgentLogs(w http.ResponseWriter, r *http.Request) {
	if s.logStore == nil {
		http.Error(w, "log store not available", http.StatusServiceUnavailable)
		return
	}

	id := r.PathValue("id")
	serverID, ok := s.agentServerID(id)
	if !ok {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}

	level := r.URL.Query().Get("level")
	limit := queryInt(r, "limit", 100, 1)
	offset := queryInt(r, "offset", 0, 0)

	rows, total, err := s.logStore.List(r.Context(), serverID, level, limit, offset)
	if err != nil {
		slog.Error("list agent logs", "error", err, "server_id", serverID)
		http.Error(w, "failed to list logs", http.StatusInternalServerError)
		return
	}

	if rows == nil {
		rows = []logstore.LogRow{}
	}

	writeJSON(w, map[string]any{
		"logs":  rows,
		"total": total,
	})
}

func (s *Server) handleGetAgentConversations(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	serverID, ok := s.agentServerID(id)
	if !ok {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}

	mem := s.router.MemoryForServer(serverID)
	if mem == nil {
		http.Error(w, "memory store not available", http.StatusServiceUnavailable)
		return
	}

	channelID := r.URL.Query().Get("channel_id")
	limit := queryInt(r, "limit", 50, 1)
	offset := queryInt(r, "offset", 0, 0)

	rows, total, err := mem.ListConversations(r.Context(), channelID, limit, offset)
	if err != nil {
		slog.Error("list agent conversations", "error", err, "server_id", serverID)
		http.Error(w, "failed to list conversations", http.StatusInternalServerError)
		return
	}

	if rows == nil {
		rows = []memory.ConversationRow{}
	}

	writeJSON(w, map[string]any{
		"conversations": rows,
		"total":         total,
	})
}

func (s *Server) handleGetAgentSoul(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	respondSoulFile(w, cfg.Agents[idx].SoulFile)
}

func (s *Server) handlePutAgentSoul(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	cfg := s.cfgStore.Get()
	agentIdx := findAgentIndex(cfg.Agents, id)
	if agentIdx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}

	agent := cfg.Agents[agentIdx]
	var soulPath string
	needsConfigUpdate := false

	if agent.SoulFile == "" {
		soulDir, ok := s.requireAgentSoulDir(w, id)
		if !ok {
			return
		}
		soulPath = filepath.Join(soulDir, "default.md")
		needsConfigUpdate = true
	} else {
		soulPath = config.ExpandPath(agent.SoulFile)
	}

	if err := os.MkdirAll(filepath.Dir(soulPath), 0o755); err != nil {
		slog.Error("create soul dir", "error", err)
		http.Error(w, "failed to create directory", http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(soulPath, []byte(body.Content), 0o644); err != nil {
		slog.Error("write soul file", "error", err)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}

	if needsConfigUpdate {
		newAgents := slices.Clone(cfg.Agents)
		newAgents[agentIdx].SoulFile = soulPath
		if err := s.writeAgents(newAgents); err != nil {
			slog.Error("write agents config", "error", err)
			http.Error(w, "failed to update config", http.StatusInternalServerError)
			return
		}
	}

	writeJSON(w, map[string]any{"path": soulPath})
}

func (s *Server) handleGetGlobalSoul(w http.ResponseWriter, r *http.Request) {
	respondSoulFile(w, s.cfgStore.Get().Bot.SoulFile)
}

// respondSoulFile reads a soul file path and writes the JSON response.
// If soulFile is empty, responds with using_default: true.
func respondSoulFile(w http.ResponseWriter, soulFile string) {
	w.Header().Set("Content-Type", "application/json")
	if soulFile == "" {
		json.NewEncoder(w).Encode(map[string]any{
			"content":       "",
			"path":          "",
			"using_default": true,
		})
		return
	}
	expanded := config.ExpandPath(soulFile)
	data, err := os.ReadFile(expanded)
	if err != nil {
		if os.IsNotExist(err) {
			json.NewEncoder(w).Encode(map[string]any{"content": "", "path": expanded})
			return
		}
		slog.Error("read soul file", "error", err)
		http.Error(w, "failed to read soul file", http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"content": string(data), "path": expanded})
}

func (s *Server) handlePutGlobalSoul(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	cfg := s.cfgStore.Get()
	var soulPath string
	needsConfigUpdate := false

	if cfg.Bot.SoulFile == "" {
		soulPath = filepath.Join(filepath.Dir(s.cfgPath), "soul.md")
		needsConfigUpdate = true
	} else {
		soulPath = config.ExpandPath(cfg.Bot.SoulFile)
	}

	if err := os.MkdirAll(filepath.Dir(soulPath), 0o755); err != nil {
		slog.Error("create soul dir", "error", err)
		http.Error(w, "failed to create directory", http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(soulPath, []byte(body.Content), 0o644); err != nil {
		slog.Error("write global soul file", "error", err)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}

	if needsConfigUpdate {
		if err := s.patchConfig(func(raw map[string]any) {
			bot, _ := raw["bot"].(map[string]any)
			if bot == nil {
				bot = make(map[string]any)
			}
			bot["soul_file"] = soulPath
			raw["bot"] = bot
		}); err != nil {
			slog.Error("update config for global soul", "error", err)
			http.Error(w, fmt.Sprintf("failed to update config: %v", err), http.StatusInternalServerError)
			return
		}
	}

	writeJSON(w, map[string]any{"path": soulPath})
}

var soulNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// validAgentID reports whether id is a safe agent identifier.
// Allows Unicode and spaces but rejects slashes, null bytes, ".", "..", and IDs over 128 runes.
func validAgentID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, "/\\\x00") {
		return false
	}
	return len([]rune(id)) <= 128
}

// requireAgentSoulDir returns the directory of the agent's named souls and true,
// or writes an HTTP 400 error and returns "", false.
func (s *Server) requireAgentSoulDir(w http.ResponseWriter, agentID string) (string, bool) {
	base := filepath.Join(filepath.Dir(s.cfgPath), "souls")
	dir := filepath.Join(base, agentID)
	if !strings.HasPrefix(dir, base+string(filepath.Separator)) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return "", false
	}
	return dir, true
}

func (s *Server) handleListAgentSouls(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfgStore.Get()
	idx := findAgentIndex(cfg.Agents, id)
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	agent := cfg.Agents[idx]
	activePath := absPath(config.ExpandPath(agent.SoulFile))
	soulDir, ok := s.requireAgentSoulDir(w, id)
	if !ok {
		return
	}

	type soulEntry struct {
		Name   string `json:"name"`
		Active bool   `json:"active"`
		Path   string `json:"path"`
	}

	souls := []soulEntry{}
	entries, err := os.ReadDir(soulDir)
	if err != nil && !os.IsNotExist(err) {
		slog.Error("read soul dir", "error", err)
		http.Error(w, "failed to list souls", http.StatusInternalServerError)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".md")
		path := filepath.Join(soulDir, entry.Name())
		souls = append(souls, soulEntry{
			Name:   name,
			Active: path == activePath,
			Path:   path,
		})
	}

	writeJSON(w, map[string]any{
		"souls":     souls,
		"soul_file": agent.SoulFile,
	})
}

func (s *Server) handleCreateAgentSoul(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfg := s.cfgStore.Get()
	if findAgentIndex(cfg.Agents, id) == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}

	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if !soulNameRe.MatchString(body.Name) {
		http.Error(w, "invalid soul name: use letters, digits, - and _ only (max 64 chars)", http.StatusBadRequest)
		return
	}

	soulDir, ok := s.requireAgentSoulDir(w, id)
	if !ok {
		return
	}
	if err := os.MkdirAll(soulDir, 0o755); err != nil {
		slog.Error("create soul dir", "error", err)
		http.Error(w, "failed to create directory", http.StatusInternalServerError)
		return
	}

	soulPath := filepath.Join(soulDir, body.Name+".md")
	f, err := os.OpenFile(soulPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			http.Error(w, "soul already exists", http.StatusConflict)
		} else {
			slog.Error("create soul file", "error", err)
			http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		}
		return
	}
	if _, err := f.WriteString(body.Content); err != nil {
		f.Close()
		os.Remove(soulPath)
		slog.Error("write soul file", "error", err)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}
	if err := f.Close(); err != nil {
		slog.Error("close soul file", "error", err)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"path": soulPath})
}

// soulForRequest resolves the {id} and {name} path values to the agent's index
// and soul file path, or writes the HTTP error and returns false.
func (s *Server) soulForRequest(w http.ResponseWriter, r *http.Request) ([]config.AgentConfig, int, string, bool) {
	name := r.PathValue("name")
	if !soulNameRe.MatchString(name) {
		http.Error(w, "invalid soul name", http.StatusBadRequest)
		return nil, -1, "", false
	}
	agents := s.cfgStore.Get().Agents
	idx := findAgentIndex(agents, r.PathValue("id"))
	if idx == -1 {
		http.Error(w, "agent not found", http.StatusNotFound)
		return nil, -1, "", false
	}
	dir, ok := s.requireAgentSoulDir(w, agents[idx].ID)
	return agents, idx, filepath.Join(dir, name+".md"), ok
}

func (s *Server) handleGetAgentSoulByName(w http.ResponseWriter, r *http.Request) {
	_, _, soulPath, ok := s.soulForRequest(w, r)
	if !ok {
		return
	}
	data, err := os.ReadFile(soulPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "soul not found", http.StatusNotFound)
			return
		}
		slog.Error("read soul file", "error", err)
		http.Error(w, "failed to read soul file", http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"name":    r.PathValue("name"),
		"content": string(data),
		"path":    soulPath,
	})
}

func (s *Server) handlePutAgentSoulByName(w http.ResponseWriter, r *http.Request) {
	_, _, soulPath, ok := s.soulForRequest(w, r)
	if !ok {
		return
	}

	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	f, err := os.OpenFile(soulPath, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "soul not found", http.StatusNotFound)
		} else {
			slog.Error("open soul file", "error", err)
			http.Error(w, "failed to open soul file", http.StatusInternalServerError)
		}
		return
	}
	_, writeErr := f.WriteString(body.Content)
	closeErr := f.Close()
	if writeErr != nil {
		slog.Error("write soul file", "error", writeErr)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}
	if closeErr != nil {
		slog.Error("close soul file", "error", closeErr)
		http.Error(w, "failed to write soul file", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteAgentSoulByName(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	agents, agentIdx, soulPath, ok := s.soulForRequest(w, r)
	if !ok {
		return
	}
	if err := os.Remove(soulPath); err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "soul not found", http.StatusNotFound)
			return
		}
		slog.Error("delete soul file", "error", err)
		http.Error(w, "failed to delete soul file", http.StatusInternalServerError)
		return
	}

	// If the deleted soul was the active one, clear the soul_file from config to avoid a dangling reference.
	if absPath(config.ExpandPath(agents[agentIdx].SoulFile)) == soulPath {
		newAgents := slices.Clone(agents)
		newAgents[agentIdx].SoulFile = ""
		if err := s.writeAgents(newAgents); err != nil {
			slog.Error("clear soul_file after delete", "error", err)
			// File is already deleted; log but do not fail the request.
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleActivateAgentSoul(w http.ResponseWriter, r *http.Request) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.reloadForWrite(w) {
		return
	}
	agents, agentIdx, soulPath, ok := s.soulForRequest(w, r)
	if !ok {
		return
	}
	if _, err := os.Stat(soulPath); err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "soul not found", http.StatusNotFound)
		} else {
			slog.Error("stat soul file", "error", err)
			http.Error(w, "failed to stat soul file", http.StatusInternalServerError)
		}
		return
	}

	newAgents := slices.Clone(agents)
	newAgents[agentIdx].SoulFile = soulPath
	if err := s.writeAgents(newAgents); err != nil {
		slog.Error("write agents config", "error", err)
		http.Error(w, "failed to update config", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetImageConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Get()
	writeJSON(w, map[string]any{
		"has_api_key":           cfg.Tools.Image.APIKey != "",
		"model":                 cfg.Tools.Image.Model,
		"edit_model":            cfg.Tools.Image.EditModel,
		"enable_safety_checker": cfg.Tools.Image.EnableSafetyChecker,
		"timeout_seconds":       cfg.Tools.Image.TimeoutSeconds,
	})
}

func (s *Server) handlePutImageConfig(w http.ResponseWriter, r *http.Request) {
	var input struct {
		APIKey              string          `json:"api_key"`
		Model               string          `json:"model"`
		EditModel           string          `json:"edit_model"`
		EnableSafetyChecker json.RawMessage `json:"enable_safety_checker"` // null = clear, true/false = set, absent = no change
		TimeoutSeconds      int             `json:"timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	err := s.patchConfig(func(raw map[string]any) {
		tools, _ := raw["tools"].(map[string]any)
		if tools == nil {
			tools = make(map[string]any)
		}
		img, _ := tools["image"].(map[string]any)
		if img == nil {
			img = make(map[string]any)
		}
		if input.APIKey != "" {
			img["api_key"] = input.APIKey
		}
		if input.Model != "" {
			img["model"] = input.Model
		}
		if input.EditModel != "" {
			img["edit_model"] = input.EditModel
		}
		if len(input.EnableSafetyChecker) > 0 {
			if string(input.EnableSafetyChecker) == "null" {
				delete(img, "enable_safety_checker")
			} else {
				var v bool
				if err := json.Unmarshal(input.EnableSafetyChecker, &v); err == nil {
					img["enable_safety_checker"] = v
				}
			}
		}
		if input.TimeoutSeconds > 0 {
			img["timeout_seconds"] = int64(input.TimeoutSeconds)
		}
		tools["image"] = img
		raw["tools"] = tools
	})
	if err != nil {
		slog.Error("save image config", "error", err)
		http.Error(w, "failed to save config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reloadForWrite loads the config file again, so that a write keeps edits made
// by hand while the bot runs. If the file is invalid, it writes the HTTP error
// and returns false. Must be called with s.writeMu held.
func (s *Server) reloadForWrite(w http.ResponseWriter) bool {
	if _, err := s.cfgStore.Reload(); err != nil {
		slog.Error("reload config before write", "error", err)
		http.Error(w, fmt.Sprintf("reload config: %v", err), http.StatusInternalServerError)
		return false
	}
	return true
}

// writeAgents replaces the [[agents]] section in the config file and reloads.
func (s *Server) writeAgents(agents []config.AgentConfig) error {
	return s.patchConfig(func(raw map[string]any) {
		if len(agents) == 0 {
			delete(raw, "agents")
		} else {
			raw["agents"] = agents
		}
	})
}

// patchConfig reads the config TOML into a generic map, applies mutate and saves the result.
func (s *Server) patchConfig(mutate func(raw map[string]any)) error {
	data, err := os.ReadFile(s.cfgPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	mutate(raw)

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := s.replaceConfigFile(buf.Bytes()); err != nil {
		return err
	}
	if err := s.reloadConfig(); err != nil {
		return fmt.Errorf("reload: %w", err)
	}
	return nil
}

var errInvalidConfig = errors.New("invalid config")

// replaceConfigFile validates data in a temp file before it replaces the config
// file, and keeps the config file's permissions.
func (s *Server) replaceConfigFile(data []byte) error {
	mode := os.FileMode(0o644)
	if stat, err := os.Stat(s.cfgPath); err == nil {
		mode = stat.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	tmpPath := s.cfgPath + ".tmp"
	// A leftover temp file would keep its own, possibly wider, permissions.
	if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// WriteFile applies the umask.
	if err := os.Chmod(tmpPath, mode); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if _, err := config.Load(tmpPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("%w: %w", errInvalidConfig, err)
	}
	if err := os.Rename(tmpPath, s.cfgPath); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// reloadConfig loads the config file into the store and broadcasts a config_reloaded event.
func (s *Server) reloadConfig() error {
	if _, err := s.cfgStore.Reload(); err != nil {
		return err
	}
	s.broadcast("event: config_reloaded\ndata: {}\n\n")
	return nil
}
