package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	maxFetchBytes  = 2 << 20 // 2 MB
	maxOutputChars = 8000

	encodingHeadBytes = 1024 // charset.DetermineEncoding looks no further
)

// skipTags is the set of HTML elements whose subtrees are skipped during text extraction.
var skipTags = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"nav":      true,
	"footer":   true,
	"aside":    true,
	"svg":      true,
	"iframe":   true,
}

var errNonPublicAddress = errors.New("address is not on the public internet")

var tailscaleAddresses = netip.MustParsePrefix("100.64.0.0/10")

var publicInternetClient = newPublicInternetClient()

func newPublicInternetClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   rejectNonPublicAddress,
	}).DialContext
	transport.ResponseHeaderTimeout = 15 * time.Second
	return &http.Client{Transport: transport}
}

func rejectNonPublicAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ownAddresses, err := net.InterfaceAddrs()
	if err != nil {
		return fmt.Errorf("list own addresses: %w", err)
	}
	if !isPublicAddress(ip) || isOwnAddress(ip, ownAddresses) {
		return fmt.Errorf("%w: %s", errNonPublicAddress, ip)
	}
	return nil
}

func isPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate() && !tailscaleAddresses.Contains(ip)
}

func isOwnAddress(ip netip.Addr, ownAddresses []net.Addr) bool {
	return slices.ContainsFunc(ownAddresses, func(own net.Addr) bool {
		prefix, err := netip.ParsePrefix(own.String())
		return err == nil && prefix.Addr().Unmap() == ip.Unmap()
	})
}

type webFetchTool struct {
	timeoutSeconds int
	allowLocal     bool // for testing
}

func (t *webFetchTool) client() *http.Client {
	if t.allowLocal {
		return http.DefaultClient
	}
	return publicInternetClient
}

func (t *webFetchTool) Name() string { return ToolNameWebFetch }
func (t *webFetchTool) Description() string {
	return "Fetch a web page and extract its readable text content. " +
		"Use when you need to read actual page content: to get current data such as stock, prices or opening hours, read an article, or inspect a URL the user shared. " +
		"Do NOT use just to provide a link to the user. It cannot read Discord links and uploads, logins or images. Do not guess addresses."
}
func (t *webFetchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "url": {"type": "string"}
        },
        "required": ["url"]
    }`)
}

func (t *webFetchTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if p.URL == "" {
		return "Error: url is required", nil
	}

	fetchCtx, cancel := context.WithTimeout(ctx, time.Duration(t.timeoutSeconds)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, p.URL, nil)
	if err != nil {
		return fmt.Sprintf("Error: invalid URL: %s", err), nil
	}
	req.Header.Set("User-Agent", "Vespra/1.0 (Discord Bot)")
	req.Header.Set("Accept", "text/html")

	resp, err := t.client().Do(req)
	if errors.Is(err, errNonPublicAddress) {
		return "Error: only public internet addresses can be fetched.", nil
	}
	if err != nil {
		return fmt.Sprintf("Error: failed to fetch URL: %s", err), nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "Error: this address does not exist (HTTP 404). Do not guess another one, search for it.", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("Error: HTTP %s", resp.Status), nil
	}

	page := bufio.NewReader(io.LimitReader(resp.Body, maxFetchBytes))
	head, err := page.Peek(encodingHeadBytes)
	if err != nil && err != io.EOF {
		return fmt.Sprintf("Error: failed to read response: %s", err), nil
	}

	contentType := resp.Header.Get("Content-Type")
	if detected := http.DetectContentType(head); !strings.HasPrefix(contentType, "text/") && !strings.HasPrefix(detected, "text/") {
		return fmt.Sprintf("Error: the URL is a file without readable text (%s).", detected), nil
	}

	text, err := readPageText(page, head, contentType)
	if err != nil {
		return fmt.Sprintf("Error: failed to read response: %s", err), nil
	}
	if len(text) > maxOutputChars {
		cut := maxOutputChars
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n\n[content truncated]"
	}
	if text == "" {
		return "No readable text content found on the page.", nil
	}
	if final := resp.Request.URL; !samePage(req.URL, final) {
		text = fmt.Sprintf("[Redirected to %s. This can be another page than the one you asked for: shops send the address of a product they no longer sell to a list of other products.]\n\n%s", final, text)
	}
	return text, nil
}

// samePage reports whether two addresses differ only in what sites commonly
// redirect without changing the page: the scheme, www, a trailing slash, the
// letter case or the query.
func samePage(a, b *url.URL) bool {
	normalize := func(u *url.URL) string {
		return strings.ToLower(strings.TrimPrefix(u.Hostname(), "www.") + strings.TrimRight(u.Path, "/"))
	}
	return normalize(a) == normalize(b)
}

// readPageText returns the text of a page, or more than maxOutputChars of its
// beginning. It stops downloading there when the head of the page settles the
// encoding; otherwise the encoding depends on every byte of the page.
func readPageText(page io.Reader, head []byte, contentType string) (string, error) {
	download := &recordedReader{source: page}
	encoding, name, declared := charset.DetermineEncoding(head, contentType)
	if declared || name == "utf-8" {
		if text, stopped := extractText(encoding.NewDecoder().Reader(download)); stopped {
			return text, nil
		}
	}
	if _, err := io.Copy(io.Discard, download); err != nil {
		return "", err
	}
	whole := download.data.Bytes()
	if len(whole) == maxFetchBytes {
		whole = dropPartialRune(whole)
	}
	text, _ := extractText(strings.NewReader(decodePage(whole, contentType)))
	return text, nil
}

// recordedReader keeps everything it read and repeats its first error, because
// a response body can report another error when it is read again.
type recordedReader struct {
	source io.Reader
	data   bytes.Buffer
	err    error
}

func (r *recordedReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.source.Read(p)
	r.data.Write(p[:n])
	r.err = err
	return n, err
}

// dropPartialRune removes a UTF-8 character that the size limit cut off at the
// end of body, which would make the whole page look like another encoding.
func dropPartialRune(body []byte) []byte {
	start := len(body) - 1
	for start > 0 && !utf8.RuneStart(body[start]) {
		start--
	}
	if utf8.FullRune(body[start:]) {
		return body
	}
	return body[:start]
}

// decodePage converts a page to UTF-8. Without a declared charset the encoding
// is only a guess, so a page that already is valid UTF-8 stays as it is.
func decodePage(body []byte, contentType string) string {
	encoding, _, declared := charset.DetermineEncoding(body, contentType)
	if !declared && utf8.Valid(body) {
		return string(body)
	}
	decoded, err := encoding.NewDecoder().Bytes(body)
	if err != nil {
		return string(body)
	}
	return string(decoded)
}

// extractText parses HTML and returns visible text, skipping non-content
// elements. It stops, and says so, at the first complete token after more than
// maxOutputChars of text, so a text cut off by a failed download never counts.
func extractText(page io.Reader) (text string, stopped bool) {
	tokenizer := html.NewTokenizer(page)
	var pageText textBuilder
	var skipStack []string

	for {
		tt := tokenizer.Next()
		if tt != html.ErrorToken && pageText.Len() > maxOutputChars {
			return pageText.String(), true
		}
		switch tt {
		case html.ErrorToken:
			return pageText.String(), false

		case html.StartTagToken, html.SelfClosingTagToken:
			tn, _ := tokenizer.TagName()
			tag := string(tn)
			if skipTags[tag] && tt == html.StartTagToken {
				skipStack = append(skipStack, tag)
			}
			if tag == "br" && len(skipStack) == 0 {
				pageText.lineBreaks++
			}

		case html.EndTagToken:
			tn, _ := tokenizer.TagName()
			tag := string(tn)
			if skipTags[tag] && len(skipStack) > 0 {
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tag {
						skipStack = append(skipStack[:i], skipStack[i+1:]...)
						break
					}
				}
			}
			if isBlockTag(tag) && len(skipStack) == 0 {
				pageText.lineBreaks++
			}

		case html.TextToken:
			if len(skipStack) == 0 {
				pageText.add(tokenizer.Token().Data)
			}
		}
	}
}

// isBlockTag reports whether the tag is a block-level element that should
// produce a line break in extracted text.
func isBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "br", "h1", "h2", "h3", "h4", "h5", "h6",
		"li", "tr", "blockquote", "pre", "section", "article",
		"header", "main":
		return true
	}
	return false
}

// textBuilder joins text with single spaces and keeps line breaks, with at most
// one blank line in a row.
type textBuilder struct {
	strings.Builder
	lineBreaks int // seen since the last word
}

func (b *textBuilder) add(text string) {
	for i, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if i > 0 {
			b.lineBreaks++
		}
		for _, word := range strings.Fields(line) {
			switch {
			case b.Len() == 0:
			case b.lineBreaks == 0:
				b.WriteByte(' ')
			default:
				b.WriteString("\n\n"[:min(b.lineBreaks, 2)])
			}
			b.WriteString(word)
			b.lineBreaks = 0
		}
	}
}
