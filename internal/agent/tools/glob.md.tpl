Find files by name/path pattern (glob syntax). Use `**` to recurse: `*foo*` matches only the search root, while `**/*foo*` matches files anywhere in the tree. Sorted by mtime, max {{ .MaxResults }}; respects .gitignore. Use grep to search file contents.

<recursion_gotcha>
Glob's pattern is matched against the path relative to the search root. A
pattern with no `**` only matches at depth 0, so `*.go` and `qwen*` will
miss everything in subdirectories. This is asymmetric with grep's
include/exclude globs (which use gitignore-style anchoring and DO match
at any depth for slash-less patterns) - a common source of confusion when
switching between the two tools.
</recursion_gotcha>

<examples>
- `*.js` - JavaScript files at the search root only (does NOT recurse)
- `**/*.js` - JavaScript files anywhere in the tree
- `src/**/*.{ts,tsx}` - TypeScript files anywhere under `src/`
- `**/*foo*` - any path with "foo" in the filename or any ancestor dir
</examples>

If glob returns nothing, the term may not be a filename at all - it may
live inside file contents (model IDs, type names, config keys); try grep
before concluding the term is absent.
