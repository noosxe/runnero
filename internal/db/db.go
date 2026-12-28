package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	// ErrCorrupted indicates the SQLite database file is corrupted, truncated,
	// or not a valid SQLite database (OQ #21).
	ErrCorrupted = errors.New("database file is corrupted")

	// ErrMigration indicates a database migration failed to apply.
	ErrMigration = errors.New("database migration failed")
)

// Options configures the database connection and migration runner.
type Options struct {
	// Path is the SQLite database file path (e.g. /data/supervisor.db or :memory:).
	Path string

	// Migrations is the filesystem containing migration files. If nil,
	// default embedded migrations are used.
	Migrations fs.FS

	// SkipMigrations skips running migrations on open when true.
	SkipMigrations bool

	// MaxOpenConns sets the maximum number of open connections. Defaults to 1
	// if <= 0 to serialize SQLite transactions and prevent database lock contention.
	MaxOpenConns int

	// EncryptionKey is the 32-byte AES-256 key for encrypting sensitive credential
	// columns at rest (auth_profiles private keys and tokens). If provided, it initializes
	// the database encryptor.
	EncryptionKey []byte
}

// DB wraps an opened SQLite database connection pool and its configuration,
// embedding sqlc-generated type-safe Queries and credential encryption.
type DB struct {
	sqlDB *sql.DB
	path  string
	*Queries
	encryptor *Encryptor
}

// Open initializes and verifies a SQLite database connection with modernc.org/sqlite
// (pure Go, CGO-free). It creates the parent directory if needed, enables WAL mode,
// foreign keys, and busy timeout, verifies database integrity, and executes pending
// goose migrations (unless SkipMigrations is true). If the database file is corrupted,
// it refuses to start with an actionable error directing the admin to restore from
// a backup snapshot (OQ #21).
func Open(opts Options) (*DB, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, errors.New("database path must not be empty")
	}

	dsn, err := buildDSN(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("building database DSN: %w", err)
	}

	if opts.Path != ":memory:" && !strings.HasPrefix(opts.Path, "file::memory:") {
		dir := filepath.Dir(opts.Path)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, fmt.Errorf("creating database directory %q: %w", dir, err)
			}
		}
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite database: %w", err)
	}

	maxConns := opts.MaxOpenConns
	if maxConns <= 0 {
		maxConns = 1
	}
	sqlDB.SetMaxOpenConns(maxConns)

	ctx := context.Background()

	// Verify connectivity and database file integrity.
	if err := checkIntegrity(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		logger.Error("database corrupted", "path", opts.Path, "err", err)
		return nil, fmt.Errorf("database file %q is corrupted: %w; refuse to start; restore from a backup in DATA_DIR/backups (OQ #21)", opts.Path, err)
	}

	var enc *Encryptor
	if len(opts.EncryptionKey) > 0 {
		var err error
		enc, err = NewEncryptor(opts.EncryptionKey)
		if err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("initializing database encryptor: %w", err)
		}
	}

	database := &DB{
		sqlDB:     sqlDB,
		path:      opts.Path,
		Queries:   New(sqlDB),
		encryptor: enc,
	}

	if !opts.SkipMigrations {
		if err := database.Migrate(ctx, opts.Migrations); err != nil {
			_ = sqlDB.Close()
			return nil, err
		}
	}

	logger.Info("database opened successfully", "path", opts.Path)
	return database, nil
}

// Encryptor returns the configured AES-256-GCM Encryptor, or nil if none was configured.
func (d *DB) Encryptor() *Encryptor {
	return d.encryptor
}

// OpenPath is a convenience wrapper that opens the database at path with default options.
func OpenPath(path string) (*DB, error) {
	return Open(Options{Path: path})
}

// buildDSN crafts the DSN with appropriate pragmas.
func buildDSN(path string) (string, error) {
	isMem := path == ":memory:" || strings.HasPrefix(path, "file::memory:")

	// Default pragmas: busy_timeout=5000ms, foreign_keys=ON.
	// WAL mode and NORMAL synchronous are standard for disk-backed databases.
	pragmas := []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=foreign_keys(ON)",
	}
	if !isMem {
		pragmas = append(pragmas, "_pragma=journal_mode(WAL)", "_pragma=synchronous(NORMAL)")
	}

	query := strings.Join(pragmas, "&")
	if strings.Contains(path, "?") {
		return path + "&" + query, nil
	}
	return path + "?" + query, nil
}

// checkIntegrity executes PRAGMA quick_check to ensure the SQLite file is valid.
func checkIntegrity(ctx context.Context, sqlDB *sql.DB) error {
	var check string
	err := sqlDB.QueryRowContext(ctx, "PRAGMA quick_check;").Scan(&check)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCorrupted, err)
	}
	if strings.ToLower(strings.TrimSpace(check)) != "ok" {
		return fmt.Errorf("%w: integrity check returned %q", ErrCorrupted, check)
	}
	return nil
}

// Ping verifies the database connection is alive.
func (d *DB) Ping(ctx context.Context) error {
	if d.sqlDB == nil {
		return errors.New("database is not open")
	}
	return d.sqlDB.PingContext(ctx)
}

// Close closes the underlying SQLite database connection.
func (d *DB) Close() error {
	if d.sqlDB == nil {
		return nil
	}
	return d.sqlDB.Close()
}

// SQL returns the underlying *sql.DB handle.
func (d *DB) SQL() *sql.DB {
	return d.sqlDB
}

// Path returns the configured database file path.
func (d *DB) Path() string {
	return d.path
}

// RecordJobTimeout closes a runner's open job_history row as 'timeout'
// (docs/21 §5.2) - the lifetime kill switch force-terminating a runner that
// was mid-job. When no row is open (an idle standby reaped by the lifetime
// switch never started a job), nothing is recorded: kill-switch churn must
// not fabricate job rows.
func (d *DB) RecordJobTimeout(ctx context.Context, poolID int64, runnerName, logPath string, startedAt, completedAt time.Time) error {
	if _, err := d.CloseOpenJobRow(ctx, CloseOpenJobRowParams{
		CompletedAt:      sql.NullTime{Time: completedAt.UTC(), Valid: true},
		Status:           "timeout",
		LogRetentionPath: sql.NullString{String: logPath, Valid: logPath != ""},
		JobID:            sql.NullInt64{},
		PoolID:           poolID,
		RunnerName:       runnerName,
	}); err != nil {
		return fmt.Errorf("closing job row as timeout: %w", err)
	}
	return nil
}

// OpenTransitionJob opens a job_history row for a runner observed transitioning
// to busy (docs/21 §5.2). Idempotent: if the runner already has an open row
// (partial unique index docs/21 §5.7), the call is a no-op.
func (d *DB) OpenTransitionJob(ctx context.Context, poolID int64, runnerName string, startedAt time.Time) error {
	if _, err := d.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: runnerName}); err == nil {
		return nil // already open
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking open job row: %w", err)
	}
	_, err := d.OpenJobLifecycleRow(ctx, OpenJobLifecycleRowParams{
		PoolID:     poolID,
		RunnerName: runnerName,
		StartedAt:  sql.NullTime{Time: startedAt.UTC(), Valid: !startedAt.IsZero()},
	})
	if err != nil {
		return fmt.Errorf("opening transition job row: %w", err)
	}
	return nil
}

// OpenJobStartedAt returns when the runner's open job_history row started, or
// the zero time when no row is open or it has no start.
func (d *DB) OpenJobStartedAt(ctx context.Context, poolID int64, runnerName string) (time.Time, error) {
	started, err := d.GetOpenJobStart(ctx, GetOpenJobStartParams{PoolID: poolID, RunnerName: runnerName})
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the open job row: %w", err)
	}
	return started.Time, nil
}

// CloseTransitionJob closes a runner's open job_history row with the given
// terminal status (docs/21 §5.2). A non-zero jobID enriches the row with the
// forge's external job id (docs/21 §5.3); zero leaves any existing value
// untouched. A no-op when no row is open.
func (d *DB) CloseTransitionJob(ctx context.Context, poolID int64, runnerName, status string, jobID int64, logPath string, completedAt time.Time) error {
	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transition close transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := d.WithTx(tx)

	// The unique job_id index admits one row per external job. When the
	// webhook path already created a row for this job, absorb an open
	// runner-less queued stub (keeping its queued_at), or skip the enrichment
	// when another row already owns the id (RUN-326).
	if jobID > 0 {
		existing, err := q.GetWebhookJobByID(ctx, sql.NullInt64{Int64: jobID, Valid: true})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("checking job id owner: %w", err)
		default:
			open, openErr := q.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: runnerName})
			switch {
			case openErr == nil && open == existing.ID:
				// The runner's own row already carries the id.
			case openErr == nil && !existing.CompletedAt.Valid && existing.RunnerName == "" && !existing.StartedAt.Valid:
				// Open, runner-less queued stub: absorb it. Closed rows (a job
				// cancelled before assignment) are never touched.
				if err := q.DeleteJobRowByID(ctx, existing.ID); err != nil {
					return fmt.Errorf("deleting absorbed queued stub: %w", err)
				}
				if _, err := q.AdoptStubDetailsOnOpenRunnerRow(ctx, AdoptStubDetailsOnOpenRunnerRowParams{
					QueuedAt:     existing.QueuedAt,
					RunID:        existing.RunID,
					WorkflowName: existing.WorkflowName,
					HeadBranch:   existing.HeadBranch,
					HeadSha:      existing.HeadSha,
					PoolID:       poolID,
					RunnerName:   runnerName,
				}); err != nil {
					return fmt.Errorf("adopting stub details: %w", err)
				}
			default:
				jobID = 0
			}
		}
	}

	if _, err := q.CloseOpenJobRow(ctx, CloseOpenJobRowParams{
		CompletedAt:      sql.NullTime{Time: completedAt.UTC(), Valid: !completedAt.IsZero()},
		Status:           status,
		LogRetentionPath: sql.NullString{String: logPath, Valid: logPath != ""},
		JobID:            sql.NullInt64{Int64: jobID, Valid: jobID > 0},
		PoolID:           poolID,
		RunnerName:       runnerName,
	}); err != nil {
		return fmt.Errorf("closing transition job row: %w", err)
	}
	return tx.Commit()
}

// JobRunnerKey identifies the runner an open job_history row belongs to.
type JobRunnerKey struct {
	PoolID     int64
	RunnerName string
}

// CloseInterruptedOpenJobs force-closes open job_history rows as
// 'interrupted' (docs/21 §5.4 boot recovery), except the rows of runners in
// keep: containers the boot audit found still on the engine, whose jobs
// survived the restart (docs/03 §7 detach). Their rows stay open, so the
// busy-state sync and the reap path close them with the real outcome.
// Returns the number of rows closed.
func (d *DB) CloseInterruptedOpenJobs(ctx context.Context, completedAt time.Time, keep []JobRunnerKey) (int64, error) {
	kept := make(map[JobRunnerKey]struct{}, len(keep))
	for _, k := range keep {
		kept[k] = struct{}{}
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting interrupted job recovery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	q := d.WithTx(tx)
	open, err := q.ListOpenJobRows(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing open job rows: %w", err)
	}
	var closed int64
	for _, row := range open {
		if _, ok := kept[JobRunnerKey{PoolID: row.PoolID, RunnerName: row.RunnerName}]; ok {
			continue
		}
		n, err := q.CloseJobRowInterrupted(ctx, CloseJobRowInterruptedParams{
			CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: true},
			ID:          row.ID,
		})
		if err != nil {
			return 0, fmt.Errorf("closing interrupted job row %d: %w", row.ID, err)
		}
		closed += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing interrupted job recovery: %w", err)
	}
	return closed, nil
}

// CloseStaleOpenJobs force-closes open job_history rows for a pool whose
// started_at predates the cutoff as 'interrupted' (docs/21 §5.4 belt-and-braces),
// except the rows of the runners named in keep, which are still tracked.
// Returns the number of rows closed.
func (d *DB) CloseStaleOpenJobs(ctx context.Context, poolID int64, cutoff, completedAt time.Time, keep []string) (int64, error) {
	rows, err := d.ListStaleOpenJobRows(ctx, ListStaleOpenJobRowsParams{
		StartedAt: sql.NullTime{Time: cutoff.UTC(), Valid: true},
		PoolID:    poolID,
	})
	if err != nil {
		return 0, fmt.Errorf("listing stale job rows: %w", err)
	}
	var closed int64
	for _, row := range rows {
		if slices.Contains(keep, row.RunnerName) {
			continue
		}
		n, err := d.CloseJobRowInterrupted(ctx, CloseJobRowInterruptedParams{
			CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: true},
			ID:          row.ID,
		})
		if err != nil {
			return closed, fmt.Errorf("closing stale job row %d: %w", row.ID, err)
		}
		closed += n
	}
	return closed, nil
}

// WebhookJobMeta carries forge-provided job identity for webhook-enriched
// job_history rows (docs/21 §5.5). Zero/empty fields leave stored values intact.
type WebhookJobMeta struct {
	RunID        int64
	WorkflowName string
	HeadBranch   string
	HeadSHA      string
}

// RecordWebhookQueued upserts a queued webhook row keyed by the external job
// id (docs/21 §5.5). Redeliveries only fill in missing metadata — the original
// queued_at, status, and runner assignment are never rewritten.
func (d *DB) RecordWebhookQueued(ctx context.Context, poolID, jobID int64, meta WebhookJobMeta, queuedAt time.Time) error {
	if jobID == 0 {
		return nil
	}
	if _, err := d.UpsertWebhookQueuedJob(ctx, UpsertWebhookQueuedJobParams{
		PoolID:       poolID,
		JobID:        sql.NullInt64{Int64: jobID, Valid: true},
		RunID:        sql.NullInt64{Int64: meta.RunID, Valid: meta.RunID != 0},
		WorkflowName: sql.NullString{String: meta.WorkflowName, Valid: meta.WorkflowName != ""},
		HeadBranch:   sql.NullString{String: meta.HeadBranch, Valid: meta.HeadBranch != ""},
		HeadSha:      sql.NullString{String: meta.HeadSHA, Valid: meta.HeadSHA != ""},
		QueuedAt:     sql.NullTime{Time: queuedAt.UTC(), Valid: !queuedAt.IsZero()},
	}); err != nil {
		return fmt.Errorf("upserting webhook queued job: %w", err)
	}
	return nil
}

// RecordWebhookStarted attaches a webhook 'in_progress' event to the job's
// open row, applying the merge rules of docs/21 §5.5: an open queued stub is
// promoted in place; an open busy-sync transition row adopts the external
// identity; when both exist the stub is absorbed into the transition row and
// deleted (the one-open-row-per-runner invariant of docs/21 §5.7 is what
// makes a plain insert unsafe); when neither exists a fresh row is created.
func (d *DB) RecordWebhookStarted(ctx context.Context, poolID, jobID int64, runnerName string, startedAt, queuedAt time.Time, meta WebhookJobMeta) error {
	if jobID == 0 || runnerName == "" {
		return nil
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning webhook start transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := d.WithTx(tx)

	stub, stubErr := q.GetOpenWebhookJobByID(ctx, sql.NullInt64{Int64: jobID, Valid: true})
	hasStub := stubErr == nil
	if stubErr != nil && !errors.Is(stubErr, sql.ErrNoRows) {
		return fmt.Errorf("checking open webhook job row: %w", stubErr)
	}

	transID, transErr := q.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: runnerName})
	hasTransition := transErr == nil
	if transErr != nil && !errors.Is(transErr, sql.ErrNoRows) {
		return fmt.Errorf("checking open transition row: %w", transErr)
	}

	// A row carrying this job id that is already closed (a 'completed' event or
	// the death handler beat this 'in_progress'): fill it in, never insert.
	var closed GetWebhookJobByIDRow
	hasClosed := false
	if !hasStub {
		row, err := q.GetWebhookJobByID(ctx, sql.NullInt64{Int64: jobID, Valid: true})
		switch {
		case err == nil:
			closed, hasClosed = row, true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("checking closed webhook job row: %w", err)
		}
	}

	// Prefer the queued_at already recorded on the stub (first delivery wins).
	effQueued := queuedAt
	if hasStub && stub.QueuedAt.Valid && !stub.QueuedAt.Time.IsZero() {
		effQueued = stub.QueuedAt.Time
	}

	fill := func(id int64) error {
		if _, err := q.FillWebhookJobDetails(ctx, FillWebhookJobDetailsParams{
			RunnerName:   runnerName,
			QueuedAt:     sql.NullTime{Time: effQueued.UTC(), Valid: !effQueued.IsZero()},
			StartedAt:    sql.NullTime{Time: startedAt.UTC(), Valid: !startedAt.IsZero()},
			RunID:        sql.NullInt64{Int64: meta.RunID, Valid: meta.RunID != 0},
			WorkflowName: sql.NullString{String: meta.WorkflowName, Valid: meta.WorkflowName != ""},
			HeadBranch:   sql.NullString{String: meta.HeadBranch, Valid: meta.HeadBranch != ""},
			HeadSha:      sql.NullString{String: meta.HeadSHA, Valid: meta.HeadSHA != ""},
			ID:           id,
		}); err != nil {
			return fmt.Errorf("filling webhook job row: %w", err)
		}
		return nil
	}

	switch {
	case hasStub && hasTransition && stub.ID == transID:
		// Redelivered in_progress: the runner's open row already carries this
		// job id, so it is both "stub" and "transition". Fill only.
		if err := fill(stub.ID); err != nil {
			return err
		}
	case hasClosed:
		// Status and completed_at stay as the closing event set them; only
		// missing columns (runner, started_at, queued_at, metadata) are filled.
		if err := fill(closed.ID); err != nil {
			return err
		}
		// The poll path may have opened a transition row for the same job (the
		// runner is spawned for one job); it would be closed again and
		// double-count the job, so drop it.
		if hasTransition && (closed.RunnerName == "" || closed.RunnerName == runnerName) {
			if _, err := q.DeleteOpenTransitionRowsByRunner(ctx, DeleteOpenTransitionRowsByRunnerParams{
				PoolID:     poolID,
				RunnerName: runnerName,
			}); err != nil {
				return fmt.Errorf("deleting duplicate transition row: %w", err)
			}
		}
	case hasStub && hasTransition:
		// Absorb the stub into the runner-owned transition row. The stub is
		// deleted FIRST — both rows would transiently carry the same external
		// job id otherwise, tripping the unique index of docs/21 section 5.5.
		if err := q.DeleteJobRowByID(ctx, stub.ID); err != nil {
			return fmt.Errorf("deleting absorbed webhook stub: %w", err)
		}
		if _, err := q.AttachWebhookToTransition(ctx, webhookStartParams(poolID, runnerName, jobID, startedAt, effQueued, meta)); err != nil {
			return fmt.Errorf("absorbing webhook stub into transition row: %w", err)
		}
	case hasStub:
		if _, err := q.PromoteWebhookStubToRunning(ctx, PromoteWebhookStubToRunningParams{
			RunnerName: runnerName,
			StartedAt:  sql.NullTime{Time: startedAt.UTC(), Valid: !startedAt.IsZero()},
			ID:         stub.ID,
		}); err != nil {
			return fmt.Errorf("promoting webhook stub: %w", err)
		}
	case hasTransition:
		if _, err := q.AttachWebhookToTransition(ctx, webhookStartParams(poolID, runnerName, jobID, startedAt, effQueued, meta)); err != nil {
			return fmt.Errorf("attaching webhook to transition row: %w", err)
		}
	default:
		if err := q.InsertWebhookRunningJob(ctx, InsertWebhookRunningJobParams{
			PoolID:       poolID,
			RunnerName:   runnerName,
			JobID:        sql.NullInt64{Int64: jobID, Valid: true},
			RunID:        sql.NullInt64{Int64: meta.RunID, Valid: meta.RunID != 0},
			WorkflowName: sql.NullString{String: meta.WorkflowName, Valid: meta.WorkflowName != ""},
			HeadBranch:   sql.NullString{String: meta.HeadBranch, Valid: meta.HeadBranch != ""},
			HeadSha:      sql.NullString{String: meta.HeadSHA, Valid: meta.HeadSHA != ""},
			StartedAt:    sql.NullTime{Time: startedAt.UTC(), Valid: !startedAt.IsZero()},
			QueuedAt:     sql.NullTime{Time: effQueued.UTC(), Valid: !effQueued.IsZero()},
		}); err != nil {
			return fmt.Errorf("inserting webhook running job: %w", err)
		}
	}
	return tx.Commit()
}

// webhookStartParams builds the shared AttachWebhookToTransition parameters.
func webhookStartParams(poolID int64, runnerName string, jobID int64, startedAt, queuedAt time.Time, meta WebhookJobMeta) AttachWebhookToTransitionParams {
	return AttachWebhookToTransitionParams{
		JobID:        sql.NullInt64{Int64: jobID, Valid: true},
		QueuedAt:     sql.NullTime{Time: queuedAt.UTC(), Valid: !queuedAt.IsZero()},
		StartedAt:    sql.NullTime{Time: startedAt.UTC(), Valid: !startedAt.IsZero()},
		RunID:        sql.NullInt64{Int64: meta.RunID, Valid: meta.RunID != 0},
		WorkflowName: sql.NullString{String: meta.WorkflowName, Valid: meta.WorkflowName != ""},
		HeadBranch:   sql.NullString{String: meta.HeadBranch, Valid: meta.HeadBranch != ""},
		HeadSha:      sql.NullString{String: meta.HeadSHA, Valid: meta.HeadSHA != ""},
		PoolID:       poolID,
		RunnerName:   runnerName,
	}
}

// RecordWebhookCompleted closes the job's open row with the mapped conclusion
// status (docs/21 §5.5). Lookup order: by external job id first, falling back
// to the runner's open transition row (which is then enriched with the job
// id). A duplicate transition row left behind by the poll path is removed so a
// single job never double-counts. A no-op when nothing is open.
func (d *DB) RecordWebhookCompleted(ctx context.Context, poolID, jobID int64, runnerName, status string, completedAt time.Time) error {
	if jobID == 0 && runnerName == "" {
		return nil
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning webhook completion transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := d.WithTx(tx)

	rows, err := q.CloseOpenWebhookJobByID(ctx, CloseOpenWebhookJobByIDParams{
		CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: !completedAt.IsZero()},
		Status:      status,
		RunnerName:  runnerName,
		JobID:       sql.NullInt64{Int64: jobID, Valid: jobID != 0},
	})
	if err != nil {
		return fmt.Errorf("closing webhook job row by id: %w", err)
	}

	if rows > 0 {
		if runnerName != "" {
			// Drop a poll-opened transition row for the same runner — it
			// records the same job and would double-count once the busy-sync
			// closes it as 'completed'.
			if _, err := q.DeleteOpenTransitionRowsByRunner(ctx, DeleteOpenTransitionRowsByRunnerParams{
				PoolID:     poolID,
				RunnerName: runnerName,
			}); err != nil {
				return fmt.Errorf("deleting duplicate transition row: %w", err)
			}
		}
	} else {
		// No row carries the external id. Fall back to the runner's open
		// transition row: close it and enrich it with the job identity
		// (docs/21 §5.5).
		closed := int64(0)
		if runnerName != "" {
			closed, err = q.CloseOpenRowByRunnerEnrichJobID(ctx, CloseOpenRowByRunnerEnrichJobIDParams{
				CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: !completedAt.IsZero()},
				Status:      status,
				JobID:       sql.NullInt64{Int64: jobID, Valid: jobID != 0},
				PoolID:      poolID,
				RunnerName:  runnerName,
				JobID_2:     sql.NullInt64{Int64: jobID, Valid: jobID != 0},
			})
			if err != nil {
				return fmt.Errorf("closing transition row with job id: %w", err)
			}
		}
		if closed == 0 {
			// No open row anywhere: the runner's death handler already closed
			// the row as 'completed' before the forge's event arrived (an
			// ephemeral container exits within seconds; webhook delivery takes
			// longer). The webhook conclusion is authoritative, so upgrade the
			// closed row — by external id first (queued-path rows carry it).
			upgraded := int64(0)
			if jobID != 0 {
				upgraded, err = q.UpgradeClosedJobRowConclusion(ctx, UpgradeClosedJobRowConclusionParams{
					CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: !completedAt.IsZero()},
					Status:      status,
					Status_2:    "completed",
					JobID:       sql.NullInt64{Int64: jobID, Valid: jobID != 0},
				})
				if err != nil {
					return fmt.Errorf("upgrading closed job row conclusion: %w", err)
				}
			}
			if upgraded == 0 && runnerName != "" {
				// Poll-path row (closed without an external id): upgrade the
				// runner's newest closed completed row and stamp the job id.
				if _, err := q.UpgradeLatestNullJobRowConclusion(ctx, UpgradeLatestNullJobRowConclusionParams{
					Status:      status,
					CompletedAt: sql.NullTime{Time: completedAt.UTC(), Valid: !completedAt.IsZero()},
					JobID:       sql.NullInt64{Int64: jobID, Valid: jobID != 0},
					PoolID:      poolID,
					RunnerName:  runnerName,
					JobID_2:     sql.NullInt64{Int64: jobID, Valid: jobID != 0},
				}); err != nil {
					return fmt.Errorf("upgrading latest closed job row conclusion: %w", err)
				}
			}
		}
	}
	return tx.Commit()
}
