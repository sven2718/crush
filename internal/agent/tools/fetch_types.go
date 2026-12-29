package tools

// AgenticFetchToolName is the name of the agentic fetch tool.
const AgenticFetchToolName = "agentic_fetch"

// WebFetchToolName is the name of the web_fetch tool.
const WebFetchToolName = "web_fetch"

// WebSearchToolName is the name of the web_search tool for subagents.
const WebSearchToolName = "web_search"

// LargeContentThreshold is the size threshold for saving content to a file.
const LargeContentThreshold = 50000 // 50KB

// AgenticFetchParams defines the parameters for the agentic fetch tool.
type AgenticFetchParams struct {
	URL    string `json:"url,omitempty" description:"URL to fetch; omit to search the web"`
	Prompt string `json:"prompt" description:"What to find or extract"`
}

// AgenticFetchPermissionsParams defines the permission parameters for the agentic fetch tool.
type AgenticFetchPermissionsParams struct {
	URL    string `json:"url,omitempty"`
	Prompt string `json:"prompt"`
}

// WebFetchParams defines the parameters for the web_fetch tool.
type WebFetchParams struct {
	URL string `json:"url"`
}

// WebSearchParams defines the parameters for the web_search tool.
type WebSearchParams struct {
	Query      string `json:"query" description:"The search query to find information on the web"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of results to return (default: 10, max: 20)"`
}

// FetchParams defines the parameters for the simple fetch tool.
type FetchParams struct {
	URL      string `json:"url"`
	Format   string `json:"format,omitempty" description:"text, markdown (default), or html"`
	Timeout  int    `json:"timeout,omitempty" description:"Seconds (max 120, or 600 with file_path)"`
	FilePath string `json:"file_path,omitempty" description:"Save the body to this file instead of returning it (binary-safe, overwrites)"`
}

// FetchBackendParams defines the parameters for the fetch tool when a
// provider-API backend is configured.  The backend decides the
// extraction (always markdown), so there is no format knob.
type FetchBackendParams struct {
	URL     string `json:"url" description:"The URL to fetch content from"`
	Timeout int    `json:"timeout,omitempty" description:"Optional timeout in seconds (max 120)"`
}

// FetchBackendPermissionsParams defines the permission parameters for
// the backend-routed fetch tool.
type FetchBackendPermissionsParams struct {
	URL     string `json:"url"`
	Timeout int    `json:"timeout,omitempty"`
}

// FetchPermissionsParams defines the permission parameters for the simple fetch tool.
type FetchPermissionsParams struct {
	URL     string `json:"url"`
	Format  string `json:"format"`
	Timeout int    `json:"timeout,omitempty"`
}
