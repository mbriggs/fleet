package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/mbriggs/fleet/internal/fleet"
)

func (d *Database) Report(ctx context.Context, id fleet.SessionID, r fleet.Report) error {
	if err := r.Validate(); err != nil {
		return err
	}
	res, err := d.db.ExecContext(ctx, `INSERT INTO reports(session_id,agent_id,kind,key,state,detail,created_at)
 SELECT id,agent_id,?,?,?,?,? FROM sessions WHERE id=? AND status='running'`, r.Kind, r.Key, r.State, r.Detail, fleet.Now(), id)
	if err != nil {
		return sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fleet.Conflict("reports require a running session")
	}
	return nil
}

// ResolveWork records an operator decision against the current observation
// without impersonating a session or rewriting its historical result.
func (d *Database) ResolveWork(ctx context.Context, agent fleet.AgentID, r fleet.Report, revision int64) error {
	if err := r.ValidateResolution(); err != nil {
		return err
	}
	res, err := d.db.ExecContext(ctx, `INSERT INTO reports(agent_id,kind,key,state,detail,created_at)
 SELECT w.agent_id,w.kind,w.key,?,?,? FROM work_items w JOIN reports r ON r.id=w.report_id
 WHERE w.agent_id=? AND w.kind=? AND (CASE WHEN w.kind='outcome' THEN r.session_id ELSE w.key END)=?
 AND (?=0 OR w.report_id=?)`, r.State, r.Detail, fleet.Now(), agent, r.Kind, r.Key, revision, revision)
	if err != nil {
		return sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if revision != 0 {
			return fleet.Conflict("Item changed. Review the latest report before resolving it.")
		}
		return fleet.NotFound("open item", r.Key)
	}
	return nil
}

func (d *Database) OpenWork(ctx context.Context, agent *fleet.AgentID) ([]fleet.WorkItem, error) {
	query := `SELECT r.id,s.status,w.agent_id,coalesce(s.routine_id,''),r.session_id,w.kind,CASE WHEN w.kind='outcome' THEN r.session_id ELSE w.key END,r.state,r.detail,r.created_at,w.last_healthy_at
 FROM work_items w CROSS JOIN reports r ON r.id=w.report_id
 JOIN sessions s ON s.id=r.session_id`
	var args []any
	if agent != nil {
		query += " WHERE w.agent_id=?"
		args = append(args, *agent)
	}
	rows, err := d.db.QueryContext(ctx, query+" ORDER BY r.created_at,w.key,w.agent_id", args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []fleet.WorkItem{}
	for rows.Next() {
		var w fleet.WorkItem
		var status fleet.SessionStatus
		if err := rows.Scan(&w.Revision, &status, &w.Agent, &w.Routine, &w.Session, &w.Kind, &w.Key, &w.State, &w.Detail, &w.Updated, &w.LastHealthy); err != nil {
			return nil, sqlErr(err)
		}
		w.Attention = w.State.IsAttention() || status == fleet.StatusCompleted && w.State.AsOutcome() == fleet.OutcomePartial
		out = append(out, w)
	}
	return out, sqlErr(rows.Err())
}

var pullRequest = regexp.MustCompile(`^https://github\.com/[-a-zA-Z0-9_.]+/[-a-zA-Z0-9_.]+/pull/[1-9][0-9]*/?$`)

type workOutcome struct {
	state  fleet.SessionOutcome
	detail string
}

// Rank the latest report per key within this attempt. A blocked or incomplete
// observation beats a conflicting success, including its evidence.
func sessionOutcome(ctx context.Context, tx *sql.Tx, s fleet.SessionRecord, status fleet.SessionStatus) (workOutcome, error) {
	if status.IsFailure() {
		return workOutcome{state: fleet.OutcomeFailed}, nil
	}
	if status != fleet.StatusCompleted {
		return workOutcome{}, nil
	}
	declared, err := declaredOutcome(ctx, tx, s)
	if err != nil {
		return workOutcome{}, err
	}
	result, err := validateDelivery(ctx, tx, s, declared)
	if err != nil {
		return workOutcome{}, err
	}
	alert := result
	rows, err := tx.QueryContext(ctx, `SELECT kind,key,state,detail FROM reports WHERE session_id=? AND id>(SELECT report_start FROM sessions WHERE id=?) AND kind<>'outcome' ORDER BY id DESC`, s.ID, s.ID)
	if err != nil {
		return workOutcome{}, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[[2]string]bool{}
	for rows.Next() {
		var kind, key, detail string
		var state fleet.ReportState
		if err := rows.Scan(&kind, &key, &state, &detail); err != nil {
			return workOutcome{}, sqlErr(err)
		}
		k := [2]string{kind, key}
		if seen[k] {
			continue
		}
		seen[k] = true
		// Only an explicit, matching gap backs the routine declaration.
		// A delivery downgrade or different severity has independent evidence.
		if state == fleet.ReportState(declared.state) && (state == fleet.StateBlocked || state == fleet.StatePartial) {
			alert = workOutcome{}
		}
		candidate := state.AsOutcome()
		if candidate == fleet.OutcomeBlocked && result.state != fleet.OutcomeFailed && result.state != fleet.OutcomeBlocked ||
			candidate == fleet.OutcomePartial && !fleet.ReportState(result.state).IsAttention() {
			result = workOutcome{candidate, detail}
		}
	}
	if err := rows.Err(); err != nil {
		return workOutcome{}, sqlErr(err)
	}
	if declared.state == "" || declared.state == fleet.OutcomeUnreported {
		return result, nil
	}
	return result, projectSessionOutcome(ctx, tx, s, alert, fleet.Now())
}

// Keep one current outcome per routine. Expose its session ID in OpenWork
// so a delayed acknowledgement cannot close a newer run's alert.
func projectSessionOutcome(ctx context.Context, tx *sql.Tx, s fleet.SessionRecord, declared workOutcome, at fleet.Timestamp) error {
	scope := "@agent"
	if s.RoutineID != nil {
		scope = string(*s.RoutineID)
	}
	if fleet.ReportState(declared.state).IsAttention() {
		_, err := tx.ExecContext(ctx, `INSERT INTO reports(session_id,agent_id,kind,key,state,detail,created_at)
 VALUES(?,?,'outcome',?,?,?,?)`, s.ID, s.AgentID, scope, declared.state, declared.detail, at)
		return sqlErr(err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO reports(session_id,agent_id,kind,key,state,detail,created_at)
 SELECT ?,agent_id,kind,key,'acknowledged','Superseded by routine result',? FROM work_items
 WHERE agent_id=? AND kind='outcome' AND key=?`, s.ID, at, s.AgentID, scope)
	return sqlErr(err)
}

// HasReportedOutcome reports whether the session declared an outcome during its current attempt.
func (d *Database) HasReportedOutcome(ctx context.Context, id fleet.SessionID) (bool, error) {
	var ok bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reports WHERE session_id=? AND id>(SELECT report_start FROM sessions WHERE id=?) AND kind='outcome' AND key='')`, id, id).Scan(&ok)
	return ok, sqlErr(err)
}

func declaredOutcome(ctx context.Context, tx *sql.Tx, s fleet.SessionRecord) (workOutcome, error) {
	var state fleet.ReportState
	var detail string
	err := tx.QueryRowContext(ctx, `SELECT state,detail FROM reports WHERE session_id=? AND id>(SELECT report_start FROM sessions WHERE id=?) AND kind='outcome' AND key='' ORDER BY id DESC LIMIT 1`, s.ID, s.ID).Scan(&state, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		if s.RoutineID != nil {
			return workOutcome{state: fleet.OutcomeUnreported}, nil
		}
		return workOutcome{}, nil
	}
	if err != nil {
		return workOutcome{}, sqlErr(err)
	}
	return workOutcome{state.AsOutcome(), detail}, nil
}

func validateDelivery(ctx context.Context, tx *sql.Tx, s fleet.SessionRecord, outcome workOutcome) (workOutcome, error) {
	if s.Snapshot.Delivery == fleet.DeliveryPR && outcome.state == fleet.OutcomeDelivered {
		rows, err := tx.QueryContext(ctx, `SELECT location FROM artifacts WHERE session_id=? AND id>(SELECT artifact_start FROM sessions WHERE id=?)`, s.ID, s.ID)
		if err != nil {
			return workOutcome{}, sqlErr(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var location string
			if err := rows.Scan(&location); err != nil {
				return workOutcome{}, sqlErr(err)
			}
			if pullRequest.MatchString(location) {
				return outcome, nil
			}
		}
		if err := rows.Err(); err != nil {
			return workOutcome{}, sqlErr(err)
		}
		return workOutcome{fleet.OutcomePartial, "Missing GitHub PR artifact for this attempt."}, nil
	}
	if s.Snapshot.Delivery == fleet.DeliveryPR && outcome.state == fleet.OutcomeHealthy {
		return workOutcome{fleet.OutcomePartial, "PR routine reported health without a delivery or an empty queue."}, nil
	}
	return outcome, nil
}

func finishOutcome(ctx context.Context, tx *sql.Tx, s fleet.SessionRecord, upd FinishSessionUpdate) (workOutcome, error) {
	if upd.Check == nil {
		return sessionOutcome(ctx, tx, s, upd.Status)
	}
	if s.Status != fleet.StatusPreparing || upd.Status != fleet.StatusSkipped {
		return workOutcome{}, fleet.InvalidInput("unexpected collector result")
	}
	now := fleet.Now()
	for _, key := range upd.Check.Coverage {
		if _, err := tx.ExecContext(ctx, `INSERT INTO reports(session_id,agent_id,kind,key,state,detail,created_at)
 VALUES(?,?,'coverage',?,'healthy',?,?)`, s.ID, s.AgentID, key, upd.Check.Detail, now); err != nil {
			return workOutcome{}, sqlErr(err)
		}
	}
	outcome := workOutcome{upd.Check.State, upd.Check.Detail}
	return outcome, projectSessionOutcome(ctx, tx, s, outcome, now)
}
