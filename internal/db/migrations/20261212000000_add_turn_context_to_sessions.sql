-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN last_model_config TEXT;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN last_git_status TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN last_git_status;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN last_model_config;
-- +goose StatementEnd
