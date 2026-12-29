package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
)

// This file implements the optional provider-API backends for the
// web_search and fetch tools (config: options.web_search_backend /
// options.fetch_backend, see config.WebToolBackend).  A backend is
// just a function the tool handler calls instead of its local
// default implementation, which makes A/B-testing a provider's web
// tooling against the local path a one-line crush.json change.
//
// Two backend shapes exist:
//
//   - Plain HTTP tool endpoints (Moonshot's /v1/tools/search and
//     /v1/tools/fetch): no model call, keyed by the provider's
//     existing base_url + api_key.  Selected by naming the provider
//     alone ({"provider": "kimi"}).
//   - Provider-native server-side search (Anthropic web_search,
//     OpenAI Responses web_search): a one-shot model call with the
//     provider-defined tool attached; the model searches server-side
//     and we return its synthesized answer.  Selected by naming
//     provider + model.
//   - DashScope Responses API (Alibaba's qwen models): same
//     provider-native shape, but spoken as raw HTTP against
//     {base_url}/responses with the built-in web_search and
//     web_extractor tools, since fantasy has no dashscope provider.
//     Selected by naming provider + model on a dashscope base_url.

// webSearchFn answers a search query, returning text formatted for
// direct inclusion in a tool response.
type webSearchFn func(ctx context.Context, query string, maxResults int) (string, error)

// webFetchFn fetches a URL, returning the page as markdown.
type webFetchFn func(ctx context.Context, url string) (string, error)

// agenticFetchFn runs a full research-and-synthesize pass for a
// prompt, returning the synthesized answer.  This is the remote
// counterpart of the agentic_fetch sub-agent.
type agenticFetchFn func(ctx context.Context, prompt string) (string, error)

// webSearchBackend resolves options.web_search_backend into a search
// function.  A nil config returns nil (caller keeps the local
// default); a misconfigured backend returns an error so registration
// can warn-and-fall-back rather than failing tool setup.
func (c *coordinator) webSearchBackend() (webSearchFn, error) {
	backend := c.cfg.Config().Options.WebSearchBackend
	if backend == nil {
		return nil, nil
	}
	// "brave" is a reserved pseudo-provider: the Brave Search API
	// needs no providers-section entry, just BRAVE_SEARCH_API_KEY in
	// the environment.  Routing through here (rather than the local
	// engine knob) removes the engine parameter from the tool schema,
	// so the agent can't wander back to the flaky scrapers.
	if backend.Provider == "brave" {
		if backend.Model != "" {
			return nil, fmt.Errorf("provider \"brave\" has no model-scoped variant; omit the model field")
		}
		if os.Getenv("BRAVE_SEARCH_API_KEY") == "" {
			return nil, fmt.Errorf("provider \"brave\" requires BRAVE_SEARCH_API_KEY in the environment")
		}
		return braveWebSearch(nil), nil
	}
	providerCfg, err := c.webToolProviderCfg(backend)
	if err != nil {
		return nil, err
	}
	if backend.Model == "" {
		if isMoonshotURL(providerCfg.BaseURL) {
			endpoint := backend.Endpoint
			if endpoint == "" {
				endpoint = "search"
			}
			if endpoint != "search" && endpoint != "search_pro" {
				return nil, fmt.Errorf("provider %q: unknown Moonshot search endpoint %q (want \"search\" or \"search_pro\")", backend.Provider, endpoint)
			}
			return c.moonshotSearch(providerCfg, endpoint), nil
		}
		return nil, fmt.Errorf("provider %q has no known plain-HTTP web search endpoint; set a model to use a provider-native search tool", backend.Provider)
	}
	return nil, fmt.Errorf("provider-native search (provider %q, model %q) synthesizes answers rather than returning a ranked site list; configure it as agentic_fetch_backend instead", backend.Provider, backend.Model)
}

// agenticFetchBackend resolves options.agentic_fetch_backend into a
// research function; same nil/error contract as webSearchBackend.
func (c *coordinator) agenticFetchBackend() (agenticFetchFn, error) {
	backend := c.cfg.Config().Options.AgenticFetchBackend
	if backend == nil {
		return nil, nil
	}
	providerCfg, err := c.webToolProviderCfg(backend)
	if err != nil {
		return nil, err
	}
	if backend.Model == "" {
		if isMoonshotURL(providerCfg.BaseURL) {
			// Moonshot's plain-HTTP search endpoints return ranked
			// results, not synthesized answers; they belong in
			// web_search_backend, not here.
			return nil, fmt.Errorf("provider %q: Moonshot's /tools/search endpoints return ranked results rather than synthesized answers; configure them as web_search_backend instead", backend.Provider)
		}
		return nil, fmt.Errorf("provider %q has no known plain-HTTP research endpoint; set a model to use a provider-native search tool", backend.Provider)
	}
	if isDashscopeURL(providerCfg.BaseURL) {
		return c.dashscopeResearch(providerCfg, backend.Model), nil
	}
	fn, err := c.nativeSearchTool(providerCfg, backend.Model)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, prompt string) (string, error) {
		return fn(ctx, prompt, 0)
	}, nil
}

// webFetchBackend resolves options.fetch_backend into a fetch
// function; same nil/error contract as webSearchBackend.
func (c *coordinator) webFetchBackend() (webFetchFn, error) {
	backend := c.cfg.Config().Options.WebFetchBackend
	if backend == nil {
		return nil, nil
	}
	providerCfg, err := c.webToolProviderCfg(backend)
	if err != nil {
		return nil, err
	}
	if backend.Model == "" {
		if isMoonshotURL(providerCfg.BaseURL) {
			return c.moonshotFetch(providerCfg), nil
		}
		return nil, fmt.Errorf("provider %q has no known plain-HTTP URL fetch endpoint", backend.Provider)
	}
	// No provider-native server-side fetch tool exists in fantasy yet
	// (Anthropic's web_fetch and OpenAI's equivalents are unwired), so
	// a model-scoped fetch backend is always an error for now.
	return nil, fmt.Errorf("provider-native fetch (provider %q, model %q) is not supported yet; use a plain HTTP fetch backend such as Moonshot's /tools/fetch", backend.Provider, backend.Model)
}

// webToolProviderCfg looks up and credential-resolves the backend's
// provider entry.
func (c *coordinator) webToolProviderCfg(backend *config.WebToolBackend) (config.ProviderConfig, error) {
	providerCfg, ok := c.cfg.Config().Providers.Get(backend.Provider)
	if !ok {
		return config.ProviderConfig{}, fmt.Errorf("web tool backend provider %q is not configured", backend.Provider)
	}
	providerCfg.APIKey, _ = c.cfg.Resolve(providerCfg.APIKey)
	providerCfg.BaseURL, _ = c.cfg.Resolve(providerCfg.BaseURL)
	return providerCfg, nil
}

// --- Moonshot plain-HTTP tool endpoints ---

func isMoonshotURL(baseURL string) bool {
	return strings.Contains(baseURL, "moonshot")
}

// moonshotToolsURL converts the provider's OpenAI-compatible base URL
// (https://api.moonshot.ai/v1) into one of its tool endpoints.
func moonshotToolsURL(baseURL, endpoint string) string {
	return strings.TrimSuffix(baseURL, "/") + "/tools/" + endpoint
}

// moonshotPost issues an authenticated POST to a Moonshot tool
// endpoint and returns the decoded JSON body.
func moonshotPost(ctx context.Context, providerCfg config.ProviderConfig, endpoint string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, moonshotToolsURL(providerCfg.BaseURL, endpoint), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+providerCfg.APIKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("moonshot /tools/%s returned status %d: %s", endpoint, resp.StatusCode, truncateForError(string(respBody)))
	}
	return respBody, nil
}

func truncateForError(s string) string {
	const max = 300
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// moonshotSearch implements webSearchFn against Moonshot's
// /v1/tools/search ("Web Search Basic") and /v1/tools/search_pro
// ("Web Search Pro") endpoints.  Both return the same structured
// search_results array; Pro additionally attaches per-result content
// chunks with relevance scores (and supports sites/time_window
// request filters, which we don't expose).  Chunk text is passed
// through verbatim: the point of routing to Pro is the richer
// payload, and truncating it would quietly defeat the experiment.
func (c *coordinator) moonshotSearch(providerCfg config.ProviderConfig, endpoint string) webSearchFn {
	type chunk struct {
		Text  string  `json:"text"`
		Score float64 `json:"score"`
	}
	type searchResult struct {
		Title    string  `json:"title"`
		URL      string  `json:"url"`
		Snippet  string  `json:"snippet"`
		SiteName string  `json:"site_name"`
		Date     string  `json:"date"`
		Chunks   []chunk `json:"chunks"`
	}
	label := "Kimi web search"
	if endpoint == "search_pro" {
		label = "Kimi web search pro"
	}
	return func(ctx context.Context, query string, maxResults int) (string, error) {
		payload := map[string]any{"text_query": query}
		if maxResults > 0 {
			payload["limit"] = maxResults
		}
		respBody, err := moonshotPost(ctx, providerCfg, endpoint, payload)
		if err != nil {
			return "", err
		}
		var decoded struct {
			SearchResults []searchResult `json:"search_results"`
		}
		if err := json.Unmarshal(respBody, &decoded); err != nil {
			return "", fmt.Errorf("decoding moonshot search response: %w", err)
		}
		results := decoded.SearchResults
		if maxResults > 0 && len(results) > maxResults {
			results = results[:maxResults]
		}
		if len(results) == 0 {
			return "No results found.", nil
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Found %d search results (via %s):\n\n", len(results), label)
		for i, r := range results {
			fmt.Fprintf(&sb, "%d. %s\n", i+1, r.Title)
			fmt.Fprintf(&sb, "   URL: %s\n", r.URL)
			if r.Snippet != "" {
				fmt.Fprintf(&sb, "   Summary: %s\n", r.Snippet)
			}
			for _, ch := range r.Chunks {
				fmt.Fprintf(&sb, "   Chunk (score %.2f): %s\n", ch.Score, ch.Text)
			}
			sb.WriteString("\n")
		}
		return sb.String(), nil
	}
}

// moonshotFetch implements webFetchFn against /v1/tools/fetch (page
// title + body as markdown).
func (c *coordinator) moonshotFetch(providerCfg config.ProviderConfig) webFetchFn {
	return func(ctx context.Context, url string) (string, error) {
		respBody, err := moonshotPost(ctx, providerCfg, "fetch", map[string]any{"url": url})
		if err != nil {
			return "", err
		}
		var decoded struct {
			Title    string `json:"title"`
			URL      string `json:"url"`
			Markdown string `json:"markdown"`
		}
		if err := json.Unmarshal(respBody, &decoded); err != nil {
			return "", fmt.Errorf("decoding moonshot fetch response: %w", err)
		}
		if decoded.Markdown == "" {
			return fmt.Sprintf("The fetch backend returned no content for %s.", url), nil
		}
		var sb strings.Builder
		if decoded.Title != "" {
			fmt.Fprintf(&sb, "# %s\n\n", decoded.Title)
		}
		sb.WriteString(decoded.Markdown)
		return sb.String(), nil
	}
}

// --- DashScope Responses API (qwen built-in web_search/web_extractor) ---

func isDashscopeURL(baseURL string) bool {
	return strings.Contains(baseURL, "dashscope")
}

// dashscopeResearch implements agenticFetchFn against DashScope's
// Responses API ({base_url}/responses) with the built-in web_search
// and web_extractor tools attached.  The model runs its search (and,
// when the prompt names specific pages, extraction) loop server-side;
// the final message text is the synthesized answer.
//
// This exists as raw HTTP rather than going through fantasy because
// fantasy has no dashscope provider, and the OpenAI-compatible chat
// completions endpoint silently ignores enable_search on current qwen
// models (probed 2026-10-22 on US Virginia and Singapore: the model
// answers from training data).  The Responses API is the only
// DashScope surface where qwen's server-side search actually fires,
// and the only one that returns per-tool usage (usage.x_tools).
//
// The provider's extra_body (e.g. enable_thinking) is merged into the
// request, so thinking can be toggled from crush.json.  Empirically
// (qwen3.8-flash, US Virginia): thinking off answers simple research
// questions in ~8s with a single search; thinking on runs ~30s with
// multi-round search and deeper synthesis.
func (c *coordinator) dashscopeResearch(providerCfg config.ProviderConfig, modelID string) agenticFetchFn {
	type responseContent struct {
		Text string `json:"text"`
	}
	type searchAction struct {
		Queries []string `json:"queries"`
		Sources []struct {
			URL string `json:"url"`
		} `json:"sources"`
	}
	type responseItem struct {
		Type    string            `json:"type"`
		Status  string            `json:"status"`
		Content []responseContent `json:"content"`
		// Action carries the queries and source URLs of
		// web_search_call items; absent on other item types.
		Action *searchAction `json:"action"`
		// Goal names what a web_extractor_call item was asked to
		// pull from its page (typically includes the URL).
		Goal string `json:"goal"`
	}
	type responseBody struct {
		Status string         `json:"status"`
		Output []responseItem `json:"output"`
		Usage  map[string]any `json:"usage"`
	}
	return func(ctx context.Context, prompt string) (string, error) {
		// web_extractor only exists in thinking mode ("Normal mode
		// does not support web_extractor", HTTP 400 otherwise), so
		// it's attached unless the provider forces thinking off.
		thinkingOff := providerCfg.ExtraBody["enable_thinking"] == false
		tools := []map[string]string{{"type": "web_search"}}
		instructions := "You are a web research agent. Use web_search to research the user's request, then answer concisely and factually. Always cite the source URLs you relied on."
		if !thinkingOff {
			tools = append(tools, map[string]string{"type": "web_extractor"})
			instructions = "You are a web research agent. Use web_search (and web_extractor when the question names specific URLs) to research the user's request, then answer concisely and factually. Always cite the source URLs you relied on."
		}
		payload := map[string]any{
			"model":        modelID,
			"instructions": instructions,
			"input":        prompt,
			"tools":        tools,
		}
		for k, v := range providerCfg.ExtraBody {
			payload[k] = v
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		url := strings.TrimSuffix(providerCfg.BaseURL, "/") + "/responses"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+providerCfg.APIKey)
		req.Header.Set("Content-Type", "application/json")

		// Research passes are slow (tens of seconds with thinking on);
		// budget well past the observed worst case.
		client := &http.Client{Timeout: 5 * time.Minute}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("dashscope /responses returned status %d: %s", resp.StatusCode, truncateForError(string(respBody)))
		}
		var decoded responseBody
		if err := json.Unmarshal(respBody, &decoded); err != nil {
			return "", fmt.Errorf("decoding dashscope responses payload: %w", err)
		}
		var texts []string
		var queries, extractionGoals []string
		var sources []researchSource
		seenSource := map[string]bool{}
		for _, item := range decoded.Output {
			switch item.Type {
			case "message":
				for _, content := range item.Content {
					if t := strings.TrimSpace(content.Text); t != "" {
						texts = append(texts, t)
					}
				}
			case "web_search_call":
				if item.Action == nil {
					continue
				}
				queries = append(queries, item.Action.Queries...)
				for _, s := range item.Action.Sources {
					if s.URL != "" && !seenSource[s.URL] {
						seenSource[s.URL] = true
						sources = append(sources, researchSource{URL: s.URL})
					}
				}
			case "web_extractor_call":
				if item.Goal != "" {
					extractionGoals = append(extractionGoals, item.Goal)
				}
			}
		}
		text := strings.Join(texts, "\n\n")
		if text == "" {
			return "", fmt.Errorf("dashscope research returned an empty answer (status: %s)", decoded.Status)
		}
		// The synthesized answer usually cites inline, but the
		// structured tool-call metadata is the authoritative record of
		// what was actually searched and read - pass it through so the
		// calling model can audit (or follow up on) the research
		// instead of trusting the summary blindly.
		text += formatResearchProvenance(queries, sources, extractionGoals)
		slog.Debug("DashScope research completed", "provider", providerCfg.ID, "model", modelID, "tools", decoded.Usage["x_tools"])
		return text, nil
	}
}

// researchSource is one consulted URL in a research answer's
// provenance block; Title is optional (DashScope's web_search_call
// items carry bare URLs).
type researchSource struct {
	URL   string
	Title string
}

// formatResearchProvenance renders the trailing metadata block for a
// provider-native research answer: the queries issued, the unique
// source URLs the searches returned, and any page-extraction goals.
// The source list is capped because a multi-round search can return
// dozens of URLs; the cap keeps the tail informative rather than a
// link dump.
func formatResearchProvenance(queries []string, sources []researchSource, extractionGoals []string) string {
	const maxSources = 15
	if len(queries) == 0 && len(sources) == 0 && len(extractionGoals) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n---\nResearch provenance:\n")
	if len(queries) > 0 {
		sb.WriteString("- Search queries:\n")
		for _, q := range queries {
			fmt.Fprintf(&sb, "  - %q\n", q)
		}
	}
	for _, g := range extractionGoals {
		fmt.Fprintf(&sb, "- Page extraction: %s\n", g)
	}
	if len(sources) > 0 {
		shown := sources
		if len(shown) > maxSources {
			shown = shown[:maxSources]
		}
		fmt.Fprintf(&sb, "- Sources consulted (%d unique", len(sources))
		if len(shown) < len(sources) {
			fmt.Fprintf(&sb, ", first %d shown", len(shown))
		}
		sb.WriteString("):\n")
		for _, s := range shown {
			if s.Title != "" {
				fmt.Fprintf(&sb, "  - %s - %s\n", s.Title, s.URL)
			} else {
				fmt.Fprintf(&sb, "  - %s\n", s.URL)
			}
		}
	}
	return sb.String()
}

// --- Provider-native server-side search (one-shot model call) ---

// nativeWebSearchTool selects the provider-defined search tool using the
// model's wire protocol. Catwalk calls Anthropic's protocol "messages" and
// OpenAI's Responses protocol "responses"; accept their legacy provider names
// too, since both spellings occur in existing configurations.
func nativeWebSearchTool(providerType catwalk.Type, modelID string) (fantasy.ProviderDefinedTool, error) {
	switch providerType {
	case catwalk.TypeMessages, anthropic.Name:
		return anthropic.WebSearchTool(nil), nil
	case catwalk.TypeResponses, openai.Name:
		if !openai.IsResponsesModel(modelID) {
			return fantasy.ProviderDefinedTool{}, fmt.Errorf("model %q does not use OpenAI's Responses API, which is required for its server-side web_search", modelID)
		}
		return openai.WebSearchTool(nil), nil
	default:
		return fantasy.ProviderDefinedTool{}, fmt.Errorf("provider type %q has no provider-native web search tool wired in fantasy", providerType)
	}
}

// nativeSearchTool builds a webSearchFn that fires a single request
// at the configured model with the provider's server-side web_search
// tool attached.  The provider executes the search mid-request; the
// model's answer (with whatever citations it includes) is the result.
func (c *coordinator) nativeSearchTool(providerCfg config.ProviderConfig, modelID string) (webSearchFn, error) {
	selected := config.SelectedModel{Provider: providerCfg.ID, Model: modelID}
	catwalkModel := c.cfg.Config().GetModel(providerCfg.ID, modelID)
	if catwalkModel == nil {
		// Research backends may use models that aren't offered in the
		// interactive model picker. The provider's wire protocol is enough
		// to construct one; catalog metadata is only an optional override.
		catwalkModel = &catwalk.Model{ID: modelID}
	}
	providerTool, err := nativeWebSearchTool(catwalkModel.EffectiveType(providerCfg.Type), modelID)
	if err != nil {
		return nil, err
	}

	provider, err := c.buildProvider(providerCfg, selected, true, catwalkModel.EffectiveType(providerCfg.Type))
	if err != nil {
		return nil, fmt.Errorf("building web search backend provider: %w", err)
	}
	lm, err := provider.LanguageModel(context.Background(), modelID)
	if err != nil {
		return nil, fmt.Errorf("building web search backend model: %w", err)
	}
	lm = newRequestGuardModel(lm, c.cfg.Config().Options.GetRequestTimeout())

	return func(ctx context.Context, query string, _ int) (string, error) {
		// The provider tool searches server-side but never opens
		// pages, so answers built on it alone are snippet-trust
		// exercises (observed: the sonnet backend confidently citing
		// a stale go.mod version from a search snippet).  Pair it
		// with a client-side fetch tool so the model can read the
		// pages its search surfaces.  Pages too large for the
		// response land in a per-call scratch dir.
		fetchDir, err := os.MkdirTemp("", "crush-native-search-*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(fetchDir)

		agent := fantasy.NewAgent(
			lm,
			fantasy.WithSystemPrompt("You are a web research assistant. Use the web_search tool to find relevant pages, and the fetch tool to actually read the pages your answer depends on - never state a page's contents from a search snippet alone when you can fetch the page. Answer concisely and factually, and always cite the source URLs you relied on."),
			fantasy.WithProviderDefinedTools(providerTool),
			// grep/glob let the model work pages that fetched too
			// large for inline return (they land in fetchDir).
			fantasy.WithTools(
				tools.NewWebFetchTool(fetchDir, nil, nil),
				tools.NewGrepTool(c.permissions, fetchDir, c.cfg.Config().Tools.Grep),
				tools.NewGlobTool(c.permissions, fetchDir, c.cfg.Config().Tools.Glob),
			),
			fantasy.WithUserAgent(userAgent),
		)
		result, err := agent.Generate(ctx, fantasy.AgentCall{Prompt: query})
		if err != nil {
			return "", err
		}
		// Provider search responses interleave text blocks with
		// server-tool blocks, and the synthesized answer is the LAST
		// text; Response.Content.Text() returns only the first block,
		// which truncates the answer to its opening fragment.
		var texts []string
		var queries []string
		var sources []researchSource
		seenSource := map[string]bool{}
		for _, content := range result.Response.Content {
			if tc, ok := fantasy.AsContentType[fantasy.TextContent](content); ok {
				if t := strings.TrimSpace(tc.Text); t != "" {
					texts = append(texts, t)
				}
				continue
			}
			// Provider-executed search calls carry the issued query
			// in their input; source blocks carry the result URLs.
			// Both are passed through so the calling model can audit
			// the research instead of trusting the summary blindly.
			if sc, ok := fantasy.AsContentType[fantasy.SourceContent](content); ok {
				if sc.URL != "" && !seenSource[sc.URL] {
					seenSource[sc.URL] = true
					sources = append(sources, researchSource{URL: sc.URL, Title: sc.Title})
				}
				continue
			}
			if tc, ok := fantasy.AsContentType[fantasy.ToolCallContent](content); ok && tc.ProviderExecuted {
				var input struct {
					Query string `json:"query"`
				}
				if json.Unmarshal([]byte(tc.Input), &input) == nil && input.Query != "" {
					queries = append(queries, input.Query)
				}
			}
		}
		text := strings.Join(texts, "\n\n")
		if strings.TrimSpace(text) == "" {
			return "", fmt.Errorf("search backend returned an empty answer (finish reason: %s)", result.Response.FinishReason)
		}
		text += formatResearchProvenance(queries, sources, nil)
		slog.Debug("Native web search completed", "provider", providerCfg.ID, "model", modelID, "usage", result.TotalUsage)
		return text, nil
	}, nil
}

// braveWebSearch routes web_search through the Brave Search API (see
// tools.searchBrave).  A nil client gets the same default transport
// the other web tools use.
func braveWebSearch(client *http.Client) webSearchFn {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return func(ctx context.Context, query string, maxResults int) (string, error) {
		results, err := tools.SearchWeb(ctx, client, "brave", query, maxResults)
		if err != nil {
			return "", err
		}
		return tools.FormatSearchResults(results), nil
	}
}
