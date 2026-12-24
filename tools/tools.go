// Package tools defines the AI tool registry and tool implementations.
package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/tomasmach/vespra/llm"
	"github.com/tomasmach/vespra/memory"
)

// Tool name constants used across packages to avoid stringly-typed checks.
const (
	ToolNameReply              = "reply"
	ToolNameWebSearch          = "web_search"
	ToolNameWebFetch           = "web_fetch"
	ToolNameSearchMessages     = "search_messages"
	ToolNameImageGen           = "generate_image"
	ToolNameVisualMemorySave   = "visual_memory_save"
	ToolNameVisualMemoryRecall = "visual_memory_recall"
	ToolNameCreatePoll         = "create_poll"
)

// Tool is the interface every tool must implement.
type Tool interface {
	Name() string
	Description() string
	Parameters() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (string, error)
}

// Registry holds registered tools and provides dispatch.
type Registry struct {
	tools           map[string]Tool
	names           []string
	Replied         bool   // set to true when the reply tool is called
	ReplyText       string // the content argument passed to the reply tool
	ReplyCount      int    // number of reply tool calls in this turn
	WebFetchCalled  bool   // set by web_fetch, cleared by a sent reply; unlocks the next reply
	WebSearchCalled bool   // set to true when web_search is invoked
	ImageGenCalled  bool   // set to true when generate_image is invoked
	Reacted         bool   // set to true when the react tool is called
	Polled          bool   // set to true when create_poll posts a poll
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

// Register adds a tool to the registry.
func (r *Registry) Register(t Tool) {
	if _, ok := r.tools[t.Name()]; !ok {
		r.names = append(r.names, t.Name())
	}
	r.tools[t.Name()] = t
}

// Definitions returns all registered tools as LLM tool definitions in
// registration order. Providers cache a prompt by its prefix, which includes
// the tools, so every request of a turn must list them in the same order.
func (r *Registry) Definitions() []llm.ToolDefinition {
	defs := make([]llm.ToolDefinition, 0, len(r.tools))
	for _, name := range r.names {
		t := r.tools[name]
		defs = append(defs, llm.ToolDefinition{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			},
		})
	}
	return defs
}

// Dispatch calls the named tool with the given args.
func (r *Registry) Dispatch(ctx context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := r.tools[name]
	if !ok {
		slog.Warn("dispatch: unknown tool", "tool", name)
		return fmt.Sprintf("Tool %q is not available. Respond to the user without it.", name), nil
	}
	if name == ToolNameWebFetch {
		r.WebFetchCalled = true
	}
	return t.Call(ctx, args)
}

// maxParallelFetches limits how many pages of one round download at a time.
const maxParallelFetches = 4

// StartWebFetches starts the web_fetch calls of one round together and returns,
// by index in calls, a function that waits for the result. Use it in place of
// Dispatch when the turn reaches that call, so WebFetchCalled changes in call order.
func (r *Registry) StartWebFetches(ctx context.Context, calls []llm.ToolCall) map[int]func() (string, error) {
	webFetch, ok := r.tools[ToolNameWebFetch]
	if !ok {
		return nil
	}
	waits := make(map[int]func() (string, error))
	slots := make(chan struct{}, maxParallelFetches)
	for i, call := range calls {
		if call.Function.Name != ToolNameWebFetch {
			continue
		}
		var result string
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			slots <- struct{}{}
			defer func() { <-slots }()
			result, err = webFetch.Call(ctx, []byte(call.Function.Arguments))
		}()
		waits[i] = func() (string, error) {
			<-done
			r.WebFetchCalled = true
			return result, err
		}
	}
	return waits
}

// SendFunc sends a text message to the channel.
type SendFunc func(content string) error

// ReactFunc adds an emoji reaction to the triggering message.
type ReactFunc func(emoji string) error

// userTagRe finds the ID in a user tag like <@123>, also inside the
// "Name (<@123>)" form in which the model sees people.
var userTagRe = regexp.MustCompile(`<@!?(\d+)>`)

type memorySaveTool struct {
	store          *memory.Store
	serverID       string
	dedupThreshold float64
}

func (t *memorySaveTool) Name() string { return "memory_save" }
func (t *memorySaveTool) Description() string {
	return "Save important information to long-term memory. " +
		"Use this for: user preferences or opinions, personal facts (location, job, hobbies, relationships), " +
		"decisions made, goals or plans, tasks to follow up on, or anything the user explicitly asks to remember. " +
		"Check memory_recall first to avoid saving duplicates."
}
func (t *memorySaveTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "content": {"type": "string", "description": "The memory content to save."},
            "user_id": {"type": "string", "description": "Optional Discord user ID this memory is about."},
            "importance": {"type": "number", "description": "Importance score 0.0-1.0, default 0.5."}
        },
        "required": ["content"]
    }`)
}
func (t *memorySaveTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Content    string   `json:"content"`
		UserID     string   `json:"user_id"`
		Importance *float64 `json:"importance"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Content) == "" {
		return "Error: content is required", nil
	}
	importance := 0.5
	if p.Importance != nil {
		importance = min(max(*p.Importance, 0), 1)
	}
	if m := userTagRe.FindStringSubmatch(p.UserID); m != nil {
		p.UserID = m[1]
	}
	result, err := t.store.Save(ctx, p.Content, t.serverID, p.UserID, "", importance, t.dedupThreshold)
	if err != nil {
		return "", err
	}
	switch result.Status {
	case memory.SaveStatusUpdated:
		return fmt.Sprintf("Memory updated with new details (id: %s)", result.ID), nil
	case memory.SaveStatusExists:
		return fmt.Sprintf("Memory already exists (id: %s)", result.ID), nil
	default:
		return fmt.Sprintf("Memory saved (id: %s)", result.ID), nil
	}
}

type memoryRecallTool struct {
	store       *memory.Store
	serverID    string
	defaultTopN int
}

func (t *memoryRecallTool) Name() string { return "memory_recall" }
func (t *memoryRecallTool) Description() string {
	return "Search long-term memory for relevant facts. " +
		"Call this proactively when the topic might connect to something already saved, " +
		"and before calling memory_save to check for duplicates."
}
func (t *memoryRecallTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {"type": "string", "description": "Search query."},
            "top_n": {"type": "integer", "description": "Max results to return."}
        },
        "required": ["query"]
    }`)
}
func (t *memoryRecallTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Query string `json:"query"`
		TopN  int    `json:"top_n"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.TopN == 0 {
		p.TopN = t.defaultTopN
	}
	// Tool-invoked recall uses threshold 0: the LLM explicitly asked, don't filter.
	rows, err := t.store.Recall(ctx, p.Query, t.serverID, p.TopN, 0)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "No memories found.", nil
	}
	var sb strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&sb, "[%s] (importance: %.1f) %s\n", r.ID, r.Importance, r.Content)
	}
	return sb.String(), nil
}

type memoryForgetTool struct {
	store    *memory.Store
	serverID string
}

func (t *memoryForgetTool) Name() string { return "memory_forget" }
func (t *memoryForgetTool) Description() string {
	return "Soft-delete a memory so it no longer appears in searches."
}
func (t *memoryForgetTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "memory_id": {"type": "string", "description": "ID of the memory to forget."}
        },
        "required": ["memory_id"]
    }`)
}
func (t *memoryForgetTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		MemoryID string `json:"memory_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if err := t.store.Forget(ctx, t.serverID, p.MemoryID); err != nil {
		if errors.Is(err, memory.ErrMemoryNotFound) {
			return "Memory not found.", nil
		}
		return "", err
	}
	return "Memory forgotten.", nil
}

type replyTool struct {
	reg           *Registry
	send          SendFunc
	maxReplyParts int
	unsentReply   string   // reply of which Discord accepted only the first parts
	unsentParts   []string // the parts of unsentReply still to be sent
}

func (t *replyTool) Name() string { return ToolNameReply }
func (t *replyTool) Description() string {
	return "Send a text reply to the Discord channel. " +
		"A step whose only call is this one ends your turn, so make any other call you still need (web_search, web_fetch, search_messages, generate_image, schedule_task, react, memory_save) before it or in the same step."
}
func (t *replyTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "content": {"type": "string", "description": "The message content to send."}
        },
        "required": ["content"]
    }`)
}
func (t *replyTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	// Suppress stage directions passed through the reply tool (e.g. <IDLE/>, (silence)).
	if IsStageDirection(p.Content) {
		return "Replied.", nil
	}
	// Guardrail: cap replies per turn to prevent runaway loops while still
	// allowing a status message followed by the real answer (max 2).
	if t.reg.ReplyCount >= 2 {
		return "Reply limit reached for this turn.", nil
	}
	// Suppress exact duplicate of the previous reply — the LLM sometimes
	// re-emits the same content in the post-reply iteration.
	if t.reg.ReplyCount > 0 && p.Content == t.reg.ReplyText {
		return "Replied.", nil
	}
	// A second reply is only legitimate after web_fetch (status message, then
	// the answer). Otherwise the model is re-sending a reworded copy of its
	// first reply, which shows up as a near-duplicate Discord message.
	if t.reg.ReplyCount > 0 && !t.reg.WebFetchCalled {
		return "Reply already sent in this turn. Do not send another reply.", nil
	}
	content, parts := t.unsentReply, t.unsentParts
	if len(parts) == 0 {
		content, parts = p.Content, FormatForDiscord(p.Content, 2000, t.maxReplyParts)
	}
	for i, part := range parts {
		if err := t.send(part); err != nil {
			if i == 0 && len(t.unsentParts) == 0 {
				return "", err
			}
			t.unsentReply, t.unsentParts = content, parts[i:]
			return "", fmt.Errorf("only the start of the reply was posted, call reply again to post the rest: %w", err)
		}
	}
	t.unsentParts = nil
	t.reg.Replied = true
	t.reg.ReplyCount++
	t.reg.ReplyText = content
	t.reg.WebFetchCalled = false // a further reply needs a new web_fetch
	return "Replied.", nil
}

// IsStageDirection reports whether s is a stage direction like "(staying silent)",
// "[MLČÍM]", or "<IDLE/>" that the model sometimes emits as a non-reply.
// Discord markup such as <@id>, <#id>, <:emoji:id> or <t:ts> is a real reply, and
// so is a line with words outside its brackets, like "(1) beer, (2) wine (red)".
func IsStageDirection(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "\n") {
		return false
	}
	bracketed := (strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")")) ||
		(strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]"))
	return (bracketed && !hasTextOutsideBrackets(s)) ||
		(strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") && !strings.ContainsAny(s, "@#:"))
}

func hasTextOutsideBrackets(s string) bool {
	depth := 0
	for _, r := range s {
		switch {
		case r == '(' || r == '[':
			depth++
		case r == ')' || r == ']':
			depth = max(depth-1, 0)
		case depth == 0 && !unicode.IsSpace(r) && !unicode.IsPunct(r):
			return true
		}
	}
	return false
}

// SplitMessage splits s into chunks of at most limit UTF-16 code units,
// matching Discord's 2000-character limit which is measured in UTF-16 units.
// A chunk ends after a line break when one falls in its second half, else
// after a space, so words and short lines stay whole. A code block cut in two
// is closed in one chunk and reopened with its language in the next.
func SplitMessage(s string, limit int) []string {
	return splitMessage(s, limit, 0)
}

// splitMessage is SplitMessage that, when maxParts > 0, only takes a break
// after which the rest still fits in the remaining parts.
func splitMessage(s string, limit, maxParts int) []string {
	if block, _ := openBlock(s, len(s), ""); block != "" && cutAt(s, limit) < len(s) {
		s += "\n" + codeFence
	}
	var parts []string
	var part, block string
	for {
		fits := func(rest, block string) bool {
			return maxParts <= 0 || hardParts(rest, block, limit) <= maxParts-len(parts)-1
		}
		part, s, block = nextPart(s, block, limit, fits)
		parts = append(parts, part)
		if s == "" {
			return parts
		}
	}
}

// nextPart cuts the first part off s, which starts in the code block that the
// line block opens, or outside one when block is empty. It returns the part,
// the rest and the block the rest starts in. The part ends after the last line
// break in its second half, else after its last space, when fits accepts what
// is left, else at the limit.
func nextPart(s, block string, limit int, fits func(rest, block string) bool) (string, string, string) {
	room := limit - len(block)
	end := cutAt(s, room)
	if end == len(s) {
		return block + s, "", ""
	}
	if cutBlock, _ := openBlock(s, outsideBackticks(s, end), block); cutBlock != "" {
		end = cutAt(s, room-len("\n"+codeFence))
	}
	var breaks []int
	if i := strings.LastIndex(s[:end], "\n"); i >= end/2 {
		breaks = append(breaks, i+1)
	}
	if i := strings.LastIndex(s[:end], " "); i > 0 {
		breaks = append(breaks, i+1)
	}
	for _, b := range breaks {
		part, rest, restBlock := cutPart(s, block, b)
		if cutAt(part, limit) == len(part) && fits(rest, restBlock) {
			return part, rest, restBlock
		}
	}
	return cutPart(s, block, end)
}

// cutPart splits s at end, or before a code fence that end would tear apart or
// separate from its code, and closes a code block left open there.
func cutPart(s, block string, end int) (string, string, string) {
	end = outsideBackticks(s, end)
	restBlock, start := openBlock(s, end, block)
	if start > 0 && strings.HasPrefix(restBlock, strings.TrimRight(s[start:end], " \n")) {
		end, restBlock = start, ""
	}
	part, rest := block+s[:end], s[end:]
	if restBlock == "" {
		return part, rest, ""
	}
	if !strings.HasSuffix(part, "\n") {
		part += "\n"
	}
	if code := strings.TrimLeft(rest, "\n"); strings.HasPrefix(code, codeFence) {
		rest, restBlock = strings.TrimPrefix(code[len(codeFence):], "\n"), ""
	}
	return part + codeFence, rest, restBlock
}

// outsideBackticks moves end to the start of the run of backticks it would cut.
func outsideBackticks(s string, end int) int {
	if start := len(strings.TrimRight(s[:end], "`")); start > 0 && strings.HasPrefix(s[end:], "`") {
		return start
	}
	return end
}

// hardParts returns how many parts s needs when every cut is at the limit.
func hardParts(s, block string, limit int) int {
	n := 0
	for s != "" {
		_, s, block = nextPart(s, block, limit, func(string, string) bool { return false })
		n++
	}
	return n
}

// cutAt returns the byte length of the longest prefix of s that fits in limit
// UTF-16 code units, and at least one rune.
func cutAt(s string, limit int) int {
	units := 0
	for i, r := range s {
		units += utf16.RuneLen(r)
		if units > limit && i > 0 {
			return i
		}
	}
	return len(s)
}

// FormatForDiscord converts markdown tables to lists and splits s into at
// most maxParts chunks, breaking at line ends and spaces where the rest still
// fits. Text that does not fit is cut, and the last kept part gets one unit
// of room and a "…" so Discord users can see that content was cut off.
func FormatForDiscord(s string, limit int, maxParts int) []string {
	s = ConvertTables(s)
	parts := splitMessage(s, limit, maxParts)
	if len(parts) > maxParts {
		parts = SplitMessage(s, limit-1)
		slog.Warn("truncated SplitMessage output", "original_parts", len(parts))
		parts = parts[:maxParts]
		parts[maxParts-1] = strings.TrimRight(parts[maxParts-1], " \n") + "…"
	}
	return parts
}

// customEmojiRe matches Discord custom emoji markup like <:name:id> or <a:name:id>
// and captures the "name:id" portion.
var customEmojiRe = regexp.MustCompile(`^<a?:(\w+:\d+)>$`)

type reactTool struct {
	react   ReactFunc
	reacted *bool
}

func (t *reactTool) Name() string { return "react" }
func (t *reactTool) Description() string {
	return "Add an emoji reaction to the user's message."
}
func (t *reactTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "emoji": {"type": "string", "description": "The emoji to react with: a Unicode emoji or a server emoji tag like <:name:id>."}
        },
        "required": ["emoji"]
    }`)
}
func (t *reactTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Emoji string `json:"emoji"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	emoji := p.Emoji
	if m := customEmojiRe.FindStringSubmatch(emoji); m != nil {
		emoji = m[1]
	}
	if err := t.react(emoji); err != nil {
		return "", err
	}
	*t.reacted = true
	return "Reacted.", nil
}

// WebSearchDeps groups dependencies for the async web search tool.
// Pass nil to NewDefaultRegistry to omit web search from the registry.
type WebSearchDeps struct {
	DeliverResult  func(result string) // injects results back into agent
	LLM            *llm.Client
	Model          string
	Ctx            context.Context
	SearchWg       *sync.WaitGroup
	SearchRunning  *atomic.Bool
	TimeoutSeconds int
	SearchProvider string // "brave" | "glm"
	SearchAPIKey   string // Brave API key
}

type webSearchTool struct {
	deps         *WebSearchDeps
	searchCalled *bool
}

func (t *webSearchTool) Name() string { return ToolNameWebSearch }
func (t *webSearchTool) Description() string {
	return "Search the web for current information. You MUST call this tool to trigger a search — " +
		"results will not appear unless you explicitly invoke it. " +
		"After calling this tool, use the reply tool to tell the user you are searching (in their language)."
}
func (t *webSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {"type": "string", "description": "The search query."}
        },
        "required": ["query"]
    }`)
}
func (t *webSearchTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.Query == "" {
		return "Error: query is required", nil
	}
	if !t.deps.SearchRunning.CompareAndSwap(false, true) {
		return "A web search is already running, please wait for results.", nil
	}
	// Set only on the successful CAS path so processTurn's loop-break guard
	// fires exclusively when a new search was actually launched, not on a skip.
	*t.searchCalled = true

	t.deps.SearchWg.Add(1)
	go t.runSearch(p.Query)
	return fmt.Sprintf("Web search started for: %q — results will arrive shortly.", p.Query), nil
}

func (t *webSearchTool) runSearch(query string) {
	defer t.deps.SearchWg.Done()
	defer t.deps.SearchRunning.Store(false)

	ctx, cancel := context.WithTimeout(t.deps.Ctx, time.Duration(t.deps.TimeoutSeconds)*time.Second)
	defer cancel()

	result, err := t.search(ctx, query)
	if err != nil {
		slog.Error("web search failed", "error", err, "query", query)
		t.deps.DeliverResult(fmt.Sprintf("[SYSTEM:web_search_results]\nWeb search for %q failed: %s", query, err))
		return
	}
	t.deps.DeliverResult(fmt.Sprintf("[SYSTEM:web_search_results]\nSearch results for %q:\n\n%s", query, result))
}

func (t *webSearchTool) search(ctx context.Context, query string) (string, error) {
	if t.deps.SearchProvider == "brave" && t.deps.SearchAPIKey != "" {
		return newBraveClient(t.deps.SearchAPIKey).searchToMarkdown(ctx, query, 10)
	}

	messages := []llm.Message{
		{Role: "user", Content: fmt.Sprintf("Search the web for: %s\n\nReturn comprehensive results with titles, URLs, and detailed content summaries.", query)},
	}

	glmSearchSpec := json.RawMessage(`{"type":"web_search","web_search":{"enable":true,"search_result":true,"search_engine":"search_pro","content_size":"high"}}`)
	opts := &llm.ChatOptions{
		Provider:   "glm",
		Model:      t.deps.Model,
		ExtraTools: []json.RawMessage{glmSearchSpec},
	}

	choice, err := t.deps.LLM.Chat(ctx, messages, nil, opts)
	if err != nil {
		return "", err
	}
	return cmp.Or(choice.Message.Content, "No results found."), nil
}

// NewReplyOnlyRegistry creates a minimal registry with only the reply and react tools.
// Used for internal turns (e.g. web search result summarization) where the LLM
// should just summarize and reply without calling memory or search tools.
func NewReplyOnlyRegistry(send SendFunc, react ReactFunc, maxReplyParts int) *Registry {
	r := NewRegistry()
	r.Register(&replyTool{reg: r, send: send, maxReplyParts: maxReplyParts})
	r.Register(&reactTool{react: react, reacted: &r.Reacted})
	return r
}

// NewDefaultRegistry creates a registry with standard tools.
// If searchDeps is non-nil, the async web_search and web_fetch tools are also registered.
func NewDefaultRegistry(store *memory.Store, serverID string, dedupThreshold float64, defaultRecallLimit int, send SendFunc, react ReactFunc, searchDeps *WebSearchDeps, imageGenDeps *ImageGenDeps, maxReplyParts int) *Registry {
	r := NewRegistry()
	r.Register(&memorySaveTool{store: store, serverID: serverID, dedupThreshold: dedupThreshold})
	r.Register(&memoryRecallTool{store: store, serverID: serverID, defaultTopN: defaultRecallLimit})
	r.Register(&memoryForgetTool{store: store, serverID: serverID})
	r.Register(&replyTool{reg: r, send: send, maxReplyParts: maxReplyParts})
	r.Register(&reactTool{react: react, reacted: &r.Reacted})
	if searchDeps != nil {
		r.Register(&webSearchTool{deps: searchDeps, searchCalled: &r.WebSearchCalled})
		r.Register(&webFetchTool{timeoutSeconds: searchDeps.TimeoutSeconds})
	}
	if imageGenDeps != nil {
		r.Register(&imageGenTool{deps: imageGenDeps, imageCalled: &r.ImageGenCalled})
		if imageGenDeps.VisualStore != nil && imageGenDeps.ServerID != "" {
			r.Register(&visualMemorySaveTool{
				store:           imageGenDeps.VisualStore,
				serverID:        imageGenDeps.ServerID,
				channelID:       imageGenDeps.SourceChannelID,
				messageID:       imageGenDeps.SourceMessageID,
				sourceImageURLs: imageGenDeps.SourceImageURLs,
			})
			r.Register(&visualMemoryRecallTool{store: imageGenDeps.VisualStore, serverID: imageGenDeps.ServerID})
		}
	}
	return r
}

// NewMemoryOnlyRegistry creates a registry with only memory_save and memory_recall.
// Used by the background memory extraction pass.
func NewMemoryOnlyRegistry(store *memory.Store, serverID string, dedupThreshold float64, defaultRecallLimit int) *Registry {
	r := NewRegistry()
	r.Register(&memorySaveTool{store: store, serverID: serverID, dedupThreshold: dedupThreshold})
	r.Register(&memoryRecallTool{store: store, serverID: serverID, defaultTopN: defaultRecallLimit})
	return r
}
