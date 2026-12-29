// EOL resolution for the write, edit, and find_replace tools.
//
// When crush creates or rewrites a file, callers ask ResolveEOLForWrite for
// the line-ending style to use, then pass the result through ApplyEOL before
// hitting disk. The resolution order is:
//
//  1. `git check-attr eol -- <path>`: if the repo's `.gitattributes` declares
//     `eol=lf` or `eol=crlf` for this path, that wins. This makes a project's
//     gitattributes the single source of truth for line-ending policy and
//     means crush picks up policy changes without restart or config edits.
//  2. If the file already exists on disk, preserve whatever style it
//     currently uses. This matches the long-standing "round-trip CRLF" guard
//     that edit already does, and avoids surprise mass-converts when
//     editing legacy files in repos that haven't declared a policy.
//  3. Otherwise (new file, no policy), default to LF. CRLF on Linux is more
//     annoying than LF on Windows in 2026, and modern toolchains all cope.
//
// `git check-attr` is invoked with the file's parent directory as cwd, so it
// finds the enclosing repo even when crush's working directory is somewhere
// else. We never error out on git failures; the resolver just falls through
// to the next step. Keep that contract in mind when extending: callers
// always get a definite EOLLF or EOLCRLF back, never EOLUnknown.

package fsext

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// EOLStyle is the resolved line-ending convention for a file. EOLUnknown is
// reserved for "leave content alone" callers and is never returned by
// ResolveEOLForWrite.
type EOLStyle string

const (
	EOLUnknown EOLStyle = ""
	EOLLF      EOLStyle = "lf"
	EOLCRLF    EOLStyle = "crlf"
)

// ResolveEOLForWrite picks the line-ending style to use when writing
// filePath. Pass currentBytes=nil for a brand-new file; pass the existing
// bytes (from a prior os.ReadFile) when overwriting, so step 2 of the
// resolution order can preserve the file's current style.
//
// The returned style is always EOLLF or EOLCRLF. filePath should be an
// absolute path or a path resolvable from the current process cwd; the
// function uses filepath.Dir(filePath) as the cwd for `git check-attr`.
func ResolveEOLForWrite(filePath string, currentBytes []byte) EOLStyle {
	if s := LookupGitAttrEOL(filePath); s != EOLUnknown {
		return s
	}
	if len(currentBytes) > 0 {
		if s := detectEOL(currentBytes); s != EOLUnknown {
			return s
		}
	}
	return EOLLF
}

// ApplyEOL converts content to the requested EOL style. The conversion is
// idempotent: any \r\n in the input is first folded to \n, then the target
// ending is applied, so we never produce \r\r\n on already-CRLF input.
//
// EOLUnknown is treated as a pass-through, mostly so callers that bypass
// resolution (e.g. for paranoid round-tripping) don't have to special-case.
func ApplyEOL(content string, style EOLStyle) string {
	switch style {
	case EOLLF:
		return strings.ReplaceAll(content, "\r\n", "\n")
	case EOLCRLF:
		// Normalize first; otherwise existing \r\n becomes \r\r\n.
		unix := strings.ReplaceAll(content, "\r\n", "\n")
		return strings.ReplaceAll(unix, "\n", "\r\n")
	}
	return content
}

// detectEOL returns the style of the first newline encountered in b. We only
// look at the first line because mixed-EOL files don't have a "correct"
// answer and the caller's preserve-style behavior is best-effort anyway. A
// file with no newlines at all yields EOLUnknown so the resolver can fall
// through to the platform default instead of guessing.
func detectEOL(b []byte) EOLStyle {
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			if i > 0 && b[i-1] == '\r' {
				return EOLCRLF
			}
			return EOLLF
		}
	}
	return EOLUnknown
}

// LookupGitAttrEOL shells out to `git check-attr -z eol -- <basename>` from
// filePath's parent directory. The -z flag asks git for NUL-separated output
// (`<path>\0eol\0<value>\0`), which avoids the quoting trouble that the
// human-readable format introduces for unusual filenames.
//
// We bound the call at 1s. The happy path on a warm git is well under 50ms,
// but on a Windows box hitting a cold antivirus scan we'd rather give up and
// fall back than block the agent. Any failure (git not on PATH, not in a
// worktree, timeout, parse error) returns EOLUnknown.
func LookupGitAttrEOL(filePath string) EOLStyle {
	if _, err := exec.LookPath("git"); err != nil {
		return EOLUnknown
	}
	dir := filepath.Dir(filePath)
	if dir == "" {
		dir = "."
	}
	base := filepath.Base(filePath)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "check-attr", "-z", "eol", "--", base)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return EOLUnknown
	}
	// Output: "<path>\x00eol\x00<value>\x00"; SplitN keeps things tight.
	parts := strings.SplitN(string(out), "\x00", 4)
	if len(parts) < 3 {
		return EOLUnknown
	}
	switch parts[2] {
	case "lf":
		return EOLLF
	case "crlf":
		return EOLCRLF
	}
	return EOLUnknown
}
