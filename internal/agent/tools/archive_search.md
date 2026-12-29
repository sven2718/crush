Search the Crush session archive — the git-backed store of past conversations under `<data-directory>/archive/` — for sessions mentioning a query, and return matching sessions with metadata and match snippets.

Use this when the user references or asks about past Crush conversations: "did we talk about X before?", "when did we decide Y?", "find the session where we worked on Z". It answers *when* a topic came up and *which sessions* to read; follow up with `archive_view` to read a matched session in full.

## How it works

Sessions are laid out `<host>/<project-path>/<session-uuid>.json` inside the archive. A byte-level pass finds candidate snapshots. Search ranks matching sessions by where the query occurs, then extracts snippets for the top results.

## Parameters

- `query` (required): text to find. Literal substring match by default.
- `regex`: treat `query` as Go RE2 syntax instead of literal text.
- `case_sensitive`: default false.
- `scope`: `all` (default) searches every host and project in the archive; `project` narrows to sessions whose working directory matches the current one (on any host — the archive spans machines).
- `sort`: `relevance` (default) favors titles, user messages and answers to questions, then assistant prose. Repetition within a message adds no weight. `recent` sorts by last modification; `matches` sorts by raw count, including tool output. Recency breaks ties.
- `max_results`: maximum sessions to return (default 10, max 50); remaining matches are counted but not listed.
- `context_chars`: snippet window around each match (default 200).

## Output

For each detailed session: title, session UUID (usable directly as `archive_view`'s `id`, prefixes work), host/project path, modified time, message and match counts, loaded skills, and up to 5 snippets attributed as `[msg N · role · part-type]`. Snippets favor user input, then assistant prose, then reasoning and tool calls, then tool output. Within each group they appear in chronological order.

Note: the archive syncs on a ~30 s debounce, so the last minute of a *currently running* session may not be searchable yet.
