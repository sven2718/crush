package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/stretchr/testify/require"
)

// The find_replace tool is wide enough that an end-to-end smoke test is
// the cheapest credible verification: it covers compile + walker + apply
// + history wiring in one go. The unit-level coverage below intentionally
// keeps the surface narrow — a sandbox tree, a literal substitution, a
// regex substitution, dry-run, and the smart-case decision — and leaves
// the rest to follow-on bug reports.

func TestFindReplaceLiteral(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	mustWrite(t, workingDir, "a.go", "package x\n\nfunc Foo() { Foo() }\n")
	mustWrite(t, workingDir, "b.go", "package x\n\nvar y = Foo\n")
	mustWrite(t, workingDir, "c.txt", "no relevant content here\n")

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     "Foo",
		Replacement: "Bar",
	})
	require.False(t, resp.IsError, resp.Content)

	require.Equal(t, "package x\n\nfunc Bar() { Bar() }\n", mustRead(t, workingDir, "a.go"))
	require.Equal(t, "package x\n\nvar y = Bar\n", mustRead(t, workingDir, "b.go"))
	require.Equal(t, "no relevant content here\n", mustRead(t, workingDir, "c.txt"))
	require.Contains(t, resp.Content, "Replaced 3 occurrence(s)")
}

func TestFindReplaceDryRun(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	original := "package x\n\nfunc Foo() {}\n"
	mustWrite(t, workingDir, "a.go", original)

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     "Foo",
		Replacement: "Bar",
		DryRun:      true,
	})
	require.False(t, resp.IsError, resp.Content)

	// Dry run preserves the file on disk.
	require.Equal(t, original, mustRead(t, workingDir, "a.go"))
	require.Contains(t, resp.Content, "Would replace")
}

func TestFindReplaceRegexBackref(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	mustWrite(t, workingDir, "a.go", "fn(alpha)\nfn(beta)\n")

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     `fn\((\w+)\)`,
		Replacement: "fn_$1()",
		Regex:       true,
	})
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "fn_alpha()\nfn_beta()\n", mustRead(t, workingDir, "a.go"))
}

func TestFindReplaceSmartCase(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	// Lowercase pattern: smart-case → insensitive, both cases match.
	mustWrite(t, workingDir, "a.txt", "foo and FOO\n")

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     "foo",
		Replacement: "BAR",
	})
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, "BAR and BAR\n", mustRead(t, workingDir, "a.txt"))
}

func TestFindReplaceIncludeExclude(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	mustWrite(t, workingDir, "src/keep.go", "Foo\n")
	mustWrite(t, workingDir, "src/skip.txt", "Foo\n")
	mustWrite(t, workingDir, "vendor/leave.go", "Foo\n")

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     "Foo",
		Replacement: "Bar",
		Include:     []string{"**/*.go"},
		Exclude:     []string{"vendor/**"},
	})
	require.False(t, resp.IsError, resp.Content)

	require.Equal(t, "Bar\n", mustRead(t, workingDir, "src/keep.go"))
	require.Equal(t, "Foo\n", mustRead(t, workingDir, "src/skip.txt"))
	require.Equal(t, "Foo\n", mustRead(t, workingDir, "vendor/leave.go"))
}

func TestFindReplaceNoMatch(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	mustWrite(t, workingDir, "a.go", "no needle here\n")

	resp := runFindReplaceTool(t, workingDir, FindReplaceParams{
		Pattern:     "needle-not-here",
		Replacement: "x",
	})
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "No matches")
}

func TestFindReplaceParallelBatchesDoNotMixFileVersions(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	const fileCount = 100
	for i := range fileCount {
		mustWrite(t, workingDir, fmt.Sprintf("%03d.txt", i), "Foo Foo\n")
	}

	tool := newFindReplaceToolForTest(t, workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i, replacement := range []string{"Bar", "Baz"} {
		input, err := json.Marshal(FindReplaceParams{Pattern: "Foo", Replacement: replacement})
		require.NoError(t, err)
		wg.Go(func() {
			<-start
			resp, err := tool.Run(ctx, fantasy.ToolCall{
				ID:    fmt.Sprintf("test-call-%d", i),
				Name:  FindReplaceToolName,
				Input: string(input),
			})
			if err == nil && resp.IsError {
				err = fmt.Errorf("%s", resp.Content)
			}
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	// One complete batch must win. Interleaved stale writes leave a mixture.
	expected := mustRead(t, workingDir, "000.txt")
	require.Contains(t, []string{"Bar Bar\n", "Baz Baz\n"}, expected)
	for i := range fileCount {
		require.Equal(t, expected, mustRead(t, workingDir, fmt.Sprintf("%03d.txt", i)))
	}
}

// --- helpers --------------------------------------------------------------

func mustWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func mustRead(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	require.NoError(t, err)
	// Tests assert against the LF form regardless of host EOL behavior.
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func runFindReplaceTool(t *testing.T, workingDir string, params FindReplaceParams) fantasy.ToolResponse {
	t.Helper()
	tool := newFindReplaceToolForTest(t, workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	input, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  FindReplaceToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	return resp
}

func newFindReplaceToolForTest(t *testing.T, workingDir string) fantasy.AgentTool {
	t.Helper()
	dbConn, err := db.Connect(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbConn.Close()) })

	queries := db.New(dbConn)
	_, err = queries.CreateSession(context.Background(), db.CreateSessionParams{
		ID:    "test-session",
		Title: "Test Session",
	})
	require.NoError(t, err)

	permissions := &mockEditPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	historySvc := &mockEditHistoryService{Broker: pubsub.NewBroker[history.File]()}
	tracker := filetracker.NewService(queries, workingDir)
	return NewFindReplaceTool(nil, permissions, historySvc, tracker, workingDir)
}
