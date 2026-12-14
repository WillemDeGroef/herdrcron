// Package store keeps the herdrcron daemon state in SQLite: one row per run
// in table runs, per task scheduling state in table task_state, the global
// pauses in table global_pause, the fires that wait for a run to end or for a
// free slot in table queued_fires, the ended runs whose tab may still be
// open on their target in table pending_cleanups, and the tab creates that
// got no answer in table lost_creates.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
	_ "modernc.org/sqlite" // Registers the "sqlite" database/sql driver.
)

// Trigger values: why a run started.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
	TriggerCatchUp  = "catch_up"
)

// Run status values.
const (
	StatusStarting        = "starting"
	StatusRunning         = "running"
	StatusBlocked         = "blocked"
	StatusDone            = "done"
	StatusFailed          = "failed"
	StatusTimeout         = "timeout"
	StatusStopped         = "stopped"
	StatusLost            = "lost" // The pane no longer exists.
	StatusHostUnreachable = "host_unreachable"
	// StatusDropped: a fire that waited in queued_fires and was discarded
	// before it started. The row never was a run: it has no herdr ids, it
	// starts and ends at the time of the drop, and its exit reason says why.
	StatusDropped = "dropped"
)

// ErrNotFound is returned, wrapped, when a requested row does not exist.
var ErrNotFound = errors.New("not found")

// schemaVersion is stored in PRAGMA user_version so later versions can
// migrate the schema.
const schemaVersion = 4

// schema creates the tables if they are missing.
const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id              TEXT PRIMARY KEY,
	task_id         TEXT NOT NULL,
	target          TEXT NOT NULL,
	trigger         TEXT NOT NULL,
	scheduled_at    TIMESTAMP,
	started_at      TIMESTAMP NOT NULL,
	ended_at        TIMESTAMP,
	status          TEXT NOT NULL,
	herdr_workspace TEXT,
	herdr_tab       TEXT,
	herdr_pane      TEXT,
	herdr_terminal  TEXT,
	exit_reason     TEXT,
	output_tail     TEXT,
	blocked_since   TIMESTAMP -- since schema version 4
);
CREATE INDEX IF NOT EXISTS runs_task_started ON runs (task_id, started_at);
CREATE TABLE IF NOT EXISTS task_state (
	task_id      TEXT PRIMARY KEY,
	last_run_id  TEXT,
	next_fire_at TIMESTAMP,
	last_fire_at TIMESTAMP
);
CREATE TABLE IF NOT EXISTS global_pause (
	target TEXT PRIMARY KEY -- "" means all targets.
);
-- queued_fires is created on every open, including a database whose
-- user_version is already current. It is not part of a schemaVersion bump,
-- so a later upgrade that only alters older versions still creates it.
CREATE TABLE IF NOT EXISTS queued_fires (
	id           INTEGER PRIMARY KEY AUTOINCREMENT, -- queue order
	task_id      TEXT NOT NULL,
	target       TEXT NOT NULL,
	trigger      TEXT NOT NULL,
	scheduled_at TIMESTAMP,
	pending      INTEGER NOT NULL -- 1: waits for the task's active run.
);
CREATE TABLE IF NOT EXISTS pending_cleanups (
	run_id        TEXT PRIMARY KEY, -- An ended run whose tab may still be open.
	-- How far the cleanup got (since schema version 3), see PendingCleanup.
	closing       INTEGER NOT NULL DEFAULT 0,
	pane_replaced INTEGER NOT NULL DEFAULT 0,
	output_tail   TEXT
);
`

// Store is the daemon's SQLite database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
}

// Run is one execution of a task.
type Run struct {
	ID             string // ULID, see NewRunID.
	TaskID         string
	Target         string    // Target name at start time.
	Trigger        string    // One of the Trigger values.
	ScheduledAt    time.Time // Planned fire time; zero for manual runs.
	StartedAt      time.Time
	EndedAt        time.Time // Zero while the run is active.
	Status         string    // One of the Status values.
	HerdrWorkspace string
	HerdrTab       string
	HerdrPane      string
	// HerdrTerminal is the pane's terminal_id at launch. herdr reuses pane
	// ids when a restarted server restores its session; the terminal id
	// tells the run's pane from the shell that replaced it. Empty for runs
	// stored before schema version 2.
	HerdrTerminal string
	ExitReason    string // Short human text, for example "timeout after 2h".
	OutputTail    string // Last lines of pane output at the end of the run.
	// BlockedSince is when the run entered blocked, for its blocked_grace
	// clock; zero when it is not blocked. Stored so a restarted daemon
	// keeps the clock. Zero for runs stored before schema version 4.
	BlockedSince time.Time
}

// Open opens the database at path, creating the file and tables if missing.
// The parent directory must exist.
func Open(path string) (*Store, error) {
	// Pragmas go in the DSN so every connection database/sql opens gets them.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// One connection: SQLite has one writer anyway, and this avoids
	// SQLITE_BUSY between connections of the same process.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// migrate creates the tables, upgrades an older schema, and refuses a database written by a newer
// schema.
func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema version %d is newer than this herdrcron (%d)", version, schemaVersion)
	}
	if _, err := db.Exec(schema + lostCreatesSchema); err != nil {
		return err
	}
	// Version 2 added runs.herdr_terminal. CREATE TABLE IF NOT EXISTS
	// leaves an older table as it was: version 1, or version 0 when a
	// daemon died after creating the table and before writing
	// user_version. A fresh database is also version 0; its CREATE
	// already added the column.
	// The column is looked up, not assumed missing: a daemon that died
	// between the ALTER and the version write must still open.
	if version < 2 {
		if err := addColumn(db, "runs", "herdr_terminal", "TEXT"); err != nil {
			return err
		}
	}
	// Version 3 added the progress columns of pending_cleanups, in the same
	// way.
	if version < 3 {
		for _, c := range [][2]string{
			{"closing", "INTEGER NOT NULL DEFAULT 0"},
			{"pane_replaced", "INTEGER NOT NULL DEFAULT 0"},
			{"output_tail", "TEXT"},
		} {
			if err := addColumn(db, "pending_cleanups", c[0], c[1]); err != nil {
				return err
			}
		}
	}
	// Version 4 added runs.blocked_since, in the same way.
	if version < 4 {
		if err := addColumn(db, "runs", "blocked_since", "TIMESTAMP"); err != nil {
			return err
		}
	}
	_, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
	return err
}

// addColumn adds the column to the table unless it is already there.
func addColumn(db *sql.DB, table, column, decl string) error {
	var n int
	err := db.QueryRow("SELECT count(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&n)
	if err != nil || n > 0 {
		return err
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + decl)
	return err
}

// Close closes the database.
func (s *Store) Close() error {
	return s.db.Close()
}

// NewRunID returns a new ULID with timestamp t. It is safe for concurrent use.
func NewRunID(t time.Time) string {
	return ulid.MustNew(ulid.Timestamp(t), rand.Reader).String()
}

const runColumns = `id, task_id, target, trigger, scheduled_at, started_at,
	ended_at, status, herdr_workspace, herdr_tab, herdr_pane, herdr_terminal,
	exit_reason, output_tail, blocked_since`

// execer is the part of *sql.DB and *sql.Tx that writes need.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// InsertRun adds a new run. r.ID must be set.
func (s *Store) InsertRun(ctx context.Context, r Run) error {
	return insertRun(ctx, s.db, r)
}

func insertRun(ctx context.Context, db execer, r Run) error {
	if r.ID == "" {
		return errors.New("insert run: empty id")
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO runs (`+runColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.TaskID, r.Target, r.Trigger, timeValue(r.ScheduledAt),
		timeValue(r.StartedAt), timeValue(r.EndedAt), r.Status,
		r.HerdrWorkspace, r.HerdrTab, r.HerdrPane, r.HerdrTerminal, r.ExitReason, r.OutputTail,
		timeValue(r.BlockedSince))
	if err != nil {
		return fmt.Errorf("insert run %s: %w", r.ID, err)
	}
	return nil
}

// GetRun returns the run with the given id. The error wraps ErrNotFound if
// there is none.
func (s *Store) GetRun(ctx context.Context, id string) (Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Run{}, fmt.Errorf("get run %s: %w", id, err)
	}
	return r, nil
}

// scanner is a *sql.Row or *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// scanRun reads one row selected with runColumns.
func scanRun(sc scanner) (Run, error) {
	var (
		r                         Run
		scheduled, started, ended sql.NullString
		blockedSince              sql.NullString
		workspace, tab, pane      sql.NullString
		terminal                  sql.NullString
		exitReason, outputTail    sql.NullString
	)
	err := sc.Scan(&r.ID, &r.TaskID, &r.Target, &r.Trigger, &scheduled,
		&started, &ended, &r.Status, &workspace, &tab, &pane, &terminal,
		&exitReason, &outputTail, &blockedSince)
	if err != nil {
		return Run{}, err
	}
	r.HerdrWorkspace, r.HerdrTab, r.HerdrPane = workspace.String, tab.String, pane.String
	r.HerdrTerminal = terminal.String
	r.ExitReason, r.OutputTail = exitReason.String, outputTail.String
	if r.ScheduledAt, err = parseTime(scheduled); err != nil {
		return Run{}, err
	}
	if r.StartedAt, err = parseTime(started); err != nil {
		return Run{}, err
	}
	if r.EndedAt, err = parseTime(ended); err != nil {
		return Run{}, err
	}
	if r.BlockedSince, err = parseTime(blockedSince); err != nil {
		return Run{}, err
	}
	return r, nil
}

// timeValue converts t to its stored form: UTC RFC 3339 text with
// nanoseconds, or NULL for the zero time. The text sorts in time order.
func timeValue(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(t), Valid: true}
}

// formatTime renders t as stored. The fixed nine digit fraction keeps
// lexical order equal to time order.
func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// timeLayout is RFC 3339 with a fixed width fraction. time.RFC3339Nano
// drops trailing zeros, which would break lexical ordering.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// parseTime reads a stored time; NULL gives the zero time.
func parseTime(v sql.NullString) (time.Time, error) {
	if !v.Valid {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", v.String, err)
	}
	return t.UTC(), nil
}

// UpdateRun stores every field of r except ID and TaskID, for the run with
// id r.ID. The error wraps ErrNotFound if there is no such run.
func (s *Store) UpdateRun(ctx context.Context, r Run) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET
		target = ?, trigger = ?, scheduled_at = ?, started_at = ?,
		ended_at = ?, status = ?, herdr_workspace = ?, herdr_tab = ?,
		herdr_pane = ?, herdr_terminal = ?, exit_reason = ?, output_tail = ?,
		blocked_since = ?
		WHERE id = ?`,
		r.Target, r.Trigger, timeValue(r.ScheduledAt), timeValue(r.StartedAt),
		timeValue(r.EndedAt), r.Status, r.HerdrWorkspace, r.HerdrTab,
		r.HerdrPane, r.HerdrTerminal, r.ExitReason, r.OutputTail,
		timeValue(r.BlockedSince), r.ID)
	if err != nil {
		return fmt.Errorf("update run %s: %w", r.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update run %s: %w", r.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("update run %s: %w", r.ID, ErrNotFound)
	}
	return nil
}

// ListRuns returns runs newest first. An empty taskID means all tasks. A
// limit of zero or less means no limit.
func (s *Store) ListRuns(ctx context.Context, taskID string, limit int) ([]Run, error) {
	query := `SELECT ` + runColumns + ` FROM runs`
	var args []any
	if taskID != "" {
		query += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY started_at DESC, id DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	runs, err := s.queryRuns(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	return runs, nil
}

// ListOpenRuns returns every run that has not ended (no ended_at), oldest
// first. The daemon recovers them at start.
func (s *Store) ListOpenRuns(ctx context.Context) ([]Run, error) {
	runs, err := s.queryRuns(ctx, `SELECT `+runColumns+` FROM runs
		WHERE ended_at IS NULL ORDER BY started_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list open runs: %w", err)
	}
	return runs, nil
}

// SetPendingCleanup records (pending true) or clears that the run ended
// while its target was unreachable, so its tab may still be open there.
func (s *Store) SetPendingCleanup(ctx context.Context, runID string, pending bool) error {
	query := `INSERT OR IGNORE INTO pending_cleanups (run_id) VALUES (?)`
	if !pending {
		query = `DELETE FROM pending_cleanups WHERE run_id = ?`
	}
	if _, err := s.db.ExecContext(ctx, query, runID); err != nil {
		return fmt.Errorf("set pending cleanup of run %s: %w", runID, err)
	}
	return nil
}

// PendingCleanup is an ended run whose stop could not reach its target, and
// how far a later try to finish that stop got.
type PendingCleanup struct {
	Run
	// Closing is set just before the cleanup closes the run's tab. If the
	// daemon dies before it stores the outcome, the next daemon knows that
	// the stop keys were sent and that a missing tab was closed by it.
	Closing bool
	// PaneReplaced: the cleanup found a new shell under the run's pane id
	// and sent it no keys. Only meaningful with Closing.
	PaneReplaced bool
	// Tail is the pane output the cleanup read before closing the tab.
	// Only meaningful with Closing.
	Tail string
}

// MarkCleanupClosing records that the pending cleanup of the run is about
// to close the run's tab (see PendingCleanup). It does nothing for a run
// without a pending cleanup.
func (s *Store) MarkCleanupClosing(ctx context.Context, runID string, paneReplaced bool, tail string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pending_cleanups
		SET closing = 1, pane_replaced = ?, output_tail = ? WHERE run_id = ?`, paneReplaced, tail, runID)
	if err != nil {
		return fmt.Errorf("mark cleanup of run %s closing: %w", runID, err)
	}
	return nil
}

// ListPendingCleanups returns the pending cleanups, oldest run first.
func (s *Store) ListPendingCleanups(ctx context.Context) ([]PendingCleanup, error) {
	cleanups, err := s.listPendingCleanups(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending cleanups: %w", err)
	}
	return cleanups, nil
}

func (s *Store) listPendingCleanups(ctx context.Context) ([]PendingCleanup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id, closing, pane_replaced, output_tail FROM pending_cleanups`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	progress := map[string]PendingCleanup{}
	for rows.Next() {
		var (
			id   string
			c    PendingCleanup
			tail sql.NullString
		)
		if err := rows.Scan(&id, &c.Closing, &c.PaneReplaced, &tail); err != nil {
			return nil, err
		}
		c.Tail = tail.String
		progress[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Closed before the next query: the store has one connection.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	runs, err := s.queryRuns(ctx, `SELECT `+runColumns+` FROM runs
		WHERE id IN (SELECT run_id FROM pending_cleanups) ORDER BY started_at, id`)
	if err != nil {
		return nil, err
	}
	cleanups := make([]PendingCleanup, 0, len(runs))
	for _, run := range runs {
		c := progress[run.ID] // zero for a cleanup recorded in between
		c.Run = run
		cleanups = append(cleanups, c)
	}
	return cleanups, nil
}

// queryRuns runs a query that selects runColumns.
func (s *Store) queryRuns(ctx context.Context, query string, args ...any) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var runs []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// LastRun returns the newest run of the task by start time. ok is false if
// the task has no runs.
func (s *Store) LastRun(ctx context.Context, taskID string) (r Run, ok bool, err error) {
	if taskID == "" {
		return Run{}, false, errors.New("last run: empty task id")
	}
	runs, err := s.ListRuns(ctx, taskID, 1)
	if err != nil {
		return Run{}, false, fmt.Errorf("last run of %s: %w", taskID, err)
	}
	if len(runs) == 0 {
		return Run{}, false, nil
	}
	return runs[0], true, nil
}

// LastNonManualRun returns the newest run whose trigger is not manual, by
// start time. ok is false if every run is manual or there are none.
// Catch-up after a target outage uses this so a newer "run now" does not
// hide a host_unreachable scheduled fire. A dropped queued fire is skipped
// for the same reason: it never ran.
func (s *Store) LastNonManualRun(ctx context.Context, taskID string) (r Run, ok bool, err error) {
	if taskID == "" {
		return Run{}, false, errors.New("last non-manual run: empty task id")
	}
	runs, err := s.ListRuns(ctx, taskID, 0)
	if err != nil {
		return Run{}, false, fmt.Errorf("last non-manual run of %s: %w", taskID, err)
	}
	for _, run := range runs {
		if run.Trigger != TriggerManual && run.Status != StatusDropped {
			return run, true, nil
		}
	}
	return Run{}, false, nil
}

// TaskState is the scheduling state the daemon keeps per task.
type TaskState struct {
	TaskID     string
	LastRunID  string    // Empty if the task never ran.
	NextFireAt time.Time // Zero if no fire is planned.
	LastFireAt time.Time // Zero if the task never fired.
}

// PutTaskState inserts or replaces the state of st.TaskID.
func (s *Store) PutTaskState(ctx context.Context, st TaskState) error {
	if st.TaskID == "" {
		return errors.New("put task state: empty task id")
	}
	lastRun := sql.NullString{String: st.LastRunID, Valid: st.LastRunID != ""}
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_state
		(task_id, last_run_id, next_fire_at, last_fire_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (task_id) DO UPDATE SET
		last_run_id = excluded.last_run_id,
		next_fire_at = excluded.next_fire_at,
		last_fire_at = excluded.last_fire_at`,
		st.TaskID, lastRun, timeValue(st.NextFireAt), timeValue(st.LastFireAt))
	if err != nil {
		return fmt.Errorf("put task state %s: %w", st.TaskID, err)
	}
	return nil
}

// SetNextFire sets the task's next_fire_at (zero: none) and keeps the rest
// of its state.
func (s *Store) SetNextFire(ctx context.Context, taskID string, next time.Time) error {
	if taskID == "" {
		return errors.New("set next fire: empty task id")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_state (task_id, next_fire_at) VALUES (?, ?)
		ON CONFLICT (task_id) DO UPDATE SET next_fire_at = excluded.next_fire_at`,
		taskID, timeValue(next))
	if err != nil {
		return fmt.Errorf("set next fire %s: %w", taskID, err)
	}
	return nil
}

// RecordFire sets the task's last_run_id and last_fire_at and keeps its
// next_fire_at.
func (s *Store) RecordFire(ctx context.Context, taskID, runID string, firedAt time.Time) error {
	if taskID == "" {
		return errors.New("record fire: empty task id")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO task_state (task_id, last_run_id, last_fire_at) VALUES (?, ?, ?)
		ON CONFLICT (task_id) DO UPDATE SET
		last_run_id = excluded.last_run_id, last_fire_at = excluded.last_fire_at`,
		taskID, runID, timeValue(firedAt))
	if err != nil {
		return fmt.Errorf("record fire %s: %w", taskID, err)
	}
	return nil
}

// GetTaskState returns the state of the task. ok is false if none is stored.
func (s *Store) GetTaskState(ctx context.Context, taskID string) (st TaskState, ok bool, err error) {
	var lastRun, next, last sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT task_id, last_run_id, next_fire_at,
		last_fire_at FROM task_state WHERE task_id = ?`, taskID).
		Scan(&st.TaskID, &lastRun, &next, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskState{}, false, nil
	}
	if err != nil {
		return TaskState{}, false, fmt.Errorf("get task state %s: %w", taskID, err)
	}
	st.LastRunID = lastRun.String
	if st.NextFireAt, err = parseTime(next); err != nil {
		return TaskState{}, false, fmt.Errorf("get task state %s: %w", taskID, err)
	}
	if st.LastFireAt, err = parseTime(last); err != nil {
		return TaskState{}, false, fmt.Errorf("get task state %s: %w", taskID, err)
	}
	return st, true, nil
}

// DeleteRunsBefore deletes ended runs that started before cutoff and
// returns how many it deleted. Active runs (no end time) and runs with a
// pending cleanup are always kept.
// Task states that pointed at a deleted run lose their last run id.
func (s *Store) DeleteRunsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("delete runs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM runs
		WHERE ended_at IS NOT NULL AND started_at < ?
		AND id NOT IN (SELECT run_id FROM pending_cleanups)`, formatTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("delete runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete runs: %w", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE task_state SET last_run_id = NULL
		WHERE last_run_id IS NOT NULL
		AND last_run_id NOT IN (SELECT id FROM runs)`)
	if err != nil {
		return 0, fmt.Errorf("delete runs: clear last run ids: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("delete runs: %w", err)
	}
	return n, nil
}

// SetGlobalPause pauses (paused true) or resumes every task on target; ""
// means all targets. Resuming "" clears every global pause, the per-target
// ones included.
func (s *Store) SetGlobalPause(ctx context.Context, target string, paused bool) error {
	var err error
	if paused {
		_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO global_pause (target) VALUES (?)`, target)
	} else {
		// Resuming "" deletes every row, the per-target pauses included.
		_, err = s.db.ExecContext(ctx, `DELETE FROM global_pause WHERE ? = '' OR target = ?`, target, target)
	}
	if err != nil {
		return fmt.Errorf("set global pause %q: %w", target, err)
	}
	return nil
}

// GlobalPause returns whether all targets are paused and the paused target
// names, sorted.
func (s *Store) GlobalPause(ctx context.Context) (all bool, targets []string, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT target FROM global_pause ORDER BY target`)
	if err != nil {
		return false, nil, fmt.Errorf("global pause: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return false, nil, fmt.Errorf("global pause: %w", err)
		}
		if target == "" {
			all = true
		} else {
			targets = append(targets, target)
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("global pause: %w", err)
	}
	return all, targets, nil
}

// DeleteTaskState removes the scheduling state of a deleted task. Its runs
// stay.
func (s *Store) DeleteTaskState(ctx context.Context, taskID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM task_state WHERE task_id = ?`, taskID); err != nil {
		return fmt.Errorf("delete task state %s: %w", taskID, err)
	}
	return nil
}

// QueuedFire is a fire the dispatcher has not started yet. The daemon
// stores it so that it survives a restart.
type QueuedFire struct {
	ID          int64 // Set by AddQueuedFire; a higher ID was queued later.
	TaskID      string
	Target      string
	Trigger     string    // One of the Trigger values.
	ScheduledAt time.Time // Planned fire time; zero for manual fires.
	// Pending: the fire waits for the task's active run to end (overlap
	// queue). Otherwise it waits in its target's max_parallel queue.
	Pending bool
}

// AddQueuedFire stores f at the end of the queue and returns its ID. f.ID
// is ignored.
func (s *Store) AddQueuedFire(ctx context.Context, f QueuedFire) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO queued_fires
		(task_id, target, trigger, scheduled_at, pending) VALUES (?, ?, ?, ?, ?)`,
		f.TaskID, f.Target, f.Trigger, timeValue(f.ScheduledAt), f.Pending)
	if err != nil {
		return 0, fmt.Errorf("add queued fire of %s: %w", f.TaskID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("add queued fire of %s: %w", f.TaskID, err)
	}
	return id, nil
}

// ReleaseQueuedFire moves a pending fire to the end of the queue and
// clears its pending mark, in one transaction. It returns the fire's new
// ID. The error wraps ErrNotFound if there is no such fire.
func (s *Store) ReleaseQueuedFire(ctx context.Context, id int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `INSERT INTO queued_fires
		(task_id, target, trigger, scheduled_at, pending)
		SELECT task_id, target, trigger, scheduled_at, 0 FROM queued_fires WHERE id = ?`, id)
	if err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	} else if n == 0 {
		return 0, fmt.Errorf("queued fire %d: %w", id, ErrNotFound)
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_fires WHERE id = ?`, id); err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("release queued fire %d: %w", id, err)
	}
	return newID, nil
}

// DeleteQueuedFire removes a queued fire that is starting. A fire that does
// not exist is not an error.
func (s *Store) DeleteQueuedFire(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM queued_fires WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete queued fire %d: %w", id, err)
	}
	return nil
}

// DropQueuedFire removes the queued fire id, which will not run, and adds
// r, the ended row that shows the drop in the task's history. Both happen
// in one transaction, so a fire is never gone without its row and a row is
// never written for a fire that still waits. id 0 is a fire that was not
// stored: only r is added. A fire that no longer exists is not an error.
func (s *Store) DropQueuedFire(ctx context.Context, id int64, r Run) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("drop queued fire %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	if id != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM queued_fires WHERE id = ?`, id); err != nil {
			return fmt.Errorf("drop queued fire %d: %w", id, err)
		}
	}
	if err := insertRun(ctx, tx, r); err != nil {
		return fmt.Errorf("drop queued fire %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("drop queued fire %d: %w", id, err)
	}
	return nil
}

// ListQueuedFires returns the queued fires in queue order, oldest first.
func (s *Store) ListQueuedFires(ctx context.Context) ([]QueuedFire, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, target, trigger,
		scheduled_at, pending FROM queued_fires ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list queued fires: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var fires []QueuedFire
	for rows.Next() {
		var (
			f         QueuedFire
			scheduled sql.NullString
		)
		if err := rows.Scan(&f.ID, &f.TaskID, &f.Target, &f.Trigger, &scheduled, &f.Pending); err != nil {
			return nil, fmt.Errorf("list queued fires: %w", err)
		}
		if f.ScheduledAt, err = parseTime(scheduled); err != nil {
			return nil, fmt.Errorf("list queued fires: %w", err)
		}
		fires = append(fires, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list queued fires: %w", err)
	}
	return fires, nil
}
