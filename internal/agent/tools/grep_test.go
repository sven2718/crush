package tools

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// adaptRegexFn lets the existing (pattern, path, include) test
// closures keep their shape after searchFilesWithRegex was refactored
// to take a searchOptions struct.
func adaptRegexFn(pattern, path, include string) ([]grepMatch, error) {
	opts := searchOptions{Pattern: pattern, Path: path, Limit: 100}
	if include != "" {
		opts.Includes = []string{include}
	}
	return searchFilesWithRegex(context.Background(), opts)
}

// adaptRgFn is the ripgrep-flavoured sibling; it captures the test's
// context so the closure matches the legacy (pattern, path, include)
// signature.
func adaptRgFn(ctx context.Context) func(pattern, path, include string) ([]grepMatch, error) {
	return func(pattern, path, include string) ([]grepMatch, error) {
		opts := searchOptions{Pattern: pattern, Path: path, Limit: 100}
		if include != "" {
			opts.Includes = []string{include}
		}
		matches, _, err := searchWithRipgrepOptionsBinary(ctx, testRgPath(), opts)
		return matches, err
	}
}

func TestRegexCache(t *testing.T) {
	cache := newRegexCache()

	// Test basic caching
	pattern := "test.*pattern"
	regex1, err := cache.get(pattern)
	if err != nil {
		t.Fatalf("Failed to compile regex: %v", err)
	}

	regex2, err := cache.get(pattern)
	if err != nil {
		t.Fatalf("Failed to get cached regex: %v", err)
	}

	// Should be the same instance (cached)
	if regex1 != regex2 {
		t.Error("Expected cached regex to be the same instance")
	}

	// Test that it actually works
	if !regex1.MatchString("test123pattern") {
		t.Error("Regex should match test string")
	}
}

func TestGlobToRegexCaching(t *testing.T) {
	// Test that globToRegex uses pre-compiled regex
	pattern1 := globToRegex("*.{js,ts}")

	// Should not panic and should work correctly
	regex1, err := regexp.Compile(pattern1)
	if err != nil {
		t.Fatalf("Failed to compile glob regex: %v", err)
	}

	if !regex1.MatchString("test.js") {
		t.Error("Glob regex should match .js files")
	}
	if !regex1.MatchString("test.ts") {
		t.Error("Glob regex should match .ts files")
	}
	if regex1.MatchString("test.go") {
		t.Error("Glob regex should not match .go files")
	}
}

func TestGrepWithIgnoreFiles(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()

	// Create test files
	testFiles := map[string]string{
		"file1.txt":           "hello world",
		"file2.txt":           "hello world",
		"ignored/file3.txt":   "hello world",
		"node_modules/lib.js": "hello world",
		"secret.key":          "hello world",
	}

	for path, content := range testFiles {
		fullPath := filepath.Join(tempDir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644))
	}

	// Create .gitignore file
	gitignoreContent := "ignored/\n*.key\n"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".gitignore"), []byte(gitignoreContent), 0o644))

	// Create .crushignore file
	crushignoreContent := "node_modules/\n"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".crushignore"), []byte(crushignoreContent), 0o644))

	// Test both implementations
	for name, fn := range map[string]func(pattern, path, include string) ([]grepMatch, error){
		"regex": adaptRegexFn,
		"rg":    adaptRgFn(t.Context()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if name == "rg" && getRg() == "" {
				t.Skip("rg is not in $PATH")
			}

			matches, err := fn("hello world", tempDir, "")
			require.NoError(t, err)

			// Convert matches to a set of file paths for easier testing
			foundFiles := make(map[string]bool)
			for _, match := range matches {
				foundFiles[filepath.Base(match.path)] = true
			}

			// Should find file1.txt and file2.txt
			require.True(t, foundFiles["file1.txt"], "Should find file1.txt")
			require.True(t, foundFiles["file2.txt"], "Should find file2.txt")

			// Should NOT find ignored files
			require.False(t, foundFiles["file3.txt"], "Should not find file3.txt (ignored by .gitignore)")
			require.False(t, foundFiles["lib.js"], "Should not find lib.js (ignored by .crushignore)")
			require.False(t, foundFiles["secret.key"], "Should not find secret.key (ignored by .gitignore)")

			// Should find exactly 2 matches
			require.Equal(t, 2, len(matches), "Should find exactly 2 matches")
		})
	}
}

func TestSearchImplementations(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()

	for path, content := range map[string]string{
		"file1.go":         "package main\nfunc main() {\n\tfmt.Println(\"hello world\")\n}",
		"file2.js":         "console.log('hello world');",
		"file3.txt":        "hello world from text file",
		"binary.exe":       "\x00\x01\x02\x03",
		"empty.txt":        "",
		"subdir/nested.go": "package nested\n// hello world comment",
		".hidden.txt":      "hello world in hidden file",
		"file4.txt":        "hello world from a banana",
		"file5.txt":        "hello world from a grape",
	} {
		fullPath := filepath.Join(tempDir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644))
	}

	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".gitignore"), []byte("file4.txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".crushignore"), []byte("file5.txt\n"), 0o644))

	for name, fn := range map[string]func(pattern, path, include string) ([]grepMatch, error){
		"regex": adaptRegexFn,
		"rg":    adaptRgFn(t.Context()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if name == "rg" && getRg() == "" {
				t.Skip("rg is not in $PATH")
			}

			matches, err := fn("hello world", tempDir, "")
			require.NoError(t, err)

			require.Len(t, matches, 5)
			foundFiles := map[string]bool{}
			for _, match := range matches {
				require.NotEmpty(t, match.path)
				require.NotZero(t, match.lineNum)
				require.NotEmpty(t, match.lineText)
				require.NotZero(t, match.modTime)
				foundFiles[filepath.Base(match.path)] = true
				require.NotContains(t, match.path, "file4.txt")
				require.NotContains(t, match.path, "file5.txt")
				require.NotContains(t, match.path, "binary.exe")
			}
			require.True(t, foundFiles[".hidden.txt"], "dotfiles should remain searchable by default")
		})
	}
}

// Benchmark to show performance improvement
func BenchmarkRegexCacheVsCompile(b *testing.B) {
	cache := newRegexCache()
	pattern := "test.*pattern.*[0-9]+"

	b.Run("WithCache", func(b *testing.B) {
		for b.Loop() {
			_, err := cache.get(pattern)
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("WithoutCache", func(b *testing.B) {
		for b.Loop() {
			_, err := regexp.Compile(pattern)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestIsText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		filename string
		content  []byte
		wantText bool
	}{
		{
			name:     "go file",
			filename: "test.go",
			content:  []byte("package main\n\nfunc main() {}\n"),
			wantText: true,
		},
		{
			name:     "yaml file",
			filename: "config.yaml",
			content:  []byte("key: value\nlist:\n  - item1\n  - item2\n"),
			wantText: true,
		},
		{
			name:     "yml file",
			filename: "config.yml",
			content:  []byte("key: value\n"),
			wantText: true,
		},
		{
			name:     "json file",
			filename: "data.json",
			content:  []byte(`{"key": "value"}`),
			wantText: true,
		},
		{
			name:     "javascript file",
			filename: "script.js",
			content:  []byte("console.log('hello');\n"),
			wantText: true,
		},
		{
			name:     "typescript file",
			filename: "script.ts",
			content:  []byte("const x: string = 'hello';\n"),
			wantText: true,
		},
		{
			name:     "markdown file",
			filename: "README.md",
			content:  []byte("# Title\n\nSome content\n"),
			wantText: true,
		},
		{
			name:     "shell script",
			filename: "script.sh",
			content:  []byte("#!/bin/bash\necho 'hello'\n"),
			wantText: true,
		},
		{
			name:     "python file",
			filename: "script.py",
			content:  []byte("print('hello')\n"),
			wantText: true,
		},
		{
			name:     "xml file",
			filename: "data.xml",
			content:  []byte("<?xml version=\"1.0\"?>\n<root></root>\n"),
			wantText: true,
		},
		{
			name:     "plain text",
			filename: "file.txt",
			content:  []byte("plain text content\n"),
			wantText: true,
		},
		{
			name:     "css file",
			filename: "style.css",
			content:  []byte("body { color: red; }\n"),
			wantText: true,
		},
		{
			name:     "scss file",
			filename: "style.scss",
			content:  []byte("$primary: blue;\nbody { color: $primary; }\n"),
			wantText: true,
		},
		{
			name:     "sass file",
			filename: "style.sass",
			content:  []byte("$primary: blue\nbody\n  color: $primary\n"),
			wantText: true,
		},
		{
			name:     "rust file",
			filename: "main.rs",
			content:  []byte("fn main() {\n    println!(\"Hello, world!\");\n}\n"),
			wantText: true,
		},
		{
			name:     "zig file",
			filename: "main.zig",
			content:  []byte("const std = @import(\"std\");\npub fn main() void {}\n"),
			wantText: true,
		},
		{
			name:     "java file",
			filename: "Main.java",
			content:  []byte("public class Main {\n    public static void main(String[] args) {}\n}\n"),
			wantText: true,
		},
		{
			name:     "c file",
			filename: "main.c",
			content:  []byte("#include <stdio.h>\nint main() { return 0; }\n"),
			wantText: true,
		},
		{
			name:     "cpp file",
			filename: "main.cpp",
			content:  []byte("#include <iostream>\nint main() { return 0; }\n"),
			wantText: true,
		},
		{
			name:     "fish shell",
			filename: "script.fish",
			content:  []byte("#!/usr/bin/env fish\necho 'hello'\n"),
			wantText: true,
		},
		{
			name:     "powershell file",
			filename: "script.ps1",
			content:  []byte("Write-Host 'Hello, World!'\n"),
			wantText: true,
		},
		{
			name:     "cmd batch file",
			filename: "script.bat",
			content:  []byte("@echo off\necho Hello, World!\n"),
			wantText: true,
		},
		{
			name:     "cmd file",
			filename: "script.cmd",
			content:  []byte("@echo off\necho Hello, World!\n"),
			wantText: true,
		},
		{
			name:     "binary exe",
			filename: "binary.exe",
			content:  []byte{0x4D, 0x5A, 0x90, 0x00, 0x03, 0x00, 0x00, 0x00},
			wantText: false,
		},
		{
			name:     "png image",
			filename: "image.png",
			content:  []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A},
			wantText: false,
		},
		{
			name:     "jpeg image",
			filename: "image.jpg",
			content:  []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46},
			wantText: false,
		},
		{
			name:     "zip archive",
			filename: "archive.zip",
			content:  []byte{0x50, 0x4B, 0x03, 0x04, 0x14, 0x00, 0x00, 0x00},
			wantText: false,
		},
		{
			name:     "pdf file",
			filename: "document.pdf",
			content:  []byte("%PDF-1.4\n%âãÏÓ\n"),
			wantText: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isText(tt.content)
			require.Equal(t, tt.wantText, got, "isText(%s) = %v, want %v", tt.filename, got, tt.wantText)
		})
	}
}

func TestMultipleMatchesPerFile(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()

	// "world" appears on lines 1 and 3, but not line 2. Both grep
	// implementations must report every matching line, not just the first.
	content := "Hello world.\nHello.\nHello world.\n"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "file.txt"), []byte(content), 0o644))

	for name, fn := range map[string]func(pattern, path, include string) ([]grepMatch, error){
		"regex": adaptRegexFn,
		"rg":    adaptRgFn(t.Context()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if name == "rg" && getRg() == "" {
				t.Skip("rg is not in $PATH")
			}

			matches, err := fn("world", tempDir, "")
			require.NoError(t, err)
			require.Len(t, matches, 2, "should report both matching lines")

			lines := make([]int, len(matches))
			for i, match := range matches {
				lines[i] = match.lineNum
				require.Equal(t, 7, match.charNum)
				require.Equal(t, "Hello world.", match.lineText)
			}
			require.ElementsMatch(t, []int{1, 3}, lines)
		})
	}
}

func TestColumnMatch(t *testing.T) {
	t.Parallel()

	// Test both implementations
	for name, fn := range map[string]func(pattern, path, include string) ([]grepMatch, error){
		"regex": adaptRegexFn,
		"rg":    adaptRgFn(t.Context()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if name == "rg" && getRg() == "" {
				t.Skip("rg is not in $PATH")
			}

			matches, err := fn("THIS", "./testdata/", "")
			require.NoError(t, err)
			require.Len(t, matches, 1)
			match := matches[0]
			require.Equal(t, 2, match.lineNum)
			require.Equal(t, 14, match.charNum)
			require.Equal(t, "I wanna grep THIS particular word", match.lineText)
			require.Equal(t, "testdata/grep.txt", filepath.ToSlash(filepath.Clean(match.path)))
		})
	}
}

// TestGrepContextAndExclude verifies that the new before/after/exclude
// surface in grep actually plumbs through to results. We use a tiny
// fixture tree where the rg path can find a single hit and the test
// asserts both the context arrays and the exclude filter.
func TestGrepContextAndExclude(t *testing.T) {
	t.Parallel()
	if testRgPath() == "" {
		t.Skip("rg is not in $PATH")
	}
	tempDir := t.TempDir()

	files := map[string]string{
		"src/keep.go":    "package keep\n// preceding line\n// the unique sentinel goes here\n// trailing line\n// far trailing line\n",
		"vendor/dupe.go": "// the unique sentinel goes here in vendor too\n",
	}
	for rel, content := range files {
		full := filepath.Join(tempDir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}

	opts := searchOptions{
		Pattern:  "unique sentinel",
		Path:     tempDir,
		Excludes: []string{"vendor/**"},
		Before:   1,
		After:    2,
		Limit:    50,
	}
	matches, truncated, err := searchWithRipgrepOptionsBinary(t.Context(), testRgPath(), opts)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, matches, 1, "exclude=vendor/** should leave only src/keep.go")
	require.Contains(t, filepath.ToSlash(matches[0].path), "src/keep.go")
	require.Equal(t, 3, matches[0].lineNum)
	require.Len(t, matches[0].before, 1, "before=1 should yield one preceding line")
	require.Equal(t, "// preceding line", matches[0].before[0].text)
	require.Len(t, matches[0].after, 2, "after=2 should yield two trailing lines")
	require.Equal(t, "// trailing line", matches[0].after[0].text)
	require.Equal(t, "// far trailing line", matches[0].after[1].text)
}

// TestRenderGrepMatchesDedupsOverlap exercises the renderer directly:
// when two matches in one file have overlapping context windows, the
// shared boundary line should appear exactly once in the transcript.
func TestRenderGrepMatchesDedupsOverlap(t *testing.T) {
	t.Parallel()
	matches := []grepMatch{
		{
			path:     "a.go",
			lineNum:  10,
			charNum:  3,
			lineText: "first match",
			before: []grepContextLine{
				{lineNum: 9, text: "before-1"},
			},
			after: []grepContextLine{
				{lineNum: 11, text: "shared"},
				{lineNum: 12, text: "shared-2"},
			},
		},
		{
			path:     "a.go",
			lineNum:  13,
			charNum:  1,
			lineText: "second match",
			before: []grepContextLine{
				// These two lines were already emitted as `after` for
				// the first match; the renderer must not re-print them.
				{lineNum: 11, text: "shared"},
				{lineNum: 12, text: "shared-2"},
			},
			after: []grepContextLine{
				{lineNum: 14, text: "after-1"},
			},
		},
	}
	out := renderGrepMatches(matches, false)
	require.Equal(t, 1, strings.Count(out, "shared\n"), "boundary line printed twice:\n%s", out)
	require.Equal(t, 1, strings.Count(out, "shared-2"), "second boundary line printed twice:\n%s", out)
	require.Contains(t, out, "9-| before-1")
	require.Contains(t, out, "10:3: first match")
	require.Contains(t, out, "13:1: second match")
	require.Contains(t, out, "14-| after-1")
}

func TestRipgrepKeepsMatchesBesideUnreadableFile(t *testing.T) {
	t.Parallel()
	if getRg() == "" || runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs ripgrep and a file the test cannot read")
	}

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("needle\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("needle\n"), 0o000))
	matches, _, err := searchWithRipgrep(t.Context(), searchOptions{Pattern: "needle", Path: dir, Limit: 100})
	require.NoError(t, err)
	require.Len(t, matches, 1)
}

func TestSearchFilesStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f.txt"), []byte("needle\n"), 0o644))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := searchFiles(ctx, time.Second, searchOptions{Pattern: "needle", Path: dir, Limit: 100})
	require.ErrorIs(t, err, context.Canceled)
	_, err = searchFilesWithRegex(ctx, searchOptions{Pattern: "needle", Path: dir})
	require.ErrorIs(t, err, context.Canceled)
}
