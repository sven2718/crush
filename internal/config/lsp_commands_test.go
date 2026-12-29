package config

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLSPConfig_ResolvedCommand_Fallback pins the "no override" behavior:
// empty Commands or no matching key means ResolvedCommand just returns
// whatever Command holds.
func TestLSPConfig_ResolvedCommand_Fallback(t *testing.T) {
	t.Parallel()

	t.Run("empty Commands falls back to Command", func(t *testing.T) {
		t.Parallel()
		cfg := LSPConfig{Command: "gopls"}
		require.Equal(t, "gopls", cfg.ResolvedCommand())
	})

	t.Run("Commands present but no match for this GOOS", func(t *testing.T) {
		t.Parallel()
		// Pick a bogus GOOS that can't possibly match runtime.GOOS on any
		// real platform Crush supports. "aix" is real but never the host
		// for CI and not what this test runs on.
		other := "unknownos"
		if runtime.GOOS == other {
			other = "anotherunknownos"
		}
		cfg := LSPConfig{
			Command:  "gopls",
			Commands: map[string]string{other: "should-not-win"},
		}
		require.Equal(t, "gopls", cfg.ResolvedCommand())
	})

	t.Run("Commands key present but empty string falls back", func(t *testing.T) {
		t.Parallel()
		cfg := LSPConfig{
			Command:  "gopls",
			Commands: map[string]string{runtime.GOOS: ""},
		}
		require.Equal(t, "gopls", cfg.ResolvedCommand())
	})
}

// TestLSPConfig_ResolvedCommand_Override pins the common path: the map's
// entry for the current GOOS wins over Command.
func TestLSPConfig_ResolvedCommand_Override(t *testing.T) {
	t.Parallel()

	cfg := LSPConfig{
		Command: "wrong-command-should-not-win",
		Commands: map[string]string{
			runtime.GOOS: "right-command",
		},
	}
	require.Equal(t, "right-command", cfg.ResolvedCommand())
}

// TestLSPConfig_ResolvedCommand_AllOSKeys smoke-tests that a realistic
// cross-platform config (what we ship for sis_lua) picks the right entry
// on whichever platform the test happens to run on.
func TestLSPConfig_ResolvedCommand_AllOSKeys(t *testing.T) {
	t.Parallel()

	cfg := LSPConfig{
		Command: "", // Intentionally no fallback; depend entirely on Commands.
		Commands: map[string]string{
			"windows": "x64/Release/server.exe",
			"linux":   "linux/build/server",
			"darwin":  "linux/build/server",
		},
	}

	want := ""
	switch runtime.GOOS {
	case "windows":
		want = "x64/Release/server.exe"
	case "linux", "darwin":
		want = "linux/build/server"
	default:
		// Unsupported GOOS -> no override -> empty Command -> empty result.
	}
	require.Equal(t, want, cfg.ResolvedCommand())
}
