-- name: CreateLibrary :one
INSERT INTO libraries (id, name, path, kind) VALUES ($1, $2, $3, $4)
RETURNING id, name, path, kind, created_at;

-- name: ListLibraries :many
SELECT id, name, path, kind, created_at FROM libraries ORDER BY created_at ASC;

-- name: GetLibrary :one
SELECT id, name, path, kind, created_at FROM libraries WHERE id = $1;

-- name: DeleteLibrary :exec
DELETE FROM libraries WHERE id = $1;

-- name: UpsertLibraryDetection :exec
INSERT INTO library_detections (library_id, game_id, version_id, executable, path, size)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (library_id, version_id, executable) DO UPDATE SET
    game_id = EXCLUDED.game_id,
    path = EXCLUDED.path,
    size = EXCLUDED.size,
    last_seen_at = now();

-- name: DeleteStaleLibraryDetections :exec
DELETE FROM library_detections WHERE library_id = $1 AND last_seen_at < $2;

-- name: ListLibraryDetections :many
SELECT ld.library_id, ld.game_id, ld.version_id, ld.executable, ld.path, ld.size,
       ld.first_seen_at, ld.last_seen_at, l.name AS library_name,
       g.name AS game_name, v.name AS version_name
FROM library_detections ld
JOIN libraries l ON l.id = ld.library_id
JOIN games g ON g.id = ld.game_id
JOIN game_versions v ON v.id = ld.version_id
ORDER BY l.name ASC, g.name ASC, ld.executable ASC;

-- name: CreateRelease :one
INSERT INTO releases (id, game_id, version_id, digest, manifest, total_size, published_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, game_id, version_id, digest, total_size, published_at;

-- name: GetReleaseByDigest :one
SELECT id, game_id, version_id, digest, manifest, total_size, published_by, published_at
FROM releases WHERE digest = $1;

-- name: GetReleaseByGameVersion :one
SELECT id, game_id, version_id, digest, manifest, total_size, published_by, published_at
FROM releases WHERE game_id = $1 AND version_id = $2;

-- name: ListReleasesForGame :many
SELECT id, game_id, version_id, digest, total_size, published_at
FROM releases WHERE game_id = $1 ORDER BY published_at DESC;

-- name: DeleteRelease :exec
DELETE FROM releases WHERE id = $1;

-- name: ListAllReleases :many
SELECT id, digest, manifest FROM releases ORDER BY published_at ASC;

-- name: CountReleasesPage :one
SELECT count(*) FROM releases r JOIN games g ON g.id = r.game_id WHERE g.name ILIKE $1;

-- name: ListReleasesPage :many
SELECT r.id, r.digest, r.manifest, r.total_size, r.published_at,
       g.id AS game_id, g.name AS game_name, g.slug AS game_slug,
       v.name AS version_name, v.platform AS version_platform,
       u.username AS published_by
FROM releases r
JOIN games g ON g.id = r.game_id
JOIN game_versions v ON v.id = r.version_id
LEFT JOIN users u ON u.id = r.published_by
WHERE g.name ILIKE $1
ORDER BY r.published_at DESC
LIMIT $2 OFFSET $3;

-- name: ListLatestReleases :many
-- Newest published release per game, in one pass: the player library shows a row for every
-- title, and asking for each game's releases separately would be a query per game.
SELECT DISTINCT ON (r.game_id) r.id, r.game_id, r.version_id, r.digest, r.total_size, r.published_at,
       v.name AS version_name, v.platform AS version_platform
FROM releases r
JOIN game_versions v ON v.id = r.version_id
ORDER BY r.game_id ASC, r.published_at DESC;
