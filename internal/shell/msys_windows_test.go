//go:build windows

package shell

import (
	"slices"
	"strings"
	"testing"
)

// TestWithMsysPosixUtils verifies the PATH splice: the Git for Windows
// usr\bin directory is prepended, the existing PATH case and content are
// preserved, and a missing PATH is created.
func TestWithMsysPosixUtils(t *testing.T) {
	dir, _ := msysUsrBin()
	if dir == "" {
		t.Skip("no Git for Windows installation found")
	}

	t.Run("prepends to existing Path", func(t *testing.T) {
		env := withMsysPosixUtils([]string{"Path=C:\\Windows\\System32", "FOO=bar"})
		var path string
		for _, e := range env {
			if strings.HasPrefix(e, "Path=") {
				path = e
			}
		}
		if !strings.HasPrefix(path, "Path="+dir+";C:\\Windows\\System32") {
			t.Fatalf("usr\\bin not prepended: %q", path)
		}
		if !slices.Contains(env, "FOO=bar") {
			t.Fatalf("unrelated entries dropped: %v", env)
		}
	})

	t.Run("creates PATH when absent", func(t *testing.T) {
		env := withMsysPosixUtils([]string{"FOO=bar"})
		if !slices.Contains(env, "PATH="+dir) {
			t.Fatalf("PATH not created: %v", env)
		}
	})

	t.Run("does not mutate caller's slice", func(t *testing.T) {
		orig := []string{"Path=C:\\Windows"}
		before := slices.Clone(orig)
		withMsysPosixUtils(orig)
		if !slices.Equal(orig, before) {
			t.Fatalf("input mutated: %v", orig)
		}
	})
}

// TestMsysPosixUtilsListsToolchain sanity-checks the utility list that
// lands in the bash tool description: the heavy hitters agents actually
// call must be present.
func TestMsysPosixUtilsListsToolchain(t *testing.T) {
	utils := MsysPosixUtils()
	if len(utils) == 0 {
		t.Skip("no Git for Windows installation found")
	}
	for _, want := range []string{"grep", "sed", "awk", "find", "xargs", "head", "tail", "sort"} {
		if !slices.Contains(utils, want) {
			t.Errorf("MsysPosixUtils missing %q", want)
		}
	}
	if !slices.IsSorted(utils) {
		t.Error("MsysPosixUtils not sorted")
	}
}

// TestMsysUtilsReachableThroughInterpreter runs a pipeline that needs the
// real GNU toolchain and asserts it executes: without the PATH splice this
// command fails with "executable file not found in $PATH" on a stock
// Windows box.
func TestMsysUtilsReachableThroughInterpreter(t *testing.T) {
	if !msysUtilsAvailable() {
		t.Skip("no Git for Windows installation found")
	}
	res, err := RunAndCapture(t.Context(), RunOptions{
		Command:   "printf 'alpha\nbeta\ngamma\n' | grep -c 'a.*a' && sed --version | head -1",
		Cwd:       t.TempDir(),
		Env:       []string{},
		Coreutils: CoreutilsSystem,
	})
	if err != nil {
		t.Fatalf("pipeline failed: %v\noutput: %s", err, res.Output)
	}
	if !strings.Contains(res.Output, "GNU sed") {
		t.Fatalf("expected GNU sed from usr\bin, got: %s", res.Output)
	}
}
