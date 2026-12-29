-- name: CreateSession :one
INSERT INTO sessions (
    id,
    parent_session_id,
    title,
    message_count,
    prompt_tokens,
    completion_tokens,
    cost,
    summary_message_id,
    git_status,
    updated_at,
    created_at
) VALUES (
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    ?,
    null,
    ?,
    strftime('%s', 'now'),
    strftime('%s', 'now')
) RETURNING *;

-- name: GetSessionByID :one
SELECT *
FROM sessions
WHERE id = ? LIMIT 1;

-- name: GetLastSession :one
SELECT *
FROM sessions
WHERE parent_session_id IS NULL
ORDER BY updated_at DESC
LIMIT 1;

-- name: ListSessions :many
SELECT *
FROM sessions
WHERE parent_session_id is NULL
ORDER BY updated_at DESC;

-- name: UpdateSession :one
-- Tooling note: stock sqlc rejects UPDATE ... RETURNING for sqlite, so the
-- code in internal/db/*.sql.go is kept in sync by hand.
--
-- Title and channel are deliberately not written here: RenameSession and
-- SetSessionChannel own those columns, so a load-modify-Save cycle cannot
-- clobber a freshly generated title or newly bound channel with stale state.
UPDATE sessions
SET
    prompt_tokens = ?,
    completion_tokens = ?,
    summary_message_id = ?,
    summary_cut_message_id = ?,
    prev_summary_message_id = ?,
    prev_summary_cut_message_id = ?,
    cost = ?,
    todos = ?,
    selected_models = ?,
    model_usage = ?,
    loaded_skills = ?,
    git_status = ?,
    system_prompt = ?
WHERE id = ?
RETURNING *;

-- name: SetSessionChannel :one
UPDATE sessions
SET channel = ?
WHERE id = ?
RETURNING *;

-- name: UpdateSessionSelectedModels :exec
-- Narrow update used by the model-picker / reasoning / thinking flows
-- to pin the active session's preferred model without round-tripping
-- the rest of the session row.  Does not bump updated_at, since
-- swapping models should not re-sort the session list.
UPDATE sessions
SET selected_models = ?
WHERE id = ?;

-- name: UpdateSessionLoadedSkills :exec
-- Narrow update used by the load_skill tool.  Mirrors
-- UpdateSessionSelectedModels in shape: a single-column UPDATE that
-- writes the new JSON-encoded loaded-skill set without touching
-- usage/cost/todos and without bumping updated_at (the session list
-- shouldn't reorder just because the model decided to consult a
-- skill mid-conversation).
UPDATE sessions
SET loaded_skills = ?
WHERE id = ?;

-- name: SetSessionCheckpoint :one
-- Writes only what compaction owns, so a rename or a cost added while the
-- checkpoint was being written survives.
UPDATE sessions
SET
    summary_message_id = ?,
    summary_cut_message_id = ?,
    prev_summary_message_id = ?,
    prev_summary_cut_message_id = ?,
    prompt_tokens = ?,
    completion_tokens = ?
WHERE id = ?
RETURNING *;

-- name: AddSessionCost :one
UPDATE sessions
SET cost = cost + ?
WHERE id = ?
RETURNING *;

-- name: RenameSession :one
UPDATE sessions
SET
    title = ?
WHERE id = ?
RETURNING *;

-- name: DeleteSession :exec
DELETE FROM sessions
WHERE id = ?;

-- name: ListDescendantSessionIDs :many
-- Returns the IDs of every session below the given one (sub-agent and
-- title sessions, and their own children), excluding the session itself.
WITH RECURSIVE descendants(id) AS (
    SELECT s.id
    FROM sessions s
    WHERE s.parent_session_id = ?
    UNION
    SELECT c.id
    FROM sessions c
    INNER JOIN descendants d ON c.parent_session_id = d.id
)
SELECT id FROM descendants;
