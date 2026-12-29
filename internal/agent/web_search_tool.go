package agent

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"strings"

	"charm.land/fantasy"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/permission"
)

// The coder-level web_search tool.  Unlike the identically-named
// sub-agent tool (tools.NewWebSearchTool, used inside agentic_fetch),
// this one is permission-gated and can be routed through a
// provider-API backend configured via options.web_search_backend -
// see web_backends.go.

//go:embed templates/web_search.md
var webSearchToolDescriptionTmpl string

var webSearchToolDescriptionTpl = template.Must(
	template.New("webSearchToolDescription").Parse(webSearchToolDescriptionTmpl),
)

type webSearchToolParams struct {
	Query      string `json:"query" description:"The search query to find information on the web"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of results to return (default: 10, max: 20)"`
}

type webSearchToolPermissionsParams struct {
	Query string `json:"query"`
}

// webSearchToolDescription renders the tool docs for the active
// backend (empty label = local search-engine scraping).
func webSearchToolDescription(backendLabel string) string {
	var sb strings.Builder
	_ = webSearchToolDescriptionTpl.Execute(&sb, map[string]any{
		"Backend":     backendLabel,
		"GhAvailable": tools.GhAvailable(),
	})
	return sb.String()
}

// webSearchTool builds the coder web_search tool.  search is the
// resolved backend (local default when no backend is configured);
// backendLabel names a provider backend in the docs, or is empty in
// local mode.
func (c *coordinator) webSearchTool(search webSearchFn, backendLabel string) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		tools.WebSearchToolName,
		webSearchToolDescription(backendLabel),
		func(ctx context.Context, params webSearchToolParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return c.runWebSearch(ctx, search, params.Query, params.MaxResults, call)
		},
	)
}

// runWebSearch is the shared handler core behind the local and
// backend-routed web_search registrations.
func (c *coordinator) runWebSearch(ctx context.Context, search webSearchFn, query string, maxResults int, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if query == "" {
		return fantasy.NewTextErrorResponse("query is required"), nil
	}

	if maxResults <= 0 {
		maxResults = 10
	}
	if maxResults > 20 {
		maxResults = 20
	}

	sessionID := tools.GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session id missing from context")
	}

	p, err := c.permissions.Request(
		ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        c.cfg.WorkingDir(),
			ToolCallID:  call.ID,
			ToolName:    tools.WebSearchToolName,
			Action:      "search",
			Description: fmt.Sprintf("Search the web: %s", query),
			Params:      webSearchToolPermissionsParams{Query: query},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		return tools.NewPermissionDeniedResponse(), nil
	}

	out, err := search(ctx, query, maxResults)
	if err != nil {
		return fantasy.NewTextErrorResponse("Failed to search: " + err.Error()), nil
	}
	return fantasy.NewTextResponse(out), nil
}
