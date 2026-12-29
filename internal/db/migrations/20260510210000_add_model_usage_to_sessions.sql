-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN model_usage TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN model_usage;
-- +goose StatementEnd
