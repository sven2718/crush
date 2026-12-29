package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/stretchr/testify/require"
)

// resetScratchRootForTest clears the package-level lazy scratch root
// state so a subsequent scratchRoot() call re-runs the initialization
// logic.  Tests that exercise the lifecycle (e.g. CleanupScratchDir,
// sweep on init) need this to escape the sync.Once.
func resetScratchRootForTest(t *testing.T) {
	t.Helper()
	// Capture the prior root so test cleanup can remove it if a
	// previous test created one we now want to forget about.
	prior := scratchRootPath
	scratchRootPath = ""
	scratchRootErr = nil
	scratchRootOnce = sync.Once{}
	t.Cleanup(func() {
		if prior != "" {
			_ = os.RemoveAll(prior)
		}
	})
}

func TestRunMktemp_FileDefault(t *testing.T) {
	resetScratchRootForTest(t)

	path, err := runMktemp(MktempParams{})
	require.NoError(t, err)

	require.True(t, filepath.IsAbs(path), "expected absolute path, got %q", path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.False(t, info.IsDir(), "kind=file should create a regular file")
	require.Equal(t, int64(0), info.Size(), "fresh scratch file should be empty")

	// Path must land inside the per-process scratch root inside
	// the OS temp dir, not in any project tree.
	root, err := scratchRoot()
	require.NoError(t, err)
	rel, err := filepath.Rel(root, path)
	require.NoError(t, err)
	require.False(t, strings.HasPrefix(rel, ".."),
		"path %q must be under scratch root %q", path, root)

	// The default prefix should show up in the basename.
	require.True(t, strings.HasPrefix(filepath.Base(path), "scratch-"),
		"expected default prefix scratch-, got %q", filepath.Base(path))
}

func TestRunMktemp_DirKind(t *testing.T) {
	resetScratchRootForTest(t)

	path, err := runMktemp(MktempParams{Kind: "dir"})
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "kind=dir should create a directory")

	// Empty directory.
	entries, err := os.ReadDir(path)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRunMktemp_PrefixAndSuffix(t *testing.T) {
	resetScratchRootForTest(t)

	path, err := runMktemp(MktempParams{
		Prefix: "diff-",
		Suffix: ".patch",
	})
	require.NoError(t, err)

	base := filepath.Base(path)
	require.True(t, strings.HasPrefix(base, "diff-"),
		"expected prefix diff-, got %q", base)
	require.True(t, strings.HasSuffix(base, ".patch"),
		"expected suffix .patch, got %q", base)
}

func TestRunMktemp_RejectsBadAffixes(t *testing.T) {
	resetScratchRootForTest(t)

	for _, tc := range []struct {
		name   string
		params MktempParams
	}{
		{"prefix-slash", MktempParams{Prefix: "evil/"}},
		{"prefix-backslash", MktempParams{Prefix: "evil\\"}},
		{"prefix-dotdot", MktempParams{Prefix: ".."}},
		{"suffix-slash", MktempParams{Suffix: "/evil"}},
		{"suffix-backslash", MktempParams{Suffix: "\\evil"}},
		{"suffix-dotdot", MktempParams{Suffix: ".."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runMktemp(tc.params)
			require.Error(t, err)
		})
	}
}

func TestRunMktemp_RejectsUnknownKind(t *testing.T) {
	resetScratchRootForTest(t)

	_, err := runMktemp(MktempParams{Kind: "socket"})
	require.Error(t, err)
}

func TestRunMktemp_UniquePaths(t *testing.T) {
	resetScratchRootForTest(t)

	seen := make(map[string]struct{}, 16)
	for range 16 {
		path, err := runMktemp(MktempParams{})
		require.NoError(t, err)
		_, dup := seen[path]
		require.False(t, dup, "mktemp returned duplicate path %q", path)
		seen[path] = struct{}{}
	}
}

func TestCleanupScratchDir_RemovesRoot(t *testing.T) {
	resetScratchRootForTest(t)

	path, err := runMktemp(MktempParams{})
	require.NoError(t, err)

	root, err := scratchRoot()
	require.NoError(t, err)

	// Both the scratch root and the file inside it should exist.
	_, err = os.Stat(path)
	require.NoError(t, err)
	_, err = os.Stat(root)
	require.NoError(t, err)

	require.NoError(t, CleanupScratchDir())

	// Both should be gone now.
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "scratch file should be removed")
	_, err = os.Stat(root)
	require.True(t, os.IsNotExist(err), "scratch root should be removed")
	require.Empty(t, scratchRootPath, "scratchRootPath should be cleared")
}

func TestCleanupScratchDir_NoopWhenUnused(t *testing.T) {
	resetScratchRootForTest(t)

	// Never called scratchRoot(), so CleanupScratchDir should be a no-op.
	require.NoError(t, CleanupScratchDir())
}

func TestSweepStaleScratchDirs(t *testing.T) {
	base := t.TempDir()

	// Three dirs: one fresh, one stale, one unrelated name.
	freshDir := filepath.Join(base, scratchSessionPfx+"123-fresh")
	staleDir := filepath.Join(base, scratchSessionPfx+"456-stale")
	otherDir := filepath.Join(base, "not-a-session")
	for _, d := range []string{freshDir, staleDir, otherDir} {
		require.NoError(t, os.Mkdir(d, 0o700))
	}

	// Backdate staleDir's mtime to two days ago.
	staleTime := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(staleDir, staleTime, staleTime))

	sweepStaleScratchDirs(base, 24*time.Hour)

	_, err := os.Stat(freshDir)
	require.NoError(t, err, "fresh session dir should survive sweep")

	_, err = os.Stat(staleDir)
	require.True(t, os.IsNotExist(err), "stale session dir should be removed")

	_, err = os.Stat(otherDir)
	require.NoError(t, err, "non-session dir should be left alone")
}

func TestSweepStaleScratchDirs_MissingBaseIsNoop(t *testing.T) {
	// A base that does not exist: the sweep should not panic and
	// should not return any signal to its caller.
	sweepStaleScratchDirs(filepath.Join(t.TempDir(), "nonexistent"), time.Hour)
}

func TestScratchRoot_RootShape(t *testing.T) {
	resetScratchRootForTest(t)

	root, err := scratchRoot()
	require.NoError(t, err)

	// Root lives directly under os.TempDir()/crush/.
	parent := filepath.Dir(root)
	require.Equal(t, filepath.Join(os.TempDir(), scratchRootName), parent)

	// Basename starts with the session prefix.
	require.True(t, strings.HasPrefix(filepath.Base(root), scratchSessionPfx),
		"expected session prefix, got %q", filepath.Base(root))
}

// newMktempToolForTest wires NewMktempTool to a real filetracker
// backed by a fresh in-memory session, so an integration test can
// assert that the freshly-created file is recorded as just-read.
func newMktempToolForTest(t *testing.T) (fantasy.AgentTool, filetracker.Service, string) {
	t.Helper()
	dbConn, err := db.Connect(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbConn.Close()) })

	queries := db.New(dbConn)
	const sessionID = "test-session"
	_, err = queries.CreateSession(context.Background(), db.CreateSessionParams{
		ID:    sessionID,
		Title: "mktemp integration test",
	})
	require.NoError(t, err)

	tracker := filetracker.NewService(queries, t.TempDir())
	return NewMktempTool(tracker), tracker, sessionID
}

func TestMktempTool_RecordsReadForFile(t *testing.T) {
	resetScratchRootForTest(t)

	tool, tracker, sessionID := newMktempToolForTest(t)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, sessionID)

	input, err := json.Marshal(MktempParams{Suffix: ".txt"})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "call-1",
		Name:  MktempToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	path := strings.TrimSpace(resp.Content)

	// The freshly-created file must have a non-zero LastReadTime so
	// the write tool's `modTime.After(lastRead)` check passes.
	lastRead := tracker.LastReadTime(ctx, sessionID, path)
	require.False(t, lastRead.IsZero(),
		"mktemp should have stamped a read record for %q", path)

	// Replay the exact mtime-vs-lastRead comparison the write tool
	// runs so the test breaks if the staleness inequality regresses.
	info, err := os.Stat(path)
	require.NoError(t, err)
	modTime := info.ModTime().Truncate(time.Second)
	require.False(t, modTime.After(lastRead),
		"mtime %s should not be after lastRead %s", modTime, lastRead)
}

func TestMktempTool_NoSessionStillSucceeds(t *testing.T) {
	resetScratchRootForTest(t)

	tool, tracker, sessionID := newMktempToolForTest(t)
	// Deliberately no SessionIDContextKey in ctx: simulates a tool
	// call made outside a real agent session (e.g. from a CLI
	// dry-run).  The tool should still return a path; the
	// filetracker just won't see it, which is the correct
	// behaviour when there's no session to attribute the read to.
	resp, err := tool.Run(context.Background(), fantasy.ToolCall{
		ID:    "call-2",
		Name:  MktempToolName,
		Input: `{}`,
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	path := strings.TrimSpace(resp.Content)
	require.True(t, filepath.IsAbs(path))

	lastRead := tracker.LastReadTime(context.Background(), sessionID, path)
	require.True(t, lastRead.IsZero(),
		"no session in ctx means no read record should be created")
}

func TestMktempTool_DirKindSkipsFiletracker(t *testing.T) {
	resetScratchRootForTest(t)

	tool, tracker, sessionID := newMktempToolForTest(t)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, sessionID)

	input, err := json.Marshal(MktempParams{Kind: "dir"})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "call-3",
		Name:  MktempToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	path := strings.TrimSpace(resp.Content)

	// Directories aren't tracked by filetracker (write/edit operate
	// on files inside the dir, which don't exist yet and so skip
	// the staleness check by virtue of os.Stat returning ENOENT).
	lastRead := tracker.LastReadTime(ctx, sessionID, path)
	require.True(t, lastRead.IsZero(),
		"dir kind should not produce a filetracker read record")
}
