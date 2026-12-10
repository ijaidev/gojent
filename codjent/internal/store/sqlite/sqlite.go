// Package sqlite implements codjent's Store on SQLite.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"

	// Register the pure-Go SQLite driver with database/sql.
	_ "modernc.org/sqlite"
)

const timeLayout = "2006-01-02T15:04:05.000000000Z"

// schema stores the canonical llm.Message JSON with its format version. The
// SDK is unreleased, so there is no migration from the v1 layout: New rejects
// old development databases and the operator drops them.
var schema = fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS threads (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    access_mode TEXT NOT NULL,
    cwd TEXT NOT NULL DEFAULT '',
    additional_dirs TEXT NOT NULL DEFAULT '',
    reasoning_level TEXT NOT NULL DEFAULT '',
    collaboration_mode TEXT NOT NULL DEFAULT 'default',
    parent_thread_id TEXT NOT NULL DEFAULT '',
    subagent_profile TEXT NOT NULL DEFAULT '',
    subagent_description TEXT NOT NULL DEFAULT '',
    subagent_branch TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    format_version INTEGER NOT NULL DEFAULT %d,
    message TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS compaction_checkpoints (
    thread_id TEXT PRIMARY KEY REFERENCES threads(id) ON DELETE CASCADE,
    raw_offset INTEGER NOT NULL,
    prefix_hash TEXT NOT NULL DEFAULT '',
    format_version INTEGER NOT NULL DEFAULT %d,
    messages TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS providers (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    format TEXT NOT NULL,
    base_url TEXT NOT NULL DEFAULT '',
    default_model TEXT NOT NULL DEFAULT '',
    api_key TEXT NOT NULL DEFAULT '',
    disabled INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS provider_models (
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    model_id TEXT NOT NULL,
    name TEXT NOT NULL,
    reasoning_levels TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (provider_id, model_id)
);

CREATE TABLE IF NOT EXISTS provider_headers (
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    name TEXT NOT NULL,
    value TEXT NOT NULL,
    dynamic INTEGER NOT NULL DEFAULT 0,
    secret INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (provider_id, name)
);

CREATE INDEX IF NOT EXISTS idx_threads_updated_at ON threads(updated_at);
CREATE INDEX IF NOT EXISTS idx_messages_thread_seq ON messages(thread_id, seq);
CREATE INDEX IF NOT EXISTS idx_threads_provider ON threads(provider);
CREATE INDEX IF NOT EXISTS idx_provider_models_position ON provider_models(provider_id, position);
CREATE INDEX IF NOT EXISTS idx_provider_headers_position ON provider_headers(provider_id, position);
`, llm.FormatVersion, llm.FormatVersion)

// Store is a SQLite-backed app.Store and compaction.CheckpointStore.
type Store struct {
	db *sql.DB
}

var (
	_ app.Store                  = (*Store)(nil)
	_ compaction.CheckpointStore = (*Store)(nil)
)

// New opens (or creates) a SQLite database and applies the schema.
func New(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("sqlite: database path is required")
	}

	inMemory := path == ":memory:"
	if !inMemory {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("sqlite: resolve database path: %w", err)
		}
		path = absolute
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("sqlite: create data directory: %w", err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("sqlite: create database file: %w", err)
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("sqlite: close database file: %w", err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("sqlite: protect database file: %w", err)
		}
	}

	db, err := sql.Open("sqlite", dataSourceName(path, inMemory))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &Store{db: db}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: connect: %w", err)
	}
	if err := ensureCompatibleSchema(ctx, db, path); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: migrate: %w", err)
	}
	if err := migrateColumns(ctx, db, "threads", threadColumnMigrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_threads_parent ON threads(parent_thread_id)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: create threads parent index: %w", err)
	}
	if err := migrateColumns(ctx, db, "providers", providerColumnMigrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateColumns(ctx, db, "provider_headers", providerHeaderColumnMigrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateColumns(ctx, db, "provider_models", providerModelColumnMigrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// columnMigration is one additive column upgrade. Each statement runs only when
// its column is missing, so opening the same database repeatedly is safe.
type columnMigration struct {
	name      string
	statement string
}

// threadColumnMigrations are additive upgrades for databases created before
// per-thread ACP metadata and subagent lineage.
var threadColumnMigrations = []columnMigration{
	{name: "cwd", statement: `ALTER TABLE threads ADD COLUMN cwd TEXT NOT NULL DEFAULT ''`},
	{name: "additional_dirs", statement: `ALTER TABLE threads ADD COLUMN additional_dirs TEXT NOT NULL DEFAULT ''`},
	{name: "reasoning_level", statement: `ALTER TABLE threads ADD COLUMN reasoning_level TEXT NOT NULL DEFAULT ''`},
	{name: "collaboration_mode", statement: `ALTER TABLE threads ADD COLUMN collaboration_mode TEXT NOT NULL DEFAULT 'default'`},
	{name: "parent_thread_id", statement: `ALTER TABLE threads ADD COLUMN parent_thread_id TEXT NOT NULL DEFAULT ''`},
	{name: "subagent_profile", statement: `ALTER TABLE threads ADD COLUMN subagent_profile TEXT NOT NULL DEFAULT ''`},
	{name: "subagent_description", statement: `ALTER TABLE threads ADD COLUMN subagent_description TEXT NOT NULL DEFAULT ''`},
	{name: "subagent_branch", statement: `ALTER TABLE threads ADD COLUMN subagent_branch TEXT NOT NULL DEFAULT ''`},
}

// providerColumnMigrations are additive upgrades for databases created before
// ACP provider configuration could disable a provider.
var providerColumnMigrations = []columnMigration{
	{name: "disabled", statement: `ALTER TABLE providers ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`},
}

// providerHeaderColumnMigrations are additive upgrades for databases created
// before custom headers could be marked secret.
var providerHeaderColumnMigrations = []columnMigration{
	{name: "secret", statement: `ALTER TABLE provider_headers ADD COLUMN secret INTEGER NOT NULL DEFAULT 0`},
}

// providerModelColumnMigrations are additive upgrades for databases created
// before per-model reasoning levels were persisted.
var providerModelColumnMigrations = []columnMigration{
	{name: "reasoning_levels", statement: `ALTER TABLE provider_models ADD COLUMN reasoning_levels TEXT NOT NULL DEFAULT ''`},
}

func migrateColumns(ctx context.Context, db *sql.DB, table string, migrations []columnMigration) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqlite: inspect %s table: %w", table, err)
	}
	defer func() { _ = conn.Close() }()

	// BEGIN IMMEDIATE serializes concurrent migrations, so two processes
	// opening the same old database cannot both decide to add a column.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("sqlite: begin %s migration: %w", table, err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	if err := addMissingColumns(ctx, conn, table, migrations); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("sqlite: commit %s migration: %w", table, err)
	}
	committed = true
	return nil
}

func addMissingColumns(ctx context.Context, conn *sql.Conn, table string, migrations []columnMigration) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`SELECT name FROM pragma_table_info('%s')`, table))
	if err != nil {
		return fmt.Errorf("sqlite: inspect %s table: %w", table, err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("sqlite: inspect %s table: %w", table, err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("sqlite: inspect %s table: %w", table, err)
	}
	// Close before ALTER: one connection serves the transaction.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("sqlite: inspect %s table: %w", table, err)
	}

	for _, migration := range migrations {
		if existing[migration.name] {
			continue
		}
		if _, err := conn.ExecContext(ctx, migration.statement); err != nil {
			return fmt.Errorf("sqlite: add %s.%s: %w", table, migration.name, err)
		}
	}
	return nil
}

// ensureCompatibleSchema fails fast when an existing database predates the v2
// message layout. The v1 rows cannot be decoded into canonical messages, so the
// operator must remove the file instead of hitting a missing-column error at
// query time.
func ensureCompatibleSchema(ctx context.Context, db *sql.DB, path string) error {
	var columns int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('messages')`).Scan(&columns)
	if err != nil {
		return fmt.Errorf("sqlite: inspect messages table: %w", err)
	}
	if columns == 0 {
		return nil
	}

	var hasFormatVersion int
	err = db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'format_version'`).Scan(&hasFormatVersion)
	if err != nil {
		return fmt.Errorf("sqlite: inspect messages table: %w", err)
	}
	if hasFormatVersion == 0 {
		return fmt.Errorf("sqlite: %q uses the v1 message layout, which is not migrated: move or delete the file", path)
	}
	return nil
}

func dataSourceName(path string, inMemory bool) string {
	if inMemory {
		return "file::memory:?cache=shared&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	u.RawQuery = q.Encode()
	return u.String()
}

const threadSelectColumns = `id, title, provider, model, access_mode, cwd, additional_dirs, reasoning_level, collaboration_mode, parent_thread_id, subagent_profile, subagent_description, subagent_branch, created_at, updated_at`

// CreateThread implements app.Store.
func (s *Store) CreateThread(ctx context.Context, thread *app.Thread) error {
	if thread == nil {
		return fmt.Errorf("%w: thread is nil", app.ErrInvalidInput)
	}
	if thread.ParentThreadID != "" {
		return s.createChildThread(ctx, thread)
	}
	if err := insertThread(ctx, s.db, thread); err != nil {
		return fmt.Errorf("sqlite: create thread: %w", err)
	}
	return nil
}

func (s *Store) createChildThread(ctx context.Context, thread *app.Thread) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqlite: create thread: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("sqlite: begin create thread: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	var exists int
	err = conn.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, thread.ParentThreadID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return app.ErrThreadNotFound
	}
	if err != nil {
		return fmt.Errorf("sqlite: check parent thread: %w", err)
	}

	if err := insertThread(ctx, conn, thread); err != nil {
		return fmt.Errorf("sqlite: create thread: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("sqlite: commit create thread: %w", err)
	}
	committed = true
	return nil
}

type sqlExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertThread(ctx context.Context, exec sqlExecutor, thread *app.Thread) error {
	_, err := exec.ExecContext(ctx, `
		INSERT INTO threads (id, title, provider, model, access_mode, cwd, additional_dirs, reasoning_level, collaboration_mode, parent_thread_id, subagent_profile, subagent_description, subagent_branch, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		thread.ID, thread.Title, thread.Provider, thread.Model, string(thread.AccessMode),
		thread.Cwd, encodeStringList(thread.AdditionalDirs), string(thread.ReasoningLevel), string(thread.CollaborationMode),
		thread.ParentThreadID, thread.SubagentProfile, thread.SubagentDescription, thread.SubagentBranch,
		formatTime(thread.CreatedAt), formatTime(thread.UpdatedAt),
	)
	return err
}

// GetThread implements app.Store.
func (s *Store) GetThread(ctx context.Context, id string) (*app.Thread, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+threadSelectColumns+`
		FROM threads WHERE id = ?`, id)
	thread, err := scanThread(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, app.ErrThreadNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get thread: %w", err)
	}
	return thread, nil
}

// ListThreads implements app.Store.
func (s *Store) ListThreads(ctx context.Context) ([]*app.Thread, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+threadSelectColumns+`
		FROM threads WHERE parent_thread_id = '' ORDER BY updated_at DESC, created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list threads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var threads []*app.Thread
	threads = make([]*app.Thread, 0)
	for rows.Next() {
		thread, err := scanThread(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan thread: %w", err)
		}
		threads = append(threads, thread)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list threads: %w", err)
	}
	return threads, nil
}

// ListThreadsFiltered implements app.Store.
func (s *Store) ListThreadsFiltered(ctx context.Context, filter app.ThreadFilter) (*app.ThreadPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = app.DefaultThreadPageLimit
	}
	if limit > app.MaxThreadPageLimit {
		limit = app.MaxThreadPageLimit
	}

	conditions := []string{"1 = 1"}
	args := make([]any, 0, 6)
	if parentID := strings.TrimSpace(filter.ParentThreadID); parentID != "" {
		conditions = append(conditions, "parent_thread_id = ?")
		args = append(args, parentID)
	} else if !filter.IncludeChildren {
		conditions = append(conditions, "parent_thread_id = ''")
	}
	if cwd := strings.TrimSpace(filter.Cwd); cwd != "" {
		if filter.IncludeUnassigned {
			conditions = append(conditions, "(cwd = ? OR cwd = '')")
		} else {
			conditions = append(conditions, "cwd = ?")
		}
		args = append(args, cwd)
	}
	if filter.After != nil {
		if filter.After.ID == "" || filter.After.UpdatedAt.IsZero() {
			return nil, fmt.Errorf("%w: thread cursor is incomplete", app.ErrInvalidInput)
		}
		boundary := formatTime(filter.After.UpdatedAt)
		conditions = append(conditions, "(updated_at < ? OR (updated_at = ? AND id < ?))")
		args = append(args, boundary, boundary, filter.After.ID)
	}
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, `
		SELECT `+threadSelectColumns+`
		FROM threads WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY updated_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list threads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := &app.ThreadPage{Threads: make([]*app.Thread, 0, limit)}
	for rows.Next() {
		thread, err := scanThread(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan thread: %w", err)
		}
		if len(page.Threads) == limit {
			last := page.Threads[limit-1]
			page.Next = &app.ThreadCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
			break
		}
		page.Threads = append(page.Threads, thread)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list threads: %w", err)
	}
	return page, nil
}

// UpdateThread implements app.Store.
func (s *Store) UpdateThread(ctx context.Context, thread *app.Thread) error {
	if thread == nil {
		return fmt.Errorf("%w: thread is nil", app.ErrInvalidInput)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE threads
		SET title = ?, provider = ?, model = ?, access_mode = ?, cwd = ?, additional_dirs = ?, reasoning_level = ?, collaboration_mode = ?, parent_thread_id = ?, subagent_profile = ?, subagent_description = ?, subagent_branch = ?, updated_at = ?
		WHERE id = ?`,
		thread.Title, thread.Provider, thread.Model, string(thread.AccessMode),
		thread.Cwd, encodeStringList(thread.AdditionalDirs), string(thread.ReasoningLevel), string(thread.CollaborationMode),
		thread.ParentThreadID, thread.SubagentProfile, thread.SubagentDescription, thread.SubagentBranch,
		formatTime(thread.UpdatedAt), thread.ID,
	)
	if err != nil {
		return fmt.Errorf("sqlite: update thread: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: update thread: %w", err)
	}
	if affected == 0 {
		return app.ErrThreadNotFound
	}
	return nil
}

// CloneThread implements app.Store.
func (s *Store) CloneThread(ctx context.Context, sourceID string, clone *app.Thread) error {
	if clone == nil {
		return fmt.Errorf("%w: thread is nil", app.ErrInvalidInput)
	}
	if sourceID == "" || clone.ID == "" {
		return fmt.Errorf("%w: source and clone thread IDs are required", app.ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin clone: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, sourceID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.ErrThreadNotFound
		}
		return fmt.Errorf("sqlite: find thread: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO threads (id, title, provider, model, access_mode, cwd, additional_dirs, reasoning_level, collaboration_mode, parent_thread_id, subagent_profile, subagent_description, subagent_branch, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		clone.ID, clone.Title, clone.Provider, clone.Model, string(clone.AccessMode),
		clone.Cwd, encodeStringList(clone.AdditionalDirs), string(clone.ReasoningLevel), string(clone.CollaborationMode),
		clone.ParentThreadID, clone.SubagentProfile, clone.SubagentDescription, clone.SubagentBranch,
		formatTime(clone.CreatedAt), formatTime(clone.UpdatedAt),
	); err != nil {
		return fmt.Errorf("sqlite: clone thread: %w", err)
	}

	// Message IDs are generated in SQL so the copy stays one statement.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO messages (id, thread_id, format_version, message, created_at)
		SELECT 'msg_' || lower(hex(randomblob(8))), ?, format_version, message, created_at
		FROM messages WHERE thread_id = ? ORDER BY seq ASC`,
		clone.ID, sourceID,
	); err != nil {
		return fmt.Errorf("sqlite: clone messages: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO compaction_checkpoints (thread_id, raw_offset, prefix_hash, format_version, messages, updated_at)
		SELECT ?, raw_offset, prefix_hash, format_version, messages, updated_at
		FROM compaction_checkpoints WHERE thread_id = ?`,
		clone.ID, sourceID,
	); err != nil {
		return fmt.Errorf("sqlite: clone compaction checkpoint: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit clone: %w", err)
	}
	return nil
}

// DeleteThread implements app.Store.
func (s *Store) DeleteThread(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin delete thread: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.ErrThreadNotFound
		}
		return fmt.Errorf("sqlite: find thread: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		WITH RECURSIVE descendants(id) AS (
			SELECT id FROM threads WHERE id = ?
			UNION ALL
			SELECT t.id FROM threads t JOIN descendants d ON t.parent_thread_id = d.id
		)
		DELETE FROM threads WHERE id IN (SELECT id FROM descendants)`, id,
	); err != nil {
		return fmt.Errorf("sqlite: delete thread: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit delete thread: %w", err)
	}
	return nil
}

// AppendMessages implements app.Store.
func (s *Store) AppendMessages(ctx context.Context, messages ...*app.Message) error {
	if len(messages) == 0 {
		return nil
	}
	if messages[0] == nil {
		return fmt.Errorf("%w: message is nil", app.ErrInvalidInput)
	}
	threadID := messages[0].ThreadID
	if threadID == "" {
		return fmt.Errorf("%w: thread ID is required", app.ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin append: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, threadID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.ErrThreadNotFound
		}
		return fmt.Errorf("sqlite: find thread: %w", err)
	}

	if err := insertMessages(ctx, tx, threadID, messages); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, formatTime(time.Now().UTC()), threadID)
	if err != nil {
		return fmt.Errorf("sqlite: touch thread: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: touch thread: %w", err)
	}
	if affected == 0 {
		return app.ErrThreadNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit append: %w", err)
	}
	return nil
}

// ReplaceMessages implements app.Store. Deleting and inserting in one
// transaction means a crash or validation error never leaves a half-compacted
// transcript.
func (s *Store) ReplaceMessages(ctx context.Context, threadID string, messages ...*app.Message) error {
	if threadID == "" {
		return fmt.Errorf("%w: thread ID is required", app.ErrInvalidInput)
	}
	if len(messages) == 0 {
		return fmt.Errorf("%w: replacement messages are required", app.ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin replace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, threadID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.ErrThreadNotFound
		}
		return fmt.Errorf("sqlite: find thread: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE thread_id = ?`, threadID); err != nil {
		return fmt.Errorf("sqlite: clear messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM compaction_checkpoints WHERE thread_id = ?`, threadID); err != nil {
		return fmt.Errorf("sqlite: clear compaction checkpoint: %w", err)
	}
	if err := insertMessages(ctx, tx, threadID, messages); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, formatTime(time.Now().UTC()), threadID)
	if err != nil {
		return fmt.Errorf("sqlite: touch thread: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: touch thread: %w", err)
	}
	if affected == 0 {
		return app.ErrThreadNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit replace: %w", err)
	}
	return nil
}

// insertMessages validates and inserts one thread's messages inside an open
// transaction.
func insertMessages(ctx context.Context, tx *sql.Tx, threadID string, messages []*app.Message) error {
	for _, message := range messages {
		if message == nil || message.ID == "" {
			return fmt.Errorf("%w: message and message ID are required", app.ErrInvalidInput)
		}
		if message.ThreadID != threadID {
			return fmt.Errorf("%w: messages span multiple threads", app.ErrInvalidInput)
		}
		if err := message.Payload.Validate(); err != nil {
			return fmt.Errorf("%w: message %q: %w", app.ErrInvalidInput, message.ID, err)
		}

		payload, err := llm.MarshalMessage(message.Payload)
		if err != nil {
			return fmt.Errorf("sqlite: encode message %q: %w", message.ID, err)
		}
		createdAt := message.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (id, thread_id, format_version, message, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			message.ID, message.ThreadID, llm.FormatVersion, string(payload),
			formatTime(createdAt),
		); err != nil {
			return fmt.Errorf("sqlite: append message: %w", err)
		}
	}
	return nil
}

// ListMessages implements app.Store.
func (s *Store) ListMessages(ctx context.Context, threadID string) ([]*app.Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, thread_id, format_version, message, created_at
		FROM messages WHERE thread_id = ? ORDER BY seq ASC`, threadID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []*app.Message
	messages = make([]*app.Message, 0)
	for rows.Next() {
		message, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan message: %w", err)
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list messages: %w", err)
	}
	return messages, nil
}

// LoadCheckpoint implements compaction.CheckpointStore.
func (s *Store) LoadCheckpoint(ctx context.Context, sess session.Session) (compaction.Checkpoint, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return compaction.Checkpoint{}, false, err
	}
	if err := sess.Validate(); err != nil {
		return compaction.Checkpoint{}, false, err
	}

	var (
		rawOffset     int
		prefixHash    string
		formatVersion int
		rawMessages   string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT raw_offset, prefix_hash, format_version, messages
		FROM compaction_checkpoints
		WHERE thread_id = ?`, sess.ID,
	).Scan(&rawOffset, &prefixHash, &formatVersion, &rawMessages)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return compaction.Checkpoint{}, false, nil
		}
		return compaction.Checkpoint{}, false, fmt.Errorf("sqlite: load compaction checkpoint: %w", err)
	}
	if formatVersion != llm.FormatVersion {
		return compaction.Checkpoint{}, false, fmt.Errorf("%w: got %d, want %d",
			llm.ErrUnsupportedFormatVersion, formatVersion, llm.FormatVersion)
	}

	var encoded []json.RawMessage
	if err := json.Unmarshal([]byte(rawMessages), &encoded); err != nil {
		return compaction.Checkpoint{}, false, fmt.Errorf("sqlite: decode compaction checkpoint: %w", err)
	}
	messages := make([]llm.Message, 0, len(encoded))
	for i, raw := range encoded {
		msg, err := llm.UnmarshalMessage(raw)
		if err != nil {
			return compaction.Checkpoint{}, false, fmt.Errorf("sqlite: decode compaction checkpoint message %d: %w", i, err)
		}
		messages = append(messages, msg)
	}
	return compaction.Checkpoint{
		Offset:     rawOffset,
		PrefixHash: prefixHash,
		Messages:   messages,
	}, true, nil
}

// SaveCheckpoint implements compaction.CheckpointStore.
func (s *Store) SaveCheckpoint(ctx context.Context, sess session.Session, cp compaction.Checkpoint) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sess.Validate(); err != nil {
		return err
	}
	if err := validateCheckpoint(cp); err != nil {
		return err
	}

	encoded := make([]json.RawMessage, 0, len(cp.Messages))
	for i := range cp.Messages {
		raw, err := llm.MarshalMessage(cp.Messages[i])
		if err != nil {
			return fmt.Errorf("sqlite: encode compaction checkpoint message %d: %w", i, err)
		}
		encoded = append(encoded, json.RawMessage(raw))
	}
	payload, err := json.Marshal(encoded)
	if err != nil {
		return fmt.Errorf("sqlite: marshal compaction checkpoint: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin save compaction checkpoint: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM threads WHERE id = ?`, sess.ID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.ErrThreadNotFound
		}
		return fmt.Errorf("sqlite: find thread for checkpoint: %w", err)
	}

	now := formatTime(time.Now().UTC())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO compaction_checkpoints (thread_id, raw_offset, prefix_hash, format_version, messages, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id) DO UPDATE SET
			raw_offset = excluded.raw_offset,
			prefix_hash = excluded.prefix_hash,
			format_version = excluded.format_version,
			messages = excluded.messages,
			updated_at = excluded.updated_at`,
		sess.ID, cp.Offset, cp.PrefixHash, llm.FormatVersion, string(payload), now,
	); err != nil {
		return fmt.Errorf("sqlite: save compaction checkpoint: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, now, sess.ID); err != nil {
		return fmt.Errorf("sqlite: touch thread for checkpoint: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit compaction checkpoint: %w", err)
	}
	return nil
}

func validateCheckpoint(cp compaction.Checkpoint) error {
	if cp.Offset <= 0 {
		return fmt.Errorf("%w: offset must be positive, got %d", compaction.ErrInvalidCheckpoint, cp.Offset)
	}
	if len(cp.Messages) == 0 {
		return fmt.Errorf("%w: empty messages", compaction.ErrInvalidCheckpoint)
	}
	for i := range cp.Messages {
		for j, part := range cp.Messages[i].Content {
			if isNilPart(part) {
				return fmt.Errorf("%w: message %d content[%d]: nil part", compaction.ErrInvalidCheckpoint, i, j)
			}
			if result, ok := part.(*llm.ToolResultPart); ok {
				for k, nested := range result.Content {
					if isNilPart(nested) {
						return fmt.Errorf("%w: message %d content[%d] tool result content[%d]: nil part", compaction.ErrInvalidCheckpoint, i, j, k)
					}
				}
			}
		}
	}
	if err := llm.ValidateTranscript(cp.Messages); err != nil {
		return fmt.Errorf("%w: %w", compaction.ErrInvalidCheckpoint, err)
	}
	if last := cp.Messages[len(cp.Messages)-1]; last.Role == llm.RoleAssistant {
		for _, call := range last.ToolCalls() {
			switch call.EffectiveKind() {
			case llm.ToolKindFunction, llm.ToolKindCustom, llm.ToolKindMCP:
				return fmt.Errorf("%w: unresolved trailing tool call %q", compaction.ErrInvalidCheckpoint, call.CallID)
			}
		}
	}
	return nil
}

func isNilPart(part llm.Part) bool {
	if part == nil {
		return true
	}
	v := reflect.ValueOf(part)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// Close implements app.Store.
func (s *Store) Close() error {
	return s.db.Close()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanThread(row scanner) (*app.Thread, error) {
	var (
		thread            app.Thread
		accessMode        string
		additionalDirs    string
		reasoningLevel    string
		collaborationMode string
		createdAt         string
		updatedAt         string
	)
	if err := row.Scan(
		&thread.ID, &thread.Title, &thread.Provider, &thread.Model, &accessMode,
		&thread.Cwd, &additionalDirs, &reasoningLevel, &collaborationMode,
		&thread.ParentThreadID, &thread.SubagentProfile, &thread.SubagentDescription, &thread.SubagentBranch,
		&createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	dirs, err := decodeStringList(additionalDirs)
	if err != nil {
		return nil, err
	}
	thread.AdditionalDirs = dirs
	thread.AccessMode = app.AccessMode(accessMode)
	thread.ReasoningLevel = llm.ReasoningLevel(reasoningLevel)
	thread.CollaborationMode = app.CollaborationMode(collaborationMode)
	thread.CreatedAt = parseTime(createdAt)
	thread.UpdatedAt = parseTime(updatedAt)
	return &thread, nil
}

func scanMessage(row scanner) (*app.Message, error) {
	var (
		message       app.Message
		formatVersion int
		payload       string
		createdAt     string
	)
	if err := row.Scan(
		&message.ID, &message.ThreadID, &formatVersion, &payload, &createdAt,
	); err != nil {
		return nil, err
	}
	if formatVersion != llm.FormatVersion {
		return nil, fmt.Errorf("%w: got %d, want %d",
			llm.ErrUnsupportedFormatVersion, formatVersion, llm.FormatVersion)
	}
	decoded, err := llm.UnmarshalMessage([]byte(payload))
	if err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}
	message.Payload = decoded
	message.CreatedAt = parseTime(createdAt)
	return &message, nil
}

func encodeStringList(values []string) string {
	if len(values) == 0 {
		return ""
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func decodeStringList(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("decode additional directories: %w", err)
	}
	return values, nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(timeLayout)
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(timeLayout, raw); err == nil {
		return parsed.UTC()
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}
