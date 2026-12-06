-- name: CreateGame :one
INSERT INTO games (id, slug, name, summary, description, cover_object_id, released_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, slug, name, summary, description, cover_object_id, released_at, created_at, updated_at, metadata_provider, metadata_id, metadata_synced_at;

-- name: GetGameByID :one
SELECT id, slug, name, summary, description, cover_object_id, released_at, created_at, updated_at, metadata_provider, metadata_id, metadata_synced_at
FROM games WHERE id = $1;

-- name: GetGameBySlug :one
SELECT id, slug, name, summary, description, cover_object_id, released_at, created_at, updated_at, metadata_provider, metadata_id, metadata_synced_at
FROM games WHERE slug = $1;

-- name: ListGames :many
SELECT id, slug, name, summary, description, cover_object_id, released_at, created_at, updated_at, metadata_provider, metadata_id, metadata_synced_at
FROM games ORDER BY name ASC;

-- name: CountGames :one
SELECT count(*) FROM games;

-- name: CountGamesPage :one
SELECT count(*) FROM games WHERE name ILIKE $1;

-- name: ListGamesPage :many
SELECT id, slug, name, summary, description, cover_object_id, released_at, created_at, updated_at, metadata_provider, metadata_id, metadata_synced_at
FROM games
WHERE name ILIKE $1
ORDER BY name ASC
LIMIT $2
OFFSET $3;

-- name: UpdateGame :exec
UPDATE games SET slug=$2, name=$3, summary=$4, description=$5, cover_object_id=$6, released_at=$7, updated_at=now()
WHERE id = $1;

-- name: SetGameMetadataRef :exec
UPDATE games SET metadata_provider=$2, metadata_id=$3, metadata_synced_at=now(), updated_at=now()
WHERE id = $1;

-- name: DeleteGame :exec
DELETE FROM games WHERE id = $1;

-- name: SetGameCover :exec
UPDATE games SET cover_object_id=$2, updated_at=now() WHERE id=$1;
