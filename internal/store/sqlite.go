package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	sessionColumns       = "id, agent_id, routine_id, thread_id, trigger_kind, handoff_mode, status, snapshot_json, harness, model, native_session_id, workdir, lane_branch, workspace_mode, pgid, prompt, summary, error, exit_code, input_tokens, output_tokens, cost_usd, turns, duration_ms, post_check_passed, pr_url, rating, feedback_note, log_path, reply_channel, created_at, started_at, finished_at, outcome, outcome_detail"
	questionColumns      = "id, session_id, agent_id, status, body, options_json, answer, external_id, delivery_status, delivery_attempts, next_delivery_at, delivery_error, approval_json, created_at, answered_at"
	notificationColumns  = "id, session_id, agent_id, source, delivery_status, delivery_attempts, next_delivery_at, delivery_error, body, external_id, created_at"
	outboundReplyColumns = "id, session_id, agent_id, body, delivery_status, delivery_attempts, next_delivery_at, delivery_error, external_id, created_at"
	runtimeColumns       = "agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at"
	oneShotColumns       = "id, agent_id, routine_id, prompt_override, run_at, status, session_id, created_at"

	failedNotificationsWindow = 24 * time.Hour
)

// HealthDBCounts holds lightweight health counters fetched in a single read pass.
type HealthDBCounts struct {
	RunningSessions     int
	ParkedSessions      int
	PendingQuestions    int
	TrippedCircuits     int
	FailedNotifications int
	LastOpsCompletedAt  *fleet.Timestamp
	WatchdogState       *fleet.OpsWatchdogState
}

// Database owns the single-connection WAL SQLite pool and exposes typed persistence methods.
type Database struct {
	db *sql.DB
}

// OpenDB opens or creates a WAL SQLite database at path with owner-only permissions.
func OpenDB(path string) (*Database, error) {
	if parent := filepath.Dir(path); parent != "" && parent != "." {
		if err := EnsureOwnerDir(parent); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fleet.Forbidden("refusing to open symlinked database " + path)
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fleet.IOErr("resolving database path "+path, err)
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_txlock", "immediate")
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(absPath), RawQuery: q.Encode()}).String()

	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, sqlErr(err)
	}
	sqldb.SetMaxOpenConns(1)
	sqldb.SetMaxIdleConns(1)
	sqldb.SetConnMaxLifetime(0)
	sqldb.SetConnMaxIdleTime(0)

	ctx := context.Background()
	if err := sqldb.PingContext(ctx); err != nil {
		_ = sqldb.Close()
		return nil, sqlErr(err)
	}
	_ = os.Chmod(absPath, 0o600)

	if err := migrateDB(ctx, sqldb); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := absPath + suffix
		if _, statErr := os.Lstat(sidecar); statErr == nil {
			_ = os.Chmod(sidecar, 0o600)
		}
	}
	return &Database{db: sqldb}, nil
}

// OpenInMemoryDB opens an isolated in-memory SQLite database migrated to the current schema.
func OpenInMemoryDB() (*Database, error) {
	q := url.Values{}
	q.Set("mode", "memory")
	q.Set("cache", "shared")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_txlock", "immediate")
	dsn := fmt.Sprintf("file:fleet_mem_%s?%s", strings.ReplaceAll(uuid.NewString(), "-", ""), q.Encode())

	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, sqlErr(err)
	}
	sqldb.SetMaxOpenConns(1)
	sqldb.SetMaxIdleConns(1)
	sqldb.SetConnMaxLifetime(0)
	sqldb.SetConnMaxIdleTime(0)

	ctx := context.Background()
	if err := migrateDB(ctx, sqldb); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	return &Database{db: sqldb}, nil
}

// Close closes the underlying SQLite connection.
func (d *Database) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	return d.db.Close()
}

func (d *Database) GetTelegramOffset(ctx context.Context) (int64, error) {
	var offset int64
	err := d.db.QueryRowContext(ctx, "SELECT last_update_id FROM telegram_state WHERE id = 1").Scan(&offset)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, sqlErr(err)
	}
	return offset, nil
}

func (d *Database) SetTelegramOffset(ctx context.Context, offset int64) error {
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO telegram_state (id, last_update_id) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET last_update_id = MAX(last_update_id, excluded.last_update_id)
	`, offset)
	return sqlErr(err)
}

func (d *Database) GetOpsWatchdogState(ctx context.Context) (*fleet.OpsWatchdogState, error) {
	row := d.db.QueryRowContext(ctx, `
		SELECT consecutive_alerts, last_alert_at, next_alert_at, last_reason, last_ok_at, updated_at
		FROM ops_watchdog_state WHERE id = 1
	`)
	var alerts int64
	var lastAlert, nextAlert, lastReason, lastOK sql.NullString
	var updatedStr string
	err := row.Scan(&alerts, &lastAlert, &nextAlert, &lastReason, &lastOK, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, sqlErr(err)
	}
	st := &fleet.OpsWatchdogState{
		ConsecutiveAlerts: clampUint32(alerts),
	}
	if lastAlert.Valid {
		ts, err := fleet.ParseTimestamp(lastAlert.String)
		if err != nil {
			return nil, fleet.StoreErr("invalid watchdog last_alert_at", err)
		}
		st.LastAlertAt = &ts
	}
	if nextAlert.Valid {
		ts, err := fleet.ParseTimestamp(nextAlert.String)
		if err != nil {
			return nil, fleet.StoreErr("invalid watchdog next_alert_at", err)
		}
		st.NextAlertAt = &ts
	}
	if lastReason.Valid {
		v := lastReason.String
		st.LastReason = &v
	}
	if lastOK.Valid {
		ts, err := fleet.ParseTimestamp(lastOK.String)
		if err != nil {
			return nil, fleet.StoreErr("invalid watchdog last_ok_at", err)
		}
		st.LastOKAt = &ts
	}
	upd, err := fleet.ParseTimestamp(updatedStr)
	if err != nil {
		return nil, fleet.StoreErr("invalid watchdog updated_at", err)
	}
	st.UpdatedAt = upd
	return st, nil
}

func (d *Database) SaveOpsWatchdogState(ctx context.Context, state fleet.OpsWatchdogState) error {
	var lastAlert, nextAlert, lastOK any
	if state.LastAlertAt != nil {
		lastAlert = *state.LastAlertAt
	}
	if state.NextAlertAt != nil {
		nextAlert = *state.NextAlertAt
	}
	if state.LastOKAt != nil {
		lastOK = *state.LastOKAt
	}
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO ops_watchdog_state
			(id, consecutive_alerts, last_alert_at, next_alert_at, last_reason, last_ok_at, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			consecutive_alerts = excluded.consecutive_alerts,
			last_alert_at = excluded.last_alert_at,
			next_alert_at = excluded.next_alert_at,
			last_reason = excluded.last_reason,
			last_ok_at = excluded.last_ok_at,
			updated_at = excluded.updated_at
	`, int64(state.ConsecutiveAlerts), lastAlert, nextAlert, state.LastReason, lastOK, state.UpdatedAt)
	return sqlErr(err)
}

func (d *Database) CollectHealthCounts(ctx context.Context, opsAgentID *fleet.AgentID) (HealthDBCounts, error) {
	running, parked, err := d.CountSessionsByStatus(ctx)
	if err != nil {
		return HealthDBCounts{}, err
	}
	pendingQuestions, err := queryCount(ctx, d.db, "SELECT COUNT(*) FROM questions WHERE status = 'pending'")
	if err != nil {
		return HealthDBCounts{}, err
	}
	trippedCircuits, err := queryCount(ctx, d.db, "SELECT COUNT(*) FROM schedule_runtime WHERE schedule_state = 'circuit_tripped'")
	if err != nil {
		return HealthDBCounts{}, err
	}
	var lastOps *fleet.Timestamp
	if opsAgentID != nil {
		var raw sql.NullString
		err := d.db.QueryRowContext(ctx, `
			SELECT COALESCE(finished_at, created_at)
			FROM sessions
			WHERE agent_id = ? AND (status = 'completed' OR (status='skipped' AND outcome IN ('healthy','no_work')))
			ORDER BY COALESCE(finished_at, created_at) DESC
			LIMIT 1
		`, string(*opsAgentID)).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return HealthDBCounts{}, sqlErr(err)
		}
		if raw.Valid {
			ts, err := fleet.ParseTimestamp(raw.String)
			if err != nil {
				return HealthDBCounts{}, fleet.StoreErr("invalid last_ops_completed_at", err)
			}
			lastOps = &ts
		}
	}
	failedSince := fleet.NewTimestamp(time.Now().UTC().Add(-failedNotificationsWindow))
	failedNotifs, err := queryCount(ctx, d.db,
		"SELECT COUNT(*) FROM notifications WHERE delivery_status = 'failed' AND created_at >= ?",
		failedSince,
	)
	if err != nil {
		return HealthDBCounts{}, err
	}
	wdState, err := d.GetOpsWatchdogState(ctx)
	if err != nil {
		return HealthDBCounts{}, err
	}
	return HealthDBCounts{
		RunningSessions:     running,
		ParkedSessions:      parked,
		PendingQuestions:    pendingQuestions,
		TrippedCircuits:     trippedCircuits,
		FailedNotifications: failedNotifs,
		LastOpsCompletedAt:  lastOps,
		WatchdogState:       wdState,
	}, nil
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type rowScanner interface {
	Scan(dest ...any) error
}

func queryCount(ctx context.Context, q queryer, sqlStr string, args ...any) (int, error) {
	var cnt int64
	if err := q.QueryRowContext(ctx, sqlStr, args...).Scan(&cnt); err != nil {
		return 0, sqlErr(err)
	}
	return int(max(cnt, 0)), nil
}

func clampLimit(limit, fallback, ceiling int) int {
	if limit <= 0 {
		return fallback
	}
	if limit > ceiling {
		return ceiling
	}
	return limit
}

func clampUint32(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func nullStrPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

func nullInt32Ptr(v sql.NullInt32) *int32 {
	if !v.Valid {
		return nil
	}
	n := v.Int32
	return &n
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	n := v.Float64
	return &n
}
