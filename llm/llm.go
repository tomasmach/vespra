// Package llm provides an HTTP client for the Experiential Labs gateway and
// OpenRouter (OpenAI Chat Completions API) for chat completions and embeddings.
package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tomasmach/vespra/config"
)

type Message struct {
	Role         string        `json:"role"`
	Content      string        `json:"-"` // use MarshalJSON/UnmarshalJSON
	ContentParts []ContentPart `json:"-"` // use MarshalJSON
	ToolCallID   string        `json:"tool_call_id,omitempty"`
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	Refusal      string        `json:"-"` // set only on API responses; never sent back
	FixedLen     int           `json:"-"` // bytes at the start of a system message's Content that stay the same between turns
	MediaNote    *MediaNote    `json:"-"`
}

// MediaNote is a description of a message's images that is written in the
// background and is not in the message's content yet. Text may be read only
// after Ready is closed; it is empty when the description failed.
type MediaNote struct {
	SourceURLs []string
	Ready      chan struct{}
	Text       string
}

// MarshalJSON serializes content as a string when no image parts are present,
// or as a content-part array when images are included (OpenAI vision format).
func (m Message) MarshalJSON() ([]byte, error) {
	type fields Message
	if len(m.ContentParts) > 0 {
		return json.Marshal(struct {
			fields
			Content []ContentPart `json:"content"`
		}{fields(m), m.ContentParts})
	}
	return json.Marshal(struct {
		fields
		Content string `json:"content,omitempty"`
	}{fields(m), m.Content})
}

// UnmarshalJSON decodes a message from JSON, handling string content from API responses.
func (m *Message) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id,omitempty"`
		ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
		Refusal    string          `json:"refusal,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	m.ToolCallID = raw.ToolCallID
	m.ToolCalls = raw.ToolCalls
	m.Refusal = raw.Refusal
	if len(raw.Content) > 0 {
		var s string
		if err := json.Unmarshal(raw.Content, &s); err == nil {
			m.Content = s
		}
	}
	return nil
}

// ContentPart is a single element in a multimodal message content array.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
	VideoURL *VideoURL `json:"video_url,omitempty"`

	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// CacheControl on a text part asks the provider to cache the request up to the
// end of that part.
type CacheControl struct {
	Type string `json:"type"`
}

// ImageURL holds the URL for an image content part. SourceURL is where the
// image was downloaded from when URL is a data URL; it is never sent.
type ImageURL struct {
	URL       string `json:"url"`
	SourceURL string `json:"-"`
}

// VideoURL holds the URL for a video content part.
type VideoURL struct {
	URL string `json:"url"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolDefinition struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type ChatResponse struct {
	ID       string          `json:"id"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Choices  []Choice        `json:"choices"`
	Usage    Usage           `json:"usage"`
	Error    json.RawMessage `json:"error"` // sent instead of choices when the request failed after a 200 status
}

type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	PromptTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokens        int `json:"completion_tokens"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type Choice struct {
	Message            Message         `json:"message"`
	FinishReason       string          `json:"finish_reason"`
	NativeFinishReason string          `json:"native_finish_reason"`
	Error              json.RawMessage `json:"error,omitempty"` // provider error reported inside a 200 response

	// Response-level metadata copied from ChatResponse for diagnostics.
	GenerationID string `json:"-"`
	Model        string `json:"-"`
	Provider     string `json:"-"`
	Usage        Usage  `json:"-"`
}

// failed reports whether the provider returned an error instead of an answer.
func (c Choice) failed() bool {
	return isError(c.Error) && c.Message.Content == "" && len(c.Message.ToolCalls) == 0
}

func isError(field json.RawMessage) bool {
	return len(field) > 0 && string(field) != "null"
}

// LogAttrs returns response metadata for diagnosing empty or failed completions.
func (c Choice) LogAttrs() []any {
	return []any{
		"generation_id", c.GenerationID,
		"model", c.Model,
		"provider", c.Provider,
		"finish_reason", c.FinishReason,
		"native_finish_reason", c.NativeFinishReason,
		"content_len", len(c.Message.Content),
		"tool_calls", len(c.Message.ToolCalls),
		"refusal", c.Message.Refusal,
		"error", string(c.Error),
		"prompt_tokens", c.Usage.PromptTokens,
		"cached_tokens", c.Usage.PromptTokensDetails.CachedTokens,
		"cache_write_tokens", c.Usage.PromptTokensDetails.CacheWriteTokens,
		"completion_tokens", c.Usage.CompletionTokens,
		"reasoning_tokens", c.Usage.CompletionTokensDetails.ReasoningTokens,
	}
}

// ChatOptions allows per-request provider and model overrides.
// A nil pointer or zero value means "use global defaults".
type ChatOptions struct {
	Provider   string            // "explabs" | "openrouter" | "glm" | "fireworks" | "" (use global)
	Model      string            // override model name; "" = use global
	ExtraTools []json.RawMessage // raw tool objects sent instead of the function tools (e.g. GLM native tools)
	MaxTokens  int               // max_tokens cap for this request; 0 means no cap
	// ReasoningEffort is sent as reasoning_effort ("low", "medium", ...);
	// "" leaves the model default. Ignored for vision, GLM and Fireworks requests.
	ReasoningEffort string
	// SingleUse says that no later request starts the same way, so Claude is not
	// asked to cache it: writing to the cache costs more than reading the text.
	SingleUse bool
}

const (
	explabsBaseURL    = "https://api.experientiallabs.ai/api/v1"
	openRouterBaseURL = "https://openrouter.ai/api/v1"
)

// explabsClaudeHosts are the hosts the Experiential Labs gateway should run
// Claude on, best first. The first one caches no prompts, and a request that
// asks for caching goes to the second unless it names the first.
var explabsClaudeHosts = []string{"experiential_cloud", "anthropic"}

type Client struct {
	cfgStore       *config.Store
	httpClient     *http.Client
	explabsBaseURL string // for testing: overrides explabsBaseURL
	openRouterURL  string // for testing: overrides openRouterBaseURL

	mu         sync.Mutex
	imageInput map[string]*imageInputLookup // keyed by API base and model
}

type imageInputLookup struct {
	done       chan struct{}
	sees       bool
	retryAfter time.Time
}

func New(cfgStore *config.Store) *Client {
	return &Client{
		httpClient: newHTTPClient(),
		cfgStore:   cfgStore,
		imageInput: make(map[string]*imageInputLookup),
	}
}

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 5 * time.Second, PingTimeout: 15 * time.Second}
	return &http.Client{Transport: transport}
}

// route is the endpoint, key and model a chat request goes to.
type route struct {
	apiBase string
	apiKey  string
	model   string
	explabs bool // the Experiential Labs gateway, not an address set in its place
}

// defaultRoute is where requests go that name no provider of their own.
func (c *Client) defaultRoute() route {
	cfg := c.cfgStore.Get().LLM
	if cfg.Provider == "openrouter" {
		return route{apiBase: cmp.Or(c.openRouterURL, openRouterBaseURL), apiKey: cfg.OpenRouterKey}
	}
	return route{apiBase: cmp.Or(cfg.BaseURL, explabsBaseURL), apiKey: cfg.ExplabsKey, explabs: cfg.BaseURL == ""}
}

// mainRoute resolves where a main chat request goes, applying the per-request
// provider and model overrides in opts.
func (c *Client) mainRoute(opts *ChatOptions) route {
	cfg := c.cfgStore.Get().LLM
	r := c.defaultRoute()
	r.model = cfg.Model
	if opts == nil {
		return r
	}
	switch opts.Provider {
	case "explabs":
		r.apiBase = cmp.Or(c.explabsBaseURL, explabsBaseURL)
		r.apiKey = cfg.ExplabsKey
		r.explabs = true
	case "openrouter":
		r.explabs = false
		r.apiBase = cmp.Or(c.openRouterURL, openRouterBaseURL)
		r.apiKey = cfg.OpenRouterKey
	case "glm":
		r.explabs = false
		r.apiBase = cfg.GLMBaseURL
		r.apiKey = cfg.GLMKey
		// Only reset the model when the global model is not a GLM model,
		// to avoid sending e.g. a gateway model name to the GLM API.
		if !strings.HasPrefix(r.model, "glm-") {
			r.model = "glm-4.7"
		}
	case "fireworks":
		r.explabs = false
		r.apiBase = cfg.FireworksBaseURL
		r.apiKey = cfg.FireworksKey
	}
	if opts.Model != "" {
		r.model = opts.Model
	}
	return r
}

// visionRoute resolves where requests for the configured vision model go: the
// default provider's endpoint and key, or VisionBaseURL, which uses the GLM
// key when it matches the GLM base.
func (c *Client) visionRoute() route {
	cfg := c.cfgStore.Get().LLM
	r := c.defaultRoute()
	r.model = cfg.VisionModel
	if cfg.VisionBaseURL != "" {
		r.apiBase = cfg.VisionBaseURL
		if cfg.VisionBaseURL == cfg.GLMBaseURL {
			r.apiKey = cfg.GLMKey
		}
	}
	return r
}

// SeesImages reports whether the main chat model for opts takes image input.
// Chat then sends it images directly in every step of a turn instead of
// routing them to the vision model.
func (c *Client) SeesImages(ctx context.Context, opts *ChatOptions) bool {
	return c.seesImages(ctx, c.mainRoute(opts))
}

// LookUpImageSupport asks for the image support of every configured chat model
// ahead of time, so the first turn with an image does not wait for the
// endpoint's model list.
func (c *Client) LookUpImageSupport(ctx context.Context) {
	c.SeesImages(ctx, nil)
	for _, agent := range c.cfgStore.Get().Agents {
		c.SeesImages(ctx, &ChatOptions{Provider: agent.Provider, Model: agent.Model})
	}
}

var failedLookupMemory = time.Minute

// seesImages reports whether the model behind r takes image input, according
// to the endpoint's model list. Answers are cached per API base and model, and
// callers that ask at the same time share one lookup. GLM and Fireworks publish
// no such metadata, and a failed lookup counts as no for failedLookupMemory, so
// media then goes through the vision model.
func (c *Client) seesImages(ctx context.Context, r route) bool {
	cfg := c.cfgStore.Get().LLM
	if r.apiBase == "" || r.apiBase == cfg.GLMBaseURL || r.apiBase == cfg.FireworksBaseURL {
		return false
	}
	key := r.apiBase + " " + r.model
	c.mu.Lock()
	lookup := c.imageInput[key]
	if lookup == nil || !lookup.retryAfter.IsZero() && time.Now().After(lookup.retryAfter) {
		lookup = &imageInputLookup{done: make(chan struct{})}
		c.imageInput[key] = lookup
		go c.lookUpImageInput(context.WithoutCancel(ctx), r, lookup)
	}
	c.mu.Unlock()
	select {
	case <-lookup.done:
		return lookup.sees
	case <-ctx.Done():
		return false
	}
}

func (c *Client) lookUpImageInput(ctx context.Context, r route, lookup *imageInputLookup) {
	defer close(lookup.done)
	sees, err := c.fetchImageInput(ctx, r)
	if err != nil {
		slog.Warn("model metadata lookup failed; media goes through the vision model", "model", r.model, "error", err)
		c.mu.Lock()
		lookup.retryAfter = time.Now().Add(failedLookupMemory)
		c.mu.Unlock()
		return
	}
	slog.Info("model image input", "model", r.model, "base_url", r.apiBase, "sees_images", sees)
	lookup.sees = sees
}

// fetchImageInput reads the model's input modalities from the endpoint's
// /models list, matching the model by id or canonical slug. A 404 or a model
// missing from the list (e.g. a custom base_url) counts as no image input.
// The gateway's list is large and takes several seconds to arrive.
func (c *Client) fetchImageInput(ctx context.Context, r route) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.apiBase+"/models", nil)
	if err != nil {
		return false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			CanonicalSlug string `json:"canonical_slug"`
			Architecture  struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return false, fmt.Errorf("decode response: %w", err)
	}
	for _, m := range list.Data {
		if m.ID == r.model || m.CanonicalSlug == r.model {
			return slices.Contains(m.Architecture.InputModalities, "image"), nil
		}
	}
	return false, nil
}

func (c *Client) Chat(ctx context.Context, messages []Message, tools []ToolDefinition, opts *ChatOptions) (Choice, error) {
	cfg := c.cfgStore.Get().LLM
	r := c.mainRoute(opts)

	last := len(messages) - 1
	vision := false
	// Video in the current message still goes to the vision model, the only
	// one that can watch it.
	videoForVision := cfg.VisionModel != "" && last >= 0 &&
		slices.ContainsFunc(messages[last].ContentParts, func(p ContentPart) bool { return p.Type == "video_url" })
	switch {
	case !messagesHaveImages(messages):
	case !videoForVision && c.seesImages(ctx, r):
		// The main model sees the images itself, in every step of the turn.
		// Only video, which it cannot take, is replaced by a note.
		messages = stripMedia(messages, true)
	case len(messages[last].ContentParts) > 0 && cfg.VisionModel != "":
		vision = true
		// Vision model takes priority over per-agent provider.
		r = c.visionRoute()
		// Strip stale media from older history messages — only the current
		// message needs its content parts; re-sending old base64 blobs wastes
		// tokens and may confuse the vision model.
		if last > 0 && messagesHaveImages(messages[:last]) {
			stripped := stripMedia(messages[:last], false)
			messages = append(stripped, messages[last])
		}
	default:
		messages = stripMedia(messages, false)
	}

	choice, err := c.complete(ctx, r, messages, tools, opts, vision)
	var refused *refusedError
	if !vision && messagesHaveImages(messages) && errors.As(err, &refused) && refused.maybeForContent() {
		slog.Warn("request with images refused, asking once more without them", "error", err)
		return c.complete(ctx, r, stripMedia(messages, false), tools, opts, vision)
	}
	return choice, err
}

// ChatWithImages sends one request without tools whose images have to be seen:
// to the main chat model when it takes images, otherwise to the vision model.
// Unlike Chat it never asks without the images.
func (c *Client) ChatWithImages(ctx context.Context, messages []Message, opts *ChatOptions) (Choice, error) {
	r := c.mainRoute(opts)
	vision := !c.seesImages(ctx, r)
	if vision {
		r = c.visionRoute()
	}
	return c.complete(ctx, r, messages, nil, opts, vision)
}

// refusedError is an answer that sending the same request again would not change.
type refusedError struct {
	status int
	body   string
}

func (e *refusedError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }

func (e *refusedError) maybeForContent() bool {
	return e.status == http.StatusBadRequest || e.status == http.StatusRequestEntityTooLarge || e.status == http.StatusUnprocessableEntity
}

// complete sends one chat completion request to r and returns the first choice.
// A provider can report a passing failure inside a successful response or drop
// the connection in the middle of it. post cannot see either, so such a request
// is sent once more.
// vision marks a request to the vision model, which gets no reasoning effort
// and no cache breakpoints, because no later request starts the same way.
func (c *Client) complete(ctx context.Context, r route, messages []Message, tools []ToolDefinition, opts *ChatOptions, vision bool) (Choice, error) {
	cfg := c.cfgStore.Get().LLM
	claude := strings.Contains(r.model, "claude") && !vision
	if claude && !r.explabs && (opts == nil || !opts.SingleUse) {
		messages = withCacheBreakpoints(messages)
	}
	body := map[string]any{
		"model":    r.model,
		"messages": messages,
	}
	if claude && r.explabs {
		body["provider"] = map[string]any{"order": explabsClaudeHosts}
	}
	if opts != nil && opts.MaxTokens > 0 {
		body["max_tokens"] = opts.MaxTokens
	}
	if opts != nil && opts.ReasoningEffort != "" && !vision && r.apiBase != cfg.GLMBaseURL && r.apiBase != cfg.FireworksBaseURL {
		body["reasoning_effort"] = opts.ReasoningEffort
	}

	// GLM vision models don't support function-calling tools alongside
	// multimodal content. Omit tools when the request goes to GLM with images.
	glmVision := cfg.GLMBaseURL != "" && r.apiBase == cfg.GLMBaseURL && messagesHaveImages(messages)

	if !glmVision {
		if opts != nil && len(opts.ExtraTools) > 0 {
			body["tools"] = opts.ExtraTools
		} else if len(tools) > 0 {
			body["tools"] = tools
		}
	}

	choice, err := c.requestChoice(ctx, r, body)
	if !errors.Is(err, errNoChoices) && !errors.Is(err, errInterrupted) && !choice.failed() {
		return choice, err
	}
	slog.Warn("no answer in a successful llm response, retrying once", append(choice.LogAttrs(), "request_error", err)...)
	select {
	case <-time.After(retryDelays[0]):
	case <-ctx.Done():
		return choice, err
	}
	choice, err = c.requestChoice(ctx, r, body)
	if err == nil && choice.failed() {
		err = fmt.Errorf("provider error: %.512s", choice.Error)
	}
	return choice, err
}

// withCacheBreakpoints returns a copy of messages that asks for two cached
// prefixes, because Claude caches only what a request marks: the instructions
// that stay the same between turns, and everything up to the last text for the
// next step of this turn. The marks go on text parts, the only kind OpenRouter
// documents them for.
func withCacheBreakpoints(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	mark := &CacheControl{Type: "ephemeral"}
	out := slices.Clone(messages)
	if first := &out[0]; first.FixedLen > 0 && first.FixedLen <= len(first.Content) {
		parts := []ContentPart{{Type: "text", Text: first.Content[:first.FixedLen], CacheControl: mark}}
		if rest := first.Content[first.FixedLen:]; rest != "" {
			parts = append(parts, ContentPart{Type: "text", Text: rest})
		}
		first.ContentParts = parts
	}
	last := &out[len(out)-1]
	if len(last.ContentParts) == 0 && last.Content != "" {
		last.ContentParts = []ContentPart{{Type: "text", Text: last.Content}}
	}
	last.ContentParts = slices.Clone(last.ContentParts)
	for i := len(last.ContentParts) - 1; i >= 0; i-- {
		if last.ContentParts[i].Text != "" {
			last.ContentParts[i].CacheControl = mark
			break
		}
	}
	return out
}

var (
	errNoChoices   = errors.New("no choices in response")
	errInterrupted = errors.New("response interrupted")
)

func (c *Client) requestChoice(ctx context.Context, r route, body map[string]any) (Choice, error) {
	slog.Debug("llm chat dispatch", "model", r.model, "base_url", r.apiBase)
	respBody, err := c.post(ctx, r.apiBase+"/chat/completions", r.apiKey, body, maxChatWait)
	if err != nil {
		return Choice{}, err
	}
	defer respBody.Close()

	var result ChatResponse
	if err := json.NewDecoder(respBody).Decode(&result); err != nil {
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		notJSON := errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
		outOfTime := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
		if notJSON || outOfTime {
			return Choice{}, fmt.Errorf("decode response: %w", err)
		}
		return Choice{}, fmt.Errorf("%w: %w", errInterrupted, err)
	}
	if len(result.Choices) == 0 {
		if isError(result.Error) {
			return Choice{}, fmt.Errorf("%w: %.512s", errNoChoices, result.Error)
		}
		return Choice{}, errNoChoices
	}
	choice := result.Choices[0]
	choice.GenerationID = result.ID
	choice.Model = result.Model
	choice.Provider = result.Provider
	choice.Usage = result.Usage
	slog.Debug("llm response", choice.LogAttrs()...)
	return choice, nil
}

const mediaDescriptionPrompt = `You describe media for an assistant that cannot see it. The assistant answers the user's message using only your description, so include everything it needs.

- Transcribe all readable text verbatim: comments, captions, usernames, labels, meme text. Keep who wrote what.
- Describe people, objects, setting, and anything the user's message asks about.
- Stay factual. Never guess unreadable text or unclear details; say they are unreadable.
- Keep it short when the media is simple. When there are several images or videos, describe each one separately.`

// DescribeMedia makes a lightweight vision call to produce a text description
// of the given media content parts. Returns "" if no vision model is configured.
func (c *Client) DescribeMedia(ctx context.Context, parts []ContentPart) (string, error) {
	cfg := c.cfgStore.Get().LLM
	if cfg.VisionModel == "" {
		return "", nil
	}
	messages := []Message{
		{Role: "system", Content: mediaDescriptionPrompt},
		{Role: "user", ContentParts: parts},
	}
	choice, err := c.complete(ctx, c.visionRoute(), messages, nil, nil, true)
	if err != nil {
		return "", err
	}
	return choice.Message.Content, nil
}

func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	cfg := c.cfgStore.Get().LLM
	body := map[string]any{
		"model": cfg.EmbeddingModel,
		"input": text,
	}

	r := c.defaultRoute()
	base := cmp.Or(cfg.EmbeddingBaseURL, r.apiBase)
	respBody, err := c.post(ctx, base+"/embeddings", cmp.Or(cfg.EmbeddingKey, r.apiKey), body, 0)
	if err != nil {
		return nil, err
	}
	defer respBody.Close()

	var result struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(respBody).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if len(result.Data) == 0 {
		return nil, fmt.Errorf("no embedding data in response")
	}
	return result.Data[0].Embedding, nil
}

// cancelOnClose wraps an io.ReadCloser to call a cancel function on Close.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// maxChatWait is the longest pause a busy provider can ask for before a chat
// request is sent again. The channel answers nobody in that time.
const maxChatWait = 10 * time.Second

// retryAfter returns the seconds in the Retry-After header, 0 when it is
// missing or a date.
func retryAfter(resp *http.Response) time.Duration {
	seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

var retryDelays = []time.Duration{500 * time.Millisecond, 1000 * time.Millisecond}

// post sends a JSON POST request to the given URL with retry on transient errors.
// Returns the response body on success; the caller must close it.
// maxWait is the longest pause a Retry-After header can ask for; a longer one is
// ignored, because the next try would fail as well.
func (c *Client) post(ctx context.Context, url, key string, body any, maxWait time.Duration) (io.ReadCloser, error) {
	cfg := c.cfgStore.Get()
	timeout := time.Duration(cfg.LLM.RequestTimeoutSeconds) * time.Second

	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.Debug("llm request", "url", url, "body", withoutRepeatedPrompt(withToolNamesOnly(bodyForLog(data), body), body))
	}

	var lastErr error
	var askedWait time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(max(retryDelays[attempt-1], askedWait)):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		askedWait = 0

		attemptCtx, attemptCancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, url, bytes.NewReader(data))
		if err != nil {
			attemptCancel()
			return nil, fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			attemptCancel()
			lastErr = err
			continue // all network errors are transient
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			attemptCancel()
			askedWait = retryAfter(resp)
			if askedWait > maxWait {
				askedWait = 0
			}
			lastErr = fmt.Errorf("transient HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			attemptCancel()
			slog.Error("llm request failed",
				"url", url,
				"status", resp.StatusCode,
				"request_body", bodyForLog(data),
				"response_body", strings.TrimSpace(string(respBody)),
			)
			return nil, &refusedError{status: resp.StatusCode, body: strings.TrimSpace(string(respBody))}
		}

		// Cancel the per-attempt context when the caller closes the body,
		// not before — the context must remain live while the body is being read.
		return &cancelOnClose{ReadCloser: resp.Body, cancel: attemptCancel}, nil
	}
	return nil, lastErr
}

// bodyForLog returns a JSON request body with the base64 payload of each media
// data URL replaced by its size, because one image can be several megabytes.
func bodyForLog(body []byte) string {
	mediaURL := []byte(`"url":"data:`)
	var sb strings.Builder
	for {
		start := bytes.Index(body, mediaURL)
		if start < 0 {
			break
		}
		start += len(mediaURL)
		length := bytes.IndexByte(body[start:], '"')
		if length < 0 {
			break
		}
		header, payload, _ := bytes.Cut(body[start:start+length], []byte(","))
		sb.Write(body[:start])
		fmt.Fprintf(&sb, "%s,[%d bytes]", header, len(payload))
		body = body[start+length:]
	}
	sb.Write(body)
	return sb.String()
}

// withToolNamesOnly replaces the tool definitions in logged, the JSON of body,
// by the tools' names. The definitions are constants of the source and make up
// much of the text of a request.
func withToolNamesOnly(logged string, body any) string {
	fields, _ := body.(map[string]any)
	tools, _ := fields["tools"].([]ToolDefinition)
	if len(tools) == 0 {
		return logged
	}
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Function.Name
	}
	definitions, err := json.Marshal(tools)
	if err != nil {
		return logged
	}
	namesJSON, err := json.Marshal(names)
	if err != nil {
		return logged
	}
	return strings.Replace(logged, `"tools":`+string(definitions), `"tools":`+string(namesJSON), 1)
}

// withoutRepeatedPrompt replaces the system prompt in logged, the JSON of body,
// by its size when the last message is a tool result. Such a request continues
// a turn whose first request logged the same prompt in full.
func withoutRepeatedPrompt(logged string, body any) string {
	fields, _ := body.(map[string]any)
	messages, _ := fields["messages"].([]Message)
	if len(messages) == 0 || messages[0].Role != "system" || messages[len(messages)-1].Role != "tool" {
		return logged
	}
	short := messages[0]
	short.Content = fmt.Sprintf("[%d bytes, same as in the first request of this turn]", len(short.Content))
	short.ContentParts = nil
	promptJSON, err := json.Marshal(messages[0])
	if err != nil {
		return logged
	}
	shortJSON, err := json.Marshal(short)
	if err != nil {
		return logged
	}
	return strings.Replace(logged, `"messages":[`+string(promptJSON), `"messages":[`+string(shortJSON), 1)
}

// messagesHaveImages reports whether any message contains image content parts.
func messagesHaveImages(messages []Message) bool {
	return slices.ContainsFunc(messages, func(m Message) bool { return len(m.ContentParts) > 0 })
}

// stripMedia returns a copy of messages without the media parts the model
// cannot take: videos always, images unless keepImages is set. Each message
// that loses media gets a short text note so the model knows it was shared
// even though it cannot see it.
func stripMedia(messages []Message, keepImages bool) []Message {
	out := make([]Message, len(messages))
	copy(out, messages)
	for i := range out {
		if len(out[i].ContentParts) == 0 {
			continue
		}
		var texts []string
		var images []ContentPart
		var imageCount, videoCount int
		for _, p := range out[i].ContentParts {
			switch p.Type {
			case "text":
				texts = append(texts, p.Text)
			case "image_url":
				if keepImages {
					images = append(images, p)
				} else {
					imageCount++
				}
			case "video_url":
				videoCount++
			}
		}
		if imageCount == 0 && videoCount == 0 {
			continue
		}
		var dropped []string
		if imageCount > 0 {
			dropped = append(dropped, fmt.Sprintf("%d image(s)", imageCount))
		}
		if videoCount > 0 {
			dropped = append(dropped, fmt.Sprintf("%d video(s)", videoCount))
		}
		texts = append(texts, fmt.Sprintf("[%s attached — vision not supported by current model]", strings.Join(dropped, " and ")))
		text := strings.Join(texts, "\n")
		if len(images) > 0 {
			out[i].ContentParts = append([]ContentPart{{Type: "text", Text: text}}, images...)
			continue
		}
		out[i].ContentParts = nil
		out[i].Content = text
	}
	return out
}

// VectorToBlob converts float32 slice to little-endian bytes.
func VectorToBlob(v []float32) []byte {
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// BlobToVector converts little-endian bytes to float32 slice.
func BlobToVector(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}
