package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/crush/internal/archive/archivepath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures below are hand-written JSON matching the archive schema
// documented in internal/session/sessionjson (which package tools cannot
// import — sessionjson imports tools for ViewResponseMetadata, so the
// back-edge would be a cycle).  If sessionjson's field names ever drift,
// these fixtures keep passing while real archives stop decoding; the
// mirror structs in archive_snapshot.go carry the same warning.

const archiveFixtureA = `{
  "meta": {
    "id": "abc",
    "uuid": "aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa",
    "title": "phpBB3 upgrade planning",
    "created": "2026-08-01T10:00:00Z",
    "modified": "2026-08-01T12:00:00Z",
    "cost": 1.25,
    "prompt_tokens": 1000,
    "completion_tokens": 500,
    "total_tokens": 1500,
    "skills": [{"name": "pell-ops", "description": "d", "loaded_at": "2026-08-01T10:01:00Z"}],
    "selected_models": {"large": {"provider": "anthropic", "model": "claude-opus-4", "reasoning_effort": "high"}}
  },
  "messages": [
    {
      "id": "m1", "role": "user", "created": "2026-08-01T10:00:00Z",
      "parts": [{"type": "text", "text": "Can we upgrade the forum to phpBB3 without losing posts?"}]
    },
    {
      "id": "m2", "role": "assistant", "created": "2026-08-01T10:01:00Z",
      "model": "claude-opus-4", "provider": "anthropic",
      "parts": [
        {"type": "reasoning", "thinking": "The user wants a phpBB3 migration plan.", "started_at": 1, "finished_at": 2},
        {"type": "text", "text": "Yes — the converter handles posts, users, and permissions."},
        {"type": "tool_call", "tool_call_id": "t1", "name": "grep", "input": "{\"pattern\": \"phpbb\"}"},
        {"type": "finish", "reason": "end_turn", "time": 3}
      ]
    },
    {
      "id": "m3", "role": "tool", "created": "2026-08-01T10:01:30Z",
      "parts": [{"type": "tool_result", "tool_call_id": "t1", "name": "grep", "content": "forum/config.php: $phpbb_root_path = './';"}]
    }
  ]
}`

const archiveFixtureB = `{
  "meta": {
    "id": "def",
    "uuid": "bbbbbbbb-1111-2222-3333-bbbbbbbbbbbb",
    "title": "Zubel balance pass",
    "created": "2026-08-02T10:00:00Z",
    "modified": "2026-08-03T09:00:00Z",
    "cost": 0, "prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0
  },
  "messages": [
    {
      "id": "m1", "role": "user", "created": "2026-08-02T10:00:00Z",
      "parts": [{"type": "text", "text": "Should the Gardeners get cheaper shovels?"}]
    }
  ]
}`

// Same project as A but from a different host; mentions the query in
// lowercase only.
const archiveFixtureC = `{
  "meta": {
    "id": "ghi",
    "uuid": "cccccccc-1111-2222-3333-cccccccccccc",
    "title": "Forum migration aftermath",
    "created": "2026-08-04T10:00:00Z",
    "modified": "2026-08-04T11:00:00Z"
  },
  "messages": [
    {
      "id": "m1", "role": "user", "created": "2026-08-04T10:00:00Z",
      "parts": [{"type": "text", "text": "The phpbb3 importer dropped signature images."}]
    },
    {
      "id": "m2", "role": "assistant", "created": "2026-08-04T10:02:00Z",
      "parts": [{"type": "reasoning", "thinking": "phpbb3 stores signatures differently."}]
    }
  ]
}`

// writeFixtureArchive builds a small archive tree:
//
//	gehenna/C/dev/Leviathan/aaaa….json   (fixture A, phpBB3, 2026-08-01)
//	gehenna/C/dev/Leviathan/bbbb….json   (fixture B, no match)
//	fintech/C/dev/Leviathan/cccc….json   (fixture C, phpbb3, 2026-08-04)
//	gehenna/C/dev/crush/<uuid>.json      (fixture C copy, other project)
//	.git/… junk containing the query     (must never be searched)
//
// Returns (archiveRoot, dataDir).
func writeFixtureArchive(t *testing.T) (string, string) {
	t.Helper()
	dataDir := t.TempDir()
	root := archivepath.Root(dataDir)

	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}

	write("gehenna/C/dev/Leviathan/aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa.json", archiveFixtureA)
	write("gehenna/C/dev/Leviathan/bbbbbbbb-1111-2222-3333-bbbbbbbbbbbb.json", archiveFixtureB)
	write("fintech/C/dev/Leviathan/cccccccc-1111-2222-3333-cccccccccccc.json", archiveFixtureC)
	write("gehenna/C/dev/crush/dddddddd-1111-2222-3333-dddddddddddd.json", archiveFixtureC)
	// A loose object inside .git that mentions the query; the walker
	// must skip .git entirely.
	write(".git/objects/pack/junk.json", `{"phpBB3": true}`)

	return root, dataDir
}

func searchParams(query string) ArchiveSearchParams {
	return ArchiveSearchParams{Query: query}
}

func TestArchiveSearchBasic(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveSearch(context.Background(), archivepath.Root(dataDir), "C:/dev/Leviathan", searchParams("phpBB3"))

	// Case-insensitive by default: matches A (phpBB3) and both copies of
	// C (phpbb3), not B, and not the .git junk.
	assert.Contains(t, out, `"phpBB3 upgrade planning"`)
	assert.Contains(t, out, `"Forum migration aftermath"`)
	assert.NotContains(t, out, "Zubel balance pass")
	assert.Contains(t, out, "Searched 4 archived sessions — 3 matched")

	// Both match a user message, but only A also matches the title.
	assert.Less(t, strings.Index(out, "phpBB3 upgrade planning"),
		strings.Index(out, "Forum migration aftermath"))
	recent := runArchiveSearch(context.Background(), archivepath.Root(dataDir), "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpBB3", Sort: "recent"})
	assert.Less(t, strings.Index(recent, "Forum migration aftermath"),
		strings.Index(recent, "phpBB3 upgrade planning"))

	// Snippets carry message attribution and collapsed whitespace.
	assert.Contains(t, out, "[msg 0 · user · text]")
	assert.Contains(t, out, "[msg 1 · assistant · reasoning]")
	// Skills surface in the entry header.
	assert.Contains(t, out, "skills: pell-ops")
}

func TestArchiveSearchLimitAndSnippets(t *testing.T) {
	root, _ := writeFixtureArchive(t)
	out := runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpbb3", MaxResults: 1})
	assert.NotContains(t, out, "Forum migration aftermath")
	assert.Contains(t, out, "Additional matching sessions omitted: 2")

	// An answer late in the session should beat even a screenful of tool hits.
	log := `{"role":"tool","parts":[{"type":"tool_result","content":"needle in log"}]},`
	data := `{"messages":[` + strings.Repeat(log, 6) + `
		{"role":"assistant","parts":[{"type":"text","text":"needle in prose"}]},
		{"role":"tool","parts":[{"type":"tool_result","name":"question","content":"Q1: needle?\nUser provided: needle in answer"}]}]}`
	require.NoError(t, os.WriteFile(filepath.Join(root, "late.json"), []byte(data), 0o600))
	out = runArchiveSearch(context.Background(), root, "C:/dev/Leviathan", searchParams("needle"))
	assert.Contains(t, out, "needle in answer")
	assert.Less(t, strings.Index(out, "needle in answer"), strings.Index(out, "needle in prose"))
	assert.Less(t, strings.Index(out, "needle in prose"), strings.Index(out, "needle in log"))
	assert.Equal(t, 3, strings.Count(out, "needle in log"))
}

func TestArchiveSearchCaseSensitive(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	out := runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpBB3", CaseSensitive: true})
	assert.Contains(t, out, "Searched 4 archived sessions — 1 matched")

	out = runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpbb3", CaseSensitive: true})
	assert.Contains(t, out, "Searched 4 archived sessions — 2 matched")
}

func TestArchiveSearchScopeProject(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	// Project scope keeps the Leviathan sessions on both hosts but
	// drops the crush-project copy of fixture C.
	out := runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpbb3", Scope: "project"})
	assert.Contains(t, out, "Searched 3 archived sessions — 2 matched")
	assert.NotContains(t, out, "gehenna/C/dev/crush/")
}

func TestArchiveSearchRegex(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveSearch(context.Background(), archivepath.Root(dataDir), "C:/dev/Leviathan",
		ArchiveSearchParams{Query: `phpBB\d`, Regex: true})
	assert.Contains(t, out, `"phpBB3 upgrade planning"`)

	out = runArchiveSearch(context.Background(), archivepath.Root(dataDir), "C:/dev/Leviathan",
		ArchiveSearchParams{Query: `phpBB(`, Regex: true})
	assert.Contains(t, out, "invalid regex")
}

func TestArchiveSearchSortByMatches(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	// Fixture A holds 3 matches, the two C copies 2 each: sorting by
	// matches details A first even though it's the oldest.
	out := runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpbb3", Sort: "matches"})
	assert.Less(t, strings.Index(out, "phpBB3 upgrade planning"),
		strings.Index(out, "Forum migration aftermath"))
	assert.Contains(t, out, "highest match count first")

	out = runArchiveSearch(context.Background(), root, "C:/dev/Leviathan",
		ArchiveSearchParams{Query: "phpbb3", Sort: "weight"})
	assert.Contains(t, out, `unknown sort "weight"`)
}

func TestArchiveSearchNoMatch(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveSearch(context.Background(), archivepath.Root(dataDir), "C:/dev/Leviathan",
		searchParams("hyperdrive"))
	assert.Contains(t, out, "no matches")
}

func TestArchiveSearchNoArchive(t *testing.T) {
	out := runArchiveSearch(context.Background(), filepath.Join(t.TempDir(), "archive"), "C:/dev/Leviathan",
		searchParams("phpBB3"))
	assert.Contains(t, out, "no session archive found")
	assert.Contains(t, out, "archive_remote")
}

func TestArchiveViewByPrefix(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveView(archivepath.Root(dataDir), ArchiveViewParams{ID: "aaaaaaaa"})

	assert.Contains(t, out, `# Archived session "phpBB3 upgrade planning"`)
	assert.Contains(t, out, "id: aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa")
	assert.Contains(t, out, "path: gehenna/C/dev/Leviathan/aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa.json")
	assert.Contains(t, out, "cost: $1.2500")
	assert.Contains(t, out, "models: large=anthropic/claude-opus-4")
	assert.Contains(t, out, "skills: pell-ops")

	assert.Contains(t, out, "── [msg 0 · user · 2026-08-01T10:00:00Z]")
	assert.Contains(t, out, "upgrade the forum to phpBB3")
	assert.Contains(t, out, "── [msg 1 · assistant · 2026-08-01T10:01:00Z] · anthropic/claude-opus-4")
	assert.Contains(t, out, "<reasoning>")
	assert.Contains(t, out, "phpBB3 migration plan")
	assert.Contains(t, out, "→ tool_call grep:")
	assert.Contains(t, out, "← tool_result grep:")
	assert.Contains(t, out, "$phpbb_root_path")
	// finish parts are noise and never rendered.
	assert.NotContains(t, out, "end_turn")
}

func TestArchiveViewAmbiguousPrefix(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	// "1" prefixes every fixture UUID's second group... but prefix
	// matching is on the UUID string itself; use "" -like broad prefixes
	// via the shared "-1111" not being a prefix.  Instead pick a prefix
	// two fixtures share: none do at the start, so simulate ambiguity by
	// adding a second file whose uuid shares a prefix with A.
	root := archivepath.Root(dataDir)
	dup := strings.Replace(archiveFixtureA,
		"aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa",
		"aaaaaaaa-9999-8888-7777-666666666666", 1)
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "gehenna", "C", "dev", "Leviathan",
			"aaaaaaaa-9999-8888-7777-666666666666.json"),
		[]byte(dup), 0o644))

	out := runArchiveView(root, ArchiveViewParams{ID: "aaaaaaaa"})
	assert.Contains(t, out, "ambiguous")
	assert.Contains(t, out, "aaaaaaaa-1111-2222-3333-aaaaaaaaaaaa.json")
	assert.Contains(t, out, "aaaaaaaa-9999-8888-7777-666666666666.json")
}

func TestArchiveViewNotFound(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveView(archivepath.Root(dataDir), ArchiveViewParams{ID: "ffffffff"})
	assert.Contains(t, out, "No archived session found")
	assert.Contains(t, out, "archive_search")
}

func TestArchiveViewPaging(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	out := runArchiveView(root, ArchiveViewParams{ID: "aaaaaaaa", Offset: 1, Limit: 1})
	assert.NotContains(t, out, "── [msg 0 ·")
	assert.Contains(t, out, "── [msg 1 ·")
	assert.NotContains(t, out, "── [msg 2 ·")
	assert.Contains(t, out, "(showing 1..1)")
	assert.Contains(t, out, "use offset=2 to continue")
}

func TestArchiveViewBudget(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	out := runArchiveView(archivepath.Root(dataDir),
		ArchiveViewParams{ID: "aaaaaaaa", MaxChars: 600})
	assert.Contains(t, out, "output budget exhausted")
}

func TestArchiveViewSkips(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	out := runArchiveView(root, ArchiveViewParams{ID: "aaaaaaaa", SkipReasoning: true})
	assert.NotContains(t, out, "phpBB3 migration plan")
	assert.Contains(t, out, "<reasoning omitted:")

	out = runArchiveView(root, ArchiveViewParams{ID: "aaaaaaaa", SkipToolResults: true})
	assert.NotContains(t, out, "$phpbb_root_path")
	assert.Contains(t, out, "← tool_result grep omitted")
}

// TestArchiveSearchBigFile exercises the snippet window over a part
// whose text dwarfs the context window.
func TestArchiveSearchBigFile(t *testing.T) {
	_, dataDir := writeFixtureArchive(t)
	root := archivepath.Root(dataDir)

	big := fmt.Sprintf(`{
	  "meta": {"id": "big", "uuid": "eeeeeeee-1111-2222-3333-eeeeeeeeeeee",
	    "title": "Big one", "created": "2026-08-05T10:00:00Z", "modified": "2026-08-05T10:00:00Z"},
	  "messages": [{"id": "m1", "role": "user", "created": "2026-08-05T10:00:00Z",
	    "parts": [{"type": "text", "text": "%s phpBB3 %s"}]}]
	}`, strings.Repeat("a", 5000), strings.Repeat("b", 5000))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "gehenna", "C", "dev", "Leviathan",
			"eeeeeeee-1111-2222-3333-eeeeeeeeeeee.json"),
		[]byte(big), 0o644))

	out := runArchiveSearch(context.Background(), root, "C:/dev/Leviathan", searchParams("phpBB3"))
	assert.Contains(t, out, `"Big one"`)
	// The snippet is windowed: 5000 a's on each side can't all appear.
	assert.NotContains(t, out, strings.Repeat("a", 500))
	assert.Contains(t, out, "…")
}
