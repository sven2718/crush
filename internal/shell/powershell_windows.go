//go:build windows

package shell

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
)

// powerShellExe resolves the PowerShell interpreter once per process.
// PowerShell 7+ (pwsh) is preferred: it is UTF-8 by default and supports
// the && / || pipeline chain operators that models reach for from bash
// muscle memory. The fallback is the always-present Windows PowerShell 5.1
// (powershell.exe). A user who installs pwsh mid-session picks it up on the
// next Crush start, which is soon enough.
var powerShellExe = sync.OnceValue(func() string {
	for _, name := range []string{"pwsh", "powershell"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
})

// PowerShellExe returns the resolved PowerShell interpreter path, or "" when
// no interpreter is available (pwsh and powershell both missing). Callers
// gate tool registration on a non-empty result, so a missing interpreter
// means the model never sees the tool rather than seeing a tool that fails.
func PowerShellExe() string {
	return powerShellExe()
}

// PowerShellExeIsLegacy reports whether the resolved interpreter is Windows
// PowerShell 5.1 (powershell.exe) as opposed to PowerShell 7+ (pwsh). The
// tool description uses this to warn about 5.1-only limitations.
func PowerShellExeIsLegacy() bool {
	return strings.EqualFold(filepath.Base(PowerShellExe()), "powershell.exe")
}

// powerShellPreamble normalizes a fresh process before the caller's script
// runs. [Console]::OutputEncoding governs what PowerShell writes to
// redirected stdout/stderr (Windows PowerShell 5.1 otherwise emits the OEM
// codepage and mangles non-ASCII); $OutputEncoding governs what the script
// pipes *into* native commands (5.1 defaults that to ASCII, which is worse).
// Progress output is silenced: it is interactive spinner noise, and 5.1
// serializes progress records as CLIXML onto redirected streams.
const powerShellPreamble = `[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$OutputEncoding = [System.Text.Encoding]::UTF8
$ProgressPreference = 'SilentlyContinue'
`

// powerShellWrapper wraps the caller's script for execution.
//
// The `& { ... } | Out-Host` wrap is load-bearing on Windows PowerShell 5.1:
// with redirected output, 5.1 defers rendering object output until the
// script's output pipeline completes, and an explicit `exit` terminates the
// process WITHOUT draining it - a bare `<script>; exit $LASTEXITCODE`
// reliably loses all output from any script whose pipeline carried objects
// (Get-Location, Get-Process, ...). Piping through Out-Host renders each
// object synchronously as it flows, so everything has been written by the
// time `exit` runs. Streaming is preserved: Out-Host emits as objects
// arrive, it does not buffer to end-of-script.
//
// The `exit $LASTEXITCODE` trailer then propagates the last native
// command's exit code (0 when the script ran no native commands and it is
// $null), which 5.1 otherwise collapses to a plain success/failure. A
// script that throws a terminating error exits 1 before reaching the
// trailer; a cmdlet that fails with a *non-terminating* error leaves the
// exit code alone - the error text still lands on stderr, and the tool
// description tells the model to look there.
//
// ExitCode understands the returned error because *exec.ExitError carries
// the real code on Windows (shared with the git-bash path).
func powerShellWrapper(script string) string {
	return powerShellPreamble + "& {\n" + script + "\n} | Out-Host\nexit $LASTEXITCODE\n"
}

// RunPowerShell executes script in a fresh PowerShell process, streaming
// stdout and stderr. It is the powershell tool's counterpart to the git-bash
// backend's runGitBash: same process-per-call model, same non-interactive
// guarantees.
//
// The script travels via -EncodedCommand (base64-encoded UTF-16LE), which
// sidesteps every quoting layer between Go's argv construction and
// PowerShell's own -Command re-parsing: quotes, dollar signs, here-strings,
// and newlines all arrive verbatim. The script itself is wrapped per
// powerShellWrapper's comment.
func RunPowerShell(ctx context.Context, cwd string, stdout, stderr io.Writer, script string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("powershell execution panic: %v", r)
		}
	}()

	exe := PowerShellExe()
	if exe == "" {
		return errors.New("no PowerShell interpreter found (looked for pwsh, powershell)")
	}

	encoded, err := encodePowerShellCommand(powerShellWrapper(script))
	if err != nil {
		return err
	}

	// -NoProfile keeps execution deterministic (no user profile banners or
	// alias surprises); -NonInteractive turns input prompts into fast
	// failures instead of hangs; -ExecutionPolicy Bypass lets the script
	// invoke .ps1 files on boxes whose policy is still Restricted.
	cmd := exec.CommandContext(ctx, exe, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encoded)
	cmd.Dir = cwd
	// Same environment contract as the POSIX shell path: strip herdr
	// pane-ownership vars, force non-interactive pager/editor settings,
	// and mark the process as Crush-spawned.
	cmd.Env = withNonInteractiveEnv(append(withoutHerdrEnv(os.Environ()), CrushEnvMarkers()...))
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	// Surface context cancellation/deadline as-is so IsInterrupt keeps
	// working; the wrapped "signal: killed" from the Kill would hide it.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return runErr
}

// encodePowerShellCommand renders script as the base64-encoded UTF-16LE blob
// that -EncodedCommand expects.
func encodePowerShellCommand(script string) (string, error) {
	units := utf16.Encode([]rune(script))
	if len(units) > MaxPowerShellScriptChars {
		return "", fmt.Errorf("script is %d characters, over the %d character limit for -EncodedCommand: write it to a .ps1 file and invoke that instead", len(units), MaxPowerShellScriptChars)
	}
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[2*i:], u)
	}
	return base64.StdEncoding.EncodeToString(buf), nil
}
