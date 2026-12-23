package store

import (
	"context"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

const spendRuns = 60

// Spend adds up what runs that started since then used. Days follow since's time zone.
func (d *Database) Spend(ctx context.Context, since time.Time) (fleet.Spend, error) {
	out := fleet.Spend{Rows: []fleet.SpendRow{}, Runs: []fleet.SpendRun{}}
	from := fleet.NewTimestamp(since.UTC())
	rows, err := d.db.QueryContext(ctx, `SELECT created_at, agent_id, COALESCE(routine_id,''), harness, input_tokens, output_tokens, cost_usd
 FROM sessions WHERE created_at >= ? AND (input_tokens > 0 OR output_tokens > 0 OR cost_usd > 0) ORDER BY created_at DESC`, from)
	if err != nil {
		return out, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	at := map[fleet.SpendRow]int{}
	for rows.Next() {
		var created string
		var key fleet.SpendRow
		var input, output int64
		var cost *float64
		if err := rows.Scan(&created, &key.AgentID, &key.RoutineID, &key.Harness, &input, &output, &cost); err != nil {
			return out, sqlErr(err)
		}
		ts, err := fleet.ParseTimestamp(created)
		if err != nil {
			return out, err
		}
		key.Day = ts.Time.In(since.Location()).Format(time.DateOnly)
		i, ok := at[key]
		if !ok {
			i = len(out.Rows)
			at[key] = i
			out.Rows = append(out.Rows, key)
		}
		out.Rows[i].Add(input, output, cost)
	}
	if err := rows.Err(); err != nil {
		return out, sqlErr(err)
	}
	out.Runs, err = d.costliestRuns(ctx, from)
	return out, err
}

func (d *Database) costliestRuns(ctx context.Context, from fleet.Timestamp) ([]fleet.SpendRun, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT s.id, s.agent_id, COALESCE(s.routine_id,''), COALESCE(t.title,''), s.input_tokens, s.output_tokens, s.cost_usd, s.created_at
 FROM sessions s LEFT JOIN threads t ON t.id=s.thread_id WHERE s.created_at >= ? AND s.cost_usd > 0 ORDER BY s.cost_usd DESC LIMIT ?`, from, spendRuns)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	out := []fleet.SpendRun{}
	for rows.Next() {
		var r fleet.SpendRun
		var created string
		if err := rows.Scan(&r.SessionID, &r.AgentID, &r.RoutineID, &r.Title, &r.InputTokens, &r.OutputTokens, &r.CostUSD, &created); err != nil {
			return nil, sqlErr(err)
		}
		if r.CreatedAt, err = fleet.ParseTimestamp(created); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, sqlErr(rows.Err())
}
