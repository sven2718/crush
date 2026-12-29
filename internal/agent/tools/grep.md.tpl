Search file contents by regex or literal text; returns matches sorted by modification time (default cap {{ .MaxResults }}); respects .gitignore while including project dotfiles. Use glob to filter by filename, not contents.

<usage>
- Set `literal_text=true` for exact text with special characters (recommended for non-regex users).
- `include` / `exclude` are arrays of doublestar globs filtering which files are searched. Multiple includes are OR-ed; exclude wins over include.
- `case` is smart / sensitive / insensitive (smart = case-insensitive when pattern is all lowercase).
- `before` / `after` request lines of surrounding context per match.
- Each match also ships in response metadata as structured JSON (path, line, column, match, before/after), useful for programmatic consumers.
</usage>

<glob_patterns>
Globs follow ripgrep / gitignore conventions:

- `["*.go"]` - only search Go files
- `["resources/**/*.lua"]` - only Lua files under `resources/` (path-anchored)
- `exclude=["**/testdata/**"]` - skip `testdata` directories anywhere

A slash-bearing pattern is matched relative to the search root, not
"anywhere", so prefer the `**/foo/**` form when you want a path
fragment to match at any depth (e.g. `**/internal/proto/**` rather
than `internal/proto/**`). Patterns with no slash (`*.go`) already
match at any depth.
</glob_patterns>
