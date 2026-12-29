package tools

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/archive/archivepath"
)

const ArchiveSearchToolName = "archive_search"

//go:embed archive_search.md
var archiveSearchDescription string

type ArchiveSearchParams struct {
	Query         string `json:"query" description:"Text to search for. Literal substring by default; set regex=true for Go RE2 syntax."`
	Regex         bool   `json:"regex,omitempty" description:"Treat query as a Go RE2 regular expression instead of a literal substring."`
	CaseSensitive bool   `json:"case_sensitive,omitempty" description:"Match case-sensitively. Default false (case-insensitive)."`
	Scope         string `json:"scope,omitempty" description:"Which sessions to search: \"all\" (default, every host and project in the archive) or \"project\" (only sessions whose working directory matches this one, on any host)."`
	Sort          string `json:"sort,omitempty" description:"Rank by \"relevance\" (default, favors user messages and titles), \"recent\" (last modified), or \"matches\" (raw count)."`
	MaxResults    int    `json:"max_results,omitempty" description:"Maximum number of sessions to return (default 10, max 50)."`
	ContextChars  int    `json:"context_chars,omitempty" description:"Snippet window: characters of context shown on each side of a match (default 200, max 1000)."`
}

const (
	archiveSearchDefaultMaxResults = 10
	archiveSearchMaxResults        = 50
	archiveSearchDefaultContext    = 200
	archiveSearchMaxContext        = 1000
	archiveSearchSnippetsPerSess   = 5
)

func NewArchiveSearchTool(dataDir, workingDir string) fantasy.AgentTool {
	archiveRoot := archivepath.Root(dataDir)
	return fantasy.NewAgentTool(
		ArchiveSearchToolName,
		archiveSearchDescription,
		func(ctx context.Context, params ArchiveSearchParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(runArchiveSearch(ctx, archiveRoot, workingDir, params)), nil
		},
	)
}

func runArchiveSearch(ctx context.Context, archiveRoot, workingDir string, params ArchiveSearchParams) string {
	if params.Query == "" {
		return "Error: query must not be empty"
	}

	scope := params.Scope
	if scope == "" {
		scope = "all"
	}
	var projectPath string
	switch scope {
	case "all":
	case "project":
		projectPath = archivepath.SanitizeCwd(workingDir)
	default:
		return fmt.Sprintf("Error: unknown scope %q (want \"all\" or \"project\")", params.Scope)
	}

	sortBy := params.Sort
	if sortBy == "" {
		sortBy = "relevance"
	}
	if sortBy != "relevance" && sortBy != "recent" && sortBy != "matches" {
		return fmt.Sprintf("Error: unknown sort %q (want \"relevance\", \"recent\" or \"matches\")", params.Sort)
	}

	matcher, err := newArchiveMatcher(params.Query, params.Regex, params.CaseSensitive)
	if err != nil {
		return "Error: " + err.Error()
	}

	maxResults := params.MaxResults
	if maxResults <= 0 {
		maxResults = archiveSearchDefaultMaxResults
	}
	maxResults = min(maxResults, archiveSearchMaxResults)

	contextChars := params.ContextChars
	if contextChars <= 0 {
		contextChars = archiveSearchDefaultContext
	}
	contextChars = min(contextChars, archiveSearchMaxContext)

	if _, err := statArchiveRoot(archiveRoot); err != nil {
		return err.Error()
	}

	matched, total, err := scanArchiveSessions(ctx, archiveRoot, matcher, projectPath, sortBy)
	if err != nil {
		return fmt.Sprintf("Error scanning archive: %v", err)
	}

	var b strings.Builder
	mode := "literal"
	if params.Regex {
		mode = "regex"
	}
	caseMode := "case-insensitive"
	if params.CaseSensitive {
		caseMode = "case-sensitive"
	}
	fmt.Fprintf(&b, "Archive search for %q (%s, %s, scope=%s)\n", params.Query, mode, caseMode, scope)

	if len(matched) == 0 {
		fmt.Fprintf(&b, "Searched %d archived sessions in %s — no matches.\n", total, archiveRoot)
		return b.String()
	}

	detailed := min(len(matched), maxResults)
	sortDesc := "most relevant"
	if sortBy == "recent" {
		sortDesc = "most recently modified"
	} else if sortBy == "matches" {
		sortDesc = "highest match count"
	}
	fmt.Fprintf(&b, "Searched %d archived sessions — %d matched; showing %d, %s first.\n\n",
		total, len(matched), detailed, sortDesc)

	for i, f := range matched[:detailed] {
		writeArchiveSearchEntry(&b, i+1, f, matcher, contextChars)
	}

	if omitted := len(matched) - detailed; omitted > 0 {
		fmt.Fprintf(&b, "Additional matching sessions omitted: %d.\n", omitted)
	}

	b.WriteString("\nUse archive_view with a session id (unique prefixes work) to read a matched session.\n")
	return b.String()
}

// writeArchiveSearchEntry parses one matched session and appends its
// report entry: a header line of metadata plus up to
// archiveSearchSnippetsPerSess snippet lines.  Sessions whose JSON no
// longer parses are reported by path alone — a corrupt snapshot
// shouldn't sink the search.
func writeArchiveSearchEntry(b *strings.Builder, rank int, f archiveSessionFile, matcher *archiveMatcher, contextChars int) {
	snap, err := loadArchiveSnapshot(f.absPath)
	if err != nil {
		fmt.Fprintf(b, "[%d] (unparseable snapshot) %s — %d raw matches\n\n", rank, f.relPath, f.matches)
		return
	}

	fmt.Fprintf(b, "[%d] %q\n", rank, shortTitle(snap.Meta.Title))
	// Display the filename-derived UUID, not meta.uuid: view resolves
	// ids by filename, and the two only differ on corrupt copies.
	id := strings.TrimSuffix(filepath.Base(f.relPath), ".json")
	fmt.Fprintf(b, "    id: %s   %s\n", id, f.relPath)
	fmt.Fprintf(b, "    modified: %s   messages: %d   matches: %d%s\n",
		snap.Meta.Modified, len(snap.Messages), min(f.matches, archiveMaxMatchCount), cappedMark(f.matches))
	if len(snap.Meta.Skills) > 0 {
		names := make([]string, 0, len(snap.Meta.Skills))
		for _, s := range snap.Meta.Skills {
			names = append(names, s.Name)
		}
		fmt.Fprintf(b, "    skills: %s\n", strings.Join(names, ", "))
	}

	// Preserve chronology within each tier. Don't even search large tool
	// results if the conversation itself supplies enough snippets.
	shown := 0
snippets:
	for tier := archiveHuman; tier <= archiveOutput; tier++ {
		for i, msg := range snap.Messages {
			for _, part := range msg.Parts {
				source, text := part.sourceText(msg.Role)
				if source != tier || text == "" {
					continue
				}
				loc := matcher.findInString(text)
				if loc == nil {
					continue
				}
				fmt.Fprintf(b, "      [msg %d · %s · %s] %s\n",
					i, msg.Role, part.label(),
					snippetAround(text, loc[0], loc[1], contextChars))
				shown++
				if shown == archiveSearchSnippetsPerSess {
					break snippets
				}
			}
		}
	}
	if f.matches > shown {
		fmt.Fprintf(b, "      (%d more raw matches in this session)\n", f.matches-shown)
	}
	b.WriteString("\n")
}

func cappedMark(n int) string {
	if n >= archiveMaxMatchCount {
		return "+"
	}
	return ""
}
