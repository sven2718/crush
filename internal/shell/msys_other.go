//go:build !windows

package shell

// Off Windows the system PATH already provides real POSIX utilities, so
// the bridge is inert.
func findMsysUsrBin() (string, error) { return "", nil }

func listExes(string) []string { return nil }
