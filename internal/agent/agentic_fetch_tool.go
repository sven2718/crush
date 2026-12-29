package agent

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/permission"
)

//go:embed templates/agentic_fetch.md
var agenticFetchToolDescriptionTmpl string

var agenticFetchToolDescriptionTpl = template.Must(
	template.New("agenticFetchToolDescription").Parse(agenticFetchToolDescriptionTmpl),
)

// agenticFetchToolDescription renders the tool docs for the active
// configuration: remote provider backend (named) or local sub-agent
// (empty).
func agenticFetchToolDescription(backendProviderID string) string {
	var sb strings.Builder
	_ = agenticFetchToolDescriptionTpl.Execute(&sb, map[string]any{
		"Backend": backendProviderID,
	})
	return sb.String()
}

// agenticFetchValidationResult holds the validated parameters from the tool call context.
type agenticFetchValidationResult struct {
	SessionID      string
	AgentMessageID string
}

// validateAgenticFetchParams validates the tool call parameters and extracts required context values.
func validateAgenticFetchParams(ctx context.Context, params tools.AgenticFetchParams) (agenticFetchValidationResult, error) {
	if params.Prompt == "" {
		return agenticFetchValidationResult{}, errors.New("prompt is required")
	}

	sessionID := tools.GetSessionFromContext(ctx)
	if sessionID == "" {
		return agenticFetchValidationResult{}, errors.New("session id missing from context")
	}

	agentMessageID := tools.GetMessageFromContext(ctx)
	if agentMessageID == "" {
		return agenticFetchValidationResult{}, errors.New("agent message id missing from context")
	}

	return agenticFetchValidationResult{
		SessionID:      sessionID,
		AgentMessageID: agentMessageID,
	}, nil
}

//go:embed templates/agentic_fetch_prompt.md.tpl
var agenticFetchPromptTmpl []byte

// agenticFetchTool builds the fetch subagent tool. allowed is the calling
// agent's effective tool list; the subagent only gets the read tools in it.
func (c *coordinator) agenticFetchTool(_ context.Context, client *http.Client, allowed []string) (fantasy.AgentTool, error) {
	if client == nil {
		client = tools.DefaultHTTPClient(30 * time.Second)
	}

	// Optional remote backend (options.agentic_fetch_backend): the
	// whole research-and-synthesize pass runs on a provider API
	// instead of a crush-managed sub-agent.  A misconfigured backend
	// warns and keeps the local sub-agent path.
	var remote agenticFetchFn
	backendProviderID := ""
	if backend, err := c.agenticFetchBackend(); err != nil {
		slog.Warn("agentic_fetch_backend misconfigured; using local sub-agent", "error", err)
	} else if backend != nil {
		remote = backend
		backendProviderID = c.cfg.Config().Options.AgenticFetchBackend.Provider
	}

	return fantasy.NewParallelAgentTool(
		tools.AgenticFetchToolName,
		agenticFetchToolDescription(backendProviderID),
		func(ctx context.Context, params tools.AgenticFetchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			validationResult, err := validateAgenticFetchParams(ctx, params)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			// Determine description based on mode.
			var description string
			if params.URL != "" {
				description = fmt.Sprintf("Fetch and analyze content from URL: %s", params.URL)
			} else {
				description = "Search the web and analyze results"
			}

			p, err := c.permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   validationResult.SessionID,
					Path:        c.cfg.WorkingDir(),
					GrantKey:    tools.URLOrigin(params.URL),
					ToolCallID:  call.ID,
					ToolName:    tools.AgenticFetchToolName,
					Action:      "fetch",
					Description: description,
					Params:      tools.AgenticFetchPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return tools.NewPermissionDeniedResponse(), nil
			}

			// Working files (fetched pages, saved PDFs, extracted text)
			// go under the process scratch root in the OS temp area -
			// never the repo, where they would show up as untracked
			// clutter in git status.  Fall back to the data directory
			// if the scratch root can't be created.
			scratch, scratchErr := tools.ScratchRoot()
			tmpParent := c.cfg.Config().Options.DataDirectory
			if scratchErr == nil {
				tmpParent = scratch
			}
			tmpDir, err := os.MkdirTemp(tmpParent, "crush-fetch-*")
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to create temporary directory: %s", err)), nil
			}
			cleanup := func() { os.RemoveAll(tmpDir) }
			started := false
			defer func() {
				if !started {
					cleanup()
				}
			}()

			small := c.smallOnlyModels(validationResult.SessionID).Small
			readers := pageReaders(allowed)
			fetchTools := c.fetchSubagentTools(tmpDir, client, allowed, small)
			toolNames := make([]string, 0, len(fetchTools))
			for _, tool := range fetchTools {
				toolNames = append(toolNames, tool.Info().Name)
			}

			var fullPrompt string

			if params.URL != "" {
				// URL mode: fetch the URL content first.
				body, contentType, err := tools.FetchURLRaw(ctx, client, params.URL)
				if err != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to fetch URL: %s", err)), nil
				}

				if tools.IsPDF(contentType, body) {
					// PDFs carry no markdown-convertible text; save the
					// document and its extracted text and let the
					// sub-agent read them with view/grep.
					pdfPath, txtPath, pdfErr := tools.SaveFetchedPDF(tmpDir, body)
					if pdfErr != nil {
						fullPrompt = fmt.Sprintf("%s\n\nThe URL %s served a PDF (%d bytes), saved to: %s\n\nAutomatic text extraction failed (%v). Try the view tool on the PDF anyway, and if it remains unreadable, say so plainly in your answer.", params.Prompt, params.URL, len(body), pdfPath, pdfErr)
					} else {
						fullPrompt = fmt.Sprintf("%s\n\nThe URL %s served a PDF (%d bytes).\n\nPDF saved to: %s\nExtracted text saved to: %s\n\nRead the extracted .txt file with an available reader tool to answer the question.", params.Prompt, params.URL, len(body), pdfPath, txtPath)
					}
				} else {
					content, err := tools.ConvertFetchedBody(body, contentType)
					if err != nil {
						return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to fetch URL: %s", err)), nil
					}
					switch {
					case len(content) <= tools.LargeContentThreshold:
						fullPrompt = fmt.Sprintf("%s\n\nWeb page URL: %s\n\n<webpage_content>\n%s\n</webpage_content>", params.Prompt, params.URL, content)
					case len(readers) == 0:
						kept := tools.TruncateUTF8(content, tools.LargeContentThreshold)
						fullPrompt = fmt.Sprintf("%s\n\nWeb page URL: %s\n\n<webpage_content>\n%s\n</webpage_content>\n\nThe page was truncated to its first %d of %d bytes.", params.Prompt, params.URL, kept, len(kept), len(content))
					default:
						tempFile, err := os.CreateTemp(tmpDir, "page-*.md")
						if err != nil {
							return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to create temporary file: %s", err)), nil
						}
						tempFilePath := tempFile.Name()
						if _, err := tempFile.WriteString(content); err != nil {
							tempFile.Close()
							return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to write content to file: %s", err)), nil
						}
						tempFile.Close()
						noun := "tools"
						if len(readers) == 1 {
							noun = "tool"
						}
						fullPrompt = fmt.Sprintf("%s\n\nThe web page from %s has been saved to: %s\n\nUse the %s %s to analyze this file and extract the requested information.", params.Prompt, params.URL, tempFilePath, strings.Join(readers, " and "), noun)
					}
				}
			} else {
				// Search mode: let the subagent search and fetch as needed.
				fullPrompt = fmt.Sprintf("%s\n\nUse the web_search tool to find relevant information. Break down the question into smaller, focused searches if needed. After searching, use web_fetch to get detailed content from the most relevant results.", params.Prompt)
			}

			// Remote backend: the provider API runs the entire research
			// pass (its own search/fetch/synthesis loop server-side) and
			// returns a synthesized answer, replacing the sub-agent
			// dispatch below wholesale.  URL mode still pre-fetches
			// locally above, so a URL's content rides along in
			// fullPrompt.
			if remote != nil {
				answer, err := remote(ctx, fullPrompt)
				if err != nil {
					return fantasy.NewTextErrorResponse("agentic_fetch backend failed: " + err.Error()), nil
				}
				return fantasy.NewTextResponse(answer), nil
			}

			promptOpts := []prompt.Option{
				prompt.WithWorkingDir(tmpDir),
				prompt.WithToolNames(toolNames),
			}

			promptTemplate, err := prompt.NewPrompt("agentic_fetch", string(agenticFetchPromptTmpl), promptOpts...)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error creating prompt: %s", err)
			}

			systemPrompt, err := promptTemplate.Build(ctx, small.ModelCfg.Provider, small.ModelCfg.Model, c.cfg, "")
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("error building system prompt: %s", err)
			}

			if _, ok := c.cfg.Config().Providers.Get(small.ModelCfg.Provider); !ok {
				return fantasy.ToolResponse{}, errors.New("small model provider not configured")
			}

			agent := c.fetchSubAgent(validationResult.SessionID, systemPrompt, fetchTools)

			started = true // The run owns the directory from here.
			return c.runSubAgentMaybeBackground(ctx, tools.AgenticFetchToolName, subAgentParams{
				Agent:          agent,
				SessionID:      validationResult.SessionID,
				AgentMessageID: validationResult.AgentMessageID,
				ToolCallID:     call.ID,
				Prompt:         fullPrompt,
				SessionTitle:   "Fetch Analysis",
				Cleanup:        cleanup,
				Access:         accessRead,
				Tool:           tools.AgenticFetchToolName,
			})
		},
	), nil
}

// onlyAllowedTools keeps the tools named in allowed, so delegating to the
// fetch subagent cannot reach a tool the calling agent was not given.
func onlyAllowedTools(all []fantasy.AgentTool, allowed []string) []fantasy.AgentTool {
	return slices.DeleteFunc(all, func(t fantasy.AgentTool) bool {
		return !slices.Contains(allowed, t.Info().Name)
	})
}

// fetchSubAgent builds the agent that runs one agentic_fetch delegation.
// It carries the coordinator's MCP manager: a turn reads the server states
// to filter channel tools and append server instructions, so an agent
// without one crashes the run.
//
// Subagent tools run without hook interception. The top-level
// `agentic_fetch` call itself is already wrapped from the coder's side;
// firing hooks again for every inner tool call would run the user's hooks
// N times per delegated turn.
func (c *coordinator) fetchSubAgent(parentID, systemPrompt string, fetchTools []fantasy.AgentTool) SessionAgent {
	return NewSessionAgent(SessionAgentOptions{
		Models:                 func() ModelSet { return c.smallOnlyModels(parentID) },
		SystemPrompt:           systemPrompt,
		Cfg:                    c.cfg,
		MCP:                    c.mcp,
		Prompts:                c.promptTexts,
		DisableAutoSummarize:   c.cfg.Config().Options.DisableAutoSummarize,
		AutoSummarizeThreshold: c.cfg.Config().Options.GetAutoSummarizeThreshold(),
		Sessions:               c.sessions,
		Messages:               c.messages,
		Tools:                  fetchTools,
		titles:                 &c.titles,
	})
}

// fetchSubagentTools returns the fetch subagent's tools: its own web tools
// plus whichever read tools the calling agent was allowed. Its web_fetch is
// told which of those can read a large page it saves.
func (c *coordinator) fetchSubagentTools(tmpDir string, client *http.Client, allowed []string, small Model) []fantasy.AgentTool {
	candidates := append(c.readTools(tmpDir, false, small), tools.NewSourcegraphTool(client), tools.NewFetchToolWithBackend(c.permissions, tmpDir, client, nil, "", false))
	return wrapToolsWithHooks(append([]fantasy.AgentTool{
		tools.NewWebFetchTool(tmpDir, client, pageReaders(allowed)),
		tools.NewWebSearchTool(client),
	}, onlyAllowedTools(candidates, allowed)...), c.hookRunner)
}

// pageReaders returns the allowed tools that can read a large page saved to
// a file. grep alone cannot read a whole page, so without view it is empty
// and large pages are truncated inline instead.
func pageReaders(allowed []string) []string {
	if !slices.Contains(allowed, tools.ViewToolName) {
		return nil
	}
	if slices.Contains(allowed, tools.GrepToolName) {
		return []string{tools.ViewToolName, tools.GrepToolName}
	}
	return []string{tools.ViewToolName}
}
