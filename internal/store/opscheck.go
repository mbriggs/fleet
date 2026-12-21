package store

import (
	"context"
	"database/sql"

	"github.com/mbriggs/fleet/internal/fleet"
)

func migrateOpsChecks(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ops_checks (
 key TEXT PRIMARY KEY, detail TEXT NOT NULL, opened_at TEXT NOT NULL,
 ops_told_at TEXT, operator_told_at TEXT)`)
	return sqlErr(err)
}

func (d *Database) OpsChecks(ctx context.Context) ([]fleet.OpsCheck, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT key,detail,opened_at,ops_told_at,operator_told_at FROM ops_checks ORDER BY opened_at,key")
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []fleet.OpsCheck{}
	for rows.Next() {
		var c fleet.OpsCheck
		var opened string
		var ops, operator sql.NullString
		if err := rows.Scan(&c.Key, &c.Detail, &opened, &ops, &operator); err != nil {
			return nil, sqlErr(err)
		}
		if c.OpenedAt, err = fleet.ParseTimestamp(opened); err != nil {
			return nil, err
		}
		if c.OpsToldAt, err = nullTimestamp(ops); err != nil {
			return nil, err
		}
		if c.OperatorToldAt, err = nullTimestamp(operator); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, sqlErr(rows.Err())
}

func nullTimestamp(raw sql.NullString) (*fleet.Timestamp, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	ts, err := fleet.ParseTimestamp(raw.String)
	if err != nil {
		return nil, err
	}
	return &ts, nil
}

func (d *Database) SaveOpsCheck(ctx context.Context, c fleet.OpsCheck) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO ops_checks(key,detail,opened_at,ops_told_at,operator_told_at) VALUES (?,?,?,?,?)
 ON CONFLICT(key) DO UPDATE SET detail=excluded.detail,ops_told_at=excluded.ops_told_at,operator_told_at=excluded.operator_told_at`,
		c.Key, c.Detail, c.OpenedAt, c.OpsToldAt, c.OperatorToldAt)
	return sqlErr(err)
}

func (d *Database) DeleteOpsCheck(ctx context.Context, key string) error {
	_, err := d.db.ExecContext(ctx, "DELETE FROM ops_checks WHERE key=?", key)
	return sqlErr(err)
}

// WaitingThreads lists every thread eligible for review. The wait starts at the
// first update since the last review or operator post, so a busy thread cannot
// reset its own clock.
func (d *Database) WaitingThreads(ctx context.Context) ([]fleet.WaitingThread, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT t.id,t.title,coalesce((
  SELECT min(p.created_at) FROM thread_posts p WHERE p.thread_id=t.id
  AND p.id > coalesce((SELECT max(o.id) FROM thread_posts o WHERE o.thread_id=t.id AND o.author_kind='operator'),0)
  AND p.created_at > coalesce((SELECT max(a.created_at) FROM ops_actions a WHERE a.thread_id=t.id AND a.is_review=1),'')
 ),t.updated_at),
 (SELECT max(s.finished_at) FROM sessions s WHERE s.thread_id=t.id)
 FROM threads t WHERE `+reviewEligible+` ORDER BY t.updated_at,t.id`)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []fleet.WaitingThread
	for rows.Next() {
		var w fleet.WaitingThread
		var id, since string
		var idle sql.NullString
		if err := rows.Scan(&id, &w.Title, &since, &idle); err != nil {
			return nil, sqlErr(err)
		}
		w.ID = fleet.ThreadID(id)
		if w.Since, err = fleet.ParseTimestamp(since); err != nil {
			return nil, err
		}
		if w.IdleSince, err = nullTimestamp(idle); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, sqlErr(rows.Err())
}

// RecentRoutineRuns lists a routine's finished runs, newest first.
func (d *Database) RecentRoutineRuns(ctx context.Context, agent fleet.AgentID, routine fleet.RoutineID, limit int) ([]fleet.RoutineRun, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT s.status,s.created_at,s.finished_at,
 EXISTS(SELECT 1 FROM ops_actions a WHERE a.is_review=1 AND json_extract(a.payload,'$.session')=s.id)
 FROM sessions s WHERE s.agent_id=? AND s.routine_id=? AND s.finished_at IS NOT NULL
 AND s.status NOT IN (`+fleet.ExecutingStatusesSQL+`,'parked')
 ORDER BY s.created_at DESC LIMIT ?`, string(agent), string(routine), limit)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []fleet.RoutineRun
	for rows.Next() {
		var r fleet.RoutineRun
		var created, finished string
		if err := rows.Scan(&r.Status, &created, &finished, &r.Decided); err != nil {
			return nil, sqlErr(err)
		}
		if r.CreatedAt, err = fleet.ParseTimestamp(created); err != nil {
			return nil, err
		}
		if r.Finished, err = fleet.ParseTimestamp(finished); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, sqlErr(rows.Err())
}
