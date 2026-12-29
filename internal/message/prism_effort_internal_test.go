package message_test

import (
	"testing"

	"github.com/charmbracelet/crush/internal/db"
	. "github.com/charmbracelet/crush/internal/message"

	"github.com/stretchr/testify/require"
)

// TestPrismModelEffortPersists covers the prism_model_effort_* columns: the
// routed model and its reasoning effort survive a database write and read,
// and messages without a reported effort read back empty.
func TestPrismModelEffortPersists(t *testing.T) {
	t.Parallel()

	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	q := db.New(conn)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO sessions (id, parent_session_id, title, updated_at, created_at) VALUES (?, NULL, ?, strftime('%s', 'now'), strftime('%s', 'now'))", "test", "test")
	require.NoError(t, err)
	svc, sessionID := NewService(q), "test"

	msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role:     Assistant,
		Model:    "prism",
		Provider: "hyper",
	})
	require.NoError(t, err)

	msg.PrismModelID = "prism-42"
	msg.PrismModelName = "GLM 5.3"
	msg.PrismModelEffortID = "high"
	msg.PrismModelEffortName = "High"
	require.NoError(t, svc.Update(t.Context(), msg))
	require.NoError(t, svc.Flush(t.Context(), msg.ID))

	got, err := svc.Get(t.Context(), msg.ID)
	require.NoError(t, err)
	require.Equal(t, "prism-42", got.PrismModelID)
	require.Equal(t, "GLM 5.3", got.PrismModelName)
	require.Equal(t, "high", got.PrismModelEffortID)
	require.Equal(t, "High", got.PrismModelEffortName)

	// Turns routed without a reported effort keep the routed model but
	// read both effort fields back empty.
	withoutEffort, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
		Role:     Assistant,
		Model:    "prism",
		Provider: "hyper",
	})
	require.NoError(t, err)
	withoutEffort.PrismModelID = "prism-42"
	withoutEffort.PrismModelName = "GLM 5.3"
	require.NoError(t, svc.Update(t.Context(), withoutEffort))
	require.NoError(t, svc.Flush(t.Context(), withoutEffort.ID))

	got, err = svc.Get(t.Context(), withoutEffort.ID)
	require.NoError(t, err)
	require.Equal(t, "prism-42", got.PrismModelID)
	require.Equal(t, "GLM 5.3", got.PrismModelName)
	require.Empty(t, got.PrismModelEffortID)
	require.Empty(t, got.PrismModelEffortName)
}
