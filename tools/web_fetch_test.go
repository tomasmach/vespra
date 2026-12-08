package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWebFetchToolRefusesLocalServer(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("token = \"secret\""))
	}))
	defer srv.Close()

	localhostURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/api/config"
	for _, url := range []string{srv.URL + "/api/config", localhostURL} {
		args, _ := json.Marshal(map[string]string{"url": url})
		result, err := (&webFetchTool{}).Call(context.Background(), args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != "Error: only public internet addresses can be fetched." {
			t.Errorf("%s: expected refusal, got: %s", url, result)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("local server received %d requests, want 0", hits.Load())
	}
}

func TestIsPublicAddress(t *testing.T) {
	for address, want := range map[string]bool{
		"127.0.0.1":         false,
		"::1":               false,
		"::ffff:127.0.0.1":  false,
		"0.0.0.0":           false,
		"10.0.0.5":          false,
		"172.18.0.1":        false,
		"192.168.1.32":      false,
		"169.254.169.254":   false,
		"100.69.148.43":     false,
		"fd7a:115c:a1e0::1": false,
		"fe80::1":           false,
		"::%eth0":           false,
		"8.8.8.8":           true,
		"2606:4700::1111":   true,
	} {
		if got := isPublicAddress(netip.MustParseAddr(address)); got != want {
			t.Errorf("isPublicAddress(%s) = %v, want %v", address, got, want)
		}
	}
}

func TestExtractText(t *testing.T) {
	html := `<html><head><title>Test</title><style>body{color:red}</style></head>
<body>
<nav>Navigation stuff</nav>
<script>var x = 1;</script>
<h1>Hello World</h1>
<p>This is a <strong>test</strong> paragraph.</p>
<footer>Footer content</footer>
<aside>Sidebar</aside>
<noscript>Enable JS</noscript>
<div>Visible content here.</div>
</body></html>`

	text := extractText(html)

	if !strings.Contains(text, "Hello World") {
		t.Errorf("expected 'Hello World' in output, got: %s", text)
	}
	if !strings.Contains(text, "test paragraph") {
		t.Errorf("expected 'test paragraph' in output, got: %s", text)
	}
	if !strings.Contains(text, "Visible content") {
		t.Errorf("expected 'Visible content' in output, got: %s", text)
	}
	if strings.Contains(text, "Navigation stuff") {
		t.Errorf("expected nav content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "var x = 1") {
		t.Errorf("expected script content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "Footer content") {
		t.Errorf("expected footer content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "Sidebar") {
		t.Errorf("expected aside content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "Enable JS") {
		t.Errorf("expected noscript content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "color:red") {
		t.Errorf("expected style content to be stripped, got: %s", text)
	}
}

func TestExtractTextNestedSkipTags(t *testing.T) {
	// <aside> is nested inside <nav>; closing </aside> must not prematurely end
	// the skip region — "nav content" should still be suppressed.
	htmlInput := `<html><body><nav><aside>ad content</aside>nav content</nav>visible text</body></html>`

	text := extractText(htmlInput)

	if strings.Contains(text, "ad content") {
		t.Errorf("expected nested aside content to be stripped, got: %s", text)
	}
	if strings.Contains(text, "nav content") {
		t.Errorf("expected content inside outer nav to be stripped after inner aside closes, got: %s", text)
	}
	if !strings.Contains(text, "visible text") {
		t.Errorf("expected 'visible text' after closing nav, got: %s", text)
	}
}

func TestExtractTextSelfClosingSkipTag(t *testing.T) {
	// A self-closing skip tag like <svg/> must not increment the skip depth,
	// so text that follows it should still be visible.
	htmlInput := `<html><body><p>before</p><svg/><p>after</p></body></html>`

	text := extractText(htmlInput)

	if !strings.Contains(text, "before") {
		t.Errorf("expected 'before' in output, got: %s", text)
	}
	if !strings.Contains(text, "after") {
		t.Errorf("expected 'after' in output after self-closing svg, got: %s", text)
	}
}

func TestWebFetchToolHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	tool := &webFetchTool{allowLocal: true}
	args, _ := json.Marshal(map[string]string{"url": srv.URL})
	result, err := tool.Call(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "404") {
		t.Errorf("expected 404 in error result, got: %s", result)
	}
}

func TestWebFetchToolSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body><h1>Title</h1><p>Body text.</p></body></html>`))
	}))
	defer srv.Close()

	tool := &webFetchTool{allowLocal: true}
	args, _ := json.Marshal(map[string]string{"url": srv.URL})
	result, err := tool.Call(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Title") {
		t.Errorf("expected 'Title' in result, got: %s", result)
	}
	if !strings.Contains(result, "Body text") {
		t.Errorf("expected 'Body text' in result, got: %s", result)
	}
}

func TestWebFetchToolTruncation(t *testing.T) {
	// Generate content larger than maxOutputChars.
	largeBody := "<html><body><p>" + strings.Repeat("word ", 3000) + "</p></body></html>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(largeBody))
	}))
	defer srv.Close()

	tool := &webFetchTool{allowLocal: true}
	args, _ := json.Marshal(map[string]string{"url": srv.URL})
	result, err := tool.Call(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(result, "[content truncated]") {
		t.Errorf("expected truncation marker, got suffix: %s", result[len(result)-50:])
	}
}
