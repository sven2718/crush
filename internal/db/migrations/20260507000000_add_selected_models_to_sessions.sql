-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN selected_models TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN selected_models;
-- +goose StatementEnd
