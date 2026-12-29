package llm

import (
	"net/http"
	"time"
)

// SetRetryDelays overrides retryDelays for the duration of a test and returns
// a restore function to be called via t.Cleanup.
func SetRetryDelays(d []time.Duration) func() {
	orig := retryDelays
	retryDelays = d
	return func() { retryDelays = orig }
}

// Transport returns the HTTP transport of a Client, to be changed only before
// the client sends its first request.
func Transport(c *Client) *http.Transport {
	return c.httpClient.Transport.(*http.Transport)
}

// SetExplabsBaseURL overrides the gateway endpoint on a Client for testing.
// Returns a restore function to be called via t.Cleanup.
func SetExplabsBaseURL(c *Client, url string) func() {
	orig := c.explabsBaseURL
	c.explabsBaseURL = url
	return func() { c.explabsBaseURL = orig }
}

// SetOpenRouterURL overrides the OpenRouter endpoint on a Client for testing.
func SetOpenRouterURL(c *Client, url string) { c.openRouterURL = url }

// SetFailedLookupMemory overrides failedLookupMemory for the duration of a test
// and returns a restore function to be called via t.Cleanup.
func SetFailedLookupMemory(d time.Duration) func() {
	orig := failedLookupMemory
	failedLookupMemory = d
	return func() { failedLookupMemory = orig }
}
