package tools

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/charlievieth/fastwalk"
	"github.com/charmbracelet/crush/internal/diff"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/permission"
)

// find_replace is crush's multi-file find/replace tool, complementing the
// single-file edit tool. Distinguishing properties:
//
//   - Multi-file by design: scans a directory tree (or a single file when
//     given one), with optional include/exclude glob filters.
//   - Pattern is literal by default. regex=true unlocks Go's RE2 with $1
//     backref expansion in the replacement.
//   - Honors crush's edit-state contracts: one permission prompt for the
//     batch, per-file history versioning, mod-time-vs-lastread staleness
//     checks, filetracker.RecordRead after each write, and a single
//     batched LSP refresh at the end (per-file notify would block O(N*5s)).
//   - Defaults to applying. dry_run=true emits the same output structure
//     without writing — useful when the agent wants to confirm scope
//     before committing.

const (
	FindReplaceToolName = "find_replace"

	// Caps that can be raised per-call but exist as runaway protection.
	defaultMaxReplaceFiles    = 200
	defaultMaxReplacements    = 10000
	maxFindReplaceFileSize    = 10 * 1024 * 1024 // skip individual files bigger than 10MB
	maxFindReplacePerFileDiff = 30               // diff lines per file in the rendered summary
	maxFindReplaceFilesShown  = 10               // file entries shown inline before "and N more"
)

//go:embed find_replace.md
var findReplaceDescription string

// A batch reads every candidate before writing any of them. Serialize whole
// executions so parallel batches cannot overwrite each other with stale edits.
var findReplaceExecutionMu sync.Mutex

type FindReplaceParams struct {
	Path            string   `json:"path,omitempty" description:"File or directory to operate on (default: working directory)."`
	Pattern         string   `json:"pattern" description:"Text or regex to find. With regex=false, special characters are matched literally."`
	Replacement     string   `json:"replacement" description:"Replacement text. With regex=true, supports $1, $2, ... backrefs."`
	Regex           bool     `json:"regex,omitempty" description:"Treat pattern as a Go RE2 regex. Default: literal text."`
	Case            string   `json:"case,omitempty" description:"Case sensitivity: smart (default), sensitive, insensitive."`
	Include         []string `json:"include,omitempty" description:"Glob patterns (relative to path) limiting which files are touched, e.g. [\"**/*.go\"]."`
	Exclude         []string `json:"exclude,omitempty" description:"Glob patterns to skip, e.g. [\"**/testdata/**\"]."`
	DryRun          bool     `json:"dry_run,omitempty" description:"Preview without writing. Default: false."`
	MaxFiles        int      `json:"max_files,omitempty" description:"Cap on files modified in a single call (default 200)."`
	MaxReplacements int      `json:"max_replacements,omitempty" description:"Cap on total replacements in a single call (default 10000)."`
}

type FindReplacePermissionsParams struct {
	Path        string   `json:"path"`
	Pattern     string   `json:"pattern"`
	Replacement string   `json:"replacement"`
	Regex       bool     `json:"regex,omitempty"`
	FileCount   int      `json:"file_count"`
	Files       []string `json:"files,omitempty"`
}

type FindReplaceFileResult struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	Skipped      string `json:"skipped,omitempty"`
	Warning      string `json:"warning,omitempty"`
	Diff         string `json:"diff,omitempty"`
}

type FindReplaceResponseMetadata struct {
	FilesModified     int                     `json:"files_modified"`
	TotalReplacements int                     `json:"total_replacements"`
	StoppedEarly      bool                    `json:"stopped_early,omitempty"`
	DryRun            bool                    `json:"dry_run,omitempty"`
	Files             []FindReplaceFileResult `json:"files,omitempty"`
}

func NewFindReplaceTool(
	lspManager *lsp.Manager,
	permissions permission.Service,
	files history.Service,
	tracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		FindReplaceToolName,
		findReplaceDescription,
		func(ctx context.Context, params FindReplaceParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return runFindReplace(ctx, lspManager, permissions, files, tracker, workingDir, params, call)
		},
	)
}

func runFindReplace(
	ctx context.Context,
	lspManager *lsp.Manager,
	permissions permission.Service,
	files history.Service,
	tracker filetracker.Service,
	workingDir string,
	params FindReplaceParams,
	call fantasy.ToolCall,
) (fantasy.ToolResponse, error) {
	findReplaceExecutionMu.Lock()
	defer findReplaceExecutionMu.Unlock()

	if params.Pattern == "" {
		return fantasy.NewTextErrorResponse("pattern is required"), nil
	}
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for find_replace")
	}

	root := filepathext.SmartJoin(workingDir, params.Path)
	rootInfo, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("path not found: %s", root)), nil
		}
		return fantasy.ToolResponse{}, fmt.Errorf("error accessing path: %w", err)
	}

	rx, err := compileFindReplacePattern(params)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	maxFiles := cmp.Or(params.MaxFiles, defaultMaxReplaceFiles)
	maxReplacements := cmp.Or(params.MaxReplacements, defaultMaxReplacements)

	candidates, err := collectFindReplaceCandidates(ctx, root, rootInfo.IsDir(), params.Include, params.Exclude)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	// Sorted order makes the cap-driven cutoff reproducible across runs;
	// fastwalk visits files concurrently so the raw order is unstable.
	sort.Strings(candidates)

	results, totalReplacements, stoppedEarly := computeFindReplace(
		candidates, rx, params.Replacement, params.Regex, maxFiles, maxReplacements,
	)
	applied := filterFindReplaceApplied(results)

	if len(applied) == 0 {
		text := fmt.Sprintf("No matches for %s under %s.\n", describeFindReplacePattern(params), root)
		return fantasy.WithResponseMetadata(
			fantasy.NewTextResponse(text),
			FindReplaceResponseMetadata{DryRun: params.DryRun, Files: results},
		), nil
	}

	if params.DryRun {
		text := renderFindReplaceSummary(true, params, root, results, totalReplacements, stoppedEarly)
		return fantasy.WithResponseMetadata(
			fantasy.NewTextResponse(text),
			FindReplaceResponseMetadata{
				FilesModified:     len(applied),
				TotalReplacements: totalReplacements,
				StoppedEarly:      stoppedEarly,
				DryRun:            true,
				Files:             results,
			},
		), nil
	}

	// Single permission prompt for the whole batch — pestering per file is
	// the wrong UX for what is conceptually one refactor.
	filesForPrompt := make([]string, 0, len(applied))
	for _, r := range applied {
		filesForPrompt = append(filesForPrompt,
			strings.TrimPrefix(r.Path, workingDir+string(filepath.Separator)))
	}
	desc := fmt.Sprintf("Replace %s in %d file(s) under %s",
		describeFindReplacePattern(params), len(applied), root)
	granted, err := permissions.Request(ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        fsext.PathOrPrefix(root, workingDir),
		ToolCallID:  call.ID,
		ToolName:    FindReplaceToolName,
		Action:      "write",
		Description: desc,
		Params: FindReplacePermissionsParams{
			Path:        root,
			Pattern:     params.Pattern,
			Replacement: params.Replacement,
			Regex:       params.Regex,
			FileCount:   len(applied),
			Files:       filesForPrompt,
		},
	})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !granted {
		return NewPermissionDeniedResponse(), nil
	}

	written := writeFindReplaceResults(ctx, results, params, sessionID, files, tracker)

	// One batched workspace refresh at the end — calling notifyLSPs per
	// file would serialize on the 5-second diagnostics wait inside each.
	notifyLSPs(ctx, lspManager, "")

	text := renderFindReplaceSummary(false, params, root, results, totalReplacements, stoppedEarly)
	if lspManager != nil {
		text += getDiagnostics("", lspManager)
	}
	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(text),
		FindReplaceResponseMetadata{
			FilesModified:     written,
			TotalReplacements: totalReplacements,
			StoppedEarly:      stoppedEarly,
			Files:             results,
		},
	), nil
}

// compileFindReplacePattern builds the regex that backs the search. In
// literal mode the pattern is QuoteMeta-escaped so meta characters match
// themselves; in regex mode it is used verbatim. Smart-case is decided
// against the *original* user pattern so that user-side casing intent is
// preserved (QuoteMeta-induced backslashes don't change the lower-vs-not
// equality test, but it's clearer to check the unmangled string).
func compileFindReplacePattern(params FindReplaceParams) (*regexp.Regexp, error) {
	pat := params.Pattern
	if !params.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	insensitive := false
	switch strings.ToLower(strings.TrimSpace(params.Case)) {
	case "", "smart":
		insensitive = strings.ToLower(params.Pattern) == params.Pattern
	case "sensitive":
		insensitive = false
	case "insensitive":
		insensitive = true
	default:
		return nil, fmt.Errorf("invalid case=%q (use smart, sensitive, or insensitive)", params.Case)
	}
	if insensitive {
		pat = "(?i)" + pat
	}
	rx, err := regexp.Compile(pat)
	if err != nil {
		return nil, fmt.Errorf("invalid pattern: %w", err)
	}
	return rx, nil
}

// collectFindReplaceCandidates fans out from root, applying gitignore /
// crushignore via FastGlobWalker plus the caller's include/exclude
// globs. A single-file root short-circuits the walk but still goes
// through the glob filters so callers can audit edge cases.
func collectFindReplaceCandidates(
	ctx context.Context,
	root string,
	isDir bool,
	include, exclude []string,
) ([]string, error) {
	if !isDir {
		if !globsAllow(filepath.Dir(root), root, include, exclude) {
			return nil, nil
		}
		if !isTextFile(root) {
			return nil, nil
		}
		return []string{root}, nil
	}
	var candidates []string
	walker := fsext.NewFastGlobWalker(root)
	conf := fastwalk.Config{
		Follow:  true,
		ToSlash: fastwalk.DefaultToSlash(),
		Sort:    fastwalk.SortFilesFirst,
	}
	err := fastwalk.Walk(&conf, root, func(path string, d os.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if walker.ShouldSkipDir(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if walker.ShouldSkip(path) {
			return nil
		}
		if !globsAllow(root, path, include, exclude) {
			return nil
		}
		if !isTextFile(path) {
			return nil
		}
		candidates = append(candidates, path)
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return nil, fmt.Errorf("walk error: %w", err)
	}
	return candidates, nil
}

// globsAllow tests `path` against caller-supplied include/exclude globs
// using forward-slash relative paths so users can write `**/*.go` instead
// of platform-specific separators. An empty include list means "match
// everything"; exclude wins over include.
func globsAllow(rootPath, path string, include, exclude []string) bool {
	rel, err := filepath.Rel(rootPath, path)
	if err != nil {
		rel = path
	}
	rel = filepath.ToSlash(rel)
	for _, ex := range exclude {
		if matched, _ := doublestar.Match(filepath.ToSlash(ex), rel); matched {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, inc := range include {
		if matched, _ := doublestar.Match(filepath.ToSlash(inc), rel); matched {
			return true
		}
	}
	return false
}

// computeFindReplace runs the regex over each candidate and produces a
// per-file result with a diff and replacement count. It is pure — no
// disk writes here, so it's safe to share between the dry-run and apply
// paths. The cap check happens *before* committing to a file's result,
// so an over-cap file becomes a `stopped_early` signal rather than a
// silent partial replacement.
func computeFindReplace(
	candidates []string,
	rx *regexp.Regexp,
	replacement string,
	regex bool,
	maxFiles, maxReplacements int,
) ([]FindReplaceFileResult, int, bool) {
	var results []FindReplaceFileResult
	total := 0
	filesTouched := 0
	stoppedEarly := false
	for _, path := range candidates {
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if fi.Size() > maxFindReplaceFileSize {
			results = append(results, FindReplaceFileResult{
				Path:    path,
				Skipped: fmt.Sprintf("file too large (%d bytes; cap is %d)", fi.Size(), maxFindReplaceFileSize),
			})
			continue
		}
		contentBytes, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		content, _ := fsext.ToUnixLineEndings(string(contentBytes))
		count := len(rx.FindAllStringIndex(content, -1))
		if count == 0 {
			continue
		}
		if filesTouched >= maxFiles || total+count > maxReplacements {
			stoppedEarly = true
			break
		}
		var newContent string
		if regex {
			newContent = rx.ReplaceAllString(content, replacement)
		} else {
			// Literal mode: ReplaceAllLiteralString skips $N expansion so
			// `$` and backslashes survive unmangled in the output.
			newContent = rx.ReplaceAllLiteralString(content, replacement)
		}
		if newContent == content {
			// Self-substituting replacement (e.g. foo -> foo). Don't
			// count it as a write but report zero-cost so the agent can
			// see the no-op rather than silently dropping it.
			continue
		}
		unified, _, _ := diff.GenerateDiff(content, newContent, path)
		results = append(results, FindReplaceFileResult{
			Path:         path,
			Replacements: count,
			Diff:         unified,
		})
		total += count
		filesTouched++
	}
	return results, total, stoppedEarly
}

// writeFindReplaceResults applies the previously-computed diffs to disk.
// It re-reads each file (so the modtime check is meaningful and a
// concurrent edit is detected), recomputes the replacement, and bails
// per-file with a Skipped reason rather than aborting the batch — the
// agent learns about the partial outcome via the response metadata.
func writeFindReplaceResults(
	ctx context.Context,
	results []FindReplaceFileResult,
	params FindReplaceParams,
	sessionID string,
	files history.Service,
	tracker filetracker.Service,
) int {
	written := 0
	for i := range results {
		r := &results[i]
		if r.Replacements == 0 || r.Skipped != "" {
			continue
		}
		path := r.Path
		fi, err := os.Stat(path)
		if err != nil {
			r.Skipped = fmt.Sprintf("stat failed: %v", err)
			continue
		}
		// Changed-after-view files are written like any other, but the
		// result carries an advisory so the model can sanity-check
		// afterwards.  Files never viewed this session stay silent -- in
		// a bulk tree edit that's the common case, not a hazard.
		if lastRead := tracker.LastReadTime(ctx, sessionID, path); !lastRead.IsZero() {
			if modTime := fi.ModTime().Truncate(time.Second); modTime.After(lastRead) {
				r.Warning = fmt.Sprintf("file changed on disk after this session last viewed it (last view: %s, mod time: %s); written anyway",
					lastRead.Format(time.RFC3339), modTime.Format(time.RFC3339))
			}
		}
		oldBytes, err := os.ReadFile(path)
		if err != nil {
			r.Skipped = fmt.Sprintf("read failed: %v", err)
			continue
		}
		oldContent, _ := fsext.ToUnixLineEndings(string(oldBytes))
		// Recompile-once vs. recompile-per-file: irrelevant here since
		// we're in the apply pass and the regex has already been
		// validated. Re-run the substitution against the freshly-read
		// content so we don't ship a stale diff to disk.
		rx, _ := compileFindReplacePattern(params)
		var newContent string
		if params.Regex {
			newContent = rx.ReplaceAllString(oldContent, params.Replacement)
		} else {
			newContent = rx.ReplaceAllLiteralString(oldContent, params.Replacement)
		}
		if newContent == oldContent {
			r.Skipped = "file changed between scan and write; no matches at write time"
			continue
		}
		eolStyle := fsext.ResolveEOLForWrite(path, oldBytes)
		if err := os.WriteFile(path, []byte(fsext.ApplyEOL(newContent, eolStyle)), 0o644); err != nil {
			r.Skipped = fmt.Sprintf("write failed: %v", err)
			continue
		}
		// History: ensure a baseline exists, then version the new
		// content. If the on-disk content didn't match a recorded
		// baseline, checkpoint the pre-edit content first so a future
		// revert lands on something the user actually saw.
		if file, hErr := files.GetByPathAndSession(ctx, path, sessionID); hErr != nil {
			if _, herr2 := files.Create(ctx, sessionID, path, oldContent); herr2 != nil {
				slog.Error("find_replace: history create failed", "path", path, "error", herr2)
			}
		} else if file.Content != oldContent {
			if _, herr := files.CreateVersion(ctx, sessionID, path, oldContent); herr != nil {
				slog.Debug("find_replace: history baseline checkpoint failed", "path", path, "error", herr)
			}
		}
		if _, hErr := files.CreateVersion(ctx, sessionID, path, newContent); hErr != nil {
			slog.Error("find_replace: history version failed", "path", path, "error", hErr)
		}
		tracker.RecordRead(ctx, sessionID, path)
		written++
	}
	return written
}

func renderFindReplaceSummary(
	dryRun bool,
	params FindReplaceParams,
	root string,
	results []FindReplaceFileResult,
	total int,
	stoppedEarly bool,
) string {
	applied := filterFindReplaceApplied(results)
	verb := "Replaced"
	if dryRun {
		verb = "Would replace"
	}
	flavor := "literal"
	if params.Regex {
		flavor = "regex"
	}
	caseDesc := strings.ToLower(strings.TrimSpace(params.Case))
	if caseDesc == "" {
		caseDesc = "smart"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s %d occurrence(s) across %d file(s) under %s (%s, %s-case).\n",
		verb, total, len(applied), root, flavor, caseDesc)
	if stoppedEarly {
		b.WriteString("Stopped early due to safety caps; raise max_files / max_replacements to widen the run.\n")
	}
	skipped, warned := 0, 0
	for _, r := range results {
		if r.Skipped != "" {
			skipped++
		}
		if r.Warning != "" {
			warned++
		}
	}
	if skipped > 0 {
		fmt.Fprintf(&b, "%d file(s) skipped (see metadata).\n", skipped)
	}
	if warned > 0 {
		fmt.Fprintf(&b, "%d file(s) had changed since this session last viewed them; written anyway (see metadata).\n", warned)
	}

	for i, r := range applied {
		if i >= maxFindReplaceFilesShown {
			fmt.Fprintf(&b, "\n... and %d more file(s); see metadata for the full list.\n",
				len(applied)-i)
			break
		}
		fmt.Fprintf(&b, "\n%s (%d replacement(s)):\n", r.Path, r.Replacements)
		b.WriteString(truncateDiff(r.Diff, maxFindReplacePerFileDiff))
	}
	return b.String()
}

func truncateDiff(s string, maxLines int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	out := strings.Join(lines[:maxLines], "\n")
	out += fmt.Sprintf("\n... (%d more diff lines truncated)\n", len(lines)-maxLines)
	return out
}

func filterFindReplaceApplied(results []FindReplaceFileResult) []FindReplaceFileResult {
	var out []FindReplaceFileResult
	for _, r := range results {
		if r.Replacements > 0 && r.Skipped == "" {
			out = append(out, r)
		}
	}
	return out
}

func describeFindReplacePattern(params FindReplaceParams) string {
	if params.Regex {
		return fmt.Sprintf("/%s/ -> %q", params.Pattern, params.Replacement)
	}
	return fmt.Sprintf("%q -> %q", params.Pattern, params.Replacement)
}
