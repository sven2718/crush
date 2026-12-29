package shell

import (
	"slices"
	"strings"
	"sync"
)

// This file implements the Windows POSIX-utilities bridge. The in-process
// mvdan.cc/sh interpreter executes unknown commands by resolving them
// through the runner's PATH and spawning real child processes — on Unix
// that finds the OS's own GNU coreutils, but a stock Windows PATH has no
// grep/sed/awk/find, so agents hit "command not found" (or worse, the
// partial Go coreutils shims). Almost every Windows dev machine has Git
// for Windows installed, and its usr\bin directory contains real MSYS2
// builds of the full GNU toolchain. When such an install is found we
// splice that directory into the interpreter's PATH, giving mvdan the
// same pass-through behavior it already has on Unix.
//
// The tradeoff versus running a real bash.exe: MSYS binaries receive
// their argv raw (no POSIX path translation happens without an MSYS
// parent), so the agent must use Windows-style paths (C:/foo) with them.
// The bash tool description surfaces the exact list of affected utilities
// via MsysPosixUtils.

// msysUsrBin returns the Git for Windows usr\bin directory when an
// installation can be found. Empty string otherwise (and always off
// Windows).
var msysUsrBin = sync.OnceValues(findMsysUsrBin)

// MsysPosixUtils returns the sorted names of the executables Git for
// Windows provides in usr\bin (grep, sed, awk, find, ...), or nil when no
// installation is available. The bash tool description lists these so the
// agent knows which commands are MSYS binaries with the path quirks
// described above.
func MsysPosixUtils() []string {
	dir, _ := msysUsrBin()
	if dir == "" {
		return nil
	}
	return listExes(dir)
}

// msysUtilsAvailable reports whether a Git for Windows install was found.
func msysUtilsAvailable() bool {
	dir, _ := msysUsrBin()
	return dir != ""
}

// withMsysPosixUtils returns env with the Git for Windows usr\bin
// directory prepended to PATH, so GNU utilities win over both the Go
// coreutils shims (disabled separately when this bridge is active) and
// the same-named Windows builtins in System32 (find.exe, sort.exe). Off
// Windows, or when no installation is found, env is returned unchanged.
func withMsysPosixUtils(env []string) []string {
	dir, _ := msysUsrBin()
	if dir == "" {
		return env
	}
	for i, e := range env {
		if key, value, ok := strings.Cut(e, "="); ok && strings.EqualFold(key, "PATH") {
			env = slices.Clone(env)
			env[i] = key + "=" + dir + ";" + value
			return env
		}
	}
	return append(slices.Clone(env), "PATH="+dir)
}
