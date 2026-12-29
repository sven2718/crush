package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// SearchResult represents a single search result.
type SearchResult struct {
	Title    string
	Link     string
	Snippet  string
	Position int
}

// rateLimitError distinguishes a throttled search from no results.
type rateLimitError struct {
	engine string
	detail string
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("The %s search backend is rate-limiting requests (%s). Wait before retrying, or fetch known URLs directly with web_fetch.", e.engine, e.detail)
}

func isRateLimitError(err error) bool {
	var rle *rateLimitError
	return errors.As(err, &rle)
}

// SearchWeb queries Brave's search API. The engine parameter is retained
// for compatibility with older callers; only "brave" is accepted.
func SearchWeb(ctx context.Context, client *http.Client, engine, query string, maxResults int) ([]SearchResult, error) {
	if engine != "" && engine != "brave" {
		return nil, fmt.Errorf("unsupported search engine %q: local search uses Brave", engine)
	}
	return searchBrave(ctx, client, query, maxResults)
}

// --- Brave Search API ---
//
// Unlike the scrapers above, Brave is a first-class JSON API
// authenticated by a subscription token, so there is no bot-dance:
// no randomized headers, no anomaly-page sniffing, and no meaningful
// throttling at the prepaid tier (50 req/s).  The key comes from the
// BRAVE_SEARCH_API_KEY environment variable.

// Search endpoint, a package var so tests can point it at a local
// httptest server.  We use the LLM Context endpoint rather than the
// human-oriented web/search endpoint: it returns pre-extracted page
// content chunks instead of raw description text, which is what a
// model actually wants from a search result.
var braveEndpoint = "https://api.search.brave.com/res/v1/llm/context"

type braveSearchResponse struct {
	Grounding struct {
		Generic []struct {
			URL      string   `json:"url"`
			Title    string   `json:"title"`
			Snippets []string `json:"snippets"`
		} `json:"generic"`
	} `json:"grounding"`
}

// braveSnippetRunes caps the snippet text shown per result; llm/context
// chunks are whole page sections, far longer than a classic search
// snippet.
const braveSnippetRunes = 600

func searchBrave(ctx context.Context, client *http.Client, query string, maxResults int) ([]SearchResult, error) {
	key := os.Getenv("BRAVE_SEARCH_API_KEY")
	if key == "" {
		return nil, errors.New("the brave engine requires a Brave Search API key in the BRAVE_SEARCH_API_KEY environment variable")
	}
	if maxResults <= 0 {
		maxResults = 10
	}

	searchURL := braveEndpoint + "?q=" + url.QueryEscape(query) +
		fmt.Sprintf("&count=%d&maximum_number_of_urls=%d", maxResults, maxResults) +
		"&maximum_number_of_snippets_per_url=1&maximum_number_of_tokens_per_url=512"

	req, err := http.NewRequestWithContext(ctx, "GET", searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", key)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &rateLimitError{engine: "brave", detail: "HTTP 429"}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Brave Search API rejected the subscription token (HTTP %d); check BRAVE_SEARCH_API_KEY", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search failed with status code: %d", resp.StatusCode)
	}

	var payload braveSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("failed to parse Brave Search response: %w", err)
	}

	results := make([]SearchResult, 0, len(payload.Grounding.Generic))
	for _, r := range payload.Grounding.Generic {
		if r.URL == "" || len(r.Snippets) == 0 {
			continue
		}
		snippet := strings.Join(strings.Fields(r.Snippets[0]), " ")
		if rs := []rune(snippet); len(rs) > braveSnippetRunes {
			snippet = string(rs[:braveSnippetRunes]) + "\u2026"
		}
		results = append(results, SearchResult{
			Title:    stripHTMLTags(r.Title),
			Link:     r.URL,
			Snippet:  snippet,
			Position: len(results) + 1,
		})
		if len(results) >= maxResults {
			break
		}
	}
	return results, nil
}

// braveHighlightTag matches the <strong>/</strong> emphasis markup Brave
// embeds in result titles and descriptions.
var braveHighlightTag = regexp.MustCompile(`</?[a-zA-Z][^>]*>`)

// stripHTMLTags removes inline markup from API-supplied text.  It is a
// tag stripper, not a sanitizer: only used on trusted single-line fields
// where the markup is emphasis, not structure.
func stripHTMLTags(s string) string {
	return strings.TrimSpace(braveHighlightTag.ReplaceAllString(s, ""))
}

// FormatSearchResults renders Brave's results for the model.
func FormatSearchResults(results []SearchResult) string {
	if len(results) == 0 {
		return "No results found. Try a different query or fetch known URLs directly with web_fetch."
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d search results:\n\n", len(results))
	for _, result := range results {
		fmt.Fprintf(&sb, "%d. %s\n", result.Position, result.Title)
		fmt.Fprintf(&sb, "   URL: %s\n", result.Link)
		fmt.Fprintf(&sb, "   Summary: %s\n\n", result.Snippet)
	}
	return sb.String()
}
