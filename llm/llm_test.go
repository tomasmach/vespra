package llm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasmach/vespra/config"
	"github.com/tomasmach/vespra/llm"
)

func TestVectorRoundtrip(t *testing.T) {
	original := []float32{1.5, -0.5, 0.0, math.MaxFloat32}
	blob := llm.VectorToBlob(original)
	decoded := llm.BlobToVector(blob)

	if len(decoded) != len(original) {
		t.Fatalf("length mismatch: got %d, want %d", len(decoded), len(original))
	}
	for i := range original {
		if math.Abs(float64(decoded[i]-original[i])) > 1e-6 {
			t.Errorf("index %d: got %v, want %v", i, decoded[i], original[i])
		}
	}
}

func clientWithBaseURL(t *testing.T, baseURL string) *llm.Client {
	t.Helper()
	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "test-key",
			Model:                 "test-model",
			EmbeddingModel:        "test-embed-model",
			RequestTimeoutSeconds: 5,
			BaseURL:               baseURL,
		},
	}
	cfgStore := config.NewStoreFromConfig(cfg)
	return llm.New(cfgStore)
}

// silentLink forwards TCP connections to addr until silence is called, which
// makes the connections open at that time drop everything without closing.
func silentLink(t *testing.T, addr string) (link string, silence func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var silenced, opened atomic.Int32
	forward := func(dst, src net.Conn, number int32) {
		defer dst.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if number > silenced.Load() {
				dst.Write(buf[:n])
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", addr)
			if err != nil {
				client.Close()
				return
			}
			number := opened.Add(1)
			go forward(server, client, number)
			go forward(client, server, number)
		}
	}()
	return listener.Addr().String(), func() { silenced.Store(opened.Load()) }
}

func TestChatLeavesDeadConnection(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	addr, silence := silentLink(t, srv.Listener.Addr().String())
	client := clientWithBaseURL(t, "https://"+addr)
	transport := llm.Transport(client)
	t.Cleanup(transport.CloseIdleConnections)
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.HTTP2.SendPingTimeout /= 100
	transport.HTTP2.PingTimeout /= 100
	messages := []llm.Message{{Role: "user", Content: "hi"}}
	if _, err := client.Chat(context.Background(), messages, nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	silence()

	start := time.Now()
	if _, err := client.Chat(context.Background(), messages, nil, nil); err != nil {
		t.Fatalf("expected an answer over a new connection, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("answer took %v, as long as a request timeout", elapsed)
	}
}

func TestChatRetriesTransientStatus(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))

	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		var callCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := callCount.Add(1)
			if n < 3 {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "hello"}},
				},
			})
		}))
		t.Cleanup(srv.Close)

		client := clientWithBaseURL(t, srv.URL)
		choice, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
		if err != nil {
			t.Fatalf("expected success after retries, got: %v", err)
		}
		if choice.Message.Content != "hello" {
			t.Errorf("unexpected content: %q", choice.Message.Content)
		}
		if callCount.Load() != 3 {
			t.Errorf("expected 3 calls (2 failures + 1 success), got %d", callCount.Load())
		}
	}
}

func TestChatRetriesErrorSentWithStatus200(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))
	for name, failure := range map[string]string{
		"cut off":            `{"choices":[{"message":{"role":"assistant","content":"hel`,
		"instead of choices": `{"error":{"code":502,"message":"Provider returned error"}}`,
		"inside a choice":    `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"error","error":{"code":502}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					w.Write([]byte(failure))
					if name == "cut off" {
						w.(http.Flusher).Flush() // sent in chunks, so the client sees the missing end
						panic(http.ErrAbortHandler)
					}
					return
				}
				w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
			}))
			t.Cleanup(srv.Close)

			choice, err := clientWithBaseURL(t, srv.URL).Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
			if err != nil || choice.Message.Content != "hello" {
				t.Errorf("answer = %q, %v, want the answer to the second request", choice.Message.Content, err)
			}
			if n := requests.Load(); n != 2 {
				t.Errorf("%d requests, want 2", n)
			}
		})
	}
}

// A one-shot reminder is deleted when its model call returns no error.
func TestChatFailsWhenTheErrorInsideAChoiceRepeats(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"error","error":{"code":502}}]}`))
	}))
	t.Cleanup(srv.Close)

	_, err := clientWithBaseURL(t, srv.URL).Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("error = %v, want the provider error", err)
	}
}

func TestChatAnswersWithoutImagesTheProviderRefuses(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Write([]byte(`{"data":[{"id":"test-model","architecture":{"input_modalities":["image"]}}]}`))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		bodies = append(bodies, string(body))
		if strings.Contains(string(body), "image_url") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	t.Cleanup(srv.Close)

	choice, err := clientWithBaseURL(t, srv.URL).Chat(context.Background(), []llm.Message{{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "text", Text: "what is this"},
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,AAAA"}},
	}}}, nil, nil)
	if err != nil || choice.Message.Content != "hello" {
		t.Errorf("answer = %q, %v, want an answer without the image", choice.Message.Content, err)
	}
	if len(bodies) != 2 || !strings.Contains(bodies[1], "what is this") {
		t.Errorf("requests = %q, want a second one that keeps the text", bodies)
	}
}

// Saving a memory must not wait: it goes on without the embedding, and a memory
// extraction that runs out of time saves nothing.
func TestOnlyChatWaitsAsLongAsTheProviderAsks(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	client := clientWithBaseURL(t, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := client.Embed(ctx, "hi"); err == nil || ctx.Err() != nil || requests.Load() != 3 {
		t.Errorf("Embed() = %v after %d requests, want an error after 3 without a wait", err, requests.Load())
	}
	requests.Store(0)
	if _, err := client.Chat(ctx, []llm.Message{{Role: "user", Content: "hi"}}, nil, nil); err == nil || requests.Load() != 1 {
		t.Errorf("Chat() = %v after %d requests, want it to wait for the provider", err, requests.Load())
	}
}

func TestChatFailsFastOn4xx(t *testing.T) {
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	client := clientWithBaseURL(t, srv.URL)
	_, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected error on 4xx, got nil")
	}
	if callCount.Load() != 1 {
		t.Errorf("expected 1 call (no retry on 4xx), got %d", callCount.Load())
	}
}

func TestChatReportsErrorSentWithStatus200(t *testing.T) {
	t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"error":{"code":502,"message":"Provider returned error"}}`))
	}))
	t.Cleanup(srv.Close)

	_, err := clientWithBaseURL(t, srv.URL).Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "Provider returned error") {
		t.Errorf("error = %v, want the provider's message", err)
	}
}

func TestRequestLogsLeaveOutMedia(t *testing.T) {
	const image, video, quoted = "SU1BR0U=", "VklERU8=", `napsal "url":"data:text/plain;base64,TEXT"`
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		sent = string(body)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	var logged bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))

	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		Model: "test-model", VisionModel: "vision-model", BaseURL: srv.URL, RequestTimeoutSeconds: 5,
	}})
	if _, err := client.DescribeMedia(context.Background(), []llm.ContentPart{
		{Type: "text", Text: quoted},
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64," + image}},
		{Type: "video_url", VideoURL: &llm.VideoURL{URL: "data:video/mp4;base64," + video}},
	}); err == nil {
		t.Fatal("expected an error on 400, got nil")
	}

	if !strings.Contains(sent, image) || !strings.Contains(sent, video) {
		t.Errorf("request lost its media: %s", sent)
	}
	got := logged.String()
	if strings.Contains(got, image) || strings.Contains(got, video) {
		t.Errorf("log contains media: %s", got)
	}
	for want, times := range map[string]int{"data:image/png;base64,[8 bytes]": 2, "data:video/mp4;base64,[8 bytes]": 2, "base64,TEXT": 2, "vision-model": 2} {
		if n := strings.Count(got, want); n < times {
			t.Errorf("log has %q %d times, want it in the debug and the error record: %s", want, n, got)
		}
	}
}

func TestRequestLogsShowThePromptOncePerTurn(t *testing.T) {
	const prompt = "You are <Vespra> & a \"friend\"."
	status := http.StatusOK
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		sent = body.Messages[0].Content
		w.WriteHeader(status)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)
	var logged bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	client := clientWithBaseURL(t, srv.URL)
	firstRound := []llm.Message{{Role: "system", Content: prompt}, {Role: "user", Content: "ahoj"}}
	laterRound := append(firstRound, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1"}}}, llm.Message{Role: "tool", ToolCallID: "1", Content: "Replied."})

	for _, tc := range []struct {
		name     string
		messages []llm.Message
		status   int
		want     int
	}{
		{"first round", firstRound, http.StatusOK, 1},
		{"later round", laterRound, http.StatusOK, 0},
		{"rejected later round", laterRound, http.StatusBadRequest, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged.Reset()
			status = tc.status
			client.Chat(context.Background(), tc.messages, nil, nil)
			if n := strings.Count(logged.String(), "Vespra"); n != tc.want {
				t.Errorf("prompt logged %d times, want %d: %s", n, tc.want, logged.String())
			}
			if !strings.Contains(logged.String(), "ahoj") {
				t.Errorf("log lost the conversation: %s", logged.String())
			}
			if sent != prompt {
				t.Errorf("sent prompt = %q, want %q", sent, prompt)
			}
		})
	}
}

func TestRequestLogsNameToolsUntilARequestFails(t *testing.T) {
	const description = "Send a text reply to the Discord channel."
	status := http.StatusOK
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		sent = string(body)
		w.WriteHeader(status)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)
	var logged bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	client := clientWithBaseURL(t, srv.URL)
	tools := []llm.ToolDefinition{{Type: "function", Function: llm.FunctionDef{Name: "reply", Description: description, Parameters: json.RawMessage(`{ "type": "object" }`)}}}
	chat := func() string {
		logged.Reset()
		client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "ahoj"}}, tools, nil)
		return logged.String()
	}

	if got := chat(); strings.Contains(got, description) || !strings.Contains(got, `\"tools\":[\"reply\"]`) || !strings.Contains(got, "ahoj") {
		t.Errorf("log of a successful request = %s, want the message and only the tool's name", got)
	}
	if !strings.Contains(sent, description) {
		t.Errorf("request lost the tool definition: %s", sent)
	}
	status = http.StatusBadRequest
	if got := chat(); strings.Count(got, description) != 1 {
		t.Errorf("log of a failed request = %s, want the full tool definition in the error record", got)
	}
}

func clientWithVisionModel(t *testing.T, baseURL string) *llm.Client {
	t.Helper()
	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "test-key",
			Model:                 "default-model",
			VisionModel:           "vision-model",
			EmbeddingModel:        "test-embed-model",
			RequestTimeoutSeconds: 5,
			BaseURL:               baseURL,
		},
	}
	cfgStore := config.NewStoreFromConfig(cfg)
	return llm.New(cfgStore)
}

func TestVisionModelUsedForCurrentImageMessage(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithVisionModel(t, srv.URL)

	messages := []llm.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi there"},
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "what's in this image?"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
			},
		},
	}

	_, err := client.Chat(context.Background(), messages, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if (*capturedBody)["model"] != "vision-model" {
		t.Errorf("expected vision-model for image message, got %q", (*capturedBody)["model"])
	}
}

func TestVisionModelNotUsedForHistoricalImageMessage(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithVisionModel(t, srv.URL)

	messages := []llm.Message{
		{Role: "user", Content: "hello"},
		// past message that had an image
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "look at this"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/old.png"}},
			},
		},
		{Role: "assistant", Content: "nice image"},
		// current plain-text message
		{Role: "user", Content: "what do you think about it?"},
	}

	_, err := client.Chat(context.Background(), messages, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if (*capturedBody)["model"] != "default-model" {
		t.Errorf("expected default-model for plain-text follow-up, got %q", (*capturedBody)["model"])
	}
}

func capturedMessages(t *testing.T, body *map[string]any) []any {
	t.Helper()
	msgs, ok := (*body)["messages"].([]any)
	if !ok || len(msgs) == 0 {
		t.Fatalf("expected messages array, got %v", (*body)["messages"])
	}
	return msgs
}

func TestNoVisionModelStripsImages(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithBaseURL(t, srv.URL)

	messages := []llm.Message{
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "what's in this image?"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://cdn.discordapp.com/img.png"}},
				{Type: "text", Text: "[Earlier message in the channel] roytak: look"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://cdn.discordapp.com/earlier.png"}},
			},
		},
	}

	_, err := client.Chat(context.Background(), messages, nil, nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	msgs := capturedMessages(t, capturedBody)
	lastMsg := msgs[len(msgs)-1].(map[string]any)

	content, ok := lastMsg["content"].(string)
	if !ok {
		t.Fatalf("expected content to be a string (images stripped), got %T: %v", lastMsg["content"], lastMsg["content"])
	}
	if !strings.Contains(content, "image(s) attached") {
		t.Errorf("expected note about image in content, got %q", content)
	}
	if !strings.Contains(content, "what's in this image?") || !strings.Contains(content, "roytak: look") {
		t.Errorf("expected every text part preserved in content, got %q", content)
	}
}

func TestNoVisionModelStripsHistoricalImages(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithBaseURL(t, srv.URL)

	messages := []llm.Message{
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "look at this"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://cdn.discordapp.com/old.png"}},
			},
		},
		{Role: "assistant", Content: "nice image"},
		{Role: "user", Content: "what do you think?"},
	}

	_, err := client.Chat(context.Background(), messages, nil, nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	msgs := capturedMessages(t, capturedBody)
	firstMsg := msgs[0].(map[string]any)
	content, ok := firstMsg["content"].(string)
	if !ok {
		t.Fatalf("expected historical message content to be a string (images stripped), got %T: %v", firstMsg["content"], firstMsg["content"])
	}
	if !strings.Contains(content, "image(s) attached") {
		t.Errorf("expected note about image in historical message content, got %q", content)
	}
}

// captureRequestServer captures the request URL path, authorization header, and
// request body for each call, then returns a success response.
func captureRequestServer(t *testing.T) (*httptest.Server, *string, *string, *map[string]any) {
	t.Helper()
	var capturedURL string
	var capturedAuth string
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedURL = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "ok"}},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &capturedURL, &capturedAuth, &capturedBody
}

func newTestClientWithConfig(t *testing.T, cfg *config.Config) *llm.Client {
	t.Helper()
	cfgStore := config.NewStoreFromConfig(cfg)
	return llm.New(cfgStore)
}

func TestChatRoutesToProvider(t *testing.T) {
	srv, capturedURL, capturedAuth, _ := captureRequestServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		ExplabsKey:            "explabs-key",
		OpenRouterKey:         "openrouter-key",
		GLMKey:                "glm-secret",
		GLMBaseURL:            srv.URL + "/glm",
		Model:                 "global-model",
		RequestTimeoutSeconds: 5,
		BaseURL:               "http://should-not-be-used.invalid",
	}})
	t.Cleanup(llm.SetExplabsBaseURL(client, srv.URL))
	llm.SetOpenRouterURL(client, srv.URL+"/openrouter")

	tests := []struct{ provider, wantPath, wantAuth string }{
		{"explabs", "/chat/completions", "Bearer explabs-key"},
		{"openrouter", "/openrouter/chat/completions", "Bearer openrouter-key"},
		{"glm", "/glm/chat/completions", "Bearer glm-secret"},
	}
	for _, tt := range tests {
		opts := &llm.ChatOptions{Provider: tt.provider}
		if _, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, opts); err != nil {
			t.Fatalf("%s: unexpected error: %v", tt.provider, err)
		}
		if *capturedURL != tt.wantPath {
			t.Errorf("%s: expected request path %q, got %q", tt.provider, tt.wantPath, *capturedURL)
		}
		if *capturedAuth != tt.wantAuth {
			t.Errorf("%s: expected Authorization header %q, got %q", tt.provider, tt.wantAuth, *capturedAuth)
		}
	}
}

func TestOpenRouterAsDefaultProvider(t *testing.T) {
	srv, capturedURL, capturedAuth, _ := captureRequestServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		Provider:              "openrouter",
		ExplabsKey:            "explabs-key",
		OpenRouterKey:         "openrouter-key",
		Model:                 "anthropic/claude-haiku-5.5",
		VisionModel:           "vision-model",
		RequestTimeoutSeconds: 5,
	}})
	t.Cleanup(llm.SetExplabsBaseURL(client, srv.URL+"/explabs"))
	llm.SetOpenRouterURL(client, srv.URL+"/openrouter")
	ctx := context.Background()

	check := func(request, wantPath, wantAuth string) {
		t.Helper()
		if *capturedURL != wantPath || *capturedAuth != wantAuth {
			t.Errorf("%s went to %q with %q, want %q with %q", request, *capturedURL, *capturedAuth, wantPath, wantAuth)
		}
	}
	hi := []llm.Message{{Role: "user", Content: "hi"}}
	client.Chat(ctx, hi, nil, &llm.ChatOptions{}) //nolint:errcheck // only the captured request matters
	check("chat of an agent without a provider", "/openrouter/chat/completions", "Bearer openrouter-key")
	client.Chat(ctx, hi, nil, &llm.ChatOptions{Provider: "explabs", Model: "deepseek"}) //nolint:errcheck
	check("chat of an agent on explabs", "/explabs/chat/completions", "Bearer explabs-key")
	client.DescribeMedia(ctx, []llm.ContentPart{{Type: "text", Text: "x"}}) //nolint:errcheck
	check("media description", "/openrouter/chat/completions", "Bearer openrouter-key")
	client.Embed(ctx, "x") //nolint:errcheck
	check("embedding", "/openrouter/embeddings", "Bearer openrouter-key")
}

func TestChatMarksClaudeRequestsForCaching(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{ExplabsKey: "k", BaseURL: srv.URL, RequestTimeoutSeconds: 5}})
	messages := []llm.Message{
		{Role: "system", Content: "fixed rules, time 10:00", FixedLen: len("fixed rules")},
		{Role: "user", Content: "hi"},
	}
	const mark = `,"cache_control":{"type":"ephemeral"}`
	for model, want := range map[string]string{
		"anthropic/claude-haiku-5.5": `[{"role":"system","content":[{"type":"text","text":"fixed rules"` + mark + `},{"type":"text","text":", time 10:00"}]},{"role":"user","content":[{"type":"text","text":"hi"` + mark + `}]}]`,
		"deepseek-v4.1-flash":        `[{"role":"system","content":"fixed rules, time 10:00"},{"role":"user","content":"hi"}]`,
	} {
		if _, err := client.Chat(context.Background(), messages, nil, &llm.ChatOptions{Model: model}); err != nil {
			t.Fatalf("%s: %v", model, err)
		}
		var wantMessages any
		if err := json.Unmarshal([]byte(want), &wantMessages); err != nil {
			t.Fatal(err)
		}
		if got := (*capturedBody)["messages"]; !reflect.DeepEqual(got, wantMessages) {
			t.Errorf("%s: messages\n got %v\nwant %v", model, got, wantMessages)
		}
	}
	if len(messages[0].ContentParts) > 0 || len(messages[1].ContentParts) > 0 {
		t.Error("Chat changed the caller's messages")
	}

	if _, err := client.Chat(context.Background(), messages, nil, &llm.ChatOptions{Model: "anthropic/claude-haiku-5.5", SingleUse: true}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint((*capturedBody)["messages"]); strings.Contains(got, "cache_control") {
		t.Errorf("a request nothing follows asks for caching: %s", got)
	}
}

func TestChatNamesTheHostForClaudeOnExplabs(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{ExplabsKey: "k", OpenRouterKey: "k", RequestTimeoutSeconds: 5}})
	t.Cleanup(llm.SetExplabsBaseURL(client, srv.URL))
	llm.SetOpenRouterURL(client, srv.URL)
	messages := []llm.Message{{Role: "system", Content: "rules", FixedLen: len("rules")}, {Role: "user", Content: "hi"}}

	for _, tt := range []struct {
		provider, model     string
		wantHost, wantMarks bool
	}{
		{"explabs", "claude-haiku-5.5", true, false},
		{"explabs", "deepseek-v4.1-flash", false, false},
		{"openrouter", "anthropic/claude-haiku-5.5", false, true},
	} {
		*capturedBody = nil
		if _, err := client.Chat(context.Background(), messages, nil, &llm.ChatOptions{Provider: tt.provider, Model: tt.model}); err != nil {
			t.Fatalf("%s %s: %v", tt.provider, tt.model, err)
		}
		var wantProvider any
		if tt.wantHost {
			wantProvider = map[string]any{"order": []any{"experiential_cloud", "anthropic"}}
		}
		if got := (*capturedBody)["provider"]; !reflect.DeepEqual(got, wantProvider) {
			t.Errorf("%s %s: provider = %v, want %v", tt.provider, tt.model, got, wantProvider)
		}
		if got := strings.Contains(fmt.Sprint((*capturedBody)["messages"]), "cache_control"); got != tt.wantMarks {
			t.Errorf("%s %s: asks for caching = %v, want %v", tt.provider, tt.model, got, tt.wantMarks)
		}
	}
}

func TestVisionModelWinsOverPerAgentProviderForImageContent(t *testing.T) {
	visionCalled := false
	var capturedAuth string
	visionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visionCalled = true
		capturedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "vision-ok"}},
			},
		})
	}))
	t.Cleanup(visionSrv.Close)

	glmCalled := false
	glmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		glmCalled = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(glmSrv.Close)

	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "or-key",
			GLMKey:                "glm-secret",
			GLMBaseURL:            glmSrv.URL,
			Model:                 "global-model",
			VisionModel:           "vision-model",
			VisionBaseURL:         visionSrv.URL,
			EmbeddingModel:        "embed-model",
			RequestTimeoutSeconds: 5,
		},
	}
	client := newTestClientWithConfig(t, cfg)

	imageMessages := []llm.Message{
		{Role: "user", Content: "hi"},
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "what is this?"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
			},
		},
	}

	opts := &llm.ChatOptions{Provider: "glm"}
	_, err := client.Chat(context.Background(), imageMessages, nil, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !visionCalled {
		t.Error("vision server was not called; vision model should override per-agent provider for image content")
	}
	if glmCalled {
		t.Error("GLM server was called but vision model should have taken precedence")
	}
	if capturedAuth != "Bearer or-key" {
		t.Errorf("expected gateway key for vision request, got %q", capturedAuth)
	}
}

func TestExtraToolsIncludedInRequestBody(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithBaseURL(t, srv.URL)

	extraTool := json.RawMessage(`{"type":"web_search","web_search":{"enable":true}}`)
	opts := &llm.ChatOptions{
		ExtraTools: []json.RawMessage{extraTool},
	}

	_, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tools, ok := (*capturedBody)["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected tools array with 1 entry, got %v", (*capturedBody)["tools"])
	}
	toolMap := tools[0].(map[string]any)
	if toolMap["type"] != "web_search" {
		t.Errorf("expected tool type web_search, got %v", toolMap["type"])
	}
}

func TestVisionRoutesToGLMWhenVisionBaseURLMatchesGLMBaseURL(t *testing.T) {
	glmSrv, _, capturedAuth, capturedBody := captureRequestServer(t)

	cfg := &config.Config{
		LLM: config.LLMConfig{
			ExplabsKey:            "or-key",
			GLMKey:                "glm-secret",
			GLMBaseURL:            glmSrv.URL,
			Model:                 "global-model",
			VisionModel:           "glm-5",
			VisionBaseURL:         glmSrv.URL, // same as GLMBaseURL
			EmbeddingModel:        "embed-model",
			RequestTimeoutSeconds: 5,
			BaseURL:               "http://should-not-be-used.invalid",
		},
	}
	client := newTestClientWithConfig(t, cfg)

	imageMessages := []llm.Message{
		{Role: "user", Content: "hi"},
		{
			Role: "user",
			ContentParts: []llm.ContentPart{
				{Type: "text", Text: "what is this?"},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
			},
		},
	}

	opts := &llm.ChatOptions{Provider: "glm"}
	_, err := client.Chat(context.Background(), imageMessages, nil, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if *capturedAuth != "Bearer glm-secret" {
		t.Errorf("expected GLM key for vision request when VisionBaseURL matches GLMBaseURL, got %q", *capturedAuth)
	}
	model, _ := (*capturedBody)["model"].(string)
	if model != "glm-5" {
		t.Errorf("expected vision model glm-5, got %q", model)
	}
}

func TestDescribeMedia(t *testing.T) {
	t.Run("no vision model returns empty string without HTTP call", func(t *testing.T) {
		var serverCalled atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serverCalled.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		// clientWithBaseURL does not set VisionModel, so DescribeMedia should short-circuit.
		client := clientWithBaseURL(t, srv.URL)
		parts := []llm.ContentPart{
			{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
		}
		desc, err := client.DescribeMedia(context.Background(), parts)
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if desc != "" {
			t.Errorf("expected empty description, got %q", desc)
		}
		if serverCalled.Load() {
			t.Error("expected no HTTP call when vision model is not set")
		}
	})

	t.Run("vision model set returns description text", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "A cat sitting on a mat."}},
				},
			})
		}))
		t.Cleanup(srv.Close)

		client := clientWithVisionModel(t, srv.URL)
		parts := []llm.ContentPart{
			{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/cat.png"}},
		}
		desc, err := client.DescribeMedia(context.Background(), parts)
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if desc != "A cat sitting on a mat." {
			t.Errorf("expected description %q, got %q", "A cat sitting on a mat.", desc)
		}
	})

	t.Run("HTTP 5xx returns error", func(t *testing.T) {
		t.Cleanup(llm.SetRetryDelays([]time.Duration{0, 0}))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		client := clientWithVisionModel(t, srv.URL)
		parts := []llm.ContentPart{
			{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
		}
		_, err := client.DescribeMedia(context.Background(), parts)
		if err == nil {
			t.Fatal("expected error on 5xx, got nil")
		}
	})
}

func TestReasoningEffortSentForTextRequests(t *testing.T) {
	srv, _, _, capturedBody := captureRequestServer(t)
	client := clientWithVisionModel(t, srv.URL)
	opts := &llm.ChatOptions{MaxTokens: 8192, ReasoningEffort: "medium"}

	if _, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if (*capturedBody)["reasoning_effort"] != "medium" {
		t.Errorf("expected reasoning_effort=medium, got %v", (*capturedBody)["reasoning_effort"])
	}

	srv, _, _, capturedBody = captureRequestServer(t) // fresh capture: decoding into the old map would keep "reasoning_effort"
	client = clientWithVisionModel(t, srv.URL)
	image := llm.Message{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/img.png"}},
	}}
	if _, err := client.Chat(context.Background(), []llm.Message{image}, nil, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := (*capturedBody)["reasoning_effort"]; ok {
		t.Errorf("reasoning_effort must not be sent to the vision model, got %v", (*capturedBody)["reasoning_effort"])
	}
}

func TestChatReturnsResponseMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"id": "gen-123",
			"model": "openai/gpt-6-luna",
			"provider": "OpenAI",
			"choices": [{
				"finish_reason": "length",
				"native_finish_reason": "max_output_tokens",
				"message": {"role": "assistant", "content": null, "refusal": "I can't help with that."}
			}],
			"usage": {"prompt_tokens": 900, "prompt_tokens_details": {"cached_tokens": 640}, "completion_tokens": 1024, "completion_tokens_details": {"reasoning_tokens": 1024}}
		}`))
	}))
	t.Cleanup(srv.Close)
	client := clientWithBaseURL(t, srv.URL)

	choice, err := client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if choice.Message.Content != "" || choice.FinishReason != "length" || choice.NativeFinishReason != "max_output_tokens" {
		t.Errorf("unexpected choice: %+v", choice)
	}
	if choice.Message.Refusal != "I can't help with that." {
		t.Errorf("refusal = %q", choice.Message.Refusal)
	}
	if choice.GenerationID != "gen-123" || choice.Provider != "OpenAI" || choice.Usage.CompletionTokensDetails.ReasoningTokens != 1024 {
		t.Errorf("unexpected metadata: id=%q provider=%q usage=%+v", choice.GenerationID, choice.Provider, choice.Usage)
	}
	if attrs := fmt.Sprintln(choice.LogAttrs()...); !strings.Contains(attrs, "cached_tokens 640") {
		t.Errorf("log attributes = %s, want the cached tokens", attrs)
	}
}

// imageModelServer serves a model list saying "sees-images" takes image
// input, counts metadata lookups, and captures chat completion request bodies.
func imageModelServer(t *testing.T) (*httptest.Server, *atomic.Int32, *[]map[string]any) {
	t.Helper()
	var lookups atomic.Int32
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			lookups.Add(1)
			if r.URL.Path != "/models" {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(`{"data":[{"id":"vendor/sees-images","canonical_slug":"sees-images","architecture":{"input_modalities":["text","image"]}}]}`))
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &lookups, &bodies
}

func TestChatSendsImagesToMainModelThatSeesThem(t *testing.T) {
	srv, lookups, bodies := imageModelServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		ExplabsKey:            "or-key",
		Model:                 "global-model",
		VisionModel:           "vision-model",
		BaseURL:               "http://should-not-be-used.invalid",
		RequestTimeoutSeconds: 5,
	}})
	t.Cleanup(llm.SetExplabsBaseURL(client, srv.URL))
	opts := &llm.ChatOptions{Provider: "explabs", Model: "sees-images", ReasoningEffort: "medium"}

	// The step after a tool call: the image must still reach the main model.
	messages := []llm.Message{
		{Role: "user", ContentParts: []llm.ContentPart{
			{Type: "text", Text: "what is this?"},
			{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,AAAA"}},
			{Type: "video_url", VideoURL: &llm.VideoURL{URL: "data:video/mp4;base64,BBBB"}},
		}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "reply", Arguments: `{"content":"hi"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: "Replied."},
	}
	for range 2 {
		if _, err := client.Chat(context.Background(), messages, nil, opts); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if lookups.Load() != 1 {
		t.Errorf("expected 1 cached metadata lookup, got %d", lookups.Load())
	}
	body := (*bodies)[1]
	if body["model"] != "sees-images" {
		t.Errorf("expected the main model, got %v", body["model"])
	}
	if body["reasoning_effort"] != "medium" {
		t.Errorf("expected reasoning_effort=medium, got %v", body["reasoning_effort"])
	}
	parts, ok := capturedMessages(t, &body)[0].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected text + image parts, got %v", capturedMessages(t, &body)[0])
	}
	if text := parts[0].(map[string]any)["text"].(string); !strings.Contains(text, "what is this?") || !strings.Contains(text, "1 video(s) attached") {
		t.Errorf("expected user text and a note for the dropped video, got %q", text)
	}
	if parts[1].(map[string]any)["type"] != "image_url" {
		t.Errorf("expected the image part to be kept, got %v", parts[1])
	}
}

func TestLookUpImageSupportCoversEveryAgent(t *testing.T) {
	srv, lookups, _ := imageModelServer(t)
	client := newTestClientWithConfig(t, &config.Config{
		LLM:    config.LLMConfig{ExplabsKey: "key", Model: "global-model", BaseURL: srv.URL, GLMBaseURL: "http://should-not-be-used.invalid"},
		Agents: []config.AgentConfig{{ServerID: "1", Model: "sees-images"}, {ServerID: "2"}, {ServerID: "3", Provider: "glm"}},
	})

	client.LookUpImageSupport(context.Background())

	if n := lookups.Load(); n != 2 {
		t.Fatalf("%d lookups, want one for each gateway model", n)
	}
	if client.SeesImages(context.Background(), nil) || !client.SeesImages(context.Background(), &llm.ChatOptions{Model: "sees-images"}) {
		t.Error("wrong image support after the lookup")
	}
	if n := lookups.Load(); n != 2 {
		t.Errorf("a turn after the lookup asked again: %d lookups", n)
	}
}

func TestSeesImagesRemembersFailedLookup(t *testing.T) {
	t.Cleanup(llm.SetFailedLookupMemory(300 * time.Millisecond))
	var lookups atomic.Int32
	var recovered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if !recovered.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"data":[{"id":"test-model","architecture":{"input_modalities":["image"]}}]}`))
	}))
	t.Cleanup(srv.Close)
	client := clientWithBaseURL(t, srv.URL)
	ctx := context.Background()

	if client.SeesImages(ctx, nil) || client.SeesImages(ctx, nil) {
		t.Error("expected a failed lookup to count as no image input")
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("%d lookups, want the failure remembered", n)
	}
	recovered.Store(true)
	time.Sleep(310 * time.Millisecond)
	if !client.SeesImages(ctx, nil) {
		t.Error("expected the recovered server to be noticed")
	}
}

func TestSeesImagesSharesOneLookup(t *testing.T) {
	var lookups atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		<-release
		w.Write([]byte(`{"data":[{"id":"test-model","architecture":{"input_modalities":["image"]}}]}`))
	}))
	t.Cleanup(srv.Close)
	client := clientWithBaseURL(t, srv.URL)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if client.SeesImages(cancelled, nil) {
		t.Error("expected a cancelled caller to get no")
	}
	answers := make(chan bool)
	for range 3 {
		go func() { answers <- client.SeesImages(context.Background(), nil) }()
	}
	close(release)
	for range 3 {
		if !<-answers {
			t.Error("expected the shared lookup to reach every caller")
		}
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("%d lookups, want 1", n)
	}
}

func TestDescribeMediaUsesVisionModelWhenMainModelSeesImages(t *testing.T) {
	srv, _, bodies := imageModelServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		Model:                 "sees-images",
		VisionModel:           "vision-model",
		BaseURL:               srv.URL,
		RequestTimeoutSeconds: 5,
	}})

	parts := []llm.ContentPart{{Type: "video_url", VideoURL: &llm.VideoURL{URL: "data:video/mp4;base64,BBBB"}}}
	if _, err := client.DescribeMedia(context.Background(), parts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*bodies) != 1 || (*bodies)[0]["model"] != "vision-model" {
		t.Errorf("expected one vision-model request, got %v", *bodies)
	}
}

func TestChatSendsCurrentVideoToVisionModelWhenMainModelSeesImages(t *testing.T) {
	srv, _, bodies := imageModelServer(t)
	client := newTestClientWithConfig(t, &config.Config{LLM: config.LLMConfig{
		Model:                 "sees-images",
		VisionModel:           "vision-model",
		BaseURL:               srv.URL,
		RequestTimeoutSeconds: 5,
	}})

	video := llm.Message{Role: "user", ContentParts: []llm.ContentPart{
		{Type: "text", Text: "what happens in this clip?"},
		{Type: "video_url", VideoURL: &llm.VideoURL{URL: "data:video/mp4;base64,BBBB"}},
	}}
	if _, err := client.Chat(context.Background(), []llm.Message{video}, nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*bodies) != 1 || (*bodies)[0]["model"] != "vision-model" {
		t.Fatalf("expected the video to go to vision-model, got %v", *bodies)
	}
	parts, _ := capturedMessages(t, &(*bodies)[0])[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "video_url" {
		t.Errorf("expected the video part to reach the vision model, got %v", parts)
	}
}

func TestEmbedUsesEmbeddingKeyWhenSet(t *testing.T) {
	tests := []struct {
		name         string
		embeddingKey string
		wantAuth     string
	}{
		{"own key", "embed-key", "Bearer embed-key"},
		{"gateway key fallback", "", "Bearer gateway-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath, gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"embedding": []float32{0.5, -0.5}}},
				})
			}))
			t.Cleanup(srv.Close)

			client := newTestClientWithConfig(t, &config.Config{
				LLM: config.LLMConfig{
					ExplabsKey:            "gateway-key",
					EmbeddingModel:        "embed-model",
					EmbeddingBaseURL:      srv.URL + "/v1",
					EmbeddingKey:          tt.embeddingKey,
					RequestTimeoutSeconds: 5,
				},
			})

			vec, err := client.Embed(context.Background(), "hello")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(vec) != 2 {
				t.Errorf("expected 2 dims, got %d", len(vec))
			}
			if gotPath != "/v1/embeddings" {
				t.Errorf("expected path /v1/embeddings, got %q", gotPath)
			}
			if gotAuth != tt.wantAuth {
				t.Errorf("expected Authorization %q, got %q", tt.wantAuth, gotAuth)
			}
		})
	}
}
