Read one archived Crush session in full: metadata header plus the complete conversation rendered as readable text.

Pair with `archive_search`: search first to find the session, then view it here by id. Unique id prefixes work — the first 8 characters of a UUID from a search result are plenty.

## Parameters

- `id` (required): session UUID or unique prefix.
- `offset` / `limit`: page through long sessions by message index (default: all messages).
- `max_chars`: total output budget (default 2,000,000 — the same 2 MB cap as the `view` tool). When the budget runs out mid-session, the output says how many messages remain; continue with `offset`.
- `skip_reasoning`: omit assistant thinking traces. Included by default — reasoning is the richest source for *why* a past decision was made.
- `skip_tool_results`: omit tool_result parts (often the bulkiest content; the tool_call inputs stay visible).

## Output

A header with title, id, archive path, created/modified times, message count, cost, token totals, models, and loaded skills — then each message as `[msg N · role · timestamp]`, with parts rendered in order: reasoning in `<reasoning>` blocks, plain text, `→ tool_call name:` inputs, and `← tool_result name:` contents. Parts render in full; only the total budget clips output, so when you're after one specific part, page to it with `offset`/`limit` and it won't be cut short.

Note: the archive syncs on a ~30 s debounce, so the last minute of a *currently running* session may be missing.
