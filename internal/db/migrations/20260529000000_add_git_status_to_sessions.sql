-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN git_status TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- SQLite does not support DROP COLUMN; this migration is irreversible
-- without table recreation. Down is intentionally a no-op.
-- +goose StatementEnd
