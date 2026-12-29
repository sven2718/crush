Multi-file find/replace across a directory tree (or a single file); literal by default, optional regex (RE2) with $1 backrefs; honors .gitignore/.crushignore; integrates with crush's permission, history, filetracker, and LSP plumbing. Each file's existing line-ending style (CRLF/LF) is preserved on write.

<usage>
- Provide `pattern` (text or regex) and `replacement`. An empty replacement deletes matches.
- `path` is a file or directory; defaults to the working directory.
- `regex=true` switches the matcher to Go RE2 syntax. With it, `replacement` may use `$1`, `$2`, named-group expansion, etc. Without it, `pattern` matches as literal text and `replacement` is inserted verbatim (`$1` is not expanded).
- `case` controls case sensitivity: `smart` (default; insensitive when `pattern` is all lowercase), `sensitive`, `insensitive`.
- `include` / `exclude` are arrays of doublestar globs evaluated relative to `path`, e.g. `["**/*.go"]` or `["**/testdata/**"]`. Exclude wins over include.
- `dry_run=true` reports what would change without writing. Apply mode is the default; the response always includes truncated unified diffs so the agent can review.
- `max_files` (default 200) and `max_replacements` (default 10000) cap a single call. Hitting either caps mid-batch reports `stopped_early=true` and leaves the rest untouched.
</usage>

<features>
- One permission prompt for the whole batch (path + file count + pattern).
- Per-file history versioning, so reverts work the same as edit.
- Files changed since this session last viewed them are written anyway, flagged with a per-file `warning` in the metadata.
- Single batched LSP refresh after writing; per-file notification would serialize on the diagnostics wait.
- Skips binary files via MIME sniff and any file larger than 10MB.
</features>

<limitations>
- Regex flavor is RE2 (no lookahead/lookbehind, no backrefs in the *pattern*; `$1` etc. work in the replacement).
- Files larger than 10MB are skipped with a `skipped` reason.
- Per-call caps default to 200 files / 10000 replacements; raise if you know what you're doing.
</limitations>

<tips>
- Run with `dry_run=true` first when you're not sure of the blast radius.
- For renaming a symbol across a Go module, prefer your LSP's rename if it's available; this tool is the right answer for cross-language refactors, prose edits, config nudges, etc.
- Pair with grep beforehand to confirm the pattern matches what you expect.
- When deleting, set `replacement=""` rather than passing an empty string elsewhere.
</tips>
