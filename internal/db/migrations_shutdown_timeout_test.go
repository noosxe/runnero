package db

import (
	"context"
	"path/filepath"
	"testing"
)

// The Settings page used to save the drain timeout under a key the daemon
// never read, and wrote it, default and all, on every save. The upgrade drops
// that row and leaves the key that is read alone.
func TestUpgradeDropsUnreadShutdownTimeout(t *testing.T) {
	ctx := context.Background()
	pre15, err := migrationsUpTo(14)
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(Options{Path: filepath.Join(t.TempDir(), "upgrade.db"), SkipMigrations: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx, pre15); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sqlDB.Exec(`UPDATE app_settings SET value = '900' WHERE key = 'shutdown_timeout_seconds';
		INSERT INTO app_settings (key, value) VALUES ('graceful_shutdown_timeout', '300')`); err != nil {
		t.Fatal(err)
	}

	if err := database.Migrate(ctx, nil); err != nil {
		t.Fatalf("migrate to head: %v", err)
	}
	settings, err := database.ListAppSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range settings {
		got[s.Key] = s.Value
	}
	if value, ok := got["graceful_shutdown_timeout"]; ok {
		t.Errorf("graceful_shutdown_timeout = %q, want the row removed", value)
	}
	if got["shutdown_timeout_seconds"] != "900" {
		t.Errorf("shutdown_timeout_seconds = %q, want 900", got["shutdown_timeout_seconds"])
	}
}
