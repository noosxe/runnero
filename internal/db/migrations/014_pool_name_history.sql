-- +goose Up
-- +goose StatementBegin

-- RUN-333 / docs/20 §4.1: runner registrations are named
-- runnero-<pool-slug>-<hex> from the pool name at spawn time. After a rename
-- the registrations of runners spawned under an earlier name still carry the
-- old slug, and the ghost sweep must keep recognising them as the pool's own.
-- Every name a pool has been renamed away from is recorded here, in the same
-- transaction as the rename. Rows go with the pool (ON DELETE CASCADE).
CREATE TABLE pool_name_history (
    pool_id    INTEGER NOT NULL,
    pool_name  TEXT NOT NULL,
    renamed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (pool_id, pool_name),
    FOREIGN KEY (pool_id) REFERENCES runner_pools(id) ON DELETE CASCADE
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE pool_name_history;
-- +goose StatementEnd
