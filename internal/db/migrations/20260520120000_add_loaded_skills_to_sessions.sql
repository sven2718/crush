-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN loaded_skills TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN loaded_skills;
-- +goose StatementEnd
