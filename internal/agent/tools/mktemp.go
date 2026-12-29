package tools

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"text/template"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/filetracker"
)

// MktempToolName is the registered tool name.
const MktempToolName = "mktemp"

//go:embed mktemp.md
var mktempDescriptionTmpl []byte

var mktempDescriptionTpl = template.Must(
	template.New("mktempDescription").
		Parse(string(mktempDescriptionTmpl)),
)

// mktempDescription renders the tool description.
func mktempDescription() string {
	var out bytes.Buffer
	if err := mktempDescriptionTpl.Execute(&out, nil); err != nil {
		panic("failed to execute mktemp description template: " + err.Error())
	}
	return out.String()
}

// scratchSubdirPrefix is the per-process subdirectory of os.TempDir()
// where mktemp parks its scratch space.  Sweeping logic on startup
// looks for siblings under <os.TempDir()>/<scratchRootName>/ that
// look like our session-* directories but are older than the sweep
// horizon, on the theory that the owning process is gone.
const (
	scratchRootName     = "crush"
	scratchSessionPfx   = "session-"
	scratchSweepHorizon = 24 * time.Hour
)

// MktempParams is the tool's input schema.
type MktempParams struct {
	// Kind is "file" (default) or "dir".  "file" creates an empty
	// regular file; "dir" creates an empty directory.
	Kind string `json:"kind,omitempty" description:"\"file\" (default) creates an empty regular file; \"dir\" creates an empty directory."`
	// Prefix is an optional prefix added before the unique random
	// component of the temp name.  Defaults to "scratch-".
	Prefix string `json:"prefix,omitempty" description:"Optional prefix added before the unique random component. Default \"scratch-\"."`
	// Suffix is an optional suffix (typically a file extension)
	// added after the unique random component.
	Suffix string `json:"suffix,omitempty" description:"Optional suffix appended after the unique random component, typically a file extension like \".txt\" or \".patch\"."`
}

// NewMktempTool returns the registered mktemp tool.
//
// The tool operates entirely inside os.TempDir() and therefore needs
// no permission gate.  The filetracker dependency is purely an
// integration nicety: a freshly-created scratch file has a "now"
// mtime and no read record, which would otherwise make every
// follow-up `write` / `edit` against the same path carry a staleness
// note.  Stamping a read record right after creation keeps those
// results clean.
func NewMktempTool(tracker filetracker.Service) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		MktempToolName,
		mktempDescription(),
		func(ctx context.Context, params MktempParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			path, err := runMktemp(params)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			// On Windows, hand the model a forward-slash path so it can be
			// used in bash commands as-is. The filetracker and the OS both
			// accept either separator, so this is purely a convenience for
			// the shell.
			if runtime.GOOS == "windows" {
				path = filepath.ToSlash(path)
			}

			// Register the freshly-created file with the
			// filetracker so write / edit / multiedit treat it
			// as just-read and don't attach a staleness note.  Only
			// useful when the call lives inside a session; the
			// dir branch creates an empty directory and writes
			// land on not-yet-existing files inside it, which
			// never trigger a note anyway.
			if tracker != nil && (params.Kind == "" || params.Kind == "file") {
				if sessionID := GetSessionFromContext(ctx); sessionID != "" {
					tracker.RecordRead(ctx, sessionID, path)
				}
			}

			return fantasy.NewTextResponse(path), nil
		},
	)
}

func runMktemp(p MktempParams) (string, error) {
	kind := p.Kind
	if kind == "" {
		kind = "file"
	}
	if kind != "file" && kind != "dir" {
		return "", fmt.Errorf("invalid kind %q (expected \"file\" or \"dir\")", p.Kind)
	}

	prefix := p.Prefix
	if prefix == "" {
		prefix = "scratch-"
	}
	if err := validateAffix("prefix", prefix); err != nil {
		return "", err
	}
	if err := validateAffix("suffix", p.Suffix); err != nil {
		return "", err
	}

	root, err := scratchRoot()
	if err != nil {
		return "", fmt.Errorf("preparing scratch root: %w", err)
	}

	// os.CreateTemp / os.MkdirTemp use "*" in the pattern as the
	// substitution point for the random component; everything before
	// "*" becomes the prefix and everything after becomes the suffix.
	pattern := prefix + "*" + p.Suffix

	switch kind {
	case "file":
		f, err := os.CreateTemp(root, pattern)
		if err != nil {
			return "", fmt.Errorf("creating temp file: %w", err)
		}
		// Close immediately: on Windows an open handle would prevent
		// the agent from re-opening the path via write/bash, and we
		// only promise to return the path (not a live fd).
		if err := f.Close(); err != nil {
			return "", fmt.Errorf("closing temp file: %w", err)
		}
		return f.Name(), nil
	case "dir":
		path, err := os.MkdirTemp(root, pattern)
		if err != nil {
			return "", fmt.Errorf("creating temp directory: %w", err)
		}
		return path, nil
	}

	// Unreachable: kind is validated above.
	return "", errors.New("unreachable")
}

// validateAffix rejects affixes that would let the agent escape the
// scratch root (e.g. prefix="../foo") or produce surprising names.
// os.CreateTemp would actually accept slashes here and create files
// in sibling directories, which is exactly the bug this tool exists
// to prevent.
func validateAffix(label, s string) error {
	if strings.ContainsAny(s, `/\`) {
		return fmt.Errorf("%s %q must not contain path separators", label, s)
	}
	if s == "." || s == ".." {
		return fmt.Errorf("%s must not be a relative path component", label)
	}
	return nil
}

// ScratchRoot exposes the process-wide scratch directory to non-tool
// callers (e.g. the agentic_fetch sub-agent's working files).  Keeping
// everything under the same os.TempDir()/crush/session-* root means one
// sweep policy and zero chance of scratch files showing up as untracked
// garbage in a user's repository.
func ScratchRoot() (string, error) {
	return scratchRoot()
}

// Per-process scratch root, created lazily and reused across calls.
// Lives inside os.TempDir() under a "crush/session-<pid>-<random>"
// path so concurrent crush instances don't collide and an outside
// observer can still tell which process owns which scratch tree.
var (
	scratchRootPath string
	scratchRootErr  error
	scratchRootOnce sync.Once
)

func scratchRoot() (string, error) {
	scratchRootOnce.Do(func() {
		base := filepath.Join(os.TempDir(), scratchRootName)
		// MkdirAll is idempotent and tolerates the directory
		// pre-existing from prior sessions; 0o700 keeps the parent
		// readable only by the current user on multi-user hosts.
		if err := os.MkdirAll(base, 0o700); err != nil {
			scratchRootErr = err
			return
		}

		// Best-effort sweep of stale sibling scratch dirs.  Errors
		// here are intentionally swallowed: a sweep failure must
		// not prevent the current call from succeeding, and the
		// next call's sweep will pick up wherever this one stopped.
		sweepStaleScratchDirs(base, scratchSweepHorizon)

		// MkdirTemp uses "*" as the random-substitution marker, so
		// the resulting name looks like
		// session-<pid>-<8 random chars>.  The pid prefix is a
		// debugging convenience, not a load-bearing identifier.
		pattern := fmt.Sprintf("%s%d-*", scratchSessionPfx, os.Getpid())
		dir, err := os.MkdirTemp(base, pattern)
		if err != nil {
			scratchRootErr = err
			return
		}
		scratchRootPath = dir
	})
	return scratchRootPath, scratchRootErr
}

// CleanupScratchDir removes the current process's scratch tree.
// Safe to call multiple times; safe to call before scratchRoot()
// has ever been invoked (no-op).  Intended for App.Shutdown.
func CleanupScratchDir() error {
	if scratchRootPath == "" {
		return nil
	}
	err := os.RemoveAll(scratchRootPath)
	scratchRootPath = ""
	return err
}

// sweepStaleScratchDirs removes session-<pid>-* directories under
// base whose mtime is older than horizon.  Using mtime instead of
// PID-liveness checks keeps the logic cross-platform: Windows
// process enumeration via Go stdlib is awkward and `os.FindProcess`
// always succeeds.  Anything older than 24 h is overwhelmingly
// likely to belong to a dead crush process, and the worst case of
// nuking a live sibling's scratch tree is that the sibling's
// next mktemp call fails with "no such directory" - the sibling
// just creates a new root.
func sweepStaleScratchDirs(base string, horizon time.Duration) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-horizon)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !strings.HasPrefix(entry.Name(), scratchSessionPfx) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(base, entry.Name()))
	}
}
