package agent

import (
	"context"
	"os"
	"testing"

	"github.com/charmbracelet/crush/internal/config"
)

// TestLiveMoonshotWebBackends exercises the Moonshot /tools/search
// and /tools/fetch backends against the real API.  Skipped unless
// CRUSH_LIVE_SMOKE=1 and KIMI_API_KEY are set, since it depends on an
// external service and bills a real account.
func TestLiveMoonshotWebBackends(t *testing.T) {
	if os.Getenv("CRUSH_LIVE_SMOKE") != "1" {
		t.Skip("set CRUSH_LIVE_SMOKE=1 to run live backend smoke test")
	}
	apiKey := os.Getenv("KIMI_API_KEY")
	if apiKey == "" {
		t.Skip("KIMI_API_KEY not set")
	}

	providerCfg := config.ProviderConfig{
		ID:      "kimi",
		BaseURL: "https://api.moonshot.ai/v1",
		APIKey:  apiKey,
	}
	c := &coordinator{}
	ctx := context.Background()

	search := c.moonshotSearch(providerCfg, "search")
	out, err := search(ctx, "stars in shadow game", 5)
	if err != nil {
		t.Fatalf("moonshot search: %v", err)
	}
	t.Logf("search output (truncated): %.400s", out)

	fetch := c.moonshotFetch(providerCfg)
	page, err := fetch(ctx, "https://example.com")
	if err != nil {
		t.Fatalf("moonshot fetch: %v", err)
	}
	if page == "" {
		t.Fatal("moonshot fetch returned empty page")
	}
	t.Logf("fetch output (truncated): %.200s", page)
}

// TestLiveDashscopeAgenticFetch exercises the DashScope Responses-API
// agentic_fetch backend against the real API.  Skipped unless
// CRUSH_LIVE_SMOKE=1 and DASHSCOPE_US_API_KEY are set, since it
// depends on an external service and bills a real account (tokens
// plus per-search fees).
func TestLiveDashscopeAgenticFetch(t *testing.T) {
	if os.Getenv("CRUSH_LIVE_SMOKE") != "1" {
		t.Skip("set CRUSH_LIVE_SMOKE=1 to run live backend smoke test")
	}
	apiKey := os.Getenv("DASHSCOPE_US_API_KEY")
	if apiKey == "" {
		t.Skip("DASHSCOPE_US_API_KEY not set")
	}

	providerCfg := config.ProviderConfig{
		ID:      "dashscope-us",
		BaseURL: "https://dashscope-us.aliyuncs.com/compatible-mode/v1",
		APIKey:  apiKey,
	}
	c := &coordinator{}

	research := c.dashscopeResearch(providerCfg, "qwen3.8-flash")
	out, err := research(context.Background(), "What is the current stable release version of the Go programming language, and when was it released?\n\nResearch this on the web.")
	if err != nil {
		t.Fatalf("dashscope research: %v", err)
	}
	if out == "" {
		t.Fatal("dashscope research returned empty answer")
	}
	// Log head and tail: the synthesized answer leads, the research
	// provenance block (queries + sources) trails.
	t.Logf("research output (head): %.400s", out)
	if len(out) > 400 {
		t.Logf("research output (tail): %s", out[len(out)-900:])
	}

	// Thinking off: web_extractor must be dropped from the request
	// (DashScope 400s on it in normal mode), leaving web_search only.
	nothinkCfg := providerCfg
	nothinkCfg.ExtraBody = map[string]any{"enable_thinking": false}
	fast := c.dashscopeResearch(nothinkCfg, "qwen3.8-flash")
	fastOut, err := fast(context.Background(), "What is the current stable release version of the Go programming language?\n\nResearch this on the web.")
	if err != nil {
		t.Fatalf("dashscope research (thinking off): %v", err)
	}
	if fastOut == "" {
		t.Fatal("dashscope research (thinking off) returned empty answer")
	}
	t.Logf("thinking-off output (head): %.300s", fastOut)
}
