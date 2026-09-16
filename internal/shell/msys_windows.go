//go:build windows

package shell

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// findMsysUsrBin probes the standard Git for Windows install locations for
// the usr\bin directory that holds the MSYS2 GNU toolchain. bash.exe on
// PATH is deliberately not consulted: C:\Windows\System32\bash.exe is the
// WSL launcher, not Git Bash.
func findMsysUsrBin() (string, error) {
	var candidates []string
	for _, root := range []string{
		os.Getenv("ProgramFiles"),
		os.Getenv("ProgramFiles(x86)"),
		filepath.Join(os.Getenv("LocalAppData"), "Programs"),
	} {
		if root != "" {
			candidates = append(candidates, filepath.Join(root, "Git", "usr", "bin"))
		}
	}
	for _, c := range candidates {
		// grep.exe stands in for the toolchain as a whole: a bare Git
		// install always ships it in usr\bin.
		if st, err := os.Stat(filepath.Join(c, "grep.exe")); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("no Git for Windows installation found (looked in %s)", strings.Join(candidates, ", "))
}

// listExes returns the sorted base names (without .exe) of every
// executable in dir.
func listExes(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if name, ok := strings.CutSuffix(e.Name(), ".exe"); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}
