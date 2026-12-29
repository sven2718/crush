package tools

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/PuerkitoBio/goquery"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/redact"
)

const (
	FetchToolName = "fetch"
	MaxFetchSize  = 100 * 1024 // 100KB
)

//go:embed fetch.md.tpl
var fetchDescriptionTmpl []byte

var fetchDescriptionTpl = template.Must(
	template.New("fetchDescription").
		Parse(string(fetchDescriptionTmpl)),
)

type fetchDescriptionData struct {
	GhAvailable    bool
	MaxFetchSizeKB int
	Backend        string
	// AgenticFetch reports whether the agentic_fetch tool is enabled
	// in this session; the local-mode description only cross-references
	// tools that actually exist.
	AgenticFetch bool
}

func fetchDescription(backendLabel string, agenticFetchEnabled bool) string {
	return renderTemplate(fetchDescriptionTpl, fetchDescriptionData{
		GhAvailable:    ghAvailable,
		MaxFetchSizeKB: MaxFetchSize / 1024,
		Backend:        backendLabel,
		AgenticFetch:   agenticFetchEnabled,
	})
}

// FetchBackendFunc fetches a URL through a provider-API backend
// (e.g. Moonshot's /v1/tools/fetch) and returns the page as markdown.
// See coordinator.webFetchBackend for the available implementations.
type FetchBackendFunc func(ctx context.Context, url string) (markdown string, err error)

func NewFetchTool(permissions permission.Service, workingDir string, client *http.Client) fantasy.AgentTool {
	return NewFetchToolWithBackend(permissions, workingDir, client, nil, "", true)
}

// fetchClients returns the clients for reading a page and for saving a file.
// A save streams a whole file, so it gets a longer limit; a given client is
// used for both.
func fetchClients(client *http.Client) (page, save *http.Client) {
	if client != nil {
		return client, client
	}
	return DefaultHTTPClient(30 * time.Second), DefaultHTTPClient(maxDownloadTimeout * time.Second)
}

// NewFetchToolWithBackend is NewFetchTool with an optional provider-API
// backend. When backend is non-nil the tool registers a slimmer parameter set
// (no format - the backend decides the extraction) and returns the backend's
// markdown; backendLabel names the backend in the tool description, e.g.
// "kimi /tools/fetch". agenticFetchEnabled controls whether the local-mode
// description cross-references agentic_fetch.
func NewFetchToolWithBackend(permissions permission.Service, workingDir string, client *http.Client, backend FetchBackendFunc, backendLabel string, agenticFetchEnabled bool) fantasy.AgentTool {
	if backend != nil {
		return newBackendFetchTool(permissions, workingDir, backend, backendLabel, agenticFetchEnabled)
	}
	client, saveClient := fetchClients(client)
	root := fsext.NewRoot(workingDir)

	return fantasy.NewParallelAgentTool(
		FetchToolName,
		fetchDescription("", agenticFetchEnabled),
		func(ctx context.Context, params FetchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.URL == "" {
				return fantasy.NewTextErrorResponse("URL parameter is required"), nil
			}
			if params.FilePath != "" {
				if !strings.HasPrefix(params.URL, "http://") && !strings.HasPrefix(params.URL, "https://") {
					return fantasy.NewTextErrorResponse("URL must start with http:// or https://"), nil
				}
				return saveURL(ctx, call.ID, saveClient, permissions, root, workingDir, params.URL, params.FilePath, params.Timeout)
			}

			format := strings.ToLower(cmp.Or(params.Format, "markdown"))
			if format != "text" && format != "markdown" && format != "html" {
				return fantasy.NewTextErrorResponse("Format must be one of: text, markdown, html"), nil
			}

			if !strings.HasPrefix(params.URL, "http://") && !strings.HasPrefix(params.URL, "https://") {
				return fantasy.NewTextErrorResponse("URL must start with http:// or https://"), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
			}

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        workingDir,
					GrantKey:    URLOrigin(params.URL),
					ToolCallID:  call.ID,
					ToolName:    FetchToolName,
					Action:      "fetch",
					Description: fmt.Sprintf("Fetch content from URL: %s", params.URL),
					Params:      FetchPermissionsParams{URL: params.URL, Format: format, Timeout: params.Timeout},
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			// maxFetchTimeoutSeconds is the maximum allowed timeout for fetch requests (2 minutes)
			const maxFetchTimeoutSeconds = 120

			// Handle timeout with context
			requestCtx := ctx
			if params.Timeout > 0 {
				if params.Timeout > maxFetchTimeoutSeconds {
					params.Timeout = maxFetchTimeoutSeconds
				}
				var cancel context.CancelFunc
				requestCtx, cancel = context.WithTimeout(ctx, time.Duration(params.Timeout)*time.Second)
				defer cancel()
			}

			body, contentType, err := FetchURLRaw(requestCtx, client, params.URL)
			if err != nil {
				return fantasy.NewTextErrorResponse("Failed to fetch URL: " + err.Error()), nil
			}

			if !utf8.Valid(body) {
				return fantasy.NewTextErrorResponse("Response content is not valid UTF-8"), nil
			}
			content := string(body)

			switch format {
			case "text":
				if strings.Contains(contentType, "text/html") {
					text, err := extractTextFromHTML(content)
					if err != nil {
						return fantasy.NewTextErrorResponse("Failed to extract text from HTML: " + err.Error()), nil
					}
					content = text
				}

			case "markdown":
				content, err = ConvertFetchedBody(body, contentType)
				if err != nil {
					return fantasy.NewTextErrorResponse("Failed to convert response: " + err.Error()), nil
				}
				content = "```\n" + content + "\n```"

			case "html":
				// return only the body of the HTML document
				if strings.Contains(contentType, "text/html") {
					doc, err := goquery.NewDocumentFromReader(strings.NewReader(content))
					if err != nil {
						return fantasy.NewTextErrorResponse("Failed to parse HTML: " + err.Error()), nil
					}
					body, err := doc.Find("body").Html()
					if err != nil {
						return fantasy.NewTextErrorResponse("Failed to extract body from HTML: " + err.Error()), nil
					}
					if body == "" {
						return fantasy.NewTextErrorResponse("No body content found in HTML"), nil
					}
					content = "<html>\n<body>\n" + body + "\n</body>\n</html>"
				}
			}
			// Hide secrets before the cut can leave a piece of one too short
			// to recognize. The capped tool wrapper adds the note.
			content = redact.Hide(ctx, content)
			if int64(len(content)) >= MaxFetchSize {
				content = content[:min(len(content), MaxFetchSize)]
				content += fmt.Sprintf("\n\n[Content truncated to %d bytes]", MaxFetchSize)
			}

			return fantasy.NewTextResponse(content), nil
		},
	)
}

// newBackendFetchTool registers the fetch tool against a provider-API
// backend.  The parameter set omits format - the backend decides the
// extraction (always markdown) - because tool docs shouldn't
// advertise knobs that do nothing in this session.
func newBackendFetchTool(permissions permission.Service, workingDir string, backend FetchBackendFunc, backendLabel string, agenticFetchEnabled bool) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		FetchToolName,
		fetchDescription(backendLabel, agenticFetchEnabled),
		func(ctx context.Context, params FetchBackendParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.URL == "" {
				return fantasy.NewTextErrorResponse("URL parameter is required"), nil
			}
			if !strings.HasPrefix(params.URL, "http://") && !strings.HasPrefix(params.URL, "https://") {
				return fantasy.NewTextErrorResponse("URL must start with http:// or https://"), nil
			}

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for fetch")
			}

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        workingDir,
					ToolCallID:  call.ID,
					ToolName:    FetchToolName,
					Action:      "fetch",
					Description: fmt.Sprintf("Fetch content from URL: %s", params.URL),
					Params:      FetchBackendPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			const maxFetchTimeoutSeconds = 120
			requestCtx := ctx
			if params.Timeout > 0 {
				if params.Timeout > maxFetchTimeoutSeconds {
					params.Timeout = maxFetchTimeoutSeconds
				}
				var cancel context.CancelFunc
				requestCtx, cancel = context.WithTimeout(ctx, time.Duration(params.Timeout)*time.Second)
				defer cancel()
			}

			content, err := backend(requestCtx, params.URL)
			if err != nil {
				return fantasy.NewTextErrorResponse("Fetch backend failed: " + err.Error()), nil
			}
			return fantasy.NewTextResponse(fenceAndTruncate(content)), nil
		},
	)
}

// fenceAndTruncate wraps backend markdown in a code fence and caps it
// at MaxFetchSize, matching the local fetch tool's output shape.
func fenceAndTruncate(content string) string {
	content = "```\n" + content + "\n```"
	if int64(len(content)) >= MaxFetchSize {
		content = content[:MaxFetchSize]
		content += fmt.Sprintf("\n\n[Content truncated to %d bytes]", MaxFetchSize)
	}
	return content
}

func extractTextFromHTML(html string) (string, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(prepareHTMLForExtraction(html)))
	if err != nil {
		return "", err
	}

	text := strings.Join(strings.Fields(doc.Text()), " ")
	return text, nil
}

// URLOrigin returns a URL's scheme and host, which a session grant covers. A
// URL that does not parse covers only itself.
func URLOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	switch scheme {
	case "http":
		host = strings.TrimSuffix(host, ":80")
	case "https":
		host = strings.TrimSuffix(host, ":443")
	}
	return scheme + "://" + host
}
