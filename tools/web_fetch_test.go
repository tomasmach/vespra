package tools

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tomasmach/vespra/llm"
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
		result, err := (&webFetchTool{timeoutSeconds: 5}).Call(context.Background(), args)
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

func TestIsOwnAddress(t *testing.T) {
	ownAddresses := []net.Addr{
		&net.IPNet{IP: net.ParseIP("203.0.113.5"), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("2a01:4f8:1::5"), Mask: net.CIDRMask(64, 128)},
	}
	for address, want := range map[string]bool{
		"203.0.113.5":        true,
		"::ffff:203.0.113.5": true,
		"2a01:4f8:1::5":      true,
		"203.0.113.6":        false,
		"2a01:4f8:1::6":      false,
	} {
		if got := isOwnAddress(netip.MustParseAddr(address), ownAddresses); got != want {
			t.Errorf("isOwnAddress(%s) = %v, want %v", address, got, want)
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

	text, _ := extractText(strings.NewReader(html))

	for _, want := range []string{"Hello World", "test paragraph", "Visible content"} {
		if !strings.Contains(text, want) {
			t.Errorf("expected %q in output, got: %s", want, text)
		}
	}
	for _, skipped := range []string{"Navigation stuff", "var x = 1", "Footer content", "Sidebar", "Enable JS", "color:red"} {
		if strings.Contains(text, skipped) {
			t.Errorf("expected %q to be stripped, got: %s", skipped, text)
		}
	}
}

func TestExtractTextNestedSkipTags(t *testing.T) {
	// <aside> is nested inside <nav>; closing </aside> must not prematurely end
	// the skip region — "nav content" should still be suppressed.
	htmlInput := `<html><body><nav><aside>ad content</aside>nav content</nav>visible text</body></html>`

	text, _ := extractText(strings.NewReader(htmlInput))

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

	text, _ := extractText(strings.NewReader(htmlInput))

	if !strings.Contains(text, "before") {
		t.Errorf("expected 'before' in output, got: %s", text)
	}
	if !strings.Contains(text, "after") {
		t.Errorf("expected 'after' in output after self-closing svg, got: %s", text)
	}
}

func fetchFromLocalServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	args, _ := json.Marshal(map[string]string{"url": srv.URL})
	result, err := (&webFetchTool{timeoutSeconds: 5, allowLocal: true}).Call(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return result
}

func TestStartWebRequestsDownloadsTogetherAndKeepsCallOrder(t *testing.T) {
	bothRequested := make(chan struct{})
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 2 {
			close(bothRequested)
		}
		select {
		case <-bothRequested:
			w.Write([]byte("page " + r.URL.Path))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	reg := NewRegistry()
	reg.Register(&webFetchTool{timeoutSeconds: 5, allowLocal: true})
	reg.Register(&replyTool{send: func(string) error { return nil }, reg: reg, maxReplyParts: 1})
	call := func(name, args string) llm.ToolCall {
		return llm.ToolCall{Function: llm.FunctionCall{Name: name, Arguments: args}}
	}
	fetches := reg.StartWebRequests(context.Background(), []llm.ToolCall{
		call(ToolNameWebFetch, `{"url":"`+srv.URL+`/first"}`),
		call(ToolNameReply, `{"content":"Looking."}`),
		call(ToolNameWebFetch, `{"url":"`+srv.URL+`/second"}`),
	})
	if len(fetches) != 2 || reg.NewResults {
		t.Fatalf("started %d fetches, NewResults = %v; want 2, false", len(fetches), reg.NewResults)
	}

	if result, err := fetches[0](); err != nil || result != "page /first" || !reg.NewResults {
		t.Errorf("first fetch = %q, %v, NewResults = %v", result, err, reg.NewResults)
	}
	if _, err := reg.Dispatch(context.Background(), ToolNameReply, []byte(`{"content":"Looking."}`)); err != nil || reg.NewResults {
		t.Errorf("reply: error %v, NewResults = %v; want nil, false", err, reg.NewResults)
	}
	if result, err := fetches[2](); err != nil || result != "page /second" || !reg.NewResults {
		t.Errorf("second fetch = %q, %v, NewResults = %v", result, err, reg.NewResults)
	}
}

func TestWebFetchToolHTTPError(t *testing.T) {
	result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	if !strings.Contains(result, "404") {
		t.Errorf("expected 404 in error result, got: %s", result)
	}
}

func TestWebFetchToolSuccess(t *testing.T) {
	result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><body><h1>Title</h1><p>Body text.</p></body></html>`))
	})
	if !strings.Contains(result, "Title") {
		t.Errorf("expected 'Title' in result, got: %s", result)
	}
	if !strings.Contains(result, "Body text") {
		t.Errorf("expected 'Body text' in result, got: %s", result)
	}
}

func TestWebFetchToolReadsPageInItsOwnCharset(t *testing.T) {
	const want = "Příliš žluťoučký kůň"
	windows1250 := "P\xf8\xedli\x9a \x9elu\x9dou\xe8k\xfd k\xf9\xf2"
	for name, page := range map[string]struct{ contentType, body string }{
		"declared in header":        {"text/html; charset=windows-1250", windows1250},
		"declared in meta":          {"text/html", `<meta charset="windows-1250">` + windows1250},
		"undeclared UTF-8, late":    {"text/html", "<title>" + strings.Repeat(" ", 2000) + "</title>" + want},
		"unknown charset, is UTF-8": {"text/html; charset=nonsense", want},
		"cut inside a character":    {"application/json", strings.Repeat(" ", maxFetchBytes-len(want)-1) + want + "ř"},
	} {
		t.Run(name, func(t *testing.T) {
			result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", page.contentType)
				w.Write([]byte(page.body))
			})
			if result != want {
				t.Errorf("result = %q, want %q", result, want)
			}
		})
	}
}

func TestWebFetchToolReadsOnlyText(t *testing.T) {
	for name, file := range map[string]struct{ contentType, body, want string }{
		"PDF":                       {"application/pdf", "%PDF-1.7\n\x9c\xed\xbd", "Error: the URL is a file without readable text (application/pdf)."},
		"image":                     {"image/png", "\x89PNG\r\n\x1a\n\x00\x01", "Error: the URL is a file without readable text (image/png)."},
		"JSON":                      {"application/json", `{"a":1}`, `{"a":1}`},
		"text sent as octet-stream": {"application/octet-stream", "plain words", "plain words"},
	} {
		t.Run(name, func(t *testing.T) {
			result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", file.contentType)
				w.Write([]byte(file.body))
			})
			if result != file.want {
				t.Errorf("result = %q, want %q", result, file.want)
			}
		})
	}
}

func TestWebFetchToolTruncation(t *testing.T) {
	result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><body><p>" + strings.Repeat("word ", 3000) + "</p></body></html>"))
	})
	if !strings.HasSuffix(result, "[content truncated]") {
		t.Errorf("expected truncation marker, got suffix: %s", result[len(result)-50:])
	}
}

func TestWebFetchToolStopsDownloadingOnceItHasEnoughText(t *testing.T) {
	result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte("<p>" + strings.Repeat("word ", 3000) + "</p>"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	if want := strings.Repeat("word ", 1600) + "\n\n[content truncated]"; result != want {
		t.Errorf("result = %q, want the first 8000 characters", result)
	}
}

func TestWebFetchToolKeepsUTF8OfLongPageDeclaredAsAnotherCharset(t *testing.T) {
	const want = "Příliš žluťoučký kůň"
	result := fetchFromLocalServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<meta charset="windows-1250"><p>` + want + strings.Repeat(" word", 3000) + "</p>"))
	})
	if !strings.HasPrefix(result, want) {
		t.Errorf("result starts with %q, want %q", result[:50], want)
	}
}

// Shops redirect the address of a product they no longer sell to a list of
// other products, which are all in stock.
func TestWebFetchToolSaysWhenAnotherPageAnswered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/milk-3":
			http.Redirect(w, r, "/all-milk", http.StatusMovedPermanently)
		case "/milk-4":
			http.Redirect(w, r, "/milk-4/", http.StatusMovedPermanently)
		default:
			w.Write([]byte("<p>Skladem</p>"))
		}
	}))
	defer srv.Close()

	for path, wantNote := range map[string]bool{"/milk-3": true, "/milk-4": false, "/all-milk": false} {
		args, _ := json.Marshal(map[string]string{"url": srv.URL + path})
		result, err := (&webFetchTool{timeoutSeconds: 5, allowLocal: true}).Call(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.HasPrefix(result, "[Redirected to "+srv.URL+"/all-milk."); got != wantNote {
			t.Errorf("%s: redirect note = %v, want %v: %s", path, got, wantNote, result)
		}
		if !strings.HasSuffix(result, "Skladem") {
			t.Errorf("%s: page text is missing: %s", path, result)
		}
	}
}
