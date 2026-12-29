-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN drop_invalid_thinking INTEGER NOT NULL DEFAULT 0;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN drop_invalid_thinking;
-- +goose StatementEnd
