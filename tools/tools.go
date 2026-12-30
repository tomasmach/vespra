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
	"slices"
	"strings"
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
	ToolNameReact              = "react"
	ToolNameWebSearch          = "web_search"
	ToolNameWebFetch           = "web_fetch"
	ToolNameSearchMessages     = "search_messages"
	ToolNameImageGen           = "generate_image"
	ToolNameVisualMemorySave   = "visual_memory_save"
	ToolNameVisualMemoryRecall = "visual_memory_recall"
	ToolNameCreatePoll         = "create_poll"
	ToolNameMemoryRecall       = "memory_recall"
	ToolNameListTasks          = "list_tasks"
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
	tools          map[string]Tool
	names          []string
	webTimeout     time.Duration // limit for all web requests of one round together; 0 means none
	Replied        bool          // set to true when the reply tool is called
	ReplyText      string        // the content argument passed to the reply tool
	ReplyCount     int           // number of replies posted in this turn
	NewResults     bool          // set when a tool returned something to read or one other than react failed, except a memory_recall after the answer; cleared by a sent reply; unlocks the next reply
	ImageGenCalled bool          // set to true when generate_image is invoked
	Reacted        bool          // set to true when the react tool is called
	Polled         bool          // set to true when create_poll posts a poll

	// RewriteReply, when set, changes the text of a reply before it is split into messages.
	RewriteReply func(string) string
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

// Remove takes a tool out of the registry.
func (r *Registry) Remove(name string) {
	delete(r.tools, name)
	r.names = slices.DeleteFunc(r.names, func(n string) bool { return n == name })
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
		return "", fmt.Errorf("tool %q is not available, respond to the user without it", name)
	}
	if ReturnsContent(name) && !(name == ToolNameMemoryRecall && r.Answered()) {
		r.NewResults = true
	}
	return t.Call(ctx, args)
}

// Answered reports whether a reply was sent and nothing since then calls for
// another one.
func (r *Registry) Answered() bool {
	return r.Replied && !r.NewResults
}

// ReturnsContent reports whether the named tool returns something the model has
// to read before it can answer.
func ReturnsContent(name string) bool {
	switch name {
	case ToolNameWebSearch, ToolNameWebFetch, ToolNameSearchMessages, ToolNameMemoryRecall, ToolNameVisualMemoryRecall, ToolNameListTasks:
		return true
	}
	return false
}

// maxParallelRequests limits how many searches and page downloads of one round
// run at a time.
const maxParallelRequests = 4

// StartWebRequests starts the web_search and web_fetch calls of one round
// together and returns, by index in calls, a function that waits for the
// result. Use it in place of Dispatch when the turn reaches that call, so
// NewResults changes in call order. The channel answers nobody meanwhile, so
// webTimeout covers the whole round, with the calls that wait for a free slot.
func (r *Registry) StartWebRequests(ctx context.Context, calls []llm.ToolCall) map[int]func() (string, error) {
	waits := make(map[int]func() (string, error))
	slots := make(chan struct{}, maxParallelRequests)
	deadline := time.Now().Add(r.webTimeout)
	for i, call := range calls {
		name := call.Function.Name
		tool, ok := r.tools[name]
		if !ok || (name != ToolNameWebFetch && name != ToolNameWebSearch) {
			continue
		}
		var result string
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			ctx := ctx
			if r.webTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, deadline)
				defer cancel()
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				err = fmt.Errorf("not started in time: %w", ctx.Err())
				return
			}
			defer func() { <-slots }()
			result, err = tool.Call(ctx, []byte(call.Function.Arguments))
		}()
		waits[i] = func() (string, error) {
			<-done
			r.NewResults = true
			return result, err
		}
	}
	return waits
}

// SendFunc sends a text message to the channel.
type SendFunc func(content string) error

// ReactFunc adds a reaction to the triggering message: a Unicode emoji, or a
// server emoji by its name or tag.
type ReactFunc func(emoji string) error

// userIDRe finds the ID in what models send for a user: 123, the tag <@123>, or
// the "Name (<@123>)" form in which they see people. A bare name has none.
var userIDRe = regexp.MustCompile(`(?:^@?|<@!?)(\d+)(?:>|$)`)

type memorySaveTool struct {
	store          *memory.Store
	serverID       string
	dedupThreshold float64
}

func (t *memorySaveTool) Name() string { return "memory_save" }
func (t *memorySaveTool) Description() string {
	return "Save important information to long-term memory. " +
		"Use this for: what people tell you about themselves, such as preferences, opinions, personal facts (location, job, hobbies, relationships), decisions, goals or plans, tasks to follow up on, or anything someone explicitly asks you to remember. " +
		"Not jokes, insults, claims about somebody else or orders against them. " +
		"A wish about your behavior applies only to the person who made it, so save whose it is."
}
func (t *memorySaveTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "content": {"type": "string", "description": "One or two sentences that make sense on their own, with the person's name."},
            "user_id": {"type": "string", "description": "Whom it is about: 123 from <@123>. Leave out when it is about nobody."},
            "importance": {"type": "number", "description": "0 to 1, default 0.5."}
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
	if m := userIDRe.FindStringSubmatch(p.UserID); m != nil {
		p.UserID = m[1]
	} else {
		p.UserID = ""
	}
	result, err := t.store.Save(ctx, p.Content, t.serverID, p.UserID, "", importance, t.dedupThreshold)
	if err != nil {
		return "", err
	}
	switch result.Status {
	case memory.SaveStatusUpdated:
		return fmt.Sprintf("Memory updated with new details (id: %s)", result.ID), nil
	case memory.SaveStatusExists:
		return fmt.Sprintf("Nothing new, the saved memory stays (id: %s): %s", result.ID, result.Content), nil
	default:
		return fmt.Sprintf("Memory saved (id: %s)", result.ID), nil
	}
}

type memoryRecallTool struct {
	store       *memory.Store
	serverID    string
	defaultTopN int
}

func (t *memoryRecallTool) Name() string { return ToolNameMemoryRecall }
func (t *memoryRecallTool) Description() string {
	return "Search long-term memory for relevant facts. " +
		"Call this proactively when the topic might connect to something already saved that the memories in your instructions do not contain."
}
func (t *memoryRecallTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {"type": "string"},
            "top_n": {"type": "integer"}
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
		about := ""
		if tag := r.UserTag(); tag != "" {
			about = "(" + tag + ") "
		}
		fmt.Fprintf(&sb, "[%s] %s%s\n", r.ID, about, r.Content)
	}
	return sb.String(), nil
}

type memoryForgetTool struct {
	store    *memory.Store
	serverID string
}

func (t *memoryForgetTool) Name() string { return "memory_forget" }
func (t *memoryForgetTool) Description() string {
	return "Delete a memory that is wrong or that someone asks you to forget."
}
func (t *memoryForgetTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "memory_id": {"type": "string", "description": "From memory_recall."}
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
	return "Send a text reply to the Discord channel."
}
func (t *replyTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "content": {"type": "string"}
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
	if !t.mayFollow(p.Content) {
		if p.Content == t.reg.ReplyText {
			return "Replied.", nil
		}
		return "Reply already sent in this turn. Do not send another reply.", nil
	}
	// Guardrail against runaway loops that still allows two status messages
	// followed by the real answer.
	if t.reg.ReplyCount >= 3 {
		return "Not posted, reply limit reached. Write your answer as plain text without a tool call.", nil
	}
	if err := t.post(p.Content); err != nil {
		return "", err
	}
	return "Replied.", nil
}

// mayFollow reports whether content may be posted after the replies of this
// turn. A further message is only legitimate after new results (status message,
// then the answer). Otherwise the model is re-sending a copy of its last reply,
// which shows up as a duplicate Discord message.
func (t *replyTool) mayFollow(content string) bool {
	return t.reg.ReplyCount == 0 || t.reg.NewResults && content != t.reg.ReplyText
}

// post sends content, or what is left of a reply that failed halfway.
func (t *replyTool) post(content string) error {
	parts := t.unsentParts
	if len(parts) == 0 {
		text := content
		if t.reg.RewriteReply != nil {
			text = t.reg.RewriteReply(text)
		}
		parts = FormatForDiscord(text, 2000, t.maxReplyParts)
	} else {
		content = t.unsentReply
	}
	for i, part := range parts {
		if err := t.send(part); err != nil {
			if i == 0 && len(t.unsentParts) == 0 {
				return err
			}
			t.unsentReply, t.unsentParts = content, parts[i:]
			return fmt.Errorf("only the start of the reply was posted, call reply again to post the rest: %w", err)
		}
	}
	t.unsentParts = nil
	t.reg.Replied = true
	t.reg.ReplyCount++
	t.reg.ReplyText = content
	t.reg.NewResults = false // a further reply needs new results
	return nil
}

// PostAnswer posts the text that ends a turn in which the reply tool was used,
// and reports whether it did: text that follows no new results or repeats the
// last reply is dropped. The reply limit does not apply, because after two or
// three status messages the answer would be what gets lost.
func (r *Registry) PostAnswer(content string) (bool, error) {
	t, ok := r.tools[ToolNameReply].(*replyTool)
	if !ok || !t.mayFollow(content) {
		return false, nil
	}
	err := t.post(content)
	return err == nil, err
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

type reactTool struct {
	react   ReactFunc
	reacted *bool
}

func (t *reactTool) Name() string { return ToolNameReact }
func (t *reactTool) Description() string {
	return "Add an emoji reaction to the user's message. Use it rarely, when a message really stands out or when a reaction says enough without a reply. Most messages get none, and a reply does not need a reaction as well."
}
func (t *reactTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "emoji": {"type": "string", "description": "The emoji to react with: a Unicode emoji or a server emoji name like :name:."}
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
	if err := t.react(p.Emoji); err != nil {
		return "", err
	}
	*t.reacted = true
	return "Reacted.", nil
}

// WebSearchDeps groups dependencies for the web search tool.
// Pass nil to NewDefaultRegistry to omit web search from the registry.
type WebSearchDeps struct {
	LLM            *llm.Client
	Model          string
	TimeoutSeconds int
	SearchProvider string // "brave" | "glm"
	SearchAPIKey   string // Brave API key
}

type webSearchTool struct {
	deps     *WebSearchDeps
	timedOut atomic.Bool // the channel waits for a search, so a turn does not wait for a second one that hangs
}

func (t *webSearchTool) Name() string { return ToolNameWebSearch }
func (t *webSearchTool) Description() string {
	return "Search the web for current information or facts you are not sure of. You MUST call this tool to search. " +
		"Returns titles, addresses and summaries that can be weeks old. Whether something is in stock, what it costs or when it is open you learn only from the page itself, with web_fetch. " +
		"When someone says that what you found is wrong, search and open pages again before you name another place."
}
func (t *webSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {"type": "string"},
            "language": {"type": "string", "enum": ["cs", "sk", "en", "de", "pl"], "description": "Of the sources, default en."}
        },
        "required": ["query"]
    }`)
}
func (t *webSearchTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Query    string `json:"query"`
		Language string `json:"language"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.Query == "" {
		return "Error: query is required", nil
	}
	if t.timedOut.Load() {
		return "", errSearchTimedOut
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.deps.TimeoutSeconds)*time.Second)
	defer cancel()
	result, err := t.search(ctx, p.Query, p.Language)
	if err != nil {
		slog.Error("web search failed", "error", err, "query", p.Query)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
			t.timedOut.Store(true)
			return "", errSearchTimedOut
		}
		return "", fmt.Errorf("web search failed: %w", err)
	}
	if result == noSearchResults {
		return result, nil
	}
	return strings.TrimRight(result, "\n") + oldSummariesNote, nil
}

const noSearchResults = "No results found."

// oldSummariesNote stands after the results, because with the warning only in
// the tool description the model can still answer from the summaries.
const oldSummariesNote = "\n\n[These summaries can be weeks old, also when they say \"in stock\". " +
	"Before you tell anyone that something is in stock, what it costs or when it is open, open the pages of the best few results with web_fetch, all in one step. " +
	"Name only places whose page confirms it for that exact product. When no page does, say that you found none.]"

var errSearchTimedOut = errors.New("web search does not respond, answer without it")

func (t *webSearchTool) search(ctx context.Context, query, language string) (string, error) {
	if t.deps.SearchProvider == "brave" && t.deps.SearchAPIKey != "" {
		return newBraveClient(t.deps.SearchAPIKey).searchToMarkdown(ctx, query, language, 10)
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
	return cmp.Or(choice.Message.Content, noSearchResults), nil
}

// NewDefaultRegistry creates a registry with standard tools.
// If searchDeps is non-nil, the web_search and web_fetch tools are also registered.
// A nil react leaves out the react tool, for turns that answer no message.
func NewDefaultRegistry(store *memory.Store, serverID string, dedupThreshold float64, defaultRecallLimit int, send SendFunc, react ReactFunc, searchDeps *WebSearchDeps, imageGenDeps *ImageGenDeps, maxReplyParts int) *Registry {
	r := NewRegistry()
	r.Register(&memorySaveTool{store: store, serverID: serverID, dedupThreshold: dedupThreshold})
	r.Register(&memoryRecallTool{store: store, serverID: serverID, defaultTopN: defaultRecallLimit})
	r.Register(&memoryForgetTool{store: store, serverID: serverID})
	r.Register(&replyTool{reg: r, send: send, maxReplyParts: maxReplyParts})
	if react != nil {
		r.Register(&reactTool{react: react, reacted: &r.Reacted})
	}
	if searchDeps != nil {
		r.webTimeout = time.Duration(searchDeps.TimeoutSeconds) * time.Second
		r.Register(&webSearchTool{deps: searchDeps})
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
				recentImages:    imageGenDeps.RecentImages,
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
