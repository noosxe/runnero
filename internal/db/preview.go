package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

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
	dir, err := os.MkdirTemp(filepath.Dir(path), ".preview-*")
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
