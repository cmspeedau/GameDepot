-- +goose Up
-- +goose StatementBegin

CREATE TABLE client_installs (
    id uuid PRIMARY KEY,
    client_id uuid NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
    game_id uuid NOT NULL REFERENCES games(id) ON DELETE CASCADE,
    version_id uuid REFERENCES game_versions(id) ON DELETE SET NULL,
    installed_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX client_installs_client_game_uniq ON client_installs(client_id, game_id);
CREATE INDEX client_installs_client_id_idx ON client_installs(client_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS client_installs;

-- +goose StatementEnd