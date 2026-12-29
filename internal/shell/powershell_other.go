//go:build !windows

package shell

import (
	"context"
	"errors"
	"io"
)

// PowerShellExe always returns "" off Windows: the powershell tool is only
// registered where a Windows PowerShell interpreter can exist, so callers
// never see the tool on other platforms. (pwsh does run cross-platform, but
// the tool's reason to exist is Windows-native work; that can be revisited
// if a real use for it appears.)
func PowerShellExe() string {
	return ""
}

// PowerShellExeIsLegacy is always false off Windows: no interpreter, no
// legacy interpreter.
func PowerShellExeIsLegacy() bool {
	return false
}

// RunPowerShell is unreachable off Windows: PowerShellExe returning ""
// keeps the powershell tool from being registered at all.
func RunPowerShell(ctx context.Context, cwd string, stdout, stderr io.Writer, script string) error {
	return errors.New("powershell is only supported on Windows")
}
