package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/mbriggs/fleet/internal/fleet"
)

// OutcomeCircuitResult reports the updated runtime state and whether the circuit just tripped.
type OutcomeCircuitResult struct {
	Runtime      fleet.RuntimeState
	NewlyTripped bool
}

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

// QueuePatrol atomically coalesces failures even when several sessions finish together.
func (d *Database) QueuePatrol(ctx context.Context, ops fleet.AgentID, routine fleet.RoutineID, due, since fleet.Timestamp) (bool, error) {
	res, err := d.db.ExecContext(ctx, `INSERT INTO one_shots(id,agent_id,routine_id,run_at,status,created_at)
 SELECT ?,?,?,?,'pending',? WHERE NOT EXISTS(
 SELECT 1 FROM one_shots WHERE agent_id=? AND routine_id=? AND (status='pending' OR created_at>=?))
 AND NOT EXISTS(SELECT 1 FROM sessions WHERE agent_id=? AND routine_id=? AND status IN (`+fleet.ExecutingStatusesSQL+`))`,
		fleet.NewOneShotID(), ops, routine, due, fleet.Now(), ops, routine, since, ops, routine)
	if err != nil {
		return false, sqlErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, sqlErr(err)
}
