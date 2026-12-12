package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	sessionColumns      = "id, agent_id, routine_id, trigger_kind, handoff_mode, status, snapshot_json, harness, model, native_session_id, workdir, lane_branch, workspace_mode, pgid, prompt, summary, error, exit_code, input_tokens, output_tokens, cost_usd, turns, duration_ms, post_check_passed, pr_url, rating, feedback_note, log_path, created_at, started_at, finished_at"
	questionColumns     = "id, session_id, agent_id, status, body, options_json, answer, external_id, created_at, answered_at"
	notificationColumns = "id, session_id, agent_id, source, delivery_status, delivery_error, body, external_id, created_at"
	runtimeColumns      = "agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at"
	oneShotColumns      = "id, agent_id, routine_id, prompt_override, run_at, status, session_id, created_at"

	failedNotificationsWindow = 24 * time.Hour
)

// NewSession is the input to create a new session row.
type NewSession struct {
	ID            fleet.SessionID
	AgentID       fleet.AgentID
	Trigger       fleet.TriggerKind
	HandoffMode   *fleet.HandoffMode
	Snapshot      fleet.ExecutionSnapshot
	Workdir       string
	LaneBranch    *string
	WorkspaceMode fleet.ResolvedWorkspaceMode
	Prompt        string
	LogPath       string
	OneShotID     *fleet.OneShotID
}

// FinishSessionUpdate applies final or parked outcome fields to a session row.
type FinishSessionUpdate struct {
	Status          fleet.SessionStatus
	NativeSessionID *string
	Summary         *string
	Error           *string
	ExitCode        *int32
	UsageDelta      fleet.UsageDelta
	DurationMS      int64
	PostCheckPassed *bool
	PRURL           *string
}

// NewQuestion creates a pending human question.
type NewQuestion struct {
	ID        fleet.QuestionID
	SessionID *fleet.SessionID
	AgentID   *fleet.AgentID
	Body      string
	Options   []string
}

// NewNotification records an immutable notification.
type NewNotification struct {
	ID             fleet.NotificationID
	SessionID      *fleet.SessionID
	AgentID        *fleet.AgentID
	Source         fleet.NotificationSource
	DeliveryStatus fleet.DeliveryStatus
	DeliveryError  *string
	Body           string
	ExternalID     *string
}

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

// InterruptedSession is returned by RecoverInterruptedSessions during boot crash recovery.
type InterruptedSession struct {
	SessionID     fleet.SessionID
	PGID          *int32
	PGIDStartedAt *int64
}

// OutcomeCircuitResult reports the updated runtime state and whether the circuit just tripped.
type OutcomeCircuitResult struct {
	Runtime      fleet.RuntimeState
	NewlyTripped bool
}

// AgentRosterStats aggregates per-agent roster metadata from SQLite.
type AgentRosterStats struct {
	Runtime         fleet.RuntimeState
	RoutineRuntimes map[fleet.RoutineID]fleet.RuntimeState
	Running         int
	Waiting         int
	LatestSession   *fleet.SessionRecord
	LatestEvents    []fleet.SessionEvent
}

// MemoryFTSDoc is a single document upsert for the derived FTS5 table.
type MemoryFTSDoc struct {
	Path    fleet.RelMemoryPath
	Scope   string
	Content string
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

// OpenInMemoryDB opens an isolated in-memory SQLite database migrated to schema v6.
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

// RecoverInterruptedSessions marks executing sessions from a prior crash as interrupted,
// expires their pending questions, and returns their saved PGIDs for orphan cleanup.
func (d *Database) RecoverInterruptedSessions(ctx context.Context) ([]InterruptedSession, error) {
	now := fleet.Now()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	query := fmt.Sprintf("SELECT id, pgid, pgid_started_at FROM sessions WHERE status IN (%s)", fleet.ExecutingStatusesSQL)
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, sqlErr(err)
	}
	var interrupted []InterruptedSession
	for rows.Next() {
		var rawID string
		var pgid sql.NullInt32
		var startedAt sql.NullInt64
		if err := rows.Scan(&rawID, &pgid, &startedAt); err != nil {
			_ = rows.Close()
			return nil, sqlErr(err)
		}
		sid, err := fleet.ParseSessionID(rawID)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		item := InterruptedSession{SessionID: sid}
		if pgid.Valid {
			v := pgid.Int32
			item.PGID = &v
		}
		if startedAt.Valid {
			v := startedAt.Int64
			item.PGIDStartedAt = &v
		}
		interrupted = append(interrupted, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, sqlErr(err)
	}
	_ = rows.Close()

	updateSQL := fmt.Sprintf(`
		UPDATE sessions
		SET status = 'interrupted',
		    error = COALESCE(error, 'daemon restarted while session was active'),
		    finished_at = COALESCE(finished_at, ?),
		    pgid = NULL,
		    pgid_started_at = NULL
		WHERE status IN (%s)
	`, fleet.ExecutingStatusesSQL)
	if _, err := tx.ExecContext(ctx, updateSQL, now); err != nil {
		return nil, sqlErr(err)
	}
	for _, row := range interrupted {
		if _, err := tx.ExecContext(ctx,
			"UPDATE questions SET status = 'expired' WHERE session_id = ? AND status = 'pending'",
			string(row.SessionID),
		); err != nil {
			return nil, sqlErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, sqlErr(err)
	}
	return interrupted, nil
}

// InsertSession inserts a queued session row and atomically claims any linked one-shot.
func (d *Database) InsertSession(ctx context.Context, req NewSession) (fleet.SessionRecord, error) {
	return d.insertSession(ctx, req, false)
}

// InsertSessionIfIdle atomically verifies the target agent/routine has no executing sessions
// and inserts a new queued session row inside one IMMEDIATE transaction.
func (d *Database) InsertSessionIfIdle(ctx context.Context, req NewSession) (fleet.SessionRecord, error) {
	return d.insertSession(ctx, req, true)
}

func (d *Database) insertSession(ctx context.Context, req NewSession, rejectIfExecuting bool) (fleet.SessionRecord, error) {
	createdAt := fleet.Now()
	routineID := req.Snapshot.RoutineID
	snapBytes, err := json.Marshal(req.Snapshot)
	if err != nil {
		return fleet.SessionRecord{}, fleet.StoreErr("serializing snapshot", err)
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	if rejectIfExecuting {
		var activeCount int64
		if routineID != nil {
			q := fmt.Sprintf(
				"SELECT COUNT(*) FROM sessions WHERE agent_id = ? AND routine_id = ? AND status IN (%s)",
				fleet.ExecutingStatusesSQL,
			)
			err = tx.QueryRowContext(ctx, q, string(req.AgentID), string(*routineID)).Scan(&activeCount)
		} else {
			q := fmt.Sprintf(
				"SELECT COUNT(*) FROM sessions WHERE agent_id = ? AND routine_id IS NULL AND status IN (%s)",
				fleet.ExecutingStatusesSQL,
			)
			err = tx.QueryRowContext(ctx, q, string(req.AgentID)).Scan(&activeCount)
		}
		if err != nil {
			return fleet.SessionRecord{}, sqlErr(err)
		}
		if activeCount > 0 {
			target := fmt.Sprintf("agent '%s'", req.AgentID)
			if routineID != nil {
				target = fmt.Sprintf("routine '%s:%s'", req.AgentID, *routineID)
			}
			return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf(
				"%s already has %d active session(s); skipped per overlap=skip", target, activeCount,
			))
		}
	}

	var routineArg any
	if routineID != nil {
		routineArg = string(*routineID)
	}
	var handoffArg any
	if req.HandoffMode != nil {
		handoffArg = string(*req.HandoffMode)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (
			id, agent_id, routine_id, trigger_kind, handoff_mode, status, snapshot_json,
			harness, model, workdir, lane_branch, workspace_mode, prompt, log_path, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(req.ID),
		string(req.AgentID),
		routineArg,
		string(req.Trigger),
		handoffArg,
		string(fleet.StatusQueued),
		string(snapBytes),
		string(req.Snapshot.Harness),
		req.Snapshot.Model,
		req.Workdir,
		req.LaneBranch,
		string(req.WorkspaceMode),
		req.Prompt,
		req.LogPath,
		createdAt,
	); err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}

	if req.OneShotID != nil {
		res, err := tx.ExecContext(ctx, `
			UPDATE one_shots SET status = 'triggered', session_id = ?
			WHERE id = ? AND status = 'pending'
		`, string(req.ID), string(*req.OneShotID))
		if err != nil {
			return fleet.SessionRecord{}, sqlErr(err)
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf(
				"one-shot '%s' was already claimed or cancelled", *req.OneShotID,
			))
		}
	}

	if err := tx.Commit(); err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}

	return fleet.SessionRecord{
		ID:            req.ID,
		AgentID:       req.AgentID,
		RoutineID:     routineID,
		Trigger:       req.Trigger,
		HandoffMode:   req.HandoffMode,
		Status:        fleet.StatusQueued,
		Snapshot:      req.Snapshot,
		Harness:       req.Snapshot.Harness,
		Model:         req.Snapshot.Model,
		Workdir:       req.Workdir,
		LaneBranch:    req.LaneBranch,
		WorkspaceMode: req.WorkspaceMode,
		Prompt:        req.Prompt,
		LogPath:       req.LogPath,
		CreatedAt:     createdAt,
	}, nil
}

// TransitionSession performs an idempotent CAS state transition on a session.
func (d *Database) TransitionSession(ctx context.Context, id fleet.SessionID, next fleet.SessionStatus, errMsg *string) (fleet.SessionRecord, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	current, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if current.Status == next {
		return current, nil
	}
	if !current.Status.CanTransitionTo(next) {
		return fleet.SessionRecord{}, fleet.InvalidTransition("session", string(id), string(current.Status), string(next))
	}

	now := fleet.Now()
	var finishedAt any
	if next.IsTerminal() {
		finishedAt = now
	}
	var startedAt any
	if next == fleet.StatusRunning {
		startedAt = now
	}
	clearFinished := 0
	if next.IsExecuting() || next.IsParked() {
		clearFinished = 1
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET status = ?,
		    error = COALESCE(?, error),
		    started_at = COALESCE(started_at, ?),
		    finished_at = CASE WHEN ? IS NOT NULL THEN ? ELSE CASE WHEN ? = 1 THEN NULL ELSE finished_at END END
		WHERE id = ? AND status = ?
	`,
		string(next), errMsg, startedAt, finishedAt, finishedAt, clearFinished, string(id), string(current.Status),
	)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf("concurrent status change on session %s", id))
	}
	if next.IsTerminal() {
		if _, err := tx.ExecContext(ctx,
			"UPDATE questions SET status = 'expired' WHERE session_id = ? AND status = 'pending'",
			string(id),
		); err != nil {
			return fleet.SessionRecord{}, sqlErr(err)
		}
	}
	rec, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if err := tx.Commit(); err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	return rec, nil
}

// MarkSessionRunning atomically transitions a session into Running with resolved workspace details.
func (d *Database) MarkSessionRunning(
	ctx context.Context,
	id fleet.SessionID,
	workdir string,
	laneBranch *string,
	workspaceMode fleet.ResolvedWorkspaceMode,
) (fleet.SessionRecord, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	current, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if !current.Status.CanTransitionTo(fleet.StatusRunning) {
		return fleet.SessionRecord{}, fleet.InvalidTransition("session", string(id), string(current.Status), string(fleet.StatusRunning))
	}

	now := fleet.Now()
	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET status = 'running',
		    workdir = ?,
		    lane_branch = COALESCE(?, lane_branch),
		    workspace_mode = ?,
		    started_at = COALESCE(started_at, ?),
		    finished_at = NULL,
		    error = NULL
		WHERE id = ? AND status = ?
	`, workdir, laneBranch, string(workspaceMode), now, string(id), string(current.Status))
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf("concurrent status change on session %s", id))
	}

	rec, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if err := tx.Commit(); err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	return rec, nil
}

// FinishSession idempotently applies terminal or parked state and accumulates usage counters.
func (d *Database) FinishSession(ctx context.Context, id fleet.SessionID, upd FinishSessionUpdate) (fleet.SessionRecord, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	current, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if current.Status == upd.Status {
		return current, nil
	}
	if !current.Status.CanTransitionTo(upd.Status) {
		return fleet.SessionRecord{}, fleet.InvalidTransition("session", string(id), string(current.Status), string(upd.Status))
	}

	now := fleet.Now()
	var finishedAt any
	if upd.Status.IsTerminal() {
		finishedAt = now
	}
	var postCheck any
	if upd.PostCheckPassed != nil {
		if *upd.PostCheckPassed {
			postCheck = int64(1)
		} else {
			postCheck = int64(0)
		}
	}
	inputTokens := max(upd.UsageDelta.InputTokens, 0)
	outputTokens := max(upd.UsageDelta.OutputTokens, 0)
	turns := max(upd.UsageDelta.Turns, 0)
	var costArg any
	if upd.UsageDelta.CostUSD != nil && !math.IsNaN(*upd.UsageDelta.CostUSD) && !math.IsInf(*upd.UsageDelta.CostUSD, 0) && *upd.UsageDelta.CostUSD >= 0 {
		costArg = *upd.UsageDelta.CostUSD
	}
	durationMS := max(upd.DurationMS, 0)

	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET status = ?,
		    native_session_id = COALESCE(?, native_session_id),
		    summary = COALESCE(?, summary),
		    error = ?,
		    exit_code = COALESCE(?, exit_code),
		    input_tokens = input_tokens + ?,
		    output_tokens = output_tokens + ?,
		    cost_usd = CASE
		        WHEN ? IS NULL THEN cost_usd
		        ELSE COALESCE(cost_usd, 0.0) + ?
		    END,
		    turns = turns + ?,
		    duration_ms = COALESCE(duration_ms, 0) + ?,
		    post_check_passed = COALESCE(?, post_check_passed),
		    pr_url = COALESCE(?, pr_url),
		    pgid = NULL,
		    pgid_started_at = NULL,
		    finished_at = ?
		WHERE id = ? AND status = ?
	`,
		string(upd.Status),
		upd.NativeSessionID,
		upd.Summary,
		upd.Error,
		upd.ExitCode,
		inputTokens,
		outputTokens,
		costArg,
		costArg,
		turns,
		durationMS,
		postCheck,
		upd.PRURL,
		finishedAt,
		string(id),
		string(current.Status),
	)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf("concurrent status change on session %s", id))
	}
	if upd.Status.IsTerminal() {
		if _, err := tx.ExecContext(ctx,
			"UPDATE questions SET status = 'expired' WHERE session_id = ? AND status = 'pending'",
			string(id),
		); err != nil {
			return fleet.SessionRecord{}, sqlErr(err)
		}
	}

	rec, found, err := fetchSessionTx(ctx, tx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	if err := tx.Commit(); err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	return rec, nil
}

func (d *Database) UpdateSessionNativeID(ctx context.Context, id fleet.SessionID, nativeID string) error {
	_, err := d.db.ExecContext(ctx, "UPDATE sessions SET native_session_id = ? WHERE id = ?", nativeID, string(id))
	return sqlErr(err)
}

func (d *Database) UpdateSessionWorkspace(ctx context.Context, id fleet.SessionID, workdir string, laneBranch *string) error {
	_, err := d.db.ExecContext(ctx,
		"UPDATE sessions SET workdir = ?, lane_branch = COALESCE(?, lane_branch) WHERE id = ?",
		workdir, laneBranch, string(id),
	)
	return sqlErr(err)
}

func (d *Database) UpdateSessionPGID(ctx context.Context, id fleet.SessionID, pgid *int32, pgidStartedAt *int64) error {
	_, err := d.db.ExecContext(ctx,
		"UPDATE sessions SET pgid = ?, pgid_started_at = ? WHERE id = ?",
		pgid, pgidStartedAt, string(id),
	)
	return sqlErr(err)
}

func (d *Database) RateSession(ctx context.Context, id fleet.SessionID, rating int32, note *string) (fleet.SessionRecord, error) {
	res, err := d.db.ExecContext(ctx,
		"UPDATE sessions SET rating = ?, feedback_note = COALESCE(?, feedback_note) WHERE id = ?",
		rating, note, string(id),
	)
	if err != nil {
		return fleet.SessionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	rec, found, err := d.GetSession(ctx, id)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	if !found {
		return fleet.SessionRecord{}, fleet.NotFound("session", string(id))
	}
	return rec, nil
}

func (d *Database) GetSession(ctx context.Context, id fleet.SessionID) (fleet.SessionRecord, bool, error) {
	return fetchSessionQuery(ctx, d.db, id)
}

func (d *Database) ResolveSession(ctx context.Context, idOrPrefix string) (fleet.SessionRecord, error) {
	trimmed := strings.TrimSpace(idOrPrefix)
	if trimmed == "" {
		return fleet.SessionRecord{}, fleet.InvalidInput("session id or prefix cannot be empty")
	}
	exactSQL := "SELECT " + sessionColumns + " FROM sessions WHERE id = ?"
	rec, err := scanSession(d.db.QueryRowContext(ctx, exactSQL, trimmed))
	if err == nil {
		return rec, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fleet.SessionRecord{}, err
	}

	pattern := escapeLikePrefix(trimmed)
	prefixSQL := "SELECT " + sessionColumns + " FROM sessions WHERE id LIKE ? ESCAPE '\\' LIMIT 3"
	matches, err := querySessions(ctx, d.db, prefixSQL, pattern)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	switch len(matches) {
	case 0:
		return fleet.SessionRecord{}, fleet.NotFound("session", trimmed)
	case 1:
		return matches[0], nil
	default:
		return fleet.SessionRecord{}, fleet.Conflict(fmt.Sprintf("session prefix '%s' is ambiguous", trimmed))
	}
}

func (d *Database) ListSessions(ctx context.Context, agentID *fleet.AgentID, limit int) ([]fleet.SessionRecord, error) {
	lim := clampLimit(limit, 100, 1000)
	if agentID != nil {
		q := "SELECT " + sessionColumns + " FROM sessions WHERE agent_id = ? ORDER BY created_at DESC LIMIT ?"
		return querySessions(ctx, d.db, q, string(*agentID), lim)
	}
	q := "SELECT " + sessionColumns + " FROM sessions ORDER BY created_at DESC LIMIT ?"
	return querySessions(ctx, d.db, q, lim)
}

func (d *Database) ListExecutingSessions(ctx context.Context, agentID fleet.AgentID) ([]fleet.SessionRecord, error) {
	q := fmt.Sprintf(
		"SELECT %s FROM sessions WHERE agent_id = ? AND status IN (%s) ORDER BY created_at DESC",
		sessionColumns, fleet.ExecutingStatusesSQL,
	)
	return querySessions(ctx, d.db, q, string(agentID))
}

func (d *Database) ListExecutingSessionsForRoutine(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID) ([]fleet.SessionRecord, error) {
	if routineID != nil {
		q := fmt.Sprintf(
			"SELECT %s FROM sessions WHERE agent_id = ? AND routine_id = ? AND status IN (%s) ORDER BY created_at DESC",
			sessionColumns, fleet.ExecutingStatusesSQL,
		)
		return querySessions(ctx, d.db, q, string(agentID), string(*routineID))
	}
	q := fmt.Sprintf(
		"SELECT %s FROM sessions WHERE agent_id = ? AND routine_id IS NULL AND status IN (%s) ORDER BY created_at DESC",
		sessionColumns, fleet.ExecutingStatusesSQL,
	)
	return querySessions(ctx, d.db, q, string(agentID))
}

func (d *Database) CountSessionsByStatus(ctx context.Context) (running, parked int, err error) {
	q := fmt.Sprintf("SELECT COUNT(*) FROM sessions WHERE status IN (%s)", fleet.ExecutingStatusesSQL)
	running, err = queryCount(ctx, d.db, q)
	if err != nil {
		return 0, 0, err
	}
	parked, err = queryCount(ctx, d.db, "SELECT COUNT(*) FROM sessions WHERE status = 'parked'")
	if err != nil {
		return 0, 0, err
	}
	return running, parked, nil
}

func (d *Database) AppendEvent(ctx context.Context, sessionID fleet.SessionID, event fleet.SessionEventKind) (fleet.SessionEvent, error) {
	items, err := d.AppendEventsBatch(ctx, sessionID, []fleet.SessionEventKind{event})
	if err != nil {
		return fleet.SessionEvent{}, err
	}
	if len(items) == 0 {
		return fleet.SessionEvent{}, fleet.StoreErr("append_events_batch returned empty result", nil)
	}
	return items[0], nil
}

func (d *Database) AppendEventsBatch(ctx context.Context, sessionID fleet.SessionID, events []fleet.SessionEventKind) ([]fleet.SessionEvent, error) {
	if len(events) == 0 {
		return []fleet.SessionEvent{}, nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	var nextSeq int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(seq), 0) + 1 FROM session_events WHERE session_id = ?",
		string(sessionID),
	).Scan(&nextSeq); err != nil {
		return nil, sqlErr(err)
	}

	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO session_events (session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)",
	)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = stmt.Close() }()

	out := make([]fleet.SessionEvent, 0, len(events))
	for _, ev := range events {
		createdAt := fleet.Now()
		evJSON, err := json.Marshal(ev)
		if err != nil {
			return nil, fleet.StoreErr("serializing event", err)
		}
		res, err := stmt.ExecContext(ctx, string(sessionID), nextSeq, string(evJSON), createdAt)
		if err != nil {
			return nil, sqlErr(err)
		}
		rowID, _ := res.LastInsertId()
		out = append(out, fleet.SessionEvent{
			ID:        rowID,
			SessionID: sessionID,
			Seq:       nextSeq,
			Event:     ev,
			CreatedAt: createdAt,
		})
		nextSeq++
	}
	if err := tx.Commit(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func (d *Database) ListEvents(ctx context.Context, sessionID fleet.SessionID, limit int) ([]fleet.SessionEvent, error) {
	return listEventsQuery(ctx, d.db, sessionID, limit)
}

func (d *Database) ListEventsBatch(ctx context.Context, sessionIDs []fleet.SessionID, perSessionLimit int) (map[fleet.SessionID][]fleet.SessionEvent, error) {
	out := make(map[fleet.SessionID][]fleet.SessionEvent, len(sessionIDs))
	for _, sid := range sessionIDs {
		evs, err := listEventsQuery(ctx, d.db, sid, perSessionLimit)
		if err != nil {
			return nil, err
		}
		out[sid] = evs
	}
	return out, nil
}

func (d *Database) ListAgentRosterStats(ctx context.Context, agentIDs []fleet.AgentID) (map[fleet.AgentID]AgentRosterStats, error) {
	runtimes, allRoutineRuntimes, err := loadAllRuntimes(ctx, d.db)
	if err != nil {
		return nil, err
	}
	runningCounts, err := loadExecutingCountsByAgent(ctx, d.db)
	if err != nil {
		return nil, err
	}
	waitingCounts, err := loadPendingQuestionCountsByAgent(ctx, d.db)
	if err != nil {
		return nil, err
	}

	latestSQL := "SELECT " + sessionColumns + " FROM sessions WHERE agent_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1"
	out := make(map[fleet.AgentID]AgentRosterStats, len(agentIDs))
	for _, aid := range agentIDs {
		rt, ok := runtimes[aid]
		if !ok {
			rt = defaultRuntime(aid, nil)
		}
		rMap := allRoutineRuntimes[aid]
		if rMap == nil {
			rMap = map[fleet.RoutineID]fleet.RuntimeState{}
		}
		var latest *fleet.SessionRecord
		rec, err := scanSession(d.db.QueryRowContext(ctx, latestSQL, string(aid)))
		if err == nil {
			latest = &rec
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var latestEvents []fleet.SessionEvent
		if latest != nil {
			latestEvents, err = listEventsQuery(ctx, d.db, latest.ID, 60)
			if err != nil {
				return nil, err
			}
		} else {
			latestEvents = []fleet.SessionEvent{}
		}
		out[aid] = AgentRosterStats{
			Runtime:         rt,
			RoutineRuntimes: rMap,
			Running:         runningCounts[aid],
			Waiting:         waitingCounts[aid],
			LatestSession:   latest,
			LatestEvents:    latestEvents,
		}
	}
	return out, nil
}

// --- Questions ---

func (d *Database) CreateQuestion(ctx context.Context, req NewQuestion) (fleet.QuestionRecord, error) {
	createdAt := fleet.Now()
	opts := req.Options
	if opts == nil {
		opts = []string{}
	}
	optsJSON, err := json.Marshal(opts)
	if err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr("serializing options", err)
	}
	var sidArg, aidArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO questions (id, session_id, agent_id, status, body, options_json, created_at)
		VALUES (?, ?, ?, 'pending', ?, ?, ?)
	`, string(req.ID), sidArg, aidArg, req.Body, string(optsJSON), createdAt); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return fleet.QuestionRecord{
		ID:        req.ID,
		SessionID: req.SessionID,
		AgentID:   req.AgentID,
		Status:    fleet.QuestionPending,
		Body:      req.Body,
		Options:   opts,
		CreatedAt: createdAt,
	}, nil
}

func (d *Database) SetQuestionExternalID(ctx context.Context, id fleet.QuestionID, externalID string) error {
	_, err := d.db.ExecContext(ctx, "UPDATE questions SET external_id = ? WHERE id = ?", externalID, string(id))
	return sqlErr(err)
}

func (d *Database) AnswerQuestion(ctx context.Context, id fleet.QuestionID, answer string) (fleet.QuestionRecord, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	var statusStr string
	err = tx.QueryRowContext(ctx, "SELECT status FROM questions WHERE id = ?", string(id)).Scan(&statusStr)
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, fleet.NotFound("question", string(id))
	}
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	status, err := fleet.ParseQuestionStatus(statusStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	if status != fleet.QuestionPending {
		return fleet.QuestionRecord{}, fleet.InvalidTransition("question", string(id), string(status), string(fleet.QuestionAnswered))
	}

	now := fleet.Now()
	res, err := tx.ExecContext(ctx, `
		UPDATE questions SET status = 'answered', answer = ?, answered_at = ?
		WHERE id = ? AND status = 'pending'
	`, answer, now, string(id))
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.QuestionRecord{}, fleet.InvalidTransition("question", string(id), string(status), string(fleet.QuestionAnswered))
	}
	q, found, err := fetchQuestionQuery(ctx, tx, id)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	if !found {
		return fleet.QuestionRecord{}, fleet.NotFound("question", string(id))
	}
	if err := tx.Commit(); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return q, nil
}

func (d *Database) ExpireQuestion(ctx context.Context, id fleet.QuestionID) (bool, error) {
	res, err := d.db.ExecContext(ctx, "UPDATE questions SET status = 'expired' WHERE id = ? AND status = 'pending'", string(id))
	if err != nil {
		return false, sqlErr(err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (d *Database) FindQuestionByExternalID(ctx context.Context, externalID string) (fleet.QuestionRecord, bool, error) {
	q := "SELECT " + questionColumns + " FROM questions WHERE external_id = ? LIMIT 1"
	rec, err := scanQuestion(d.db.QueryRowContext(ctx, q, externalID))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, false, nil
	}
	if err != nil {
		return fleet.QuestionRecord{}, false, err
	}
	return rec, true, nil
}

func (d *Database) GetQuestion(ctx context.Context, id fleet.QuestionID) (fleet.QuestionRecord, bool, error) {
	return fetchQuestionQuery(ctx, d.db, id)
}

func (d *Database) ListQuestions(ctx context.Context, status *fleet.QuestionStatus, limit int) ([]fleet.QuestionRecord, error) {
	lim := clampLimit(limit, 100, 500)
	if status != nil {
		q := "SELECT " + questionColumns + " FROM questions WHERE status = ? ORDER BY created_at DESC LIMIT ?"
		return queryQuestions(ctx, d.db, q, string(*status), lim)
	}
	q := "SELECT " + questionColumns + " FROM questions ORDER BY created_at DESC LIMIT ?"
	return queryQuestions(ctx, d.db, q, lim)
}

func (d *Database) ListQuestionsForSessions(ctx context.Context, sessionIDs []fleet.SessionID) (map[fleet.SessionID][]fleet.QuestionRecord, error) {
	out := make(map[fleet.SessionID][]fleet.QuestionRecord, len(sessionIDs))
	q := "SELECT " + questionColumns + " FROM questions WHERE session_id = ? ORDER BY created_at ASC LIMIT 200"
	for _, sid := range sessionIDs {
		list, err := queryQuestions(ctx, d.db, q, string(sid))
		if err != nil {
			return nil, err
		}
		out[sid] = list
	}
	return out, nil
}

// --- Notifications ---

func (d *Database) CreateNotification(ctx context.Context, req NewNotification) (fleet.NotificationRecord, error) {
	createdAt := fleet.Now()
	var sidArg, aidArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO notifications (id, session_id, agent_id, source, delivery_status, delivery_error, body, external_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(req.ID), sidArg, aidArg,
		string(req.Source), string(req.DeliveryStatus), req.DeliveryError,
		req.Body, req.ExternalID, createdAt,
	); err != nil {
		return fleet.NotificationRecord{}, sqlErr(err)
	}
	return fleet.NotificationRecord{
		ID:             req.ID,
		SessionID:      req.SessionID,
		AgentID:        req.AgentID,
		Source:         req.Source,
		DeliveryStatus: req.DeliveryStatus,
		DeliveryError:  req.DeliveryError,
		Body:           req.Body,
		ExternalID:     req.ExternalID,
		CreatedAt:      createdAt,
	}, nil
}

func (d *Database) ListNotificationsForAgent(ctx context.Context, agentID fleet.AgentID, limit int) ([]fleet.NotificationRecord, error) {
	lim := clampLimit(limit, 100, 500)
	q := fmt.Sprintf(`
		SELECT %s FROM (
			SELECT %s FROM notifications WHERE agent_id = ? ORDER BY created_at DESC LIMIT ?
		) ORDER BY created_at ASC
	`, notificationColumns, notificationColumns)
	return queryNotifications(ctx, d.db, q, string(agentID), lim)
}

func (d *Database) ListNotifications(ctx context.Context, agentID *fleet.AgentID, since *fleet.Timestamp, limit int) ([]fleet.NotificationRecord, error) {
	lim := clampLimit(limit, 100, 500)
	var aidArg, sinceArg any
	if agentID != nil {
		aidArg = string(*agentID)
	}
	if since != nil {
		sinceArg = *since
	}
	q := fmt.Sprintf(`
		SELECT %s FROM notifications
		WHERE (? IS NULL OR agent_id = ?)
		  AND (? IS NULL OR created_at >= ?)
		ORDER BY created_at DESC
		LIMIT ?
	`, notificationColumns)
	return queryNotifications(ctx, d.db, q, aidArg, aidArg, sinceArg, sinceArg, lim)
}

// --- Metrics & Artifacts ---

func (d *Database) RecordMetric(
	ctx context.Context,
	agentID fleet.AgentID,
	sessionID *fleet.SessionID,
	name string,
	value float64,
	unit *string,
	tags json.RawMessage,
) (fleet.MetricPoint, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fleet.MetricPoint{}, fleet.InvalidInput("metric value must be a finite number")
	}
	recordedAt := fleet.Now()
	var sidArg, tagsArg any
	if sessionID != nil {
		sidArg = string(*sessionID)
	}
	var cleanTags json.RawMessage
	if len(tags) > 0 && string(tags) != "null" {
		tagsArg = string(tags)
		cleanTags = append(json.RawMessage(nil), tags...)
	}
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO metrics (agent_id, session_id, name, value, unit, tags_json, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, string(agentID), sidArg, name, value, unit, tagsArg, recordedAt)
	if err != nil {
		return fleet.MetricPoint{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	return fleet.MetricPoint{
		ID:         id,
		AgentID:    agentID,
		SessionID:  sessionID,
		Name:       name,
		Value:      value,
		Unit:       unit,
		Tags:       cleanTags,
		RecordedAt: recordedAt,
	}, nil
}

func (d *Database) ListMetrics(ctx context.Context, agentID *fleet.AgentID, metricName *string, limit int) ([]fleet.MetricPoint, error) {
	lim := clampLimit(limit, 200, 2000)
	var aidArg, nameArg any
	if agentID != nil {
		aidArg = string(*agentID)
	}
	if metricName != nil {
		nameArg = *metricName
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, agent_id, session_id, name, value, unit, tags_json, recorded_at
		FROM metrics
		WHERE (? IS NULL OR agent_id = ?) AND (? IS NULL OR name = ?)
		ORDER BY recorded_at DESC
		LIMIT ?
	`, aidArg, aidArg, nameArg, nameArg, lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.MetricPoint{}
	for rows.Next() {
		var m fleet.MetricPoint
		var aidStr, recStr string
		var sidStr, unitStr, tagsStr sql.NullString
		if err := rows.Scan(&m.ID, &aidStr, &sidStr, &m.Name, &m.Value, &unitStr, &tagsStr, &recStr); err != nil {
			return nil, sqlErr(err)
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		m.AgentID = aid
		if sidStr.Valid {
			sid, err := fleet.ParseSessionID(sidStr.String)
			if err != nil {
				return nil, err
			}
			m.SessionID = &sid
		}
		if unitStr.Valid {
			v := unitStr.String
			m.Unit = &v
		}
		if tagsStr.Valid {
			if !json.Valid([]byte(tagsStr.String)) {
				return nil, fleet.StoreErr("corrupt metric tags_json", nil)
			}
			m.Tags = json.RawMessage(tagsStr.String)
		}
		ts, err := fleet.ParseTimestamp(recStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid metric timestamp", err)
		}
		m.RecordedAt = ts
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func (d *Database) AddArtifact(
	ctx context.Context,
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	kind, label, location string,
) (fleet.ArtifactRecord, error) {
	cleanLoc, err := fleet.ValidateArtifactLocation(location)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	createdAt := fleet.Now()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO artifacts (session_id, agent_id, kind, label, location, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, string(sessionID), string(agentID), kind, label, cleanLoc, createdAt)
	if err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()

	isHTTP := strings.HasPrefix(cleanLoc, "https://") || strings.HasPrefix(cleanLoc, "http://")
	if isHTTP && (strings.EqualFold(kind, "pr") || strings.Contains(cleanLoc, "/pull/")) {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET pr_url = ? WHERE id = ?", cleanLoc, string(sessionID)); err != nil {
			return fleet.ArtifactRecord{}, sqlErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}

	return fleet.ArtifactRecord{
		ID:        id,
		SessionID: sessionID,
		AgentID:   agentID,
		Kind:      kind,
		Label:     label,
		Location:  cleanLoc,
		CreatedAt: createdAt,
	}, nil
}

func (d *Database) ListArtifacts(ctx context.Context, sessionID fleet.SessionID) ([]fleet.ArtifactRecord, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, session_id, agent_id, kind, label, location, created_at
		FROM artifacts WHERE session_id = ? ORDER BY created_at ASC LIMIT 200
	`, string(sessionID))
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.ArtifactRecord{}
	for rows.Next() {
		var a fleet.ArtifactRecord
		var sidStr, aidStr, createdStr string
		if err := rows.Scan(&a.ID, &sidStr, &aidStr, &a.Kind, &a.Label, &a.Location, &createdStr); err != nil {
			return nil, sqlErr(err)
		}
		sid, err := fleet.ParseSessionID(sidStr)
		if err != nil {
			return nil, err
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		ts, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid artifact timestamp", err)
		}
		a.SessionID = sid
		a.AgentID = aid
		a.CreatedAt = ts
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// --- One-shot schedules ---

func (d *Database) AddOneShot(
	ctx context.Context,
	id fleet.OneShotID,
	agentID fleet.AgentID,
	routineID *fleet.RoutineID,
	promptOverride *string,
	runAt fleet.Timestamp,
) (fleet.OneShotSchedule, error) {
	createdAt := fleet.Now()
	var ridArg any
	if routineID != nil {
		ridArg = string(*routineID)
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO one_shots (id, agent_id, routine_id, prompt_override, run_at, status, created_at)
		VALUES (?, ?, ?, ?, ?, 'pending', ?)
	`, string(id), string(agentID), ridArg, promptOverride, runAt, createdAt); err != nil {
		return fleet.OneShotSchedule{}, sqlErr(err)
	}
	return fleet.OneShotSchedule{
		ID:             id,
		AgentID:        agentID,
		RoutineID:      routineID,
		PromptOverride: promptOverride,
		RunAt:          runAt,
		Status:         fleet.OneShotPending,
		CreatedAt:      createdAt,
	}, nil
}

func (d *Database) ListOneShots(ctx context.Context, status *fleet.OneShotStatus) ([]fleet.OneShotSchedule, error) {
	if status != nil {
		q := "SELECT " + oneShotColumns + " FROM one_shots WHERE status = ? ORDER BY run_at ASC LIMIT 500"
		return queryOneShots(ctx, d.db, q, string(*status))
	}
	q := "SELECT " + oneShotColumns + " FROM one_shots ORDER BY run_at DESC LIMIT 200"
	return queryOneShots(ctx, d.db, q)
}

func (d *Database) ListDueOneShots(ctx context.Context, now fleet.Timestamp) ([]fleet.OneShotSchedule, error) {
	q := "SELECT " + oneShotColumns + " FROM one_shots WHERE status = 'pending' AND run_at <= ? ORDER BY run_at ASC"
	return queryOneShots(ctx, d.db, q, now)
}

func (d *Database) CancelOneShot(ctx context.Context, id fleet.OneShotID) (bool, error) {
	res, err := d.db.ExecContext(ctx, "UPDATE one_shots SET status = 'cancelled' WHERE id = ? AND status = 'pending'", string(id))
	if err != nil {
		return false, sqlErr(err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// --- Schedule runtime & circuit breaker ---

func routineKey(routineID *fleet.RoutineID) string {
	if routineID == nil {
		return ""
	}
	return string(*routineID)
}

func defaultRuntime(agentID fleet.AgentID, routineID *fleet.RoutineID) fleet.RuntimeState {
	return fleet.RuntimeState{
		AgentID:       agentID,
		RoutineID:     routineID,
		ScheduleState: fleet.ActiveScheduleState(0),
		UpdatedAt:     fleet.Now(),
	}
}

func (d *Database) GetRuntime(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID) (fleet.RuntimeState, error) {
	return getRuntimeQuery(ctx, d.db, agentID, routineID)
}

func (d *Database) ListRoutineRuntimesForAgent(ctx context.Context, agentID fleet.AgentID) (map[fleet.RoutineID]fleet.RuntimeState, error) {
	q := "SELECT " + runtimeColumns + " FROM schedule_runtime WHERE agent_id = ? AND routine_id != ''"
	rows, err := queryRuntimes(ctx, d.db, q, string(agentID))
	if err != nil {
		return nil, err
	}
	out := make(map[fleet.RoutineID]fleet.RuntimeState, len(rows))
	for _, r := range rows {
		if r.RoutineID != nil {
			out[*r.RoutineID] = r
		}
	}
	return out, nil
}

func (d *Database) SetPaused(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID, action fleet.PauseAction) (fleet.RuntimeState, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.RuntimeState{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	now := fleet.Now()
	dbState := "active"
	if action == fleet.ActionPause {
		dbState = "paused"
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, updated_at)
		VALUES (?, ?, ?, 0, NULL, ?)
		ON CONFLICT(agent_id, routine_id) DO UPDATE SET
			schedule_state = excluded.schedule_state,
			consecutive_failures = CASE WHEN excluded.schedule_state = 'active' THEN 0 ELSE consecutive_failures END,
			tripped_error = CASE WHEN excluded.schedule_state = 'active' THEN NULL ELSE tripped_error END,
			updated_at = excluded.updated_at
	`, string(agentID), routineKey(routineID), dbState, now); err != nil {
		return fleet.RuntimeState{}, sqlErr(err)
	}
	updated, err := getRuntimeQuery(ctx, tx, agentID, routineID)
	if err != nil {
		return fleet.RuntimeState{}, err
	}
	if err := tx.Commit(); err != nil {
		return fleet.RuntimeState{}, sqlErr(err)
	}
	return updated, nil
}

func (d *Database) SetLastScheduledAt(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID, at fleet.Timestamp) error {
	now := fleet.Now()
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, last_scheduled_at, updated_at)
		VALUES (?, ?, 'active', 0, ?, ?)
		ON CONFLICT(agent_id, routine_id) DO UPDATE SET
			last_scheduled_at = excluded.last_scheduled_at,
			updated_at = excluded.updated_at
	`, string(agentID), routineKey(routineID), at, now)
	return sqlErr(err)
}

func computeNextCircuitState(current fleet.ScheduleState, status fleet.SessionStatus, maxFailures uint32, errMsg *string) (dbState string, failures uint32, trippedErr *string, newlyTripped, changed bool) {
	if status.IsFailure() {
		nextFails := current.ConsecutiveFailures
		if nextFails < math.MaxUint32 {
			nextFails++
		}
		switch {
		case current.IsPaused():
			return "paused", nextFails, nil, false, true
		case maxFailures > 0 && nextFails >= maxFailures && !current.IsCircuitTripped():
			return "circuit_tripped", nextFails, errMsg, true, true
		case current.IsCircuitTripped():
			return "circuit_tripped", nextFails, errMsg, false, true
		default:
			return "active", nextFails, nil, false, true
		}
	}
	if status == fleet.StatusCompleted {
		if current.IsPaused() {
			return "paused", 0, nil, false, true
		}
		return "active", 0, nil, false, true
	}
	return "", 0, nil, false, false
}

func (d *Database) RecordCircuitOutcome(
	ctx context.Context,
	agentID fleet.AgentID,
	routineID *fleet.RoutineID,
	status fleet.SessionStatus,
	maxConsecutiveFailures uint32,
	errMsg *string,
) (OutcomeCircuitResult, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return OutcomeCircuitResult{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := getRuntimeQuery(ctx, tx, agentID, routineID)
	if err != nil {
		return OutcomeCircuitResult{}, err
	}
	nextState, nextFailures, nextErr, newlyTripped, changed := computeNextCircuitState(
		current.ScheduleState, status, maxConsecutiveFailures, errMsg,
	)
	if !changed {
		if err := tx.Commit(); err != nil {
			return OutcomeCircuitResult{}, sqlErr(err)
		}
		return OutcomeCircuitResult{Runtime: current, NewlyTripped: false}, nil
	}

	now := fleet.Now()
	var lastSched any
	if current.LastScheduledAt != nil {
		lastSched = *current.LastScheduledAt
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(agent_id, routine_id) DO UPDATE SET
			schedule_state = excluded.schedule_state,
			consecutive_failures = excluded.consecutive_failures,
			tripped_error = excluded.tripped_error,
			updated_at = excluded.updated_at
	`, string(agentID), routineKey(routineID), nextState, int64(nextFailures), nextErr, lastSched, now); err != nil {
		return OutcomeCircuitResult{}, sqlErr(err)
	}

	rt, err := getRuntimeQuery(ctx, tx, agentID, routineID)
	if err != nil {
		return OutcomeCircuitResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return OutcomeCircuitResult{}, sqlErr(err)
	}
	return OutcomeCircuitResult{Runtime: rt, NewlyTripped: newlyTripped}, nil
}

func (d *Database) DeleteRuntime(ctx context.Context, agentID fleet.AgentID, routineID *fleet.RoutineID) error {
	if routineID != nil {
		_, err := d.db.ExecContext(ctx,
			"DELETE FROM schedule_runtime WHERE agent_id = ? AND routine_id = ?",
			string(agentID), string(*routineID),
		)
		return sqlErr(err)
	}
	_, err := d.db.ExecContext(ctx, "DELETE FROM schedule_runtime WHERE agent_id = ?", string(agentID))
	return sqlErr(err)
}

// --- Telegram state, Watchdog, Health ---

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
			WHERE agent_id = ? AND status = 'completed'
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

// --- Derived FTS5 memory index ---

func (d *Database) UpsertMemoryDoc(ctx context.Context, path fleet.RelMemoryPath, scope, content string) error {
	return d.ApplyMemoryFTSDelta(ctx, []MemoryFTSDoc{{Path: path, Scope: scope, Content: content}}, nil)
}

func (d *Database) ApplyMemoryFTSDelta(ctx context.Context, upserts []MemoryFTSDoc, removals []fleet.RelMemoryPath) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, rel := range removals {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_fts WHERE path = ?", string(rel)); err != nil {
			return sqlErr(err)
		}
	}
	for _, doc := range upserts {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_fts WHERE path = ?", string(doc.Path)); err != nil {
			return sqlErr(err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO memory_fts (path, scope, content) VALUES (?, ?, ?)",
			string(doc.Path), doc.Scope, doc.Content,
		); err != nil {
			return sqlErr(err)
		}
	}
	return sqlErr(tx.Commit())
}

func (d *Database) ListIndexedMemoryPaths(ctx context.Context) ([]fleet.RelMemoryPath, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT path FROM memory_fts")
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.RelMemoryPath{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, sqlErr(err)
		}
		if rel, err := fleet.ParseRelMemoryPath(raw); err == nil {
			out = append(out, rel)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// SanitizeFTSQuery turns an arbitrary user query string into a safe FTS5 MATCH expression.
func SanitizeFTSQuery(raw string) string {
	clipped := takeRunes(raw, 512)
	fields := strings.Fields(clipped)
	tokens := make([]string, 0, min(len(fields), 16))
	for _, tok := range fields {
		var b strings.Builder
		runeCount := 0
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
				b.WriteRune(r)
				runeCount++
				if runeCount >= 64 {
					break
				}
			}
		}
		if runeCount == 0 {
			continue
		}
		if runeCount >= 2 {
			tokens = append(tokens, `"`+b.String()+`"*`)
		} else {
			tokens = append(tokens, `"`+b.String()+`"`)
		}
		if len(tokens) >= 16 {
			break
		}
	}
	return strings.Join(tokens, " ")
}

func takeRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

func (d *Database) SearchMemory(ctx context.Context, query string, limit int) ([]fleet.MemorySearchHit, error) {
	sanitized := SanitizeFTSQuery(query)
	if sanitized == "" {
		return []fleet.MemorySearchHit{}, nil
	}
	lim := clampLimit(limit, 20, 100)
	rows, err := d.db.QueryContext(ctx, `
		SELECT path, scope, snippet(memory_fts, 2, '[', ']', '…', 20) AS snippet
		FROM memory_fts WHERE memory_fts MATCH ? ORDER BY bm25(memory_fts) LIMIT ?
	`, sanitized, lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.MemorySearchHit{}
	for rows.Next() {
		var pathStr, scope, snippet string
		if err := rows.Scan(&pathStr, &scope, &snippet); err != nil {
			return nil, sqlErr(err)
		}
		rel, err := fleet.ParseRelMemoryPath(pathStr)
		if err != nil {
			return nil, err
		}
		out = append(out, fleet.MemorySearchHit{
			Path:    rel,
			Scope:   scope,
			Snippet: snippet,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// --- Internal query & scan helpers ---

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type rowScanner interface {
	Scan(dest ...any) error
}

func fetchSessionTx(ctx context.Context, q queryer, id fleet.SessionID) (fleet.SessionRecord, bool, error) {
	return fetchSessionQuery(ctx, q, id)
}

func fetchSessionQuery(ctx context.Context, q queryer, id fleet.SessionID) (fleet.SessionRecord, bool, error) {
	sqlStr := "SELECT " + sessionColumns + " FROM sessions WHERE id = ?"
	rec, err := scanSession(q.QueryRowContext(ctx, sqlStr, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.SessionRecord{}, false, nil
	}
	if err != nil {
		return fleet.SessionRecord{}, false, err
	}
	return rec, true, nil
}

func querySessions(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.SessionRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.SessionRecord{}
	for rows.Next() {
		rec, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func scanSession(s rowScanner) (fleet.SessionRecord, error) {
	var (
		idStr, agentStr, triggerStr, statusStr, snapRaw, harnessStr, workdir, wsModeStr, prompt, logPath, createdStr string
		routineStr, handoffStr, modelStr, nativeStr, laneStr, summaryStr, errStr, prStr, feedbackStr                 sql.NullString
		startedStr, finishedStr                                                                                      sql.NullString
		pgid, exitCode, rating                                                                                       sql.NullInt32
		inputTokens, outputTokens, turns                                                                             int64
		costUSD                                                                                                      sql.NullFloat64
		durationMS, postCheck                                                                                        sql.NullInt64
	)
	if err := s.Scan(
		&idStr, &agentStr, &routineStr, &triggerStr, &handoffStr, &statusStr, &snapRaw,
		&harnessStr, &modelStr, &nativeStr, &workdir, &laneStr, &wsModeStr, &pgid,
		&prompt, &summaryStr, &errStr, &exitCode,
		&inputTokens, &outputTokens, &costUSD, &turns, &durationMS,
		&postCheck, &prStr, &rating, &feedbackStr, &logPath, &createdStr, &startedStr, &finishedStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.SessionRecord{}, sql.ErrNoRows
		}
		return fleet.SessionRecord{}, sqlErr(err)
	}

	sid, err := fleet.ParseSessionID(idStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	aid, err := fleet.ParseAgentID(agentStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	var rid *fleet.RoutineID
	if routineStr.Valid {
		parsed, err := fleet.ParseRoutineID(routineStr.String)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		rid = &parsed
	}
	trigger, err := fleet.ParseTriggerKind(triggerStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	var handoff *fleet.HandoffMode
	if handoffStr.Valid {
		parsed, err := fleet.ParseHandoffMode(handoffStr.String)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		handoff = &parsed
	}
	status, err := fleet.ParseSessionStatus(statusStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	var snap fleet.ExecutionSnapshot
	if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil {
		return fleet.SessionRecord{}, fleet.StoreErr(fmt.Sprintf("corrupt session snapshot for %s", sid), err)
	}
	harness, err := fleet.ParseHarnessKind(harnessStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	wsMode, err := fleet.ParseResolvedWorkspaceMode(wsModeStr)
	if err != nil {
		return fleet.SessionRecord{}, err
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.SessionRecord{}, fleet.StoreErr("invalid session created_at", err)
	}
	var startedAt, finishedAt *fleet.Timestamp
	if startedStr.Valid {
		ts, err := fleet.ParseTimestamp(startedStr.String)
		if err != nil {
			return fleet.SessionRecord{}, fleet.StoreErr("invalid session started_at", err)
		}
		startedAt = &ts
	}
	if finishedStr.Valid {
		ts, err := fleet.ParseTimestamp(finishedStr.String)
		if err != nil {
			return fleet.SessionRecord{}, fleet.StoreErr("invalid session finished_at", err)
		}
		finishedAt = &ts
	}

	rec := fleet.SessionRecord{
		ID:              sid,
		AgentID:         aid,
		RoutineID:       rid,
		Trigger:         trigger,
		HandoffMode:     handoff,
		Status:          status,
		Snapshot:        snap,
		Harness:         harness,
		Model:           nullStrPtr(modelStr),
		NativeSessionID: nullStrPtr(nativeStr),
		Workdir:         workdir,
		LaneBranch:      nullStrPtr(laneStr),
		WorkspaceMode:   wsMode,
		PGID:            nullInt32Ptr(pgid),
		Prompt:          prompt,
		Summary:         nullStrPtr(summaryStr),
		Error:           nullStrPtr(errStr),
		ExitCode:        nullInt32Ptr(exitCode),
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		CostUSD:         nullFloatPtr(costUSD),
		Turns:           turns,
		DurationMS:      nullInt64Ptr(durationMS),
		PRURL:           nullStrPtr(prStr),
		Rating:          nullInt32Ptr(rating),
		FeedbackNote:    nullStrPtr(feedbackStr),
		LogPath:         logPath,
		CreatedAt:       createdAt,
		StartedAt:       startedAt,
		FinishedAt:      finishedAt,
	}
	if postCheck.Valid {
		b := postCheck.Int64 != 0
		rec.PostCheckPassed = &b
	}
	return rec, nil
}

func listEventsQuery(ctx context.Context, q queryer, sessionID fleet.SessionID, limit int) ([]fleet.SessionEvent, error) {
	lim := clampLimit(limit, 500, 5000)
	rows, err := q.QueryContext(ctx, `
		SELECT id, session_id, seq, event_json, created_at
		FROM (
			SELECT id, session_id, seq, event_json, created_at
			FROM session_events WHERE session_id = ? ORDER BY seq DESC LIMIT ?
		)
		ORDER BY seq ASC
	`, string(sessionID), lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.SessionEvent{}
	for rows.Next() {
		var ev fleet.SessionEvent
		var sidStr, evJSON, createdStr string
		if err := rows.Scan(&ev.ID, &sidStr, &ev.Seq, &evJSON, &createdStr); err != nil {
			return nil, sqlErr(err)
		}
		sid, err := fleet.ParseSessionID(sidStr)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(evJSON), &ev.Event); err != nil {
			return nil, fleet.StoreErr(fmt.Sprintf("corrupt session_event %d", ev.ID), err)
		}
		ts, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid session_event timestamp", err)
		}
		ev.SessionID = sid
		ev.CreatedAt = ts
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func fetchQuestionQuery(ctx context.Context, q queryer, id fleet.QuestionID) (fleet.QuestionRecord, bool, error) {
	sqlStr := "SELECT " + questionColumns + " FROM questions WHERE id = ?"
	rec, err := scanQuestion(q.QueryRowContext(ctx, sqlStr, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, false, nil
	}
	if err != nil {
		return fleet.QuestionRecord{}, false, err
	}
	return rec, true, nil
}

func queryQuestions(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.QuestionRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.QuestionRecord{}
	for rows.Next() {
		rec, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func scanQuestion(s rowScanner) (fleet.QuestionRecord, error) {
	var (
		idStr, statusStr, body, optsRaw, createdStr string
		sidStr, aidStr, ansStr, extStr, ansAtStr    sql.NullString
	)
	if err := s.Scan(&idStr, &sidStr, &aidStr, &statusStr, &body, &optsRaw, &ansStr, &extStr, &createdStr, &ansAtStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.QuestionRecord{}, sql.ErrNoRows
		}
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	qid, err := fleet.ParseQuestionID(idStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	var sid *fleet.SessionID
	if sidStr.Valid {
		parsed, err := fleet.ParseSessionID(sidStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, err
		}
		sid = &parsed
	}
	var aid *fleet.AgentID
	if aidStr.Valid {
		parsed, err := fleet.ParseAgentID(aidStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, err
		}
		aid = &parsed
	}
	status, err := fleet.ParseQuestionStatus(statusStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	var opts []string
	if err := json.Unmarshal([]byte(optsRaw), &opts); err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr(fmt.Sprintf("corrupt options_json for question %s", qid), err)
	}
	if opts == nil {
		opts = []string{}
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr("invalid question created_at", err)
	}
	var answeredAt *fleet.Timestamp
	if ansAtStr.Valid {
		ts, err := fleet.ParseTimestamp(ansAtStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, fleet.StoreErr("invalid question answered_at", err)
		}
		answeredAt = &ts
	}
	return fleet.QuestionRecord{
		ID:         qid,
		SessionID:  sid,
		AgentID:    aid,
		Status:     status,
		Body:       body,
		Options:    opts,
		Answer:     nullStrPtr(ansStr),
		ExternalID: nullStrPtr(extStr),
		CreatedAt:  createdAt,
		AnsweredAt: answeredAt,
	}, nil
}

func queryNotifications(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.NotificationRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.NotificationRecord{}
	for rows.Next() {
		var (
			idStr, srcStr, delivStr, body, createdStr string
			sidStr, aidStr, delivErrStr, extStr       sql.NullString
		)
		if err := rows.Scan(&idStr, &sidStr, &aidStr, &srcStr, &delivStr, &delivErrStr, &body, &extStr, &createdStr); err != nil {
			return nil, sqlErr(err)
		}
		nid, err := fleet.ParseNotificationID(idStr)
		if err != nil {
			return nil, err
		}
		var sid *fleet.SessionID
		if sidStr.Valid {
			parsed, err := fleet.ParseSessionID(sidStr.String)
			if err != nil {
				return nil, err
			}
			sid = &parsed
		}
		var aid *fleet.AgentID
		if aidStr.Valid {
			parsed, err := fleet.ParseAgentID(aidStr.String)
			if err != nil {
				return nil, err
			}
			aid = &parsed
		}
		src, err := fleet.ParseNotificationSource(srcStr)
		if err != nil {
			src = fleet.NotifySourceAgent
		}
		deliv, err := fleet.ParseDeliveryStatus(delivStr)
		if err != nil {
			deliv = fleet.DeliveryLocalOnly
		}
		createdAt, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid notification created_at", err)
		}
		out = append(out, fleet.NotificationRecord{
			ID:             nid,
			SessionID:      sid,
			AgentID:        aid,
			Source:         src,
			DeliveryStatus: deliv,
			DeliveryError:  nullStrPtr(delivErrStr),
			Body:           body,
			ExternalID:     nullStrPtr(extStr),
			CreatedAt:      createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func queryOneShots(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.OneShotSchedule, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.OneShotSchedule{}
	for rows.Next() {
		var (
			idStr, aidStr, runAtStr, statusStr, createdStr string
			ridStr, promptStr, sidStr                      sql.NullString
		)
		if err := rows.Scan(&idStr, &aidStr, &ridStr, &promptStr, &runAtStr, &statusStr, &sidStr, &createdStr); err != nil {
			return nil, sqlErr(err)
		}
		oid, err := fleet.ParseOneShotID(idStr)
		if err != nil {
			return nil, err
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		var rid *fleet.RoutineID
		if ridStr.Valid {
			parsed, err := fleet.ParseRoutineID(ridStr.String)
			if err != nil {
				return nil, err
			}
			rid = &parsed
		}
		var sid *fleet.SessionID
		if sidStr.Valid {
			parsed, err := fleet.ParseSessionID(sidStr.String)
			if err != nil {
				return nil, err
			}
			sid = &parsed
		}
		runAt, err := fleet.ParseTimestamp(runAtStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid one_shot run_at", err)
		}
		status, err := fleet.ParseOneShotStatus(statusStr)
		if err != nil {
			return nil, err
		}
		createdAt, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid one_shot created_at", err)
		}
		out = append(out, fleet.OneShotSchedule{
			ID:             oid,
			AgentID:        aid,
			RoutineID:      rid,
			PromptOverride: nullStrPtr(promptStr),
			RunAt:          runAt,
			Status:         status,
			SessionID:      sid,
			CreatedAt:      createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func getRuntimeQuery(ctx context.Context, q queryer, agentID fleet.AgentID, routineID *fleet.RoutineID) (fleet.RuntimeState, error) {
	sqlStr := "SELECT " + runtimeColumns + " FROM schedule_runtime WHERE agent_id = ? AND routine_id = ?"
	rt, err := scanRuntime(q.QueryRowContext(ctx, sqlStr, string(agentID), routineKey(routineID)))
	if errors.Is(err, sql.ErrNoRows) {
		return defaultRuntime(agentID, routineID), nil
	}
	if err != nil {
		return fleet.RuntimeState{}, err
	}
	return rt, nil
}

func queryRuntimes(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.RuntimeState, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.RuntimeState{}
	for rows.Next() {
		rt, err := scanRuntime(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rt)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func scanRuntime(s rowScanner) (fleet.RuntimeState, error) {
	var (
		aidStr, rawRoutine, stateStr, updatedStr string
		consecFailures                           int64
		trippedErr, lastSchedStr                 sql.NullString
	)
	if err := s.Scan(&aidStr, &rawRoutine, &stateStr, &consecFailures, &trippedErr, &lastSchedStr, &updatedStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.RuntimeState{}, sql.ErrNoRows
		}
		return fleet.RuntimeState{}, sqlErr(err)
	}
	aid, err := fleet.ParseAgentID(aidStr)
	if err != nil {
		return fleet.RuntimeState{}, err
	}
	var rid *fleet.RoutineID
	label := fmt.Sprintf("agent '%s'", aid)
	if rawRoutine != "" {
		parsed, err := fleet.ParseRoutineID(rawRoutine)
		if err != nil {
			return fleet.RuntimeState{}, err
		}
		rid = &parsed
		label = fmt.Sprintf("routine '%s:%s'", aid, parsed)
	}
	fails := clampUint32(consecFailures)
	var schedState fleet.ScheduleState
	switch stateStr {
	case "active":
		schedState = fleet.ActiveScheduleState(fails)
	case "paused":
		schedState = fleet.PausedScheduleState(fails)
	case "circuit_tripped":
		schedState = fleet.TrippedScheduleState(fails, nullStrPtr(trippedErr))
	default:
		return fleet.RuntimeState{}, fleet.StoreErr(fmt.Sprintf("invalid schedule_state '%s' for %s", stateStr, label), nil)
	}
	var lastSched *fleet.Timestamp
	if lastSchedStr.Valid {
		ts, err := fleet.ParseTimestamp(lastSchedStr.String)
		if err != nil {
			return fleet.RuntimeState{}, fleet.StoreErr("invalid last_scheduled_at", err)
		}
		lastSched = &ts
	}
	updatedAt, err := fleet.ParseTimestamp(updatedStr)
	if err != nil {
		return fleet.RuntimeState{}, fleet.StoreErr("invalid schedule_runtime updated_at", err)
	}
	return fleet.RuntimeState{
		AgentID:         aid,
		RoutineID:       rid,
		ScheduleState:   schedState,
		LastScheduledAt: lastSched,
		UpdatedAt:       updatedAt,
	}, nil
}

func loadAllRuntimes(ctx context.Context, q queryer) (map[fleet.AgentID]fleet.RuntimeState, map[fleet.AgentID]map[fleet.RoutineID]fleet.RuntimeState, error) {
	rows, err := queryRuntimes(ctx, q, "SELECT "+runtimeColumns+" FROM schedule_runtime")
	if err != nil {
		return nil, nil, err
	}
	agentMap := map[fleet.AgentID]fleet.RuntimeState{}
	routineMap := map[fleet.AgentID]map[fleet.RoutineID]fleet.RuntimeState{}
	for _, r := range rows {
		if r.RoutineID != nil {
			if routineMap[r.AgentID] == nil {
				routineMap[r.AgentID] = map[fleet.RoutineID]fleet.RuntimeState{}
			}
			routineMap[r.AgentID][*r.RoutineID] = r
		} else {
			agentMap[r.AgentID] = r
		}
	}
	return agentMap, routineMap, nil
}

func loadExecutingCountsByAgent(ctx context.Context, q queryer) (map[fleet.AgentID]int, error) {
	sqlStr := fmt.Sprintf("SELECT agent_id, COUNT(*) FROM sessions WHERE status IN (%s) GROUP BY agent_id", fleet.ExecutingStatusesSQL)
	return collectAgentCounts(ctx, q, sqlStr)
}

func loadPendingQuestionCountsByAgent(ctx context.Context, q queryer) (map[fleet.AgentID]int, error) {
	sqlStr := `
		SELECT COALESCE(q.agent_id, s.agent_id) AS agent_id, COUNT(*)
		FROM questions q
		LEFT JOIN sessions s ON q.session_id = s.id
		WHERE q.status = 'pending' AND COALESCE(q.agent_id, s.agent_id) IS NOT NULL
		GROUP BY COALESCE(q.agent_id, s.agent_id)
	`
	return collectAgentCounts(ctx, q, sqlStr)
}

func collectAgentCounts(ctx context.Context, q queryer, sqlStr string) (map[fleet.AgentID]int, error) {
	rows, err := q.QueryContext(ctx, sqlStr)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := map[fleet.AgentID]int{}
	for rows.Next() {
		var aidStr string
		var cnt int64
		if err := rows.Scan(&aidStr, &cnt); err != nil {
			return nil, sqlErr(err)
		}
		if aid, err := fleet.ParseAgentID(aidStr); err == nil {
			out[aid] = int(max(cnt, 0))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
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
