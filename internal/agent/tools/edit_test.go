package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/stretchr/testify/require"
)

type mockEditFileTracker struct {
	lastRead time.Time
	reads    []string
}

func (m *mockEditFileTracker) RecordRead(ctx context.Context, sessionID, path string) {
	m.reads = append(m.reads, path)
}

func (m *mockEditFileTracker) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return m.lastRead
}

func (m *mockEditFileTracker) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return m.reads, nil
}

func TestReplaceContentPreservesCRLFAndMetadata(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "test.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("alpha\r\nbeta\r\n"), 0o644))

	tracker := &mockEditFileTracker{lastRead: time.Now().Add(time.Second)}
	edit := editContext{
		ctx:         context.WithValue(t.Context(), SessionIDContextKey, "session"),
		permissions: &mockPermissionService{},
		files:       &mockHistoryService{},
		filetracker: tracker,
		workingDir:  dir,
		root:        fsext.NewRoot(dir),
	}

	resp, err := editFile(edit, filePath, []MultiEditOperation{{OldString: "beta", NewString: "BETA"}}, fantasy.ToolCall{ID: "call"})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, "Content replaced in file: "+filePath, resp.Content)

	content, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, "alpha\r\nBETA\r\n", string(content))
	require.Equal(t, []string{filePath}, tracker.reads)

	var meta EditResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Equal(t, "--- a/test.txt\n+++ b/test.txt\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+BETA\n", meta.Diff, "metadata is LF normalized on both sides so diffs of it stay minimal")
	require.Equal(t, 1, meta.Additions)
	require.Equal(t, 1, meta.Removals)
}

func TestDeleteContentRejectsMultipleMatchesWithoutReplaceAll(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "test.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("alpha\nbeta\nalpha\n"), 0o644))

	edit := editContext{
		ctx:         context.WithValue(t.Context(), SessionIDContextKey, "session"),
		permissions: &mockPermissionService{},
		files:       &mockHistoryService{},
		filetracker: &mockEditFileTracker{lastRead: time.Now().Add(time.Second)},
		workingDir:  dir,
		root:        fsext.NewRoot(dir),
	}

	resp, err := editFile(edit, filePath, []MultiEditOperation{{OldString: "alpha\n"}}, fantasy.ToolCall{ID: "call"})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "old_string appears multiple times")

	content, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, "alpha\nbeta\nalpha\n", string(content))
}

type mockEditPermissionService struct {
	*pubsub.Broker[permission.PermissionRequest]
}

func (m *mockEditPermissionService) Request(ctx context.Context, req permission.CreatePermissionRequest) (bool, error) {
	return true, nil
}

func (m *mockEditPermissionService) Grant(req permission.PermissionRequest) bool { return true }

func (m *mockEditPermissionService) Deny(req permission.PermissionRequest) bool { return true }

func (m *mockEditPermissionService) GrantPersistent(req permission.PermissionRequest) bool {
	return true
}

func (m *mockEditPermissionService) AutoApproveSession(sessionID string) {}

func (m *mockEditPermissionService) SetSkipRequests(skip bool) {}

func (m *mockEditPermissionService) SkipRequests() bool {
	return false
}

func (m *mockEditPermissionService) SetPermissionMode(permission.PermissionMode) {}

func (m *mockEditPermissionService) PermissionMode() permission.PermissionMode {
	return permission.PermissionModeNormal
}

func (m *mockEditPermissionService) SubscribeModeChanges(context.Context) <-chan pubsub.Event[permission.ModeChangedEvent] {
	return make(<-chan pubsub.Event[permission.ModeChangedEvent])
}

func (m *mockEditPermissionService) ActiveRequests() []permission.PermissionRequest {
	return nil
}

func (m *mockEditPermissionService) SetSessionScope(permission.SessionScope) {}

func (m *mockEditPermissionService) InheritAutoApproval(parentSessionID, childSessionID string) {}

func (m *mockEditPermissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[permission.PermissionNotification] {
	return make(<-chan pubsub.Event[permission.PermissionNotification])
}

type mockEditHistoryService struct {
	*pubsub.Broker[history.File]
}

func (m *mockEditHistoryService) Create(ctx context.Context, sessionID, path, content string) (history.File, error) {
	return history.File{Path: path, Content: content}, nil
}

func (m *mockEditHistoryService) CreateVersion(ctx context.Context, sessionID, path, content string) (history.File, error) {
	return history.File{}, nil
}

func (m *mockEditHistoryService) GetByPathAndSession(ctx context.Context, path, sessionID string) (history.File, error) {
	return history.File{Path: path, Content: ""}, nil
}

func (m *mockEditHistoryService) Get(ctx context.Context, id string) (history.File, error) {
	return history.File{}, nil
}

func (m *mockEditHistoryService) ListBySession(ctx context.Context, sessionID string) ([]history.File, error) {
	return nil, nil
}

func (m *mockEditHistoryService) ListLatestSessionFiles(ctx context.Context, sessionID string) ([]history.File, error) {
	return nil, nil
}

func (m *mockEditHistoryService) Delete(ctx context.Context, id string) error {
	return nil
}

func (m *mockEditHistoryService) DeleteSessionFiles(ctx context.Context, sessionID string) error {
	return nil
}

func TestEditWithoutPriorViewAppliesWithNote(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	tool, _ := newEditToolForTest(t, workingDir)
	filePath := filepath.Join(workingDir, "test.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("hello\n"), 0o644))

	resp := runEditTool(t, tool, ctx, EditParams{
		FilePath:  filePath,
		OldString: "hello",
		NewString: "world",
	})

	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "had not been viewed")
	updated, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, "world\n", string(updated))
}

func TestEditAfterExternalChangeAppliesWithNote(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	tool, tracker := newEditToolForTest(t, workingDir)
	filePath := filepath.Join(workingDir, "test.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("hello\n"), 0o644))

	// Simulate a view followed by an external modification: the tracker
	// believes the file was seen, but the on-disk mod time is newer.
	tracker.RecordRead(ctx, "test-session", filePath)
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filePath, future, future))

	resp := runEditTool(t, tool, ctx, EditParams{
		FilePath:  filePath,
		OldString: "hello",
		NewString: "world",
	})

	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "changed on disk after")
	updated, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, "world\n", string(updated))
}

func TestEditRejectsEmptyContentBeforeFileAccess(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	tool, _ := newEditToolForTest(t, workingDir)

	// Deliberately omit the session ID. Empty input used to reach file
	// creation and fail on that missing internal dependency instead of
	// returning an actionable argument error.
	resp := runEditTool(t, tool, t.Context(), EditParams{
		FilePath: filepath.Join(workingDir, "new.txt"),
	})

	require.True(t, resp.IsError)
	require.Equal(t, "old_string and new_string cannot both be empty; provide new_string to create a file or old_string to edit one", resp.Content)
	_, err := os.Stat(filepath.Join(workingDir, "new.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func newEditToolForTest(t *testing.T, workingDir string) (fantasy.AgentTool, filetracker.Service) {
	t.Helper()

	dbConn, err := db.Connect(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, dbConn.Close())
	})

	queries := db.New(dbConn)
	_, err = queries.CreateSession(context.Background(), db.CreateSessionParams{
		ID:    "test-session",
		Title: "Test Session",
	})
	require.NoError(t, err)

	permissions := &mockEditPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	historySvc := &mockEditHistoryService{Broker: pubsub.NewBroker[history.File]()}
	tracker := filetracker.NewService(queries, workingDir)
	return NewEditTool(nil, permissions, historySvc, tracker, workingDir), tracker
}

func runEditTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params EditParams) fantasy.ToolResponse {
	t.Helper()

	input, err := json.Marshal(params)
	require.NoError(t, err)

	call := fantasy.ToolCall{
		ID:    "test-call",
		Name:  EditToolName,
		Input: string(input),
	}

	resp, err := tool.Run(ctx, call)
	require.NoError(t, err)
	return resp
}
