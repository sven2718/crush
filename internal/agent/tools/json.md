Read, query, and rewrite JSON files using jq filter expressions.

This is a **file-level** tool: it opens a JSON file, applies a jq filter to
the decoded document, and returns the result.  With `write_back=true` the
filtered output replaces the file.

**Not a shell command.**  This tool is unrelated to the `jq` command-line
utility available in `bash`.  Use `json` when you have a JSON file on disk
and want to query or transform it structurally.  Use `bash` with `jq` when
you are building a shell pipeline that processes streamed JSON text.

<parameters>
- `filter` (string, optional): A jq filter expression.  Defaults to `.`
  (identity — returns the whole document pretty-printed).
- `file` (string, required): Path to the JSON file to process.
- `write_back` (bool, optional): If true, write the result back to the
  file.  Default: false (read-only).
</parameters>

<notebooks>
The `.vsnb` notebook format is JSON: an object with a `cells` array where
each cell has `kind` (1 = markdown, 2 = code), `value` (cell content as a
string), `languageId`, and `outputs`.  Use the `json` tool — not `view` or
`edit` — when reading or rewriting cell content in these files.

Why this matters:

1. **Readability.**  Cell `value` strings contain escaped newlines (`\n`)
   and escaped quotes (`\"`) because they are JSON string values.  `view`
   shows the raw escaped text, which is hard to read.  `json` decodes the
   JSON and returns the actual string content.

2. **Safe edits.**  Using `edit` on cell values requires you to manually
   produce valid JSON-escaped strings — getting `\n`, `\"`, and `\\` right
   inside a multi-line markdown cell is error-prone and a common source of
   corrupted notebooks.  `json` filters operate on the *decoded* string
   values and handle re-encoding automatically on `write_back`.

3. **Structural validation.**  The tool parses the entire file as JSON
   before applying the filter.  If the file is malformed, the tool returns
   an error instead of silently writing garbage.

Common notebook tasks:

    # Read all markdown cells as plain text
    json filter='[.cells[] | select(.kind==1) | .value]' file='notebook.vsnb'

    # Read all code cells
    json filter='[.cells[] | select(.kind==2) | .value]' file='notebook.vsnb'

    # Find-and-replace across all markdown cells (write back)
    json filter='(.cells[] | select(.kind==1) | .value) |= gsub("teh"; "the")' file='notebook.vsnb' write_back=true

    # Update a specific cell by index
    json filter='.cells[3].value = "# New Title\n\nReplacement content."' file='notebook.vsnb' write_back=true

    # Strip outputs from all code cells
    json filter='(.cells[] | select(.kind==2) | .outputs) |= []' file='notebook.vsnb' write_back=true
</notebooks>

<usage>
Read-only — count cells by kind:

    json filter='group_by(.kind) | map({kind: .[0].kind, count: length})' file='notebook.vsnb'

Rewrite — update a specific nested field:

    json filter='.config.timeout = 30' file='config.json' write_back=true
</usage>

<notes>
- The filter operates on the *decoded* JSON value, so escaping is handled
  internally.  You write `"pastime"` in the filter, not the JSON-encoded
  `\"pastime\"`.
- `write_back=true` produces pretty-printed JSON with 1-space indent and a
  trailing newline.  Read-only mode returns pretty-printed output to the
  agent but does not modify the file.
- For multiple output values (from a generator filter), the tool returns
  them separated by newlines in read-only mode, or as a JSON array in
  write-back mode.
</notes>
