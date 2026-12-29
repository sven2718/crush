package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/stretchr/testify/require"
)

func newPowerShellToolForTest(workingDir string) fantasy.AgentTool {
	permissions := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	return NewPowerShellTool(nil, permissions, workingDir, workingDir, 50, BackgroundJobs{}, nil, nil)
}

func runPowerShellTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params PowerShellParams) fantasy.ToolResponse {
	t.Helper()

	input, err := json.Marshal(params)
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  PowerShellToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	return resp
}

func TestCheckPowerShellBlocked(t *testing.T) {
	t.Parallel()

	banned := []string{"curl", "wget", "ssh"}
	blocked := []string{
		"curl https://example.com",
		"CURL https://example.com",
		"& curl.exe https://example.com",
		`C:\tools\curl.exe -s https://example.com`,
		"Get-Content f.txt; ssh host 'id'",
		"Get-Process | Where-Object cpu -gt 5; wget http://x",
		"\t curl  https://example.com",
	}
	for _, script := range blocked {
		require.Error(t, checkPowerShellBlocked(script, banned), "want blocked: %q", script)
	}

	allowed := []string{
		"Get-ChildItem",
		"git status | Select-Object -First 1",
		// "curl" inside a quoted argument is not a command name; the scan is
		// best-effort and the permission prompt is the real gate.
		`Write-Output "curl is banned"`,
		"Invoke-RestMethod https://example.com",
		"$x = 'ssh'; Write-Output $x",
	}
	for _, script := range allowed {
		require.NoError(t, checkPowerShellBlocked(script, banned), "want allowed: %q", script)
	}

	// An empty ban list blocks nothing.
	require.NoError(t, checkPowerShellBlocked("curl https://example.com", nil))
}

func TestPowerShellDescriptionMatchesPermissionMode(t *testing.T) {
	t.Parallel()

	banned := []string{"curl", "wget"}
	t.Run("normal", func(t *testing.T) {
		description := powerShellDescription(banned, false, true, true)
		require.Contains(t, description, "Banned commands (curl, wget) are rejected")
		require.Contains(t, description, "Every call requires user permission")
		require.NotContains(t, description, "Sysadmin mode is active")
	})

	t.Run("yolo", func(t *testing.T) {
		description := powerShellDescription(banned, true, true, true)
		require.Contains(t, description, "Banned commands (curl, wget) are rejected")
		require.NotContains(t, description, "Every call requires user permission")
		require.NotContains(t, description, "Sysadmin mode is active")
	})

	t.Run("sysadmin", func(t *testing.T) {
		description := powerShellDescription(banned, true, false, true)
		require.Contains(t, description, "Every command is auto-approved")
		require.Contains(t, description, "block list that catches dangerous commands at run time is switched off")
		require.NotContains(t, description, "Banned commands")
		require.NotContains(t, description, "Every call requires user permission")
	})
}

func TestPowerShellTool_AlwaysRequestsPermission(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
	}
	tool := NewPowerShellTool(nil, perms, workingDir, workingDir, 50, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// Even the most trivially read-only script prompts: unlike the bash
	// tool there is no safe-command fast path for PowerShell.
	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "trivial script",
		Command:     "Get-Location",
	})
	require.False(t, resp.IsError)
	require.Equal(t, 1, perms.requestCount)
}

func TestPowerShellTool_BlockedSkipsPermission(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
	}
	tool := NewPowerShellTool(nil, perms, workingDir, workingDir, 50, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "banned command",
		Command:     "curl https://example.com",
	})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "not allowed")
	require.Equal(t, 0, perms.requestCount, "banned commands are rejected before the permission prompt")
}

func TestPowerShellTool_PermissionDenied(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  false,
	}
	tool := NewPowerShellTool(nil, perms, workingDir, workingDir, 50, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "denied script",
		Command:     "Get-Location",
	})
	require.Contains(t, resp.Content, "User denied permission")
}

func TestPowerShellTool_RunsScript(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// The quoting gauntlet: mixed quotes, $variables, and newlines must all
	// arrive verbatim thanks to -EncodedCommand transport.
	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "quoting and output",
		Command:     "$x = 'hello' \nWrite-Output \"$x from 'powershell': $(40 + 2)\"",
	})
	require.False(t, resp.IsError)

	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Contains(t, meta.Output, "hello from 'powershell': 42")
	require.False(t, meta.Background)
}

func TestPowerShellTool_UnicodeOutput(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "unicode round-trip",
		Command:     "[Console]::WriteLine('héllo ✓ 你好')",
	})
	require.False(t, resp.IsError)

	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Contains(t, meta.Output, "héllo ✓ 你好")
}

// TestPowerShellTool_ObjectOutputSurvives guards against a Windows
// PowerShell 5.1 pathology: with redirected output, an explicit `exit`
// skips the end-of-script output-pipeline drain, discarding any buffered
// object (table/list) output. The executor wraps scripts in
// `& { ... } | Out-Host` so output is rendered before the exit runs.
func TestPowerShellTool_ObjectOutputSurvives(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// Table-formatted object output, a plain string, and list-formatted
	// object output must all reach the captured stream.
	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "object output",
		Command:     "Get-Location; Write-Output 'middle'; Get-Process -Id $PID | Select-Object Id, ProcessName",
	})
	require.False(t, resp.IsError)

	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Contains(t, meta.Output, workingDir, "Get-Location table output must survive")
	require.Contains(t, meta.Output, "middle")
	require.Contains(t, meta.Output, "ProcessName", "list-formatted object output must survive")
}

func TestPowerShellTool_ExitCodes(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// A native command's exit code propagates through $LASTEXITCODE.
	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "native exit code",
		Command:     "cmd /c exit 7",
	})
	require.Contains(t, resp.Content, "Exit code 7")

	// An explicit script exit wins over everything else.
	resp = runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "explicit exit",
		Command:     "exit 3",
	})
	require.Contains(t, resp.Content, "Exit code 3")

	// A successful script reports no exit-code decoration at all.
	resp = runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "success",
		Command:     "Write-Output 'fine'",
	})
	require.False(t, resp.IsError)
	require.NotContains(t, resp.Content, "Exit code")

	// A terminating error exits non-zero and the error text is visible.
	resp = runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "throwing script",
		Command:     "throw 'boom'",
	})
	require.Contains(t, resp.Content, "boom")
	require.Contains(t, resp.Content, "Exit code 1")
}

func TestPowerShellTool_TimeoutAliasBackgroundsWithoutKilling(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description: "timeout alias",
		Command:     "Start-Sleep -Seconds 2; Write-Output 'done'",
		Timeout:     1,
	})
	require.False(t, resp.IsError)

	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)
	require.Contains(t, resp.Content, "job_kill to terminate")

	bgManager := shell.GetBackgroundShellManager()
	bgShell, ok := bgManager.Get(meta.ShellID)
	require.True(t, ok)
	bgShell.Wait()
	stdout, _, done, err := bgShell.GetOutput()
	require.True(t, done)
	require.NoError(t, err)
	require.Contains(t, stdout, "done")
	require.NoError(t, bgManager.Remove(meta.ShellID))
}

func TestPowerShellTool_BackgroundTimeoutTerminates(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description:         "background timeout",
		Command:             "Start-Sleep -Seconds 10; Write-Output 'unexpected'",
		RunInBackground:     true,
		AutoBackgroundAfter: 60,
		Timeout:             2,
	})
	require.False(t, resp.IsError)
	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)

	bgManager := shell.GetBackgroundShellManager()
	bgShell, ok := bgManager.Get(meta.ShellID)
	require.True(t, ok)
	bgShell.Wait()
	stdout, stderr, done, err := bgShell.GetOutput()
	require.True(t, done)
	require.Error(t, err)
	require.True(t, shell.IsInterrupt(err))
	require.NotContains(t, stdout, "unexpected")
	require.Contains(t, formatOutput(t.Context(), stdout, stderr, err, workingDir), "timed out before completion")
	jobOutput := ReadJobResult(t.Context(), bgShell, workingDir)
	require.Contains(t, jobOutput.Text, "Command timed out before completion")
	require.NoError(t, bgManager.Remove(meta.ShellID))
}

func TestPowerShellTool_ReportsScopedBackgroundJob(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	reports := make(jobReports, 1)
	jobs := NewBackgroundJobs(new(int), nil, nil).WithReports(reports.report)
	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	tool := NewPowerShellTool(nil, perms, workingDir, workingDir, 50, jobs, nil, nil)

	resp := runPowerShellTool(t, tool, sessionCtx(t, "s"), PowerShellParams{
		Description:     "reporting script",
		Command:         "Start-Sleep -Seconds 2; Write-Output 'done'",
		RunInBackground: true,
	})
	require.False(t, resp.IsError)
	require.Contains(t, resp.Content, "<job-report>")
	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.NotEmpty(t, meta.ShellID)
	_, ok := shell.GetBackgroundShellManager().Lookup(mustScope(t, jobs, "s"), meta.ShellID)
	require.True(t, ok, "PowerShell jobs use the same scope as bash jobs")
	require.Equal(t, "s:"+meta.ShellID, reports.next(10*time.Second))
	require.NoError(t, shell.GetBackgroundShellManager().Remove(meta.ShellID))
}

func TestPowerShellTool_BackgroundJob(t *testing.T) {
	if shell.PowerShellExe() == "" {
		t.Skip("no PowerShell interpreter available")
	}
	workingDir := t.TempDir()
	tool := newPowerShellToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// A script that outlives the fast-failure window comes back as a
	// background job whose output job_output can read, exactly like a
	// bash background job.
	resp := runPowerShellTool(t, tool, ctx, PowerShellParams{
		Description:     "background script",
		Command:         "Start-Sleep -Seconds 2; Write-Output 'woke up'",
		RunInBackground: true,
	})
	require.False(t, resp.IsError)

	var meta PowerShellResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)

	bgManager := shell.GetBackgroundShellManager()
	bgShell, ok := bgManager.Get(meta.ShellID)
	require.True(t, ok)
	bgShell.Wait()

	stdout, _, done, err := bgShell.GetOutput()
	require.True(t, done)
	require.NoError(t, err)
	require.Contains(t, stdout, "woke up")
}
