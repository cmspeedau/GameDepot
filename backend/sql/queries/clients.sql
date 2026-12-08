-- name: GetClientByTokenHash :one
SELECT id, user_id, name, platform, token_hash, scopes, created_at, last_seen_at, revoked_at
FROM clients
WHERE token_hash = $1;

-- name: GetClientByID :one
SELECT id, user_id, name, platform, token_hash, scopes, created_at, last_seen_at, revoked_at
FROM clients
WHERE id = $1;

-- name: ListClientsForUser :many
SELECT id, user_id, name, platform, token_hash, scopes, created_at, last_seen_at, revoked_at
FROM clients
WHERE user_id = $1
ORDER BY created_at DESC;

-- name: ListAllClients :many
SELECT c.id, c.user_id, c.name, c.platform, c.token_hash, c.scopes, c.created_at, c.last_seen_at, c.revoked_at,
       COALESCE(u.username, '') AS username
FROM clients c
LEFT JOIN users u ON u.id = c.user_id
ORDER BY c.created_at DESC;

-- name: CreateClient :one
INSERT INTO clients (id, user_id, name, platform, token_hash, scopes)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, user_id, name, platform, scopes, created_at, last_seen_at;

-- name: RevokeClient :exec
UPDATE clients SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL;

-- name: DeleteClientRunners :exec
DELETE FROM client_runners WHERE client_id = $1;

-- name: InsertClientRunner :exec
INSERT INTO client_runners (client_id, kind, version, path, chosen, reported_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (client_id, kind, version)
DO UPDATE SET path = EXCLUDED.path, chosen = EXCLUDED.chosen, reported_at = now();

-- The build the device picked if it picked one, otherwise the first by name: the same
-- deterministic fallback the client uses, so the server never shows a runner that the
-- device would not choose.
-- name: GetClientRunnerPreference :one
SELECT kind, version, path, chosen, reported_at
FROM client_runners
WHERE client_id = $1
ORDER BY chosen DESC, kind ASC, version ASC
LIMIT 1;

-- What the instance shows on the admin game page, where no single device owns the
-- answer: the most recently reported preference wins, chosen rows first.
-- name: GetLatestClientRunner :one
SELECT kind, version, path, chosen, reported_at
FROM client_runners
ORDER BY chosen DESC, reported_at DESC
LIMIT 1;

-- name: ListClientRunners :many
SELECT c.name, c.platform, r.kind, r.version, r.path, r.chosen, r.reported_at
FROM client_runners r
JOIN clients c ON c.id = r.client_id
ORDER BY c.name, r.kind, r.version;

-- name: GetActiveClientByDevice :one
SELECT id, user_id, name, platform, token_hash, scopes, created_at, last_seen_at, revoked_at
FROM clients
WHERE user_id = $1 AND name = $2 AND platform = $3 AND revoked_at IS NULL
ORDER BY created_at DESC
LIMIT 1;

-- name: RotateClientToken :execrows
UPDATE clients SET token_hash = $2, last_seen_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: RevokeClientForUser :execrows
UPDATE clients SET revoked_at = now() WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL;

-- name: UpsertClientInstall :one
INSERT INTO client_installs (id, client_id, game_id, version_id)
VALUES ($1, $2, $3, $4)
ON CONFLICT (client_id, game_id) DO UPDATE SET version_id = EXCLUDED.version_id, updated_at = now()
RETURNING id, client_id, game_id, version_id, installed_at, updated_at;

-- name: ListClientInstalls :many
SELECT id, client_id, game_id, version_id, installed_at, updated_at
FROM client_installs
WHERE client_id = $1;

-- name: GetClientInstall :one
SELECT id, client_id, game_id, version_id, installed_at, updated_at
FROM client_installs
WHERE client_id = $1 AND game_id = $2;

-- name: TouchClient :exec
UPDATE clients SET last_seen_at = now() WHERE id = $1;

-- name: CreatePairingCode :exec
INSERT INTO pairing_codes (code_hash, name, platform, scopes, expires_at)
VALUES ($1, $2, $3, $4, $5);

-- name: GetPairingCode :one
SELECT code_hash, name, platform, scopes, created_at, expires_at, approved_by, approved_at, claimed_at, client_id
FROM pairing_codes
WHERE code_hash = $1;

-- name: ApprovePairingCode :execrows
UPDATE pairing_codes
SET approved_by = $2, approved_at = now()
WHERE code_hash = $1 AND approved_at IS NULL AND expires_at > now();

-- name: ClaimPairingCode :execrows
UPDATE pairing_codes
SET claimed_at = now(), client_id = $2
WHERE code_hash = $1 AND approved_at IS NOT NULL AND claimed_at IS NULL AND expires_at > now();

-- name: ListPendingPairingCodes :many
SELECT code_hash, name, platform, scopes, created_at, expires_at, approved_by, approved_at, claimed_at, client_id
FROM pairing_codes
WHERE claimed_at IS NULL
ORDER BY created_at DESC;

-- name: DeleteExpiredPairingCodes :execrows
DELETE FROM pairing_codes WHERE expires_at <= now() AND claimed_at IS NULL;
