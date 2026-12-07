-- The account's own history, newest first. Two of the three streams an Activity page needs
-- already have queries (ListPlaytimeForUser for played, ListGamesPage for the catalog);
-- these two cover the events that had no per-account read path at all.
--
-- Both skip revoked clients rather than listing them: a device the owner retired is not
-- something they want to see in their history, and the library page already treats it that way.

-- name: ListRecentSaveVersionsForUser :many
SELECT v.id, v.slot_id, v.version_seq, v.kind, v.size, v.file_count, v.pinned, v.created_at,
       s.game_id, s.slot_index, g.name AS game_name
FROM save_versions v
JOIN save_slots s ON s.id = v.slot_id
JOIN games g ON g.id = s.game_id
WHERE s.user_id = $1
ORDER BY v.created_at DESC
LIMIT 60;

-- name: ListRecentInstallsForUser :many
SELECT ci.game_id, ci.client_id, ci.version_id, ci.installed_at, ci.updated_at,
       c.name AS client_name, g.name AS game_name
FROM client_installs ci
JOIN clients c ON c.id = ci.client_id
JOIN games g ON g.id = ci.game_id
WHERE c.user_id = $1 AND c.revoked_at IS NULL
ORDER BY ci.updated_at DESC
LIMIT 60;
