-- +goose Up
-- +goose StatementBegin

-- What runner software a device actually has, as that device reported it.
--
-- The recipe's runner id used to be a string an operator typed into a form, with no way
-- to know whether the named build existed anywhere. A device that has GE-Proton11, a
-- CachyOS build and UMU-Proton installed can run the same title under any of them, and
-- which one it picks changes the result — so the device says what it found, and the
-- recipe's runner id is read from that rather than invented.
--
-- Keyed by (client, kind, version) because the same version name can appear under two
-- paths (Steam's library and a user-managed directory). reported_at is refreshed on every
-- report, and rows a device no longer has are dropped by the replace path, so a removed
-- runner cannot linger as a suggestion.
CREATE TABLE client_runners (
    client_id   uuid    NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
    kind        text    NOT NULL,
    version     text    NOT NULL,
    path        text    NOT NULL,
    chosen      boolean NOT NULL DEFAULT false,
    reported_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (client_id, kind, version)
);

CREATE INDEX client_runners_client_idx ON client_runners(client_id);

-- +goose StatementEnd

-- +goose Down
DROP TABLE IF EXISTS client_runners;
