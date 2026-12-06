-- +goose Up
-- +goose StatementBegin

-- Provenance for metadata that came from a provider. Empty means the row was entered
-- by hand, which is also the fallback when no provider is configured or a lookup fails.
ALTER TABLE games
    ADD COLUMN metadata_provider text NOT NULL DEFAULT '',
    ADD COLUMN metadata_id text NOT NULL DEFAULT '',
    ADD COLUMN metadata_synced_at timestamptz;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE games
    DROP COLUMN IF EXISTS metadata_synced_at,
    DROP COLUMN IF EXISTS metadata_id,
    DROP COLUMN IF EXISTS metadata_provider;

-- +goose StatementEnd
