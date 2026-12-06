-- +goose Up
-- +goose StatementBegin

-- What a library scan found on disk. One row per (library, version, launch
-- executable): the same version reachable through two launch options is two
-- proofs, and the key has to include the executable for that to hold.
--
-- last_seen_at is stamped by every pass that finds the file, so a row older than
-- the current pass means the file disappeared. first_seen_at is kept so the
-- dashboard can say how long a title has been sitting there unread.
CREATE TABLE library_detections (
    library_id uuid NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    game_id uuid NOT NULL REFERENCES games(id) ON DELETE CASCADE,
    version_id uuid NOT NULL REFERENCES game_versions(id) ON DELETE CASCADE,
    executable text NOT NULL,
    path text NOT NULL,
    size bigint NOT NULL DEFAULT 0,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (library_id, version_id, executable)
);

CREATE INDEX library_detections_game_idx ON library_detections (game_id);

-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS library_detections;

-- +goose StatementEnd
