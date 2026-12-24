package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const braveSearchAPIBase = "https://api.search.brave.com/res/v1/web/search"

type braveSearchResponse struct {
	Web struct {
		Results []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"results"`
	} `json:"web"`
}

type braveClient struct {
	apiKey string
}

func newBraveClient(apiKey string) *braveClient {
	return &braveClient{apiKey: apiKey}
}

func (c *braveClient) searchToMarkdown(ctx context.Context, query string, count int) (string, error) {
	params := url.Values{"q": {query}, "count": {strconv.Itoa(count)}, "offset": {"0"}, "mkt": {"en-US"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, braveSearchAPIBase+"?"+params.Encode(), nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", c.apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("brave API request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("brave API returned %s", resp.Status)
	}

	var braveResp braveSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&braveResp); err != nil {
		return "", fmt.Errorf("decode brave response: %w", err)
	}

	results := braveResp.Web.Results
	slog.Debug("brave search completed", "query", query, "results", len(results))
	if len(results) == 0 {
		return "No results found.", nil
	}

	var sb strings.Builder
	for i, r := range results {
		fmt.Fprintf(&sb, "**%d. %s**\n\n%s\n\n%s\n\n", i+1, r.Title, r.Description, r.URL)
	}
	return sb.String(), nil
}
