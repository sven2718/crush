package tools

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/permission"
)

// regexCache provides thread-safe caching of compiled regex patterns
type regexCache struct {
	*csync.Map[string, *regexp.Regexp]
}

// newRegexCache creates a new regex cache
func newRegexCache() *regexCache {
	return &regexCache{
		Map: csync.NewMap[string, *regexp.Regexp](),
	}
}

// get retrieves a compiled regex from cache or compiles and caches it
func (rc *regexCache) get(pattern string) (*regexp.Regexp, error) {
	re, ok := rc.Get(pattern)
	if ok && re != nil {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	rc.Set(pattern, re)
	return re, nil
}

// ResetCache clears compiled regex caches to prevent unbounded growth across sessions.
func ResetCache() {
	searchRegexCache.Reset(map[string]*regexp.Regexp{})
	globRegexCache.Reset(map[string]*regexp.Regexp{})
}

// Global regex cache instances
var (
	searchRegexCache = newRegexCache()
	globRegexCache   = newRegexCache()
	// Pre-compiled regex for glob conversion (used frequently)
	globBraceRegex = regexp.MustCompile(`\{([^}]+)\}`)
)

// GrepParams is the agent-facing tool schema. The shape mirrors what
// ripgrep itself accepts, with two notable choices:
//
//   - Include/Exclude are arrays of globs because real searches almost
//     always want to combine "Lua under resources/" with "but not
//     resources/generated/". A single string forced agents to fall back
//     to monstrous brace-glob expressions.
//   - Case is an explicit knob (smart by default) instead of expecting
//     the agent to remember to write `(?i)` in the pattern.
//   - Before/After plumb directly to ripgrep's -B/-A. They're off by
//     default to keep responses tight; agents that need surrounding
//     code ask for it.
//   - MaxResults overrides the default cap. The cap exists to keep
//     responses scannable in the chat transcript, not because of
//     model context limits, so it's safe to raise per-call.
type GrepParams struct {
	Pattern     string   `json:"pattern" description:"The regex pattern to search for in file contents"`
	Path        string   `json:"path,omitempty" description:"The directory to search in. Defaults to the current working directory."`
	Include     []string `json:"include,omitempty" description:"Glob patterns of files to search, e.g. [\"*.go\"] or [\"resources/**/*.lua\"]. Multiple patterns are OR-ed."`
	Exclude     []string `json:"exclude,omitempty" description:"Glob patterns to skip, e.g. [\"**/testdata/**\"]. Wins over include."`
	LiteralText bool     `json:"literal_text,omitempty" description:"If true, the pattern will be treated as literal text with special regex characters escaped. Default is false."`
	Case        string   `json:"case,omitempty" description:"Case sensitivity: \"smart\" (default; case-insensitive when pattern is all lowercase), \"sensitive\", or \"insensitive\"."`
	Before      int      `json:"before,omitempty" description:"Lines of context to show before each match. Default 0."`
	After       int      `json:"after,omitempty" description:"Lines of context to show after each match. Default 0."`
	MaxResults  int      `json:"max_results,omitempty" description:"Cap on returned matches (newest by mtime first). Default 500."`
}

type grepContextLine struct {
	lineNum int
	text    string
}

type grepMatch struct {
	path     string
	modTime  time.Time
	lineNum  int
	charNum  int
	lineText string
	before   []grepContextLine
	after    []grepContextLine
}

// GrepMatchInfo is the structured form of a single match that we ship
// in response metadata. The chat-transcript text is great for humans
// (and current LLMs); programmatic callers (subagents, evals) get
type GrepMatchInfo struct {
	Path   string                 `json:"path"`
	Line   int                    `json:"line"`
	Column int                    `json:"column,omitempty"`
	Text   string                 `json:"text"`
	Match  string                 `json:"match,omitempty"`
	Before []GrepMatchContextInfo `json:"before,omitempty"`
	After  []GrepMatchContextInfo `json:"after,omitempty"`
}

type GrepMatchContextInfo struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type GrepResponseMetadata struct {
	NumberOfMatches int             `json:"number_of_matches"`
	Truncated       bool            `json:"truncated"`
	Matches         []GrepMatchInfo `json:"matches,omitempty"`
}

// searchOptions bundles the knobs that flow from GrepParams down
// through the ripgrep / fallback search layers. Keeping these in one
// place avoids growing function signatures every time a new flag is
// added (history shows that's exactly what happens).
type searchOptions struct {
	Pattern  string
	Path     string
	Includes []string
	Excludes []string
	Before   int
	After    int
	Case     string // "" / "smart" / "sensitive" / "insensitive"
	Limit    int
	// IgnoreFiles adds explicit ignore files beyond those at the search root.
	IgnoreFiles []string
}

const (
	GrepToolName        = "grep"
	maxGrepContentWidth = 500

	// defaultGrepLimit was 100 in earlier crush versions. With modern
	// large-context models 500 fits comfortably in a tool response and
	// cuts down on "results truncated, ask again" round-trips. Agents
	// that want even more can pass max_results explicitly.
	defaultGrepLimit = 500
)

//go:embed grep.md.tpl
var grepDescriptionTmpl []byte

var grepDescriptionTpl = template.Must(
	template.New("grepDescription").
		Parse(string(grepDescriptionTmpl)),
)

type grepDescriptionData struct {
	MaxResults int
}

func grepDescription() string {
	return renderTemplate(grepDescriptionTpl, grepDescriptionData{
		MaxResults: defaultGrepLimit,
	})
}

// escapeRegexPattern escapes special regex characters so they're treated as literal characters
func escapeRegexPattern(pattern string) string {
	specialChars := []string{"\\", ".", "+", "*", "?", "(", ")", "[", "]", "{", "}", "^", "$", "|"}
	escaped := pattern

	for _, char := range specialChars {
		escaped = strings.ReplaceAll(escaped, char, "\\"+char)
	}

	return escaped
}

func NewGrepTool(permissions permission.Service, workingDir string, config config.ToolGrep) fantasy.AgentTool {
	root := fsext.NewRoot(workingDir)
	return fantasy.NewAgentTool(
		GrepToolName,
		grepDescription(),
		func(ctx context.Context, params GrepParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Pattern == "" {
				return fantasy.NewTextErrorResponse("pattern is required"), nil
			}

			searchPattern := params.Pattern
			if params.LiteralText {
				searchPattern = escapeRegexPattern(params.Pattern)
			}

			caseMode, err := normalizeCaseMode(params.Case)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			limit := cmp.Or(params.MaxResults, defaultGrepLimit)
			if limit < 0 {
				limit = defaultGrepLimit
			}

			opts := searchOptions{
				Pattern:  searchPattern,
				Path:     cmp.Or(params.Path, workingDir),
				Includes: params.Include,
				Excludes: params.Exclude,
				Before:   max(0, params.Before),
				After:    max(0, params.After),
				Case:     caseMode,
				Limit:    limit,
			}

			searchPath := filepathext.SmartJoin(workingDir, cmp.Or(params.Path, workingDir))

			// Symlinks are resolved, so a link inside the working directory that points outside still asks.
			realPath, inside := root.Resolve(searchPath)
			if !inside {
				granted, err := askOutside(ctx, permissions, permission.CreatePermissionRequest{
					Path:        realPath,
					ToolCallID:  call.ID,
					ToolName:    GrepToolName,
					Action:      "read",
					Description: "Search directory outside working directory: " + realPath,
					Params:      params,
				})
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !granted {
					return NewPermissionDeniedResponse(), nil
				}
			}
			opts.Path = realPath

			matches, truncated, err := searchFiles(ctx, config.GetTimeout(), opts)
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return fantasy.NewTextErrorResponse("the search timed out; narrow path or include, or ask the user to raise tools.grep.timeout"), nil
			}
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error searching files: %v", err)), nil
			}
			searched := fsext.Root{Lexical: searchPath, Physical: realPath}
			for i := range matches {
				matches[i].path = searched.Rebase(matches[i].path)
			}
			if h := hostFor(ctx, HostRead); h != nil {
				matches = searchHost(ctx, h, matches, opts, searchPath)
			}

			output := renderGrepMatches(matches, truncated)
			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				GrepResponseMetadata{
					NumberOfMatches: len(matches),
					Truncated:       truncated,
					Matches:         matchesToInfo(matches),
				},
			), nil
		},
	)
}

// renderGrepMatches builds the human-readable transcript form. Context
// lines (when present) are rendered next to each match using a "  N |
// text" gutter so it's obvious which lines are matches and which are
// surrounding context.
//
// When two matches in the same file are close enough that their
// before/after windows overlap, we'd otherwise print the boundary
// line twice (once as match-1's `after`, once as match-2's `before`).
// `lastLine` tracks the highest line number already emitted in the
// current file and lets us skip the duplicate. The structured
// metadata is unaffected — the dedup is purely cosmetic.
func renderGrepMatches(matches []grepMatch, truncated bool) string {
	if len(matches) == 0 {
		// Mirrors the empty-result hint in glob.go: only the first line of
		// grep.md reaches the model by default, so the pivot suggestion
		// belongs in the response itself. "No matches found" (not "No files
		// found") is also the more accurate phrasing for a content search.
		return "No matches found. If the term might be a filename or path rather than file contents, try the glob tool. If your include/exclude globs may be too narrow, consider widening them or removing them."
	}
	var output strings.Builder
	fmt.Fprintf(&output, "Found %d matches\n", len(matches))
	currentFile := ""
	lastLine := 0
	for _, match := range matches {
		if currentFile != match.path {
			if currentFile != "" {
				output.WriteString("\n")
			}
			currentFile = match.path
			lastLine = 0
			fmt.Fprintf(&output, "%s:\n", filepath.ToSlash(match.path))
		}
		if match.lineNum <= 0 {
			fmt.Fprintf(&output, "  %s\n", match.path)
			continue
		}
		// Match lines always render as "line:col: text" (or "line: text"
		// when the searcher couldn't pin a column) so consumers can parse
		// us with the same `file:line:col:` regex they use for gcc /
		// ripgrep / our own diagnostics output. Context lines use a
		// distinct "line-| text" gutter so a quick visual scan tells
		// matches and surrounding code apart without re-reading numbers.
		for _, ctx := range match.before {
			if ctx.lineNum <= lastLine {
				continue
			}
			fmt.Fprintf(&output, "  %d-| %s\n", ctx.lineNum, truncateGrepLine(ctx.text))
			lastLine = ctx.lineNum
		}
		lineText := truncateGrepLine(match.lineText)
		if match.charNum > 0 {
			fmt.Fprintf(&output, "  %d:%d: %s\n", match.lineNum, match.charNum, lineText)
		} else {
			fmt.Fprintf(&output, "  %d: %s\n", match.lineNum, lineText)
		}
		lastLine = match.lineNum
		for _, ctx := range match.after {
			if ctx.lineNum <= lastLine {
				continue
			}
			fmt.Fprintf(&output, "  %d-| %s\n", ctx.lineNum, truncateGrepLine(ctx.text))
			lastLine = ctx.lineNum
		}
	}
	if truncated {
		output.WriteString("\n(Results are truncated. Consider using a more specific path or pattern, or raise max_results.)")
	}
	return output.String()
}

func matchesToInfo(matches []grepMatch) []GrepMatchInfo {
	if len(matches) == 0 {
		return nil
	}
	out := make([]GrepMatchInfo, 0, len(matches))
	for _, m := range matches {
		info := GrepMatchInfo{
			Path:   m.path,
			Line:   m.lineNum,
			Column: m.charNum,
			Text:   m.lineText,
		}
		for _, ctx := range m.before {
			info.Before = append(info.Before, GrepMatchContextInfo{Line: ctx.lineNum, Text: ctx.text})
		}
		for _, ctx := range m.after {
			info.After = append(info.After, GrepMatchContextInfo{Line: ctx.lineNum, Text: ctx.text})
		}
		out = append(out, info)
	}
	return out
}

// normalizeCaseMode validates the user-facing case knob. Empty/blank
// means smart; anything we don't recognize is an error so a typo
// doesn't silently fall back to a different sensitivity.
func normalizeCaseMode(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "smart":
		return "smart", nil
	case "sensitive", "case-sensitive":
		return "sensitive", nil
	case "insensitive", "case-insensitive", "i":
		return "insensitive", nil
	default:
		return "", fmt.Errorf("invalid case=%q (use smart, sensitive, or insensitive)", s)
	}
}

func searchFiles(ctx context.Context, timeout time.Duration, opts searchOptions) ([]grepMatch, bool, error) {
	if opts.Limit <= 0 {
		opts.Limit = defaultGrepLimit
	}

	rgCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	matches, truncated, err := searchWithRipgrep(rgCtx, opts)
	if err == nil {
		// The streaming collector has already applied the mtime ordering and
		// limit while retaining only O(limit) matches.
		return matches, truncated, nil
	}

	// A search that was cancelled or timed out must not start a slower one.
	if ctxErr := rgCtx.Err(); ctxErr != nil {
		return nil, false, ctxErr
	}

	fallbackCtx, fallbackCancel := context.WithTimeout(ctx, max(timeout, fallbackSearchTimeout))
	defer fallbackCancel()
	matches, err = searchFilesWithRegex(fallbackCtx, opts)
	if err != nil {
		return nil, false, err
	}

	// Use a stable sort so multiple matches from a file keep their line order.
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].modTime.After(matches[j].modTime)
	})
	truncated = len(matches) > opts.Limit
	if truncated {
		matches = matches[:opts.Limit]
	}
	return matches, truncated, nil
}

// fallbackSearchTimeout is the least time given to the search used without
// ripgrep, which is many times slower.
const fallbackSearchTimeout = time.Minute

// searchHost searches again, through the session's host, the files that
// matched and the files the host read under root, as the user may not have
// saved them: what the host has decides what matches. A file the host cannot
// read keeps the matches found on disk.
func searchHost(ctx context.Context, h Host, matches []grepMatch, opts searchOptions, root string) []grepMatch {
	re, err := compileSearchRegex(opts.Pattern, opts.Case)
	if err != nil {
		return matches
	}
	includePatterns, err := compileGlobPatterns(opts.Includes)
	if err != nil {
		return matches
	}
	excludePatterns, err := compileGlobPatterns(opts.Excludes)
	if err != nil {
		return matches
	}
	var paths []string
	for _, m := range matches {
		if !slices.Contains(paths, m.path) {
			paths = append(paths, m.path)
		}
	}
	for _, p := range readThrough(h) {
		rel, err := filepath.Rel(root, p)
		inside := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		if inside && globMatchAny(includePatterns, p, true) && !globMatchAny(excludePatterns, p, false) && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	var found []grepMatch
	for _, p := range paths {
		content, err := h.ReadTextFile(ctx, p)
		if err != nil {
			for _, m := range matches {
				if m.path == p {
					found = append(found, m)
				}
			}
			continue
		}
		for i, line := range strings.Split(content, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if loc := re.FindStringIndex(line); loc != nil {
				found = append(found, grepMatch{path: p, lineNum: i + 1, charNum: loc[0] + 1, lineText: line})
			}
		}
	}
	if len(found) > opts.Limit {
		found = found[:opts.Limit]
	}
	return found
}

// searchWithRipgrep runs ripgrep and returns the newest opts.Limit matches,
// ordered by file modification time (newest first), and whether more matches
// were found than were returned.
func searchWithRipgrep(ctx context.Context, opts searchOptions) ([]grepMatch, bool, error) {
	if getRg() == "" {
		return nil, false, fmt.Errorf("ripgrep not found in $PATH")
	}
	return searchWithRipgrepOptionsBinary(ctx, getRg(), opts)
}

// searchWithRipgrepBinary preserves the upstream test/helper surface while
// routing through the fork's full search options.
func searchWithRipgrepBinary(ctx context.Context, rg, pattern, path, include string, limit int) ([]grepMatch, bool, error) {
	opts := searchOptions{Pattern: pattern, Path: path, Limit: limit}
	if include != "" {
		opts.Includes = []string{include}
	}
	return searchWithRipgrepOptionsBinary(ctx, rg, opts)
}

// searchWithRipgrepOptionsBinary is searchWithRipgrep with the rg binary
// given explicitly, so tests can run a real ripgrep.
func searchWithRipgrepOptionsBinary(ctx context.Context, rg string, opts searchOptions) ([]grepMatch, bool, error) {
	if rg == "" {
		return nil, false, fmt.Errorf("ripgrep not found in $PATH")
	}
	cmd := rgSearchCmd(ctx, rg, opts)

	// Stream ripgrep's output instead of buffering it: a broad pattern
	// over a large tree can produce hundreds of MB of JSON, of which we
	// only keep limit matches.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}

	collector := newRipgrepCollectorWithOptions(opts, os.Stat)
	readErr := collector.readFrom(stdout)

	// Close our end so ripgrep cannot block on a full pipe if reading
	// stopped early, then reap it.
	_ = stdout.Close()
	if err := cmd.Wait(); err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if ok && exitErr.ExitCode() == 1 {
			return []grepMatch{}, false, nil
		}
		// Status 2 also covers a file it could not read beside ones it could.
		matches, truncated := collector.results()
		if ok && exitErr.ExitCode() == 2 && readErr == nil && len(matches) > 0 {
			return matches, truncated, nil
		}
		return nil, false, err
	}
	if readErr != nil {
		return nil, false, readErr
	}

	matches, truncated := collector.results()
	return matches, truncated, nil
}

type ripgrepEvent struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		Lines struct {
			Text string `json:"text"`
		} `json:"lines"`
		LineNumber int `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
			End   int `json:"end"`
			Match struct {
				Text string `json:"text"`
			} `json:"match"`
		} `json:"submatches"`
	} `json:"data"`
}

// searchFilesWithRegex is the rg-less fallback. It loses ripgrep's gitignore
// semantics (we lean on FastGlobWalker for that) and is noticeably slower on
// big trees, but keeps grep usable when the binary just isn't around. Context
// support is best-effort: re-read each matching file for surrounding lines.
func searchFilesWithRegex(ctx context.Context, opts searchOptions) ([]grepMatch, error) {
	matches := []grepMatch{}

	regex, err := compileSearchRegex(opts.Pattern, opts.Case)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}

	includePatterns, err := compileGlobPatterns(opts.Includes)
	if err != nil {
		return nil, fmt.Errorf("invalid include pattern: %w", err)
	}
	excludePatterns, err := compileGlobPatterns(opts.Excludes)
	if err != nil {
		return nil, fmt.Errorf("invalid exclude pattern: %w", err)
	}

	walker := fsext.NewFastGlobWalker(opts.Path)
	hardCap := opts.Limit
	if hardCap <= 0 {
		hardCap = defaultGrepLimit
	}
	// Walk a bit past the limit so the post-sort truncation has at least a few
	// "newer" candidates to choose between.
	walkCap := max(hardCap*2, 200)
	scanner := newGrepScanner()

	err = filepath.Walk(opts.Path, func(path string, info os.FileInfo, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil // Skip errors
		}

		// Like ripgrep, do not follow symlinks out of the tree; the caller
		// passes a physical root, so the root itself is never a link.
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		if info.IsDir() {
			if walker.ShouldSkip(path) {
				return filepath.SkipDir
			}
			return nil
		}

		if walker.ShouldSkip(path) {
			return nil
		}

		if !globMatchAny(includePatterns, path, true) {
			return nil
		}
		if globMatchAny(excludePatterns, path, false) {
			return nil
		}

		lineMatches, err := scanner.fileMatches(path, regex)
		if err != nil {
			return nil // Skip files we can't read
		}

		for _, lm := range lineMatches {
			gm := grepMatch{
				path:     path,
				modTime:  info.ModTime(),
				lineNum:  lm.lineNum,
				charNum:  lm.charNum,
				lineText: lm.lineText,
			}
			if opts.Before > 0 || opts.After > 0 {
				before, after := readContext(path, lm.lineNum, opts.Before, opts.After)
				gm.before = before
				gm.after = after
			}
			matches = append(matches, gm)

			if len(matches) >= walkCap {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return matches, nil
}

// compileSearchRegex applies the case knob via a leading `(?i)` flag
// for the insensitive cases. Smart-case mirrors ripgrep's
// behaviour: lowercase pattern -> insensitive, mixed/uppercase ->
// sensitive.
func compileSearchRegex(pattern, caseMode string) (*regexp.Regexp, error) {
	insensitive := false
	switch caseMode {
	case "insensitive":
		insensitive = true
	case "smart", "":
		insensitive = strings.ToLower(pattern) == pattern
	}
	cacheKey := pattern
	if insensitive {
		cacheKey = "(?i)" + pattern
	}
	return searchRegexCache.get(cacheKey)
}

func compileGlobPatterns(globs []string) ([]*regexp.Regexp, error) {
	if len(globs) == 0 {
		return nil, nil
	}
	out := make([]*regexp.Regexp, 0, len(globs))
	for _, g := range globs {
		rx, err := globRegexCache.get(globToRegex(g))
		if err != nil {
			return nil, err
		}
		out = append(out, rx)
	}
	return out, nil
}

// globMatchAny returns whether `path` matches any of the provided
// patterns. When the pattern list is empty, callers pass `defaultEmpty`
// to encode the desired semantics (include-list empty = match all,
// exclude-list empty = match none).
func globMatchAny(patterns []*regexp.Regexp, path string, defaultEmpty bool) bool {
	if len(patterns) == 0 {
		return defaultEmpty
	}
	for _, rx := range patterns {
		if rx.MatchString(path) {
			return true
		}
	}
	return false
}

// readContext slurps the surrounding lines of a match for the regex
// fallback. We re-open the file because the scanner above only kept
// the matching line in memory; for fallback callers context is rare
// enough that a second pass is fine.
func readContext(path string, matchLine, before, after int) ([]grepContextLine, []grepContextLine) {
	if matchLine <= 0 || (before == 0 && after == 0) {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var beforeBuf []grepContextLine
	var afterBuf []grepContextLine
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		txt := scanner.Text()
		switch {
		case lineNum >= matchLine-before && lineNum < matchLine:
			beforeBuf = append(beforeBuf, grepContextLine{lineNum: lineNum, text: txt})
		case lineNum > matchLine && lineNum <= matchLine+after:
			afterBuf = append(afterBuf, grepContextLine{lineNum: lineNum, text: txt})
		}
		if lineNum > matchLine+after {
			break
		}
	}
	return beforeBuf, afterBuf
}

// lineMatch is a single matching line within a file: its 1-based line
// number, the 1-based column of the first match on that line, and the
// line text (with the trailing newline stripped).
type lineMatch struct {
	lineNum  int
	charNum  int
	lineText string
}

// grepScanner is the reader and line buffer one search reuses from file
// to file.
type grepScanner struct {
	r    *bufio.Reader
	line []byte
}

func newGrepScanner() *grepScanner {
	return &grepScanner{r: bufio.NewReaderSize(nil, 64<<10)}
}

// fileMatches returns every line in filePath that matches pattern. Like
// ripgrep, it reports one entry per matching line (using the first match
// on the line for the column) instead of stopping at the first match in
// the file.
func (s *grepScanner) fileMatches(filePath string, pattern *regexp.Regexp) ([]lineMatch, error) {
	if pattern == nil {
		return nil, nil
	}
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	s.r.Reset(file)

	// Only search text files.
	head, err := s.r.Peek(512)
	if err != nil && err != io.EOF {
		return nil, nil
	}
	if !isText(head) {
		return nil, nil
	}

	var matches []lineMatch
	for lineNum := 1; ; lineNum++ {
		s.line, err = readLine(s.r, s.line[:0])
		if loc := pattern.FindIndex(s.line); loc != nil {
			matches = append(matches, lineMatch{
				lineNum:  lineNum,
				charNum:  loc[0] + 1,
				lineText: string(s.line),
			})
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}

	return matches, nil
}

// isText reports whether a file is text by the MIME type sniffed from its
// first 512 bytes.
func isTextFile(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var head [512]byte
	n, err := file.Read(head[:])
	return (err == nil || err == io.EOF) && isText(head[:n])
}

func isText(head []byte) bool {
	contentType := http.DetectContentType(head)
	return strings.HasPrefix(contentType, "text/") ||
		contentType == "application/json" ||
		contentType == "application/xml" ||
		contentType == "application/javascript" ||
		contentType == "application/x-sh"
}

func globToRegex(glob string) string {
	regexPattern := strings.ReplaceAll(glob, ".", "\\.")
	regexPattern = strings.ReplaceAll(regexPattern, "*", ".*")
	regexPattern = strings.ReplaceAll(regexPattern, "?", ".")

	// Use pre-compiled regex instead of compiling each time
	regexPattern = globBraceRegex.ReplaceAllStringFunc(regexPattern, func(match string) string {
		inner := match[1 : len(match)-1]
		return "(" + strings.ReplaceAll(inner, ",", "|") + ")"
	})

	return regexPattern
}
