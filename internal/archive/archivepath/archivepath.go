// Package archivepath holds the pure path-mapping helpers that decide
// where session snapshots live inside the archive working tree:
// <archive-root>/<host>/<sanitized-cwd>/<session-uuid>.json.
//
// It exists as a leaf package (no crush-internal imports) so that both
// the archiver (internal/archive) and read-side consumers (the
// archive_search / archive_view agent tools) share one canonical
// mapping without an import cycle:
// tools -> archive -> sessionjson -> tools would be one.
package archivepath

import (
	"path"
	"path/filepath"
	"strings"
)

// Root returns the archive working-tree directory for a Crush data dir.
func Root(dataDir string) string {
	return filepath.Join(dataDir, "archive")
}

// RelativeProjectPath returns the "<host>/<sanitized-cwd>" subtree a
// given host + working directory archives its sessions under.  Forward
// slashes are used regardless of OS, matching how the paths appear
// inside the git tree.
func RelativeProjectPath(host, workingDir string) string {
	// path.Join (not filepath.Join): forward slashes are the universal
	// separator inside the git tree and in commit messages.
	return path.Join(SanitizeHost(host), SanitizeCwd(workingDir))
}

// SanitizeHost reduces a hostname to lowercase ASCII alnum + dash.
// Anything else (e.g. dots in `box.lan`) becomes a dash.  This is
// deliberately stricter than the cwd sanitizer because hostnames
// flatten into a single path component.
func SanitizeHost(name string) string {
	out := strings.Builder{}
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z':
			out.WriteRune(r)
		case r >= '0' && r <= '9':
			out.WriteRune(r)
		case r == '-':
			out.WriteRune(r)
		default:
			out.WriteRune('-')
		}
	}
	cleaned := strings.Trim(out.String(), "-")
	if cleaned == "" {
		return "unknown-host"
	}
	return cleaned
}

// SanitizeCwd turns a working-directory path into a nested,
// git-checkoutable subpath.  We split on path separators (both POSIX
// and Windows), sanitize each component to drop characters that git
// or Windows can't store in a filename (most importantly the `:` in
// `C:`), and rejoin with forward slashes.  Forward slashes work on
// every OS git supports.
func SanitizeCwd(p string) string {
	p = filepath.ToSlash(p)
	parts := strings.Split(p, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		c := sanitizePathComponent(part)
		if c != "" {
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return "unknown-cwd"
	}
	return strings.Join(clean, "/")
}

// sanitizePathComponent strips characters disallowed by either Windows
// (the strict superset) or git: `:`, `\`, `/`, `*`, `?`, `"`, `<`,
// `>`, `|`, plus control characters.  Allowed-through: alnum, dot,
// dash, underscore, plus, and any non-ASCII rune (Unicode paths are
// fine in git working trees on every modern OS).
func sanitizePathComponent(part string) string {
	out := strings.Builder{}
	for _, r := range part {
		switch r {
		case ':', '\\', '/', '*', '?', '"', '<', '>', '|':
			// drop entirely — squashing to `-` would create
			// confusing collisions for Windows drive letters
			// (`C:` and `C` would both map to `C-`).
			continue
		}
		if r < 0x20 {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}
