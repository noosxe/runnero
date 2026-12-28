-- +goose Up
-- +goose StatementBegin

-- The Settings page saved the drain timeout under a key nothing reads, and
-- wrote it, default included, on every save of that page. The value is not
-- copied to shutdown_timeout_seconds: it could replace a timeout chosen in
-- onboarding with a default nobody picked (docs/07).
DELETE FROM app_settings WHERE key = 'graceful_shutdown_timeout';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- Nothing to restore: nothing reads the removed row.
SELECT 1;
-- +goose StatementEnd
