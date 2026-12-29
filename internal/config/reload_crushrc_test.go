package config_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// isolateReloadEnv points HOME/XDG/CRUSH_* at a throwaway directory so a
// reload only sees the config files the test writes. No t.Parallel(): these
// tests Setenv.
func isolateReloadEnv(t *testing.T) (workDir, dataDir string) {
	t.Helper()
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(isolated, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(isolated, ".local", "share"))
	t.Setenv("CRUSH_GLOBAL_CONFIG", filepath.Join(isolated, ".config", "crush"))
	t.Setenv("CRUSH_GLOBAL_DATA", filepath.Join(isolated, ".local", "share", "crush"))
	return t.TempDir(), t.TempDir()
}

// TestReloadFromDisk_PicksUpEditedCrushrc verifies that a crushrc edit on
// disk is reflected in memory after a reload, matching how JSON config
// already behaves.
func TestReloadFromDisk_PicksUpEditedCrushrc(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	rcPath := filepath.Join(workDir, "crushrc")
	require.NoError(t, os.WriteFile(rcPath, []byte("option notifications bell\n"), 0o644))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, "bell", store.Config().Options.Notifications)

	require.NoError(t, os.WriteFile(rcPath, []byte("option notifications osc\n"), 0o644))
	require.NoError(t, store.ReloadFromDisk(context.Background()))
	require.Equal(t, "osc", store.Config().Options.Notifications,
		"reload must re-execute the crushrc and pick up the new value")
}

// TestReloadFromDisk_FailingCrushrcKeepsOldConfig verifies that a crushrc
// which fails to load during a reload does not clobber the in-memory config.
// The reload must return an error and leave the previously-loaded config
// intact (the swap happens only after a successful parse).
func TestReloadFromDisk_FailingCrushrcKeepsOldConfig(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	rcPath := filepath.Join(workDir, "crushrc")
	require.NoError(t, os.WriteFile(rcPath, []byte("option notifications bell\n"), 0o644))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, "bell", store.Config().Options.Notifications)

	// Overwrite with a crushrc that errors at load time (unknown option key).
	require.NoError(t, os.WriteFile(rcPath, []byte("option totally-bogus-key value\n"), 0o644))

	err = store.ReloadFromDisk(context.Background())
	require.Error(t, err, "a failing crushrc must surface a reload error")
	require.Equal(t, "bell", store.Config().Options.Notifications,
		"in-memory config must be preserved when a reload fails")
}

// TestReloadFromDisk_HangingCrushrcIsInterruptible is the core regression test
// for the reload-path blocker: config reloads run while holding the store's
// write lock, so a crushrc that blocks (busy loop, hung command substitution)
// must be interruptible via the reload context rather than wedging the store
// forever. A cancelled reload must return an error and leave the old config
// in place. The test bounds its own wait so a regression can't hang CI.
func TestReloadFromDisk_HangingCrushrcIsInterruptible(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	rcPath := filepath.Join(workDir, "crushrc")
	require.NoError(t, os.WriteFile(rcPath, []byte("option notifications bell\n"), 0o644))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.Equal(t, "bell", store.Config().Options.Notifications)

	// Overwrite with a crushrc that never terminates.
	require.NoError(t, os.WriteFile(rcPath, []byte("while true; do :; done\n"), 0o644))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)

	done := make(chan error, 1)
	go func() {
		done <- store.ReloadFromDisk(ctx)
	}()

	select {
	case err := <-done:
		require.Error(t, err, "a cancelled reload must fail, not succeed")
	case <-time.After(3 * time.Second):
		t.Fatal("ReloadFromDisk did not return after context cancellation; the store would be wedged")
	}

	require.Equal(t, "bell", store.Config().Options.Notifications,
		"in-memory config must be preserved when a reload is cancelled")
}

// TestLoad_IgnoresGlobalCrushrcChanges verifies that project-only loading
// neither reads nor tracks a global crushrc.
func TestLoad_IgnoresGlobalCrushrcChanges(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	globalRC := filepath.Join(t.TempDir(), "crushrc")
	t.Setenv("CRUSH_GLOBAL_CONFIG", filepath.Dir(globalRC))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "crushrc"), []byte("provider add openai --api-key k\n"), 0o644))
	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.False(t, store.ConfigStaleness().Dirty)
	require.NoError(t, os.WriteFile(globalRC, []byte("option debug true\n"), 0o644))
	require.False(t, store.ConfigStaleness().Dirty)
}

func TestLoad_TracksCrushrcWithOnlySignedOutProviders(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	rcPath := filepath.Join(workDir, "crushrc")
	script := `option default-providers false
provider add signedout --type anthropic --base-url https://example.com --oauth-client-id public --oauth-token-url https://example.com/token --oauth-auth-url https://example.com/authorize
model add signedout/test --name Test
`
	require.NoError(t, os.WriteFile(rcPath, []byte(script), 0o644))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.True(t, store.Config().IsConfigured())
	require.False(t, store.Config().HasUsableSelection())
	require.False(t, store.ConfigStaleness().Dirty)

	require.NoError(t, os.WriteFile(rcPath, []byte(script+"option notifications bell\n"), 0o644))
	staleness := store.ConfigStaleness()
	require.True(t, staleness.Dirty)
	require.Contains(t, staleness.Changed, rcPath)
}

// A saved model on a provider that is signed out must survive startup rather
// than be overwritten by the empty fallback.
func TestLoad_KeepsSavedModelWhileSignedOut(t *testing.T) {
	workDir, dataDir := isolateReloadEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "crushrc"), []byte(`option default-providers false
provider add signedout --type anthropic --base-url https://example.com --oauth-client-id public --oauth-token-url https://example.com/token --oauth-auth-url https://example.com/authorize
model add signedout/test --name Test
`), 0o644))
	globalData := config.GlobalConfigData()
	require.NoError(t, os.MkdirAll(filepath.Dir(globalData), 0o755))
	saved := `{"models":{"large":{"provider":"elsewhere","model":"gone"}}}`
	require.NoError(t, os.WriteFile(globalData, []byte(saved), 0o600))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)
	require.False(t, store.Config().HasUsableSelection())

	onDisk, err := os.ReadFile(globalData)
	require.NoError(t, err)
	require.JSONEq(t, saved, string(onDisk))
}
