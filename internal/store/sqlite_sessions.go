package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

// NewSession is the input to create a new session row.
type NewSession struct {
	ID            fleet.SessionID
	AgentID       fleet.AgentID
	ThreadID      *fleet.ThreadID
	Trigger       fleet.TriggerKind
	HandoffMode   *fleet.HandoffMode
	Snapshot      fleet.ExecutionSnapshot
	Workdir       string
	LaneBranch    *string
	WorkspaceMode fleet.ResolvedWorkspaceMode
	Prompt        string
	LogPath       string
	ReplyChannel  *string
	OneShotID     *fleet.OneShotID
}

// FinishSessionUpdate applies final or parked outcome fields to a session row.
type FinishSessionUpdate struct {
	Check           *fleet.CheckResult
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

// InterruptedSession is returned by RecoverInterruptedSessions during boot crash recovery.
type InterruptedSession struct {
	SessionID     fleet.SessionID
	PGID          *int32
	PGIDStartedAt *int64
}

const interruptedSessionWhereSQL = "status IN ('preparing', 'running', 'parking', 'finalizing') OR (status = 'queued' AND (pgid IS NOT NULL OR started_at IS NOT NULL))"

// RecoverInterruptedSessions marks sessions that had already begun executing before a crash as interrupted,
// expires their pending questions, and returns their saved PGIDs for orphan cleanup.
// Unstarted queued sessions (status='queued' with pgid IS NULL and started_at IS NULL) are preserved for replay.
func (d *Database) RecoverInterruptedSessions(ctx context.Context) ([]InterruptedSession, error) {
	now := fleet.Now()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	// A queued answer has not begun executing until MarkSessionRunning
	// consumes it. Return it to the parked replay queue after a crash.
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET status='parked' WHERE status='queued' AND pending_answer_id IS NOT NULL AND pgid IS NULL`); err != nil {
		return nil, sqlErr(err)
	}
	query := "SELECT id, pgid, pgid_started_at FROM sessions WHERE " + interruptedSessionWhereSQL
	interrupted, err := scanInterruptedSessions(ctx, tx, query)
	if err != nil {
		return nil, err
	}

	updateSQL := `
		UPDATE sessions
		SET status = 'interrupted', outcome='', outcome_detail='',
		    error = COALESCE(error, 'daemon restarted while session was active'),
		    finished_at = COALESCE(finished_at, ?),
		    pgid = NULL,
		    pgid_started_at = NULL
		WHERE ` + interruptedSessionWhereSQL
	if _, err := tx.ExecContext(ctx, updateSQL, now); err != nil {
		return nil, sqlErr(err)
	}
	for _, row := range interrupted {
		if _, err := tx.ExecContext(ctx,
			"UPDATE questions SET status = 'expired', next_delivery_at = NULL WHERE session_id = ? AND status = 'pending'",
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

// ListUnstartedQueuedSessions returns queued sessions that never started executing before a restart.
func (d *Database) ListUnstartedQueuedSessions(ctx context.Context) ([]fleet.SessionRecord, error) {
	q := "SELECT " + sessionColumns + " FROM sessions WHERE status = 'queued' AND pgid IS NULL AND started_at IS NULL ORDER BY created_at ASC LIMIT 100"
	return querySessions(ctx, d.db, q)
}

// FindExecutingConversationSession returns the latest executing non-routine session for agentID, if any.
func (d *Database) FindExecutingConversationSession(ctx context.Context, agentID fleet.AgentID) (*fleet.SessionRecord, error) {
	q := fmt.Sprintf(
		"SELECT %s FROM sessions WHERE agent_id = ? AND routine_id IS NULL AND status IN (%s) ORDER BY created_at DESC LIMIT 1",
		sessionColumns, fleet.ExecutingStatusesSQL,
	)
	rec, err := scanSession(d.db.QueryRowContext(ctx, q, string(agentID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// SetSessionReplyChannel sets the outbound reply channel on an existing session (e.g., "telegram").
func (d *Database) SetSessionReplyChannel(ctx context.Context, id fleet.SessionID, channel *string) error {
	_, err := d.db.ExecContext(ctx, "UPDATE sessions SET reply_channel = ? WHERE id = ?", channel, string(id))
	return sqlErr(err)
}

func scanInterruptedSessions(ctx context.Context, tx *sql.Tx, query string) ([]InterruptedSession, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var interrupted []InterruptedSession
	for rows.Next() {
		var rawID string
		var pgid sql.NullInt32
		var startedAt sql.NullInt64
		if err := rows.Scan(&rawID, &pgid, &startedAt); err != nil {
			return nil, sqlErr(err)
		}
		sid, err := fleet.ParseSessionID(rawID)
		if err != nil {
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
		return nil, sqlErr(err)
	}
	return interrupted, nil
}

type sessionInsertPolicy uint8

const (
	insertSessionAlways sessionInsertPolicy = iota
	insertSessionOnlyIfIdle
)

// InsertSession inserts a queued session row and atomically claims any linked one-shot.
func (d *Database) InsertSession(ctx context.Context, req NewSession) (fleet.SessionRecord, error) {
	return d.insertSession(ctx, req, insertSessionAlways)
}

// InsertSessionIfIdle atomically verifies the target agent/routine has no executing sessions
// and inserts a new queued session row inside one IMMEDIATE transaction.
func (d *Database) InsertSessionIfIdle(ctx context.Context, req NewSession) (fleet.SessionRecord, error) {
	return d.insertSession(ctx, req, insertSessionOnlyIfIdle)
}

func (d *Database) insertSession(ctx context.Context, req NewSession, policy sessionInsertPolicy) (fleet.SessionRecord, error) {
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

	if policy == insertSessionOnlyIfIdle {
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
	var threadArg any
	if req.ThreadID != nil {
		threadArg = string(*req.ThreadID)
	}
	var handoffArg any
	if req.HandoffMode != nil {
		handoffArg = string(*req.HandoffMode)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (
			id, agent_id, routine_id, thread_id, trigger_kind, handoff_mode, status, snapshot_json,
			harness, model, workdir, lane_branch, workspace_mode, prompt, log_path, reply_channel, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(req.ID),
		string(req.AgentID),
		routineArg,
		threadArg,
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
		req.ReplyChannel,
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
		ThreadID:      req.ThreadID,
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
		ReplyChannel:  req.ReplyChannel,
		CreatedAt:     createdAt,
	}, nil
}

// TransitionSession performs an idempotent CAS state transition on a session.
func (d *Database) TransitionSession(ctx context.Context, id fleet.SessionID, next fleet.SessionStatus, errMsg *string) (fleet.SessionRecord, error) {
	return d.transitionSession(ctx, id, next, errMsg, "")
}

// ParkForQuestion captures an answer committed between removing the inline
// waiter and persisting the parking transition.
func (d *Database) ParkForQuestion(ctx context.Context, id fleet.SessionID, qid fleet.QuestionID) error {
	_, err := d.transitionSession(ctx, id, fleet.StatusParking, nil, qid)
	return err
}

func (d *Database) transitionSession(ctx context.Context, id fleet.SessionID, next fleet.SessionStatus, errMsg *string, question fleet.QuestionID) (fleet.SessionRecord, error) {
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
	if err := syncParkingAnswer(ctx, tx, id, next, question); err != nil {
		return fleet.SessionRecord{}, err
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
		SET status = ?, pending_answer_id=CASE WHEN ? THEN pending_answer_id END,
            outcome_detail='',outcome=CASE WHEN ? THEN 'failed' ELSE '' END,
		    error = COALESCE(?, error),
		    started_at = COALESCE(started_at, ?),
		    finished_at = CASE WHEN ? IS NOT NULL THEN ? ELSE CASE WHEN ? = 1 THEN NULL ELSE finished_at END END
		WHERE id = ? AND status = ?
	`,
		string(next), question != "" || next == fleet.StatusParked, next.IsFailure(), errMsg, startedAt, finishedAt, finishedAt, clearFinished, string(id), string(current.Status),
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
	return d.markSessionRunning(ctx, id, workdir, laneBranch, workspaceMode, "")
}

// ResumeAnswered consumes only the exact answer still reserved for this parked attempt.
func (d *Database) ResumeAnswered(ctx context.Context, s fleet.SessionRecord, answer fleet.QuestionID, next fleet.SessionStatus) (fleet.SessionRecord, error) {
	if answer == "" {
		return fleet.SessionRecord{}, fleet.InvalidInput("missing answer id")
	}
	if next == fleet.StatusQueued {
		return d.transitionSession(ctx, s.ID, fleet.StatusQueued, nil, answer)
	}
	if next != fleet.StatusRunning {
		return fleet.SessionRecord{}, fleet.InvalidInput("expected queued or running")
	}
	return d.markSessionRunning(ctx, s.ID, s.Workdir, s.LaneBranch, s.WorkspaceMode, answer)
}

func syncParkingAnswer(ctx context.Context, tx *sql.Tx, id fleet.SessionID, next fleet.SessionStatus, question fleet.QuestionID) error {
	if next != fleet.StatusParking || question == "" {
		return checkPendingAnswer(ctx, tx, id, question)
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET pending_answer_id=? WHERE id=? AND status='running'
 AND EXISTS(SELECT 1 FROM questions WHERE id=? AND session_id=? AND status='answered')`, question, id, question, id)
	return sqlErr(err)
}

func checkPendingAnswer(ctx context.Context, tx *sql.Tx, id fleet.SessionID, answer fleet.QuestionID) error {
	if answer == "" {
		return nil
	}
	var ok bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND status='parked' AND pending_answer_id=?)`, id, answer).Scan(&ok); err != nil {
		return sqlErr(err)
	}
	if !ok {
		return fleet.Conflict("answer is no longer pending")
	}
	return nil
}

func (d *Database) markSessionRunning(ctx context.Context, id fleet.SessionID, workdir string, laneBranch *string, workspaceMode fleet.ResolvedWorkspaceMode, answer fleet.QuestionID) (fleet.SessionRecord, error) {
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
	if err := checkPendingAnswer(ctx, tx, id, answer); err != nil {
		return fleet.SessionRecord{}, err
	}
	if !current.Status.CanTransitionTo(fleet.StatusRunning) {
		return fleet.SessionRecord{}, fleet.InvalidTransition("session", string(id), string(current.Status), string(fleet.StatusRunning))
	}

	now := fleet.Now()
	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET status = 'running', outcome = '', outcome_detail = '', pending_answer_id=NULL, artifact_start=coalesce((SELECT max(id) FROM artifacts),0),
            report_start = COALESCE((SELECT max(id) FROM reports), 0),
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
	outcome, err := finishOutcome(ctx, tx, current, upd)
	if err != nil {
		return fleet.SessionRecord{}, err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET outcome = ?, outcome_detail = ?, status = ?,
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
		outcome.state, outcome.detail, string(upd.Status),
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

// ListSessionsWithoutOldSkips leaves out checks from before skipsSince that found nothing to do. A
// routine that checks every few minutes would otherwise push real runs off the end of the list.
func (d *Database) ListSessionsWithoutOldSkips(ctx context.Context, agentID *fleet.AgentID, limit int, skipsSince fleet.Timestamp) ([]fleet.SessionRecord, error) {
	agent := ""
	if agentID != nil {
		agent = string(*agentID)
	}
	q := "SELECT " + sessionColumns + ` FROM sessions
		WHERE (? = '' OR agent_id = ?)
			AND (status <> 'skipped' OR outcome NOT IN ('', 'healthy', 'no_work') OR created_at >= ?)
		ORDER BY created_at DESC LIMIT ?`
	return querySessions(ctx, d.db, q, agent, agent, skipsSince, clampLimit(limit, 100, 1000))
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
		idStr, agentStr, triggerStr, statusStr, snapRaw, harnessStr, workdir, wsModeStr, prompt, logPath, createdStr          string
		routineStr, threadStr, handoffStr, modelStr, nativeStr, laneStr, summaryStr, errStr, prStr, feedbackStr, replyChanStr sql.NullString
		startedStr, finishedStr                                                                                               sql.NullString
		pgid, exitCode, rating                                                                                                sql.NullInt32
		inputTokens, outputTokens, turns                                                                                      int64
		costUSD                                                                                                               sql.NullFloat64
		durationMS, postCheck                                                                                                 sql.NullInt64
	)
	var outcome, detail string
	if err := s.Scan(
		&idStr, &agentStr, &routineStr, &threadStr, &triggerStr, &handoffStr, &statusStr, &snapRaw,
		&harnessStr, &modelStr, &nativeStr, &workdir, &laneStr, &wsModeStr, &pgid,
		&prompt, &summaryStr, &errStr, &exitCode,
		&inputTokens, &outputTokens, &costUSD, &turns, &durationMS,
		&postCheck, &prStr, &rating, &feedbackStr, &logPath, &replyChanStr, &createdStr, &startedStr, &finishedStr, &outcome, &detail,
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
	var tid *fleet.ThreadID
	if threadStr.Valid {
		parsed, err := fleet.ParseThreadID(threadStr.String)
		if err != nil {
			return fleet.SessionRecord{}, err
		}
		tid = &parsed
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
		ThreadID:        tid,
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
		Outcome:         fleet.SessionOutcome(outcome),
		OutcomeDetail:   detail,
		Rating:          nullInt32Ptr(rating),
		FeedbackNote:    nullStrPtr(feedbackStr),
		LogPath:         logPath,
		ReplyChannel:    nullStrPtr(replyChanStr),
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
