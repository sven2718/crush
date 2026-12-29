package tools

// Shared machinery for the archive_search / archive_view tools: decoding
// archived session snapshots and matching query text against them.
//
// The structs below mirror the archive JSON schema just closely enough
// for reading.  The canonical schema is sessionjson.Snapshot
// (internal/session/sessionjson); we deliberately do NOT import that
// package because it imports this one (sessionjson -> tools for
// ViewResponseMetadata), and a back-edge would be an import cycle.
// The fields we read are the stable core of the format, and encoding/json
// ignores everything else.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// archiveSnapshot is the read-side mirror of sessionjson.Snapshot.
type archiveSnapshot struct {
	Meta     archiveMeta      `json:"meta"`
	Messages []archiveMessage `json:"messages"`
}

type archiveMeta struct {
	UUID             string  `json:"uuid"`
	Title            string  `json:"title"`
	Created          string  `json:"created"`
	Modified         string  `json:"modified"`
	Cost             float64 `json:"cost"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Skills           []struct {
		Name     string `json:"name"`
		LoadedAt string `json:"loaded_at"`
	} `json:"skills"`
	// SelectedModels is decoded loosely (role -> {provider, model});
	// the archive embeds the full config.SelectedModel, we only display
	// the provider/model pair.
	SelectedModels map[string]struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"selected_models"`
}

type archiveMessage struct {
	Role     string        `json:"role"`
	Created  string        `json:"created"`
	Model    string        `json:"model"`
	Provider string        `json:"provider"`
	Parts    []archivePart `json:"parts"`
}

type archivePart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
	Name     string `json:"name"`
	Input    string `json:"input"`
	Content  string `json:"content"`
	IsError  bool   `json:"is_error"`
	Label    string `json:"label"`
	Output   string `json:"output"`
	Failed   bool   `json:"failed"`
}

// searchableText returns the free-text content of a part, i.e. the
// field a human would read.  Returns "" for part types that carry no
// searchable prose (finish markers, binary/image stubs).
func (p archivePart) searchableText() string {
	switch p.Type {
	case "text":
		return p.Text
	case "reasoning":
		return p.Thinking
	case "tool_call":
		return p.Input
	case "tool_result":
		return p.Content
	case "subagent_report":
		return p.Output
	}
	return ""
}

// label describes a part compactly for match attribution, e.g.
// "text", "reasoning", "tool_call(grep)", "tool_result(rg)".
func (p archivePart) label() string {
	if p.Name != "" {
		return fmt.Sprintf("%s(%s)", p.Type, p.Name)
	}
	return p.Type
}

// loadArchiveSnapshot reads and decodes one archived session file.
func loadArchiveSnapshot(path string) (*archiveSnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var snap archiveSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	return &snap, nil
}

// archiveMatcher finds query matches in both raw file bytes (cheap
// pre-filter over the whole tree) and decoded part text (snippets).
type archiveMatcher struct {
	re      *regexp.Regexp // regex mode
	literal string         // literal mode: lowered when fold is set
	fold    bool           // literal mode: case-insensitive
}

// newArchiveMatcher builds a matcher for the query.  Literal queries
// match as substrings, case-insensitively unless caseSensitive is set.
// Regex queries are Go RE2 syntax; case-insensitivity is applied by
// wrapping the pattern in (?i) so the user's pattern can't re-enable
// case sensitivity for part of itself.
func newArchiveMatcher(query string, regex, caseSensitive bool) (*archiveMatcher, error) {
	if query == "" {
		return nil, fmt.Errorf("query must not be empty")
	}
	if regex {
		pat := query
		if !caseSensitive {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, fmt.Errorf("invalid regex: %w", err)
		}
		return &archiveMatcher{re: re}, nil
	}
	m := &archiveMatcher{literal: query, fold: !caseSensitive}
	if m.fold {
		m.literal = strings.ToLower(m.literal)
	}
	return m, nil
}

// countInBytes counts matches in raw file content, capped at max.
// Used as the cheap whole-tree pre-filter; a count > 0 means the file
// is worth parsing.
func (m *archiveMatcher) countInBytes(content []byte, max int) int {
	if m.re != nil {
		return len(m.re.FindAllIndex(content, max))
	}
	if m.fold {
		content = bytes.ToLower(content)
	}
	return bytes.Count(content, []byte(m.literal))
}

// findInString returns the [start, end) byte offsets of the first
// match in s, or nil when s doesn't match.
func (m *archiveMatcher) findInString(s string) []int {
	if m.re != nil {
		return m.re.FindStringIndex(s)
	}
	haystack := s
	if m.fold {
		haystack = strings.ToLower(s)
	}
	i := strings.Index(haystack, m.literal)
	if i < 0 {
		return nil
	}
	return []int{i, i + len(m.literal)}
}

// snippetAround extracts a one-line window of text around the match
// span [start, end), widening by context chars on each side, collapsing
// all whitespace to single spaces, and ellipsizing cut edges.
func snippetAround(text string, start, end, context int) string {
	lo := max(0, start-context)
	hi := min(len(text), end+context)
	// Don't split multi-byte runes at the cut points.
	for lo > 0 && !utf8.RuneStart(text[lo]) {
		lo++
	}
	for hi < len(text) && hi > 0 && !utf8.RuneStart(text[hi]) {
		hi--
	}
	snip := strings.Join(strings.Fields(text[lo:hi]), " ")
	if lo > 0 {
		snip = "…" + snip
	}
	if hi < len(text) {
		snip += "…"
	}
	return snip
}

// Search the same sources in the same order for scoring and snippets.
// Tool output is a fallback for snippets, never a reason to boost a session.
type archiveSource int

const (
	archiveHuman archiveSource = iota
	archiveProse
	archiveIncidental
	archiveOutput
)

func (p archivePart) sourceText(role string) (archiveSource, string) {
	switch p.Type {
	case "text":
		if role == "user" {
			return archiveHuman, p.Text
		}
		return archiveProse, p.Text
	case "tool_call", "reasoning":
		return archiveIncidental, p.searchableText()
	case "tool_result":
		// Skip the agent's echoed question when looking for a human hit.
		if p.Name == "question" {
			if _, answer, ok := strings.Cut(p.Content, "\nUser "); ok {
				return archiveHuman, answer
			}
		}
	}
	return archiveOutput, p.searchableText()
}

// Count messages, not occurrences: a pasted log can repeat a term hundreds
// of times. Even a long assistant monologue shouldn't outweigh one user hit.
func (m *archiveMatcher) relevance(snap *archiveSnapshot) int {
	var title, user, assistant, incidental int
	if m.findInString(shortTitle(snap.Meta.Title)) != nil {
		title = 1
	}
	for _, msg := range snap.Messages {
		best := archiveOutput
		for _, p := range msg.Parts {
			source, text := p.sourceText(msg.Role)
			if source == archiveIncidental {
				if incidental == 0 && m.findInString(text) != nil {
					incidental = 1
				}
			} else if source < best && m.findInString(text) != nil {
				best = source
			}
		}
		switch best {
		case archiveHuman:
			user++
		case archiveProse:
			assistant++
		}
	}
	return 8*title + 8*min(user, 3) + 2*min(assistant, 3) + incidental
}

// archiveSessionFile holds the ranking and display fields for one hit.
type archiveSessionFile struct {
	absPath  string    // full path on disk
	relPath  string    // path relative to the archive root, forward slashes
	modified time.Time // meta.modified when extractable, else file mtime
	matches  int       // raw match count from the byte-level pre-filter
	score    int       // relevance or raw count; zero for chronological order
}

// modifiedHeaderRe pulls meta.modified out of the first few KB of a
// snapshot file.  Meta is rendered first in the JSON and `modified` is
// an early field within it, so this almost always hits; we fall back to
// the file mtime when it doesn't.  Ranking by meta.modified rather than
// mtime matters because a fresh `git clone` of the archive gives every
// file the clone time, erasing recency order.
var modifiedHeaderRe = regexp.MustCompile(`"modified"\s*:\s*"([^"]+)"`)

// scanArchiveSessions walks the archive root and returns every session
// snapshot that matches the matcher. Only relevance needs decoded text
// before we know which sessions will be displayed.
func scanArchiveSessions(ctx context.Context, root string, m *archiveMatcher, projectPath, sortBy string) ([]archiveSessionFile, int, error) {
	var matched []archiveSessionFile
	total := 0

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			// Never descend into the git metadata of the archive
			// working tree itself.
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".json") {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		// scope=project: keep only files laid out as
		// <host>/<this-cwd>/<uuid>.json.  The first path segment is
		// the host, the last is the file; everything between must
		// equal the sanitized cwd.
		if projectPath != "" {
			rest, ok := cutFirstSegment(rel)
			if !ok {
				return nil
			}
			dir, _, ok := strings.Cut(rest, "/"+name)
			if !ok || dir != projectPath {
				return nil
			}
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return nil // unreadable file: skip, don't sink the search.
		}
		total++

		n := m.countInBytes(content, archiveMaxMatchCount)
		if n == 0 {
			return nil
		}

		f := archiveSessionFile{
			absPath:  path,
			relPath:  rel,
			modified: extractModified(content, path),
			matches:  n,
		}
		switch sortBy {
		case "relevance":
			var snap archiveSnapshot
			if json.Unmarshal(content, &snap) == nil {
				f.score = m.relevance(&snap)
			}
		case "matches":
			f.score = n
		}
		matched = append(matched, f)
		return nil
	})
	if err != nil {
		return nil, total, err
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		if matched[i].modified.Equal(matched[j].modified) {
			return matched[i].relPath < matched[j].relPath
		}
		return matched[i].modified.After(matched[j].modified)
	})
	return matched, total, nil
}

// cutFirstSegment splits "a/b/c" into "a" and "b/c".
func cutFirstSegment(p string) (string, bool) {
	i := strings.Index(p, "/")
	if i < 0 {
		return "", false
	}
	return p[i+1:], true
}

// extractModified pulls meta.modified out of the head of a snapshot
// file; falls back to the file mtime when the header scan misses.
func extractModified(content []byte, path string) time.Time {
	const headSize = 4096
	head := content
	if len(head) > headSize {
		head = head[:headSize]
	}
	if m := modifiedHeaderRe.FindSubmatch(head); m != nil {
		if t, err := time.Parse(time.RFC3339, string(m[1])); err == nil {
			return t
		}
	}
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// findArchiveSession locates one snapshot file by session UUID or
// unique UUID prefix.  Returns the path, or a list of candidate files
// when the prefix is ambiguous.
func findArchiveSession(root, idPrefix string) (string, []string, error) {
	if idPrefix == "" {
		return "", nil, fmt.Errorf("id must not be empty")
	}
	var exact, prefix []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".json") {
			return nil
		}
		uuid := strings.TrimSuffix(name, ".json")
		switch {
		case uuid == idPrefix:
			exact = append(exact, path)
		case strings.HasPrefix(uuid, idPrefix):
			prefix = append(prefix, path)
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	if len(exact) > 0 {
		return exact[0], nil, nil
	}
	if len(prefix) == 1 {
		return prefix[0], nil, nil
	}
	if len(prefix) > 1 {
		var cands []string
		for _, p := range prefix {
			rel, _ := filepath.Rel(root, p)
			cands = append(cands, filepath.ToSlash(rel))
		}
		sort.Strings(cands)
		return "", cands, nil
	}
	return "", nil, nil
}

// archiveMaxMatchCount caps the per-file byte-level match count.  The
// count is reported as "matches: N (capped)" when hit; it only exists
// to bound regex worst cases.
const archiveMaxMatchCount = 10000

// shortTitle bounds a session title for one-line display.  Titles are
// model-generated and occasionally pathological — the archive contains
// at least one that swallowed an entire title-generation reasoning
// trace — so we collapse whitespace and cap length.
func shortTitle(t string) string {
	const maxTitle = 120
	t = strings.Join(strings.Fields(t), " ")
	if len(t) > maxTitle {
		return t[:maxTitle] + "…"
	}
	return t
}

// statArchiveRoot verifies the archive directory exists and returns a
// user-facing error when it doesn't — usually because archive_remote
// isn't configured for this project.
func statArchiveRoot(root string) (bool, error) {
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return false, fmt.Errorf(
			"no session archive found at %s — the archive feature is enabled by setting the `archive_remote` config variable to a shared git repo; without it there is no archive to search",
			root)
	}
	return true, nil
}
