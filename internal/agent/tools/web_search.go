package tools

import (
	"context"
	_ "embed"
	"log/slog"
	"net/http"
	"text/template"
	"time"

	"charm.land/fantasy"
)

//go:embed web_search.md.tpl
var webSearchDescriptionTmpl []byte

var webSearchDescriptionTpl = template.Must(
	template.New("webSearchDescription").
		Parse(string(webSearchDescriptionTmpl)),
)

// NewWebSearchTool creates a web search tool for subagents (no permissions needed).
func NewWebSearchTool(client *http.Client) fantasy.AgentTool {
	if client == nil {
		client = DefaultHTTPClient(30 * time.Second)
	}

	return fantasy.NewParallelAgentTool(
		WebSearchToolName,
		renderToolDescription(webSearchDescriptionTpl),
		func(ctx context.Context, params WebSearchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Query == "" {
				return fantasy.NewTextErrorResponse("query is required"), nil
			}

			maxResults := params.MaxResults
			if maxResults <= 0 {
				maxResults = 10
			}
			if maxResults > 20 {
				maxResults = 20
			}

			results, err := SearchWeb(ctx, client, "brave", params.Query, maxResults)
			slog.Debug("Web search completed", "engine", "brave", "query", params.Query, "results", len(results), "err", err)
			if err != nil {
				// Rate limiting gets a first-class, non-retryable-sounding
				// message; everything else is an ordinary tool error.
				if isRateLimitError(err) {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				return fantasy.NewTextErrorResponse("Failed to search: " + err.Error()), nil
			}

			return fantasy.NewTextResponse(FormatSearchResults(results)), nil
		},
	)
}
