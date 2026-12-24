package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

func migrateOps(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "pending_messages", "handoff_mode", "TEXT"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS ops_actions (
 id INTEGER PRIMARY KEY, thread_id TEXT NOT NULL, revision INTEGER NOT NULL,
 is_review INTEGER NOT NULL, action TEXT NOT NULL, parent INTEGER NOT NULL,
 agent_id TEXT NOT NULL, created_at TEXT NOT NULL, payload TEXT NOT NULL);
 CREATE UNIQUE INDEX IF NOT EXISTS ops_review_revision ON ops_actions(thread_id,revision) WHERE is_review=1;
 CREATE INDEX IF NOT EXISTS ops_thread ON ops_actions(thread_id,id);
 CREATE INDEX IF NOT EXISTS ops_parent ON ops_actions(parent,action);
 CREATE UNIQUE INDEX IF NOT EXISTS ops_correction ON ops_actions(parent) WHERE action='correct';
 CREATE TABLE IF NOT EXISTS ops_results (
 decision INTEGER PRIMARY KEY REFERENCES ops_actions(id), result TEXT NOT NULL, created_at TEXT NOT NULL, session_id TEXT);
 `)
	return sqlErr(err)
}

// The review rows themselves are the durable revision cursor. Filter before LIMIT
// so a busy inbox cannot hide older, unreviewed work.
const reviewEligible = threadIdle + `
 AND NOT EXISTS(SELECT 1 FROM ops_actions a WHERE a.thread_id=t.id AND a.revision=t.revision AND a.is_review=1)
 AND (SELECT p.author_kind FROM thread_posts p WHERE p.thread_id=t.id ORDER BY p.id DESC LIMIT 1) IN ('agent','monitor','system')`

// threadRuns matches a thread's own runs, and those from elsewhere that reported on it, such as a routine's.
const threadRuns = `(s.thread_id=t.id OR s.id IN (SELECT p.session_id FROM thread_posts p WHERE p.thread_id=t.id))`

// runMoves matches runs that are going, or parked with an answer and waiting for a free place to go on.
const runMoves = `(s.status IN (` + fleet.ExecutingStatusesSQL + `) OR s.status='parked' AND s.pending_answer_id IS NOT NULL)`

// threadIdle matches open threads that no session, question or message is about to move.
const threadIdle = `t.closed_at IS NULL AND coalesce(t.key,'') <> 'inbox'
 AND NOT EXISTS(SELECT 1 FROM sessions s WHERE ` + threadRuns + ` AND ` + runMoves + `)
 AND NOT EXISTS(SELECT 1 FROM sessions s JOIN questions q ON q.session_id=s.id WHERE ` + threadRuns + ` AND q.status='pending')
 AND NOT EXISTS(SELECT 1 FROM pending_messages m WHERE m.thread_id=t.id)`

func (d *Database) RecordOps(ctx context.Context, a *fleet.OpsDecision) error {
	return recordOps(ctx, d.db, a)
}

func recordOps(ctx context.Context, db execer, a *fleet.OpsDecision) error {
	review := a.IsReview()
	a.At = fleet.Now()
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	query := `INSERT INTO ops_actions(thread_id,revision,is_review,action,parent,agent_id,created_at,payload)
 SELECT ?,?,?,?,?,?,?,?`
	args := []any{a.Thread, a.Revision, review, a.Action, a.Parent, a.Agent, a.At, string(raw)}
	if review {
		query += ` FROM threads t WHERE t.id=? AND t.revision=? AND ` + reviewEligible
		args = append(args, a.Thread, a.Revision)
		if a.Action == "dispatch" {
			query += ` AND NOT EXISTS (SELECT 1 FROM ops_actions prev WHERE prev.thread_id=t.id AND prev.is_review=1 AND prev.action='dispatch')`
		}
	} else if a.Action == "correct" {
		query += ` WHERE NOT EXISTS (SELECT 1 FROM ops_actions WHERE parent=? AND action='correct')`
		args = append(args, a.Parent)
	}
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fleet.Conflict("decision is stale, already recorded, or ineligible (one follow-up per thread)")
	}
	a.ID, err = res.LastInsertId()
	return sqlErr(err)
}

// FinishOps appends a receipt. An absent receipt means the outcome is unknown.
func (d *Database) FinishOps(ctx context.Context, a *fleet.OpsDecision) error {
	return finishOps(ctx, d.db, a)
}

// AcceptOps does what Ops recommended and records that you agreed, together or not at all.
func (d *Database) AcceptOps(ctx context.Context, a *fleet.OpsDecision, disposition fleet.ThreadDisposition, reason string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	// You may have corrected it since it was read.
	var corrected bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ops_actions WHERE parent=? AND action='correct')", a.Parent).Scan(&corrected); err != nil {
		return sqlErr(err)
	}
	if corrected {
		return fleet.Conflict("that recommendation was corrected")
	}
	if _, _, err := closeThreadTx(ctx, tx, a.Thread, disposition, reason, "operator", a.Revision, fleet.Now()); err != nil {
		return err
	}
	a.Result = string(disposition)
	if err := recordOps(ctx, tx, a); err != nil {
		return err
	}
	if err := finishOps(ctx, tx, a); err != nil {
		return err
	}
	return sqlErr(tx.Commit())
}

func finishOps(ctx context.Context, db execer, a *fleet.OpsDecision) error {
	_, err := db.ExecContext(ctx, "INSERT INTO ops_results(decision,result,created_at,session_id) VALUES (?,?,?,?)", a.ID, a.Result, fleet.Now(), a.FollowUp)
	return sqlErr(err)
}

const decisionQuery = `SELECT json_set(a.payload,'$.id',a.id,'$.result',coalesce(r.result,'unconfirmed'),
 '$.follow_up',r.session_id,'$.follow_up_status',s.status,
 '$.source_thread',CASE WHEN s.thread_id IS NOT NULL AND a.thread_id!=s.thread_id THEN nullif(a.thread_id,'') END,
 '$.thread',coalesce(s.thread_id,nullif(a.thread_id,''))),
 EXISTS (SELECT 1 FROM ops_actions c WHERE c.parent=a.id AND c.action='correct')
 FROM ops_actions a LEFT JOIN ops_results r ON r.decision=a.id LEFT JOIN sessions s ON s.id=r.session_id`

func scanDecision(row rowScanner) (fleet.OpsDecision, error) {
	var raw string
	var corrected bool
	var a fleet.OpsDecision
	if err := row.Scan(&raw, &corrected); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return a, fleet.NotFound("ops decision", "")
		}
		return a, sqlErr(err)
	}
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return a, sqlErr(err)
	}
	a.Corrected = corrected
	return a, nil
}

func (d *Database) OpsDecision(ctx context.Context, id int64) (fleet.OpsDecision, error) {
	return scanDecision(d.db.QueryRowContext(ctx, decisionQuery+" WHERE a.id=?", id))
}

func (d *Database) OpsHistory(ctx context.Context, f fleet.OpsFilter) ([]fleet.OpsDecision, error) {
	var where []string
	var args []any
	for _, v := range []struct{ col, val string }{{"a.agent_id", f.Agent}, {"a.action", f.Action}, {"substr(a.created_at,1,10)", f.Day}} {
		if v.val != "" {
			where = append(where, v.col+"=?")
			args = append(args, v.val)
		}
	}
	if f.Thread != "" {
		where = append(where, "(a.thread_id=? OR s.thread_id=?)")
		args = append(args, f.Thread, f.Thread)
	}
	if f.Before > 0 {
		where = append(where, "a.id<?")
		args = append(args, f.Before)
	}
	if f.Corrected {
		where = append(where, "EXISTS(SELECT 1 FROM ops_actions c WHERE c.parent=a.id AND c.action='correct')")
	}
	q := decisionQuery
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, clampLimit(f.Limit, 100, 500))
	rows, err := d.db.QueryContext(ctx, q+" ORDER BY a.id DESC LIMIT ?", args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []fleet.OpsDecision{}
	for rows.Next() {
		a, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, sqlErr(rows.Err())
}
