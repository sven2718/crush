---
name: crush-archive
description: Use when the user references or asks about past Crush conversations - searching chat history ("did we talk about X before?", "what did we decide about Y?"), finding old sessions by topic/tool/model, auditing token costs, or analyzing agent behavior across past sessions. Covers the archive_search/archive_view tools, the two underlying session stores (the shared git archive and the live crush.db), their schemas, and the search patterns and gotchas for each.
---

# crush archive

## Where things live

The "data directory" below is always **project-local**: `.crush/` in the
repo you were launched from.  The two stores are:

- archive: `.crush/archive/`
- live db: `.crush/crush.db`

Do NOT go looking in the *global* config dir (`~/.local/share/crush`,
`%LOCALAPPDATA%/crush`, ...) — that holds `crush.json`, provider config,
and projects.json, never session data.  If `.crush/archive` is missing
in the current project, the archive feature isn't configured there; say
so instead of searching the filesystem for it.

Crush keeps two overlapping records of past sessions.  Pick the one that
fits the question:

- **The JSON archive** — `<data-directory>/archive/`, a git working tree
  that crush auto-clones from the configured `archive_remote` and keeps
  synced.  One `<session-uuid>.json` per conversation, laid out
  `<host>/<sanitized-project-path>/`, so a single repo spans machines and
  projects.  Long-term, append-friendly, diff-able.  Syncs on a 30 s
  debounce, so the last minute of a live session may not be in it.
- **The live database** — `<data-directory>/crush.db` (SQLite).  Current
  project only, but right up to the current minute, and carries fields the
  archive drops (per-message token counts, timestamps).  It's the db of the
  running CLI: snapshot it before heavy queries
  (`sqlite3 -readonly crush.db ".backup '/path/to/copy.db'"`), don't query
  it live.

If the archive feature is working as intended, then for most use cases,
the archive JSON is probably the right source of truth.  But if you're trying to debug
*crush itself*, either a live example of a failing peer session, or a bug
in the archive feature, then working with the db directly is a good thing
to understand how to do.

## Archive JSON schema

Each file: `{"meta": {...}, "messages": [...]}`.

`meta`: `uuid` (matches filename), `title` (auto-generated, often vague —
"New Session" is common; prefer content search), `created`/`modified` (ISO
8601), `cost`, `prompt_tokens`, `completion_tokens`, `skills` (loaded skill
names + when), `selected_models`, `model_usage` (per role/model token and
cost breakdown).

You rarely need to read this raw — `archive_view` renders it all — but
it matters for hand-rolled queries.

`messages[]`: `id`, `role` (user/assistant/tool), `created`, `model`,
`provider`, `parts[]`.

`parts[]` is a **flat** discriminated union on `type`:
`text` (`.text`), `reasoning` (`.thinking` — the model's chain-of-thought,
the richest source for *why* something happened), `tool_call`
(`.tool_call_id`, `.name`, `.input` — input is a *stringified* JSON object),
`tool_result` (`.tool_call_id`, `.name`, `.content`, `.is_error`),
`finish`, plus `binary`/`image_url` stubs (image payloads are never
archived — only mime type and size survive; see below for recovering
them from the db).

## Searching the archive

Reach for the `archive_search` and `archive_view` tools first — they
know where the archive lives and how its JSON is shaped:

- `archive_search(query: "phpBB3")` scans every snapshot with a fast
  byte-level pass, then details the most relevant matches:
  title, session id, host/project path, and snippets attributed as
  `[msg N · role · part-type]`.  `scope: "project"` narrows to this
  working directory across all hosts; `regex` / `case_sensitive` /
  `max_results` / `context_chars` tune the query. Default ranking favors
  titles and user input over assistant prose and tool output. Use
  `sort: "recent"` for last modification or `sort: "matches"` for raw counts.
- `archive_view(id: "4d2f8c1e")` renders one session (unique prefixes
  work) with its meta header and full conversation.  `offset`/`limit`
  page long sessions; `skip_reasoning` / `skip_tool_results` trim bulk;
  `max_chars` defaults to the same 2 MB budget as `view`.

Fall back to `rg` over the tree only for questions the tools can't
answer (aggregate statistics, structural queries):

```bash
# every tool_call name used across a project's sessions
rg -o '"type": "tool_call"' -A2 .crush/archive/gehenna/C/dev/Leviathan \
  | rg -o '"name": "[^"]*"' | sort | uniq -c | sort -rn

# sessions that loaded a particular skill
rg -l '"name": "sis-galaxy"' .crush/archive
```

Notes:

- Paths use forward slashes and drop the drive colon:
  `gehenna/C/dev/Leviathan/`.
- Tool results carry a structured `is_error` flag (unlike the db, where
  errors are just text).
- Forked/continued sessions are separate files whose early messages
  duplicate the parent's — dedupe by content when aggregating.
- The archive predates nothing: sessions before the feature existed
  (or before a given machine was configured) simply aren't there.
  `git log` inside the archive tree shows the sync history itself.

## The live database

`<data-directory>/crush.db`, tables `sessions` and `messages`.
`messages.parts` is a JSON array shaped `{"type": ..., "data": {...}}` —
note the nested `data`, which differs from the archive's flat parts.

Realities to work around:

- **The db keeps what the archive drops: image bytes.**  `binary` parts
  (screenshots, pasted images) are size-only stubs in the archive, but
  the db row holds the full payload — `BinaryContent.Data` marshals as
  base64 in `messages.parts`.  Recover one by finding the part in the
  session's db row and decoding the base64.
- Timestamps are unix **seconds**, despite schema comments claiming ms.
- `tool_call`/`tool_result` ids are per-session counters — join on
  `(session_id, tool_call_id)`, never the id alone.
- `sessions.loaded_skills` records which skills were live — the key
  column for "did the agent have the doc and stumble anyway?".
- Guard JSON extraction with `json_valid()`; malformed parts abort
  whole queries otherwise.
- `jq` may not be installed; sqlite3's JSON1 functions cover the same
  ground (`json_extract(p.value,'$.data.thinking')`, ...).
