package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pressly/goose/v3"
)

// Pending says what Open would first do to the database at a path.
type Pending int

const (
	PendingNothing Pending = iota
	// PendingCreate: there is no database yet.
	PendingCreate
	// PendingMigration: the database has an older schema.
	PendingMigration
)

// OpenPreview opens what a command would meet at opts.Path, to find out what
// it would do, without creating or migrating anything there: a missing database
// is stood in for by one in memory, and an older one by a migrated copy next to
// it. A current database is opened itself. The returned function closes what
// was opened and removes the copy.
func OpenPreview(ctx context.Context, opts Options) (*DB, Pending, func(), error) {
	path := opts.Path
	release := claimPreviews(filepath.Dir(path))
	database, pending, closeDatabase, err := openPreview(ctx, opts)
	if err != nil {
		release()
		return nil, pending, func() {}, err
	}
	return database, pending, func() { closeDatabase(); release() }, nil
}

// RemovePreviewLeftovers removes the copies of a database that killed previews
// left beside it, unless one is running.
func RemovePreviewLeftovers(path string) {
	claimPreviews(filepath.Dir(path))()
}

// previewPrefix starts the name of every directory that holds a copy.
const previewPrefix = ".runnero-preview-"

// claimPreviews marks dir as holding a running preview until the returned
// function is called. Every preview shares a lock on the directory, so whoever
// gets it alone knows that each copy there was left behind, and removes it.
// Without the lock nothing is removed.
func claimPreviews(dir string) (release func()) {
	handle, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return func() {}
	}
	fd := int(handle.Fd())
	if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), previewPrefix) {
				_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
		}
	}
	// Turning the lock into a shared one needs no care: a preview makes its
	// copy only after this.
	_ = syscall.Flock(fd, syscall.LOCK_SH)
	return func() { _ = handle.Close() }
}

// openPreview is OpenPreview without the lock.
func openPreview(ctx context.Context, opts Options) (*DB, Pending, func(), error) {
	none := func() {}
	path := opts.Path

	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		opts.Path = ":memory:"
		database, err := Open(opts)
		if err != nil {
			return nil, PendingCreate, none, err
		}
		return database, PendingCreate, func() { _ = database.Close() }, nil
	}

	asIs := opts
	asIs.SkipMigrations = true
	database, err := Open(asIs)
	if err != nil {
		return nil, PendingNothing, none, err
	}
	older, err := database.hasOlderSchema(ctx)
	if err != nil {
		_ = database.Close()
		return nil, PendingNothing, none, err
	}
	if !older {
		return database, PendingNothing, func() { _ = database.Close() }, nil
	}
	defer func() { _ = database.Close() }()

	// The copy holds what the database holds, so it stays beside it, in a
	// directory only this user can read.
	dir, err := os.MkdirTemp(filepath.Dir(path), previewPrefix+"*")
	if err != nil {
		return nil, PendingMigration, none, fmt.Errorf("creating a directory for a copy of the database: %w", err)
	}
	remove := func() { _ = os.RemoveAll(dir) }
	opts.Path = filepath.Join(dir, "preview.db")
	if err := database.Backup(ctx, opts.Path); err != nil {
		remove()
		return nil, PendingMigration, none, err
	}
	migrated, err := Open(opts)
	if err != nil {
		remove()
		return nil, PendingMigration, none, err
	}
	return migrated, PendingMigration, func() { _ = migrated.Close(); remove() }, nil
}

// hasOlderSchema reports whether a migration is still to be applied. It only
// reads.
func (d *DB) hasOlderSchema(ctx context.Context) (bool, error) {
	var current int64
	err := d.sqlDB.QueryRowContext(ctx, "SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1").Scan(&current)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return true, nil
		}
		return false, fmt.Errorf("reading the schema version: %w", err)
	}
	sub, err := fs.Sub(defaultMigrationsFS, "migrations")
	if err != nil {
		return false, fmt.Errorf("reading embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, d.sqlDB, sub)
	if err != nil {
		return false, fmt.Errorf("reading embedded migrations: %w", err)
	}
	sources := provider.ListSources()
	return len(sources) > 0 && current < sources[len(sources)-1].Version, nil
}
