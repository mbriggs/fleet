package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/mbriggs/fleet/internal/fleet"
)

func migrateSummaries(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS daily_summaries (
 day TEXT PRIMARY KEY, agent_id TEXT NOT NULL, session_id TEXT NOT NULL, body TEXT NOT NULL,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL, seen_at TEXT, queued_at TEXT, notification_id TEXT)`)
	return sqlErr(err)
}

// SaveSummary writes the summary for a day. Writing it again replaces the text only, so a day is never
// sent twice. When it was first written stays too, so rewriting can neither put off sending it nor make an old
// one news again.
func (d *Database) SaveSummary(ctx context.Context, s fleet.DailySummary) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO daily_summaries(day,agent_id,session_id,body,created_at,updated_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(day) DO UPDATE SET agent_id=excluded.agent_id, session_id=excluded.session_id, body=excluded.body, updated_at=excluded.updated_at`,
		s.Day, s.AgentID, s.SessionID, s.Body, s.CreatedAt, s.UpdatedAt)
	return sqlErr(err)
}

// UpdateSummary replaces the text of the latest summary if it was first written after oldest. It reports false if
// there's none that recent. The same text again changes nothing, so it doesn't look like news.
func (d *Database) UpdateSummary(ctx context.Context, s fleet.DailySummary, oldest fleet.Timestamp) (bool, error) {
	res, err := d.db.ExecContext(ctx, `UPDATE daily_summaries SET agent_id=?, session_id=?, body=?,
 updated_at=CASE WHEN body=? THEN updated_at ELSE ? END
 WHERE day=(SELECT MAX(day) FROM daily_summaries) AND created_at>?`, s.AgentID, s.SessionID, s.Body, s.Body, s.UpdatedAt, oldest)
	if err != nil {
		return false, sqlErr(err)
	}
	n, err := res.RowsAffected()
	return n == 1, sqlErr(err)
}

// LatestSummary returns nil if there has never been one.
func (d *Database) LatestSummary(ctx context.Context) (*fleet.DailySummary, error) {
	var s fleet.DailySummary
	var created, updated string
	var seen, queued, delivered sql.NullString
	err := d.db.QueryRowContext(ctx, `SELECT s.day,s.agent_id,s.session_id,s.body,s.created_at,s.updated_at,s.seen_at,s.queued_at,
 CASE WHEN n.delivery_status='delivered' THEN s.queued_at END
 FROM daily_summaries s LEFT JOIN notifications n ON n.id=s.notification_id ORDER BY s.day DESC LIMIT 1`).Scan(&s.Day, &s.AgentID, &s.SessionID, &s.Body, &created, &updated, &seen, &queued, &delivered)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, sqlErr(err)
	}
	if s.CreatedAt, err = fleet.ParseTimestamp(created); err != nil {
		return nil, err
	}
	if s.UpdatedAt, err = fleet.ParseTimestamp(updated); err != nil {
		return nil, err
	}
	for raw, dst := range map[*sql.NullString]**fleet.Timestamp{&seen: &s.SeenAt, &queued: &s.QueuedAt, &delivered: &s.DeliveredAt} {
		if raw.Valid && raw.String != "" {
			ts, err := fleet.ParseTimestamp(raw.String)
			if err != nil {
				return nil, err
			}
			*dst = &ts
		}
	}
	return &s, nil
}

// MarkSummarySeen reports whether there was anything new to read.
func (d *Database) MarkSummarySeen(ctx context.Context, day string, at fleet.Timestamp) (bool, error) {
	res, err := d.db.ExecContext(ctx, `UPDATE daily_summaries SET seen_at=? WHERE day=? AND (seen_at IS NULL OR seen_at<updated_at)`, at, day)
	if err != nil {
		return false, sqlErr(err)
	}
	n, err := res.RowsAffected()
	return n == 1, sqlErr(err)
}

// QueueSummary marks a summary sent and queues its notification together, so stopping in between can neither
// lose it nor send it twice. It reports false if the operator has read it, it's queued already, or Ops has
// changed it since it was loaded.
func (d *Database) QueueSummary(ctx context.Context, s fleet.DailySummary, at fleet.Timestamp, req NewNotification) (fleet.NotificationRecord, bool, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.NotificationRecord{}, false, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE daily_summaries SET queued_at=?, notification_id=?
 WHERE day=? AND body=? AND seen_at IS NULL AND queued_at IS NULL`, at, string(req.ID), s.Day, s.Body)
	if err != nil {
		return fleet.NotificationRecord{}, false, sqlErr(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fleet.NotificationRecord{}, false, sqlErr(err)
	}
	notif, err := insertNotification(ctx, tx, req)
	if err != nil {
		return fleet.NotificationRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return fleet.NotificationRecord{}, false, sqlErr(err)
	}
	return notif, true, nil
}

// ClearOutdatedSummaryDeliveries stops retries for summaries that have been read or are no longer news.
func (d *Database) ClearOutdatedSummaryDeliveries(ctx context.Context, oldest fleet.Timestamp) error {
	_, err := d.db.ExecContext(ctx, `UPDATE notifications SET next_delivery_at=NULL, delivery_status='local_only'
 WHERE source='summary' AND next_delivery_at IS NOT NULL
 AND id IN (SELECT notification_id FROM daily_summaries WHERE seen_at IS NOT NULL OR created_at<?)`, oldest)
	return sqlErr(err)
}
