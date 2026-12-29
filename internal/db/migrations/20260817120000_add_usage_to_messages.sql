-- +goose Up
-- +goose StatementBegin
-- Provider-reported token usage and computed cost for the LLM call
-- that produced the message. NULL when the provider reported no
-- usage (or the message predates these columns).
ALTER TABLE messages ADD COLUMN input_tokens INTEGER;
ALTER TABLE messages ADD COLUMN output_tokens INTEGER;
ALTER TABLE messages ADD COLUMN reasoning_tokens INTEGER;
ALTER TABLE messages ADD COLUMN cache_creation_tokens INTEGER;
ALTER TABLE messages ADD COLUMN cache_read_tokens INTEGER;
ALTER TABLE messages ADD COLUMN cost REAL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE messages DROP COLUMN cost;
ALTER TABLE messages DROP COLUMN cache_read_tokens;
ALTER TABLE messages DROP COLUMN cache_creation_tokens;
ALTER TABLE messages DROP COLUMN reasoning_tokens;
ALTER TABLE messages DROP COLUMN output_tokens;
ALTER TABLE messages DROP COLUMN input_tokens;
-- +goose StatementEnd
