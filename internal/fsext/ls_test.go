package fsext

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListDirectory(t *testing.T) {
	tmp := t.TempDir()

	testFiles := map[string]string{
		"regular.txt":     "content",
		".hidden":         "hidden content",
		".gitignore":      ".*\n*.log\n",
		"subdir/file.go":  "package main",
		"subdir/.another": "more hidden",
		"build.log":       "build output",
	}

	for name, content := range testFiles {
		fp := filepath.Join(tmp, name)
		dir := filepath.Dir(fp)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(fp, []byte(content), 0o644))
	}

	t.Run("no limit", func(t *testing.T) {
		files, truncated, err := ListDirectory(tmp, nil, -1, -1)
		require.NoError(t, err)
		require.False(t, truncated)
		// A repository can still choose to ignore dotfiles explicitly.  Crush's
		// default filters should not add an extra hidden-file rule on top.
		require.Len(t, files, 3)
		require.ElementsMatch(t, []string{
			"regular.txt",
			"subdir",
			"subdir/file.go",
		}, relPaths(t, files, tmp))
	})
	t.Run("limit", func(t *testing.T) {
		files, truncated, err := ListDirectory(tmp, nil, -1, 2)
		require.NoError(t, err)
		require.True(t, truncated)
		require.Len(t, files, 2)
	})
}

func TestListDirectoryIncludesProjectDotfiles(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := []string{
		".vscode/settings.json",
		".github/workflows/ci.yml",
		".agents/skills/example/SKILL.md",
		".env.example",
		"src/main.go",
		".git/config",
		"node_modules/package/index.js",
		".cache/tool/state.json",
	}
	for _, name := range paths {
		fp := filepath.Join(tmp, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(fp), 0o755))
		require.NoError(t, os.WriteFile(fp, []byte("content"), 0o644))
	}

	files, truncated, err := ListDirectory(tmp, nil, -1, -1)
	require.NoError(t, err)
	require.False(t, truncated)
	rel := relPaths(t, files, tmp)

	require.Contains(t, rel, ".vscode")
	require.Contains(t, rel, ".vscode/settings.json")
	require.Contains(t, rel, ".github")
	require.Contains(t, rel, ".github/workflows/ci.yml")
	require.Contains(t, rel, ".agents/skills/example/SKILL.md")
	require.Contains(t, rel, ".env.example")
	require.Contains(t, rel, "src/main.go")

	require.NotContains(t, rel, ".git")
	require.NotContains(t, rel, ".git/config")
	require.NotContains(t, rel, "node_modules")
	require.NotContains(t, rel, "node_modules/package/index.js")
	require.NotContains(t, rel, ".cache")
	require.NotContains(t, rel, ".cache/tool/state.json")
}

func TestListFiles(t *testing.T) {
	t.Parallel()

	// A folder of this name is ignored inside a project, but not when it is
	// the project.
	dir := filepath.Join(t.TempDir(), ".cache")
	for _, name := range []string{"a/b.go", "a/.cache/c.go", "a.go", "a.log"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o644))
	}

	for _, root := range []string{dir, dir + string(filepath.Separator)} {
		files, err := ListFiles(root, 0, 0)
		require.NoError(t, err)
		require.Equal(t, []string{"a.go", "a/", "a/b.go"}, files)
	}

	files, err := ListFiles(dir, 1, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"a.go", "a/"}, files)

	_, err = ListFiles(filepath.Join(dir, "missing"), 0, 0)
	require.Error(t, err)
}

// TestListFilesThroughLinks checks a link to a folder is listed, or ignored,
// as the folder it is.
func TestListFilesThroughLinks(t *testing.T) {
	t.Parallel()

	dir, elsewhere := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "a.go"), nil, 0o644))
	for _, name := range []string{"docs", "node_modules"} {
		require.NoError(t, os.Symlink(elsewhere, filepath.Join(dir, name)))
	}
	require.NoError(t, os.Symlink(filepath.Join(elsewhere, "a.go"), filepath.Join(dir, "main.go")))
	require.NoError(t, os.Symlink(filepath.Join(elsewhere, "gone"), filepath.Join(dir, "broken")))

	files, err := ListFiles(dir, 0, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"broken", "docs/", "docs/a.go", "main.go"}, files)
}

func relPaths(tb testing.TB, in []string, base string) []string {
	tb.Helper()
	out := make([]string, 0, len(in))
	for _, p := range in {
		rel, err := filepath.Rel(base, p)
		require.NoError(tb, err)
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}
