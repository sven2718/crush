package session

import (
	"database/sql"
	"testing"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/stretchr/testify/require"
)

func TestEstimatedUsageStateSurvivesFetchModifySave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn, "")

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, fetched.EstimatedUsage)

	fetched.Todos = []Todo{{
		Content:    "Check estimate state",
		Status:     TodoStatusInProgress,
		ActiveForm: "Checking estimate state",
	}}

	updated, err := sessions.Save(t.Context(), fetched)
	require.NoError(t, err)
	require.True(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, refetched.EstimatedUsage)
}

func TestAddUsageAppliesCostAndModelDeltasAtomically(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	svc := NewService(db.New(conn), conn)
	created, err := svc.Create(t.Context(), "usage")
	require.NoError(t, err)

	key := ModelUsageKey(ModelUsageRoleSubAgent, "anthropic", "model")
	updated, err := svc.AddUsage(t.Context(), created.ID, 1.25, map[string]*ModelUsage{
		key: {
			Provider: "anthropic", Model: "model", Role: ModelUsageRoleSubAgent,
			InputTokens: 10, OutputTokens: 4, Cost: 1.25, FirstUsed: 20, LastUsed: 20,
		},
	})
	require.NoError(t, err)
	require.InDelta(t, 1.25, updated.Cost, 0)
	require.Equal(t, int64(10), updated.ModelUsage[key].InputTokens)

	updated, err = svc.AddUsage(t.Context(), created.ID, 0.75, map[string]*ModelUsage{
		key: {
			Provider: "anthropic", Model: "model", Role: ModelUsageRoleSubAgent,
			InputTokens: 5, OutputTokens: 2, CacheReadTokens: 7, Cost: 0.75,
			FirstUsed: 10, LastUsed: 30,
		},
	})
	require.NoError(t, err)
	require.InDelta(t, 2, updated.Cost, 0)
	require.Equal(t, int64(15), updated.ModelUsage[key].InputTokens)
	require.Equal(t, int64(6), updated.ModelUsage[key].OutputTokens)
	require.Equal(t, int64(7), updated.ModelUsage[key].CacheReadTokens)
	require.Equal(t, int64(10), updated.ModelUsage[key].FirstUsed)
	require.Equal(t, int64(30), updated.ModelUsage[key].LastUsed)

	_, err = svc.AddUsage(t.Context(), created.ID, 100, map[string]*ModelUsage{key: nil})
	require.Error(t, err)
	fetched, err := svc.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.InDelta(t, 2, fetched.Cost, 0, "failed delta must not change cost")
	require.Equal(t, int64(15), fetched.ModelUsage[key].InputTokens)

	_, err = svc.AddUsage(t.Context(), "missing", 1, nil)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestSessionChannelPersists(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		// Release only this test's pooled connection; a global
		// db.ResetPool() here would close the databases of tests still
		// running in parallel.
		require.NoError(t, db.Release(dataDir))
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "channel")
	require.NoError(t, err)
	updated, err := sessions.SetChannel(t.Context(), created.ID, "signal")
	require.NoError(t, err)
	require.Equal(t, "signal", updated.Channel)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "signal", fetched.Channel)
}

func TestSystemPromptSnapshotPersistsAndForks(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "append only")
	require.NoError(t, err)
	created.SystemPrompt = "exact initial prompt"
	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.Equal(t, "exact initial prompt", saved.SystemPrompt)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "exact initial prompt", fetched.SystemPrompt)

	forked, err := sessions.Fork(t.Context(), created.ID, "fork", "")
	require.NoError(t, err)
	require.Equal(t, "exact initial prompt", forked.SystemPrompt)
}

// TestRenameOnlyChangesTitle verifies that Rename returns the stored session
// with the new title and leaves usage alone.
func TestRenameOnlyChangesTitle(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "old")
	require.NoError(t, err)
	created.PromptTokens = 42
	created.Cost = 1.5
	_, err = sessions.Save(t.Context(), created)
	require.NoError(t, err)

	renamed, err := sessions.Rename(t.Context(), created.ID, "new")
	require.NoError(t, err)
	require.Equal(t, "new", renamed.Title)
	require.Equal(t, int64(42), renamed.PromptTokens)
	require.InDelta(t, 1.5, renamed.Cost, 0)
}

func TestRenameRejectsBlankTitles(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "old")
	require.NoError(t, err)
	for _, title := range []string{"", " \t\n"} {
		_, err := sessions.Rename(t.Context(), created.ID, title)
		require.ErrorIs(t, err, ErrEmptyTitle, "title %q", title)
	}

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "old", fetched.Title)
}

// TestMissingSessionIsNotFound verifies that Get, Rename and Delete report a
// missing session as ErrNotFound while still matching sql.ErrNoRows.
func TestMissingSessionIsNotFound(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	_, err = sessions.Get(t.Context(), "missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, err, sql.ErrNoRows)

	_, err = sessions.Rename(t.Context(), "missing", "title")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, err, sql.ErrNoRows)

	err = sessions.Delete(t.Context(), "missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestMCPServerDisabledRoundTrip(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	disabled, err := sessions.MCPDisabledServers(t.Context())
	require.NoError(t, err)
	require.Empty(t, disabled, "a new repository must default to the config")

	require.NoError(t, sessions.SetMCPServerDisabled(t.Context(), "docker", true))
	require.NoError(t, sessions.SetMCPServerDisabled(t.Context(), "serena", true))
	require.NoError(t, sessions.SetMCPServerDisabled(t.Context(), "docker", true), "disabling twice must be idempotent")

	disabled, err = sessions.MCPDisabledServers(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"docker", "serena"}, disabled)

	require.NoError(t, sessions.SetMCPServerDisabled(t.Context(), "docker", false))
	disabled, err = sessions.MCPDisabledServers(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"serena"}, disabled)

	// Enabling records an enabled override so a config-disabled server
	// stays enabled across restarts; disabling removes it again.
	enabled, err := sessions.MCPServersEnabled(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"docker"}, enabled)

	require.NoError(t, sessions.SetMCPServerDisabled(t.Context(), "docker", true))
	enabled, err = sessions.MCPServersEnabled(t.Context())
	require.NoError(t, err)
	require.Empty(t, enabled)
}

func TestEstimatedUsageStateCanBeClearedByExplicitSave(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn, "")

	created, err := sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	created.PromptTokens = 100
	created.CompletionTokens = 50
	created.EstimatedUsage = true

	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.True(t, saved.EstimatedUsage)

	saved.EstimatedUsage = false
	updated, err := sessions.Save(t.Context(), saved)
	require.NoError(t, err)
	require.False(t, updated.EstimatedUsage)

	refetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.False(t, refetched.EstimatedUsage)
}

// TestSaveDoesNotClobberTitle asserts the contract that service.Save
// never writes the `title` column.  Title is owned by Rename; the
// agent's title-generation goroutine writes through Rename while the
// main agent loop does Get → mutate cost → Save in parallel.  Before
// this contract existed, the Save's `title = ?` clause would clobber
// a freshly-generated title with the stale in-memory copy whenever
// the Rename happened to land between the Get and the Save.
//
// The test is deterministic - we sequence the Rename in between the
// Get and the Save by hand - because the SQLite serialization order
// is exactly what the agent loop's sessionLock guarantees: the two
// writes are serialized but the in-memory snapshot the loop carries
// is older than the racing Rename.
func TestSaveDoesNotClobberTitle(t *testing.T) {
	ctx := t.Context()
	conn, err := db.Connect(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	svc := NewService(db.New(conn), conn, "")

	sess, err := svc.Create(ctx, "Untitled Session")
	require.NoError(t, err)

	// Agent loop reads the session row; title is stale in memory.
	stale, err := svc.Get(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Untitled Session", stale.Title)

	// Title-generation goroutine wins the race and writes the real
	// title via Rename.
	_, err = svc.Rename(ctx, sess.ID, "Real Title")
	require.NoError(t, err)

	// Agent loop now mutates cost and calls Save.  Save must NOT
	// write title back, even though stale.Title carries the
	// pre-Rename value.
	stale.Cost += 0.42
	saved, err := svc.Save(ctx, stale)
	require.NoError(t, err)
	require.Equal(t, "Real Title", saved.Title, "Save returned stale title")
	require.InEpsilon(t, 0.42, saved.Cost, 1e-9)

	// Source-of-truth check from the DB.
	final, err := svc.Get(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "Real Title", final.Title, "Save clobbered the freshly-renamed title")
	require.InEpsilon(t, 0.42, final.Cost, 1e-9)
}

func TestSkillDisabledRoundTrip(t *testing.T) {
	dataDir := t.TempDir()
	t.Cleanup(func() {
		require.NoError(t, db.Release(dataDir))
		db.ResetPool()
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)

	sessions := NewService(db.New(conn), conn)

	disabled, err := sessions.SkillsDisabled(t.Context())
	require.NoError(t, err)
	require.Empty(t, disabled, "a new repository must default to the config")

	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "charmtone", true, false))
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "pair", true, false))
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "charmtone", true, false), "disabling twice must be idempotent")

	disabled, err = sessions.SkillsDisabled(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"charmtone", "pair"}, disabled)

	// Re-enabling a skill the config does not disable records no enabled
	// override, so a later config disable still applies here.
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "pair", false, false))
	enabled, err := sessions.SkillsEnabled(t.Context())
	require.NoError(t, err)
	require.Empty(t, enabled)

	// Re-enabling a config-disabled skill records an enabled override so
	// it stays enabled across restarts; disabling removes it again.
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "charmtone", false, true))
	enabled, err = sessions.SkillsEnabled(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"charmtone"}, enabled)

	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "charmtone", true, true))
	enabled, err = sessions.SkillsEnabled(t.Context())
	require.NoError(t, err)
	require.Empty(t, enabled)
}

func TestSaveDoesNotClobberTitleOrChannel(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		// Release only this test's pooled connection; a global
		// db.ResetPool() here would close the databases of tests still
		// running in parallel.
		require.NoError(t, db.Release(dataDir))
	})

	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := NewService(db.New(conn), conn)

	created, err := sessions.Create(t.Context(), "channel")
	require.NoError(t, err)
	_, err = sessions.SetChannel(t.Context(), created.ID, "signal")
	require.NoError(t, err)
	_, err = sessions.Rename(t.Context(), created.ID, "renamed")
	require.NoError(t, err)

	// A fetch-modify-Save cycle whose snapshot predates the rename and the
	// binding must not undo them: UpdateSession writes neither.
	// RenameSession and SetSessionChannel own them.
	created.Title = "stale title"
	created.Cost = 1
	saved, err := sessions.Save(t.Context(), created)
	require.NoError(t, err)
	require.InDelta(t, 1, saved.Cost, 0)
	require.Equal(t, "renamed", saved.Title)

	fetched, err := sessions.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, "renamed", fetched.Title)
	require.Equal(t, "signal", fetched.Channel)
}
