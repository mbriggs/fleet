package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mbriggs/fleet/internal/fleet"
)

// AgentRosterStats aggregates per-agent roster metadata from SQLite.
type AgentRosterStats struct {
	Runtime         fleet.RuntimeState
	RoutineRuntimes map[fleet.RoutineID]fleet.RuntimeState
	Running         int
	Waiting         int
	LatestSession   *fleet.SessionRecord
	LatestEvents    []fleet.SessionEvent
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
