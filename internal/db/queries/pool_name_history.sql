-- Pool name history (RUN-333, docs/20 section 4.1): names a pool was renamed away
-- from, so the ghost sweep still recognises runners registered under them.

-- name: InsertPoolNameHistory :exec
-- Idempotent: renaming back and forth records each old name once.
INSERT INTO pool_name_history (pool_id, pool_name)
VALUES (?, ?)
ON CONFLICT(pool_id, pool_name) DO NOTHING;

-- name: ListPoolNameHistory :many
SELECT pool_id, pool_name FROM pool_name_history ORDER BY pool_id, pool_name;
