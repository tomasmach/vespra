package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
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
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   rejectNonPublicAddress,
	}).DialContext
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
	if !isPublicAddress(ip) {
		return fmt.Errorf("%w: %s", errNonPublicAddress, ip)
	}
	return nil
}

func isPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate() && !tailscaleAddresses.Contains(ip)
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
		"Use when you need to read actual page content — to get current data, " +
		"read an article, or inspect a URL the user shared. " +
		"Do NOT use just to provide a link to the user."
}
func (t *webFetchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "url": {"type": "string", "description": "The URL to fetch."}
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

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("Error: HTTP %d %s", resp.StatusCode, resp.Status), nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return fmt.Sprintf("Error: failed to read response: %s", err), nil
	}
	if len(body) == maxFetchBytes {
		body = dropPartialRune(body)
	}

	contentType := resp.Header.Get("Content-Type")
	if detected := http.DetectContentType(body); !strings.HasPrefix(contentType, "text/") && !strings.HasPrefix(detected, "text/") {
		return fmt.Sprintf("Error: the URL is a file without readable text (%s).", detected), nil
	}

	text := extractText(decodePage(body, contentType))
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
	return text, nil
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

// extractText parses HTML and returns visible text, skipping non-content elements.
func extractText(htmlContent string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(htmlContent))
	var sb strings.Builder
	var skipStack []string

	for {
		tt := tokenizer.Next()
		switch tt {
		case html.ErrorToken:
			return strings.TrimSpace(collapseWhitespace(sb.String()))

		case html.StartTagToken, html.SelfClosingTagToken:
			tn, _ := tokenizer.TagName()
			tag := string(tn)
			if skipTags[tag] && tt == html.StartTagToken {
				skipStack = append(skipStack, tag)
			}
			if tag == "br" && len(skipStack) == 0 {
				sb.WriteByte('\n')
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
				sb.WriteByte('\n')
			}

		case html.TextToken:
			if len(skipStack) == 0 {
				text := strings.TrimSpace(tokenizer.Token().Data)
				if text != "" {
					sb.WriteString(text)
					sb.WriteByte(' ')
				}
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

// collapseWhitespace reduces runs of whitespace to a single space per line
// and collapses multiple blank lines into at most two newlines.
func collapseWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	var result []string
	blankCount := 0
	for _, line := range lines {
		trimmed := strings.Join(strings.Fields(line), " ")
		if trimmed == "" {
			blankCount++
			if blankCount <= 1 {
				result = append(result, "")
			}
			continue
		}
		blankCount = 0
		result = append(result, trimmed)
	}
	return strings.Join(result, "\n")
}
