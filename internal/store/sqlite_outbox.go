package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/mbriggs/fleet/internal/fleet"
)

// OutboxDeliveryUpdate carries the outcome of one outbound delivery attempt.
type OutboxDeliveryUpdate struct {
	Status     fleet.DeliveryStatus
	Attempts   int
	NextAt     *fleet.Timestamp
	ErrMsg     *string
	ExternalID *string
}

// UpdateNotificationDelivery persists the result and retry schedule for a notification outbox row.
func (d *Database) UpdateNotificationDelivery(ctx context.Context, id fleet.NotificationID, upd OutboxDeliveryUpdate) error {
	var nextArg any
	if upd.NextAt != nil {
		nextArg = *upd.NextAt
	}
	_, err := d.db.ExecContext(ctx, `
		UPDATE notifications
		SET delivery_status = ?,
		    delivery_attempts = ?,
		    next_delivery_at = ?,
		    delivery_error = ?,
		    external_id = COALESCE(?, external_id)
		WHERE id = ?
	`, string(upd.Status), upd.Attempts, nextArg, upd.ErrMsg, upd.ExternalID, string(id))
	return sqlErr(err)
}

// ListDueNotificationDeliveries returns notifications whose outbox delivery is due at or before now.
func (d *Database) ListDueNotificationDeliveries(ctx context.Context, now fleet.Timestamp, limit int) ([]fleet.NotificationRecord, error) {
	lim := clampLimit(limit, 50, 200)
	q := fmt.Sprintf(`
		SELECT %s FROM notifications
		WHERE delivery_status IN ('pending', 'failed')
		  AND next_delivery_at IS NOT NULL
		  AND next_delivery_at <= ?
		ORDER BY next_delivery_at ASC, created_at ASC
		LIMIT ?
	`, notificationColumns)
	return queryNotifications(ctx, d.db, q, now, lim)
}

// UpdateQuestionDelivery persists the result and retry schedule for an outbound question delivery.
func (d *Database) UpdateQuestionDelivery(ctx context.Context, id fleet.QuestionID, upd OutboxDeliveryUpdate) error {
	var nextArg any
	if upd.NextAt != nil {
		nextArg = *upd.NextAt
	}
	_, err := d.db.ExecContext(ctx, `
		UPDATE questions
		SET delivery_status = ?,
		    delivery_attempts = ?,
		    next_delivery_at = ?,
		    delivery_error = ?,
		    external_id = COALESCE(?, external_id)
		WHERE id = ?
	`, string(upd.Status), upd.Attempts, nextArg, upd.ErrMsg, upd.ExternalID, string(id))
	return sqlErr(err)
}

// ListDueQuestionDeliveries returns still-pending questions whose outbound Telegram delivery is due.
func (d *Database) ListDueQuestionDeliveries(ctx context.Context, now fleet.Timestamp, limit int) ([]fleet.QuestionRecord, error) {
	lim := clampLimit(limit, 50, 200)
	q := fmt.Sprintf(`
		SELECT %s FROM questions
		WHERE status = 'pending'
		  AND delivery_status IN ('pending', 'failed')
		  AND next_delivery_at IS NOT NULL
		  AND next_delivery_at <= ?
		ORDER BY next_delivery_at ASC, created_at ASC
		LIMIT ?
	`, questionColumns)
	return queryQuestions(ctx, d.db, q, now, lim)
}

// ClearStaleQuestionDeliveries stops retries for questions that are no longer pending.
func (d *Database) ClearStaleQuestionDeliveries(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `
		UPDATE questions
		SET next_delivery_at = NULL
		WHERE status != 'pending' AND next_delivery_at IS NOT NULL
	`)
	return sqlErr(err)
}

// EnqueueSessionReply atomically clears sessions.reply_channel and inserts a durable outbound_replies row
// when the session still expects a reply on channel (e.g. "telegram").
func (d *Database) EnqueueSessionReply(
	ctx context.Context,
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	channel string,
	body string,
	status fleet.DeliveryStatus,
	nextAt *fleet.Timestamp,
) (fleet.OutboundReplyRecord, bool, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.OutboundReplyRecord{}, false, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	var curChan sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT reply_channel FROM sessions WHERE id = ?", string(sessionID)).Scan(&curChan)
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.OutboundReplyRecord{}, false, nil
	}
	if err != nil {
		return fleet.OutboundReplyRecord{}, false, sqlErr(err)
	}
	if !curChan.Valid || curChan.String != channel {
		return fleet.OutboundReplyRecord{}, false, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET reply_channel = NULL WHERE id = ?", string(sessionID)); err != nil {
		return fleet.OutboundReplyRecord{}, false, sqlErr(err)
	}

	replyID := fleet.NewOutboundReplyID()
	createdAt := fleet.Now()
	var nextArg any
	if nextAt != nil {
		nextArg = *nextAt
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbound_replies (
			id, session_id, agent_id, body, delivery_status, delivery_attempts, next_delivery_at, created_at
		) VALUES (?, ?, ?, ?, ?, 0, ?, ?)
	`, string(replyID), string(sessionID), string(agentID), body, string(status), nextArg, createdAt); err != nil {
		return fleet.OutboundReplyRecord{}, false, sqlErr(err)
	}
	if err := tx.Commit(); err != nil {
		return fleet.OutboundReplyRecord{}, false, sqlErr(err)
	}
	sidCopy := sessionID
	return fleet.OutboundReplyRecord{
		ID:             replyID,
		SessionID:      &sidCopy,
		AgentID:        agentID,
		Body:           body,
		DeliveryStatus: status,
		NextDeliveryAt: nextAt,
		CreatedAt:      createdAt,
	}, true, nil
}

// UpdateOutboundReplyDelivery persists the outcome and retry schedule for an outbound reply row.
func (d *Database) UpdateOutboundReplyDelivery(ctx context.Context, id fleet.OutboundReplyID, upd OutboxDeliveryUpdate) error {
	var nextArg any
	if upd.NextAt != nil {
		nextArg = *upd.NextAt
	}
	_, err := d.db.ExecContext(ctx, `
		UPDATE outbound_replies
		SET delivery_status = ?,
		    delivery_attempts = ?,
		    next_delivery_at = ?,
		    delivery_error = ?,
		    external_id = COALESCE(?, external_id)
		WHERE id = ?
	`, string(upd.Status), upd.Attempts, nextArg, upd.ErrMsg, upd.ExternalID, string(id))
	return sqlErr(err)
}

// ListDueOutboundReplies returns outbound ops replies due for delivery at or before now.
func (d *Database) ListDueOutboundReplies(ctx context.Context, now fleet.Timestamp, limit int) ([]fleet.OutboundReplyRecord, error) {
	lim := clampLimit(limit, 50, 200)
	q := fmt.Sprintf(`
		SELECT %s FROM outbound_replies
		WHERE delivery_status IN ('pending', 'failed')
		  AND next_delivery_at IS NOT NULL
		  AND next_delivery_at <= ?
		ORDER BY next_delivery_at ASC, created_at ASC
		LIMIT ?
	`, outboundReplyColumns)
	return queryOutboundReplies(ctx, d.db, q, now, lim)
}

// ListOutboundRepliesForSession lists outbound reply rows recorded for a session (for inspection/tests).
func (d *Database) ListOutboundRepliesForSession(ctx context.Context, sid fleet.SessionID) ([]fleet.OutboundReplyRecord, error) {
	q := fmt.Sprintf("SELECT %s FROM outbound_replies WHERE session_id = ? ORDER BY created_at ASC", outboundReplyColumns)
	return queryOutboundReplies(ctx, d.db, q, string(sid))
}

func queryOutboundReplies(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.OutboundReplyRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.OutboundReplyRecord{}
	for rows.Next() {
		rec, err := scanOutboundReply(rows)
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

func scanOutboundReply(s rowScanner) (fleet.OutboundReplyRecord, error) {
	var (
		idStr, aidStr, body, delivStr, createdStr string
		sidStr, nextAtStr, delivErrStr, extStr    sql.NullString
		delivAttempts                             int
	)
	if err := s.Scan(
		&idStr, &sidStr, &aidStr, &body, &delivStr, &delivAttempts, &nextAtStr, &delivErrStr, &extStr, &createdStr,
	); err != nil {
		return fleet.OutboundReplyRecord{}, sqlErr(err)
	}
	rid, err := fleet.ParseOutboundReplyID(idStr)
	if err != nil {
		return fleet.OutboundReplyRecord{}, err
	}
	sid, err := parseOptionalSessionID(sidStr)
	if err != nil {
		return fleet.OutboundReplyRecord{}, err
	}
	aid, err := fleet.ParseAgentID(aidStr)
	if err != nil {
		return fleet.OutboundReplyRecord{}, err
	}
	deliv, err := fleet.ParseDeliveryStatus(delivStr)
	if err != nil {
		deliv = fleet.DeliveryPending
	}
	nextAt, err := parseOptionalTimestamp(nextAtStr, "outbound_reply next_delivery_at")
	if err != nil {
		return fleet.OutboundReplyRecord{}, err
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.OutboundReplyRecord{}, fleet.StoreErr("invalid outbound_reply created_at", err)
	}
	return fleet.OutboundReplyRecord{
		ID:               rid,
		SessionID:        sid,
		AgentID:          aid,
		Body:             body,
		DeliveryStatus:   deliv,
		DeliveryAttempts: delivAttempts,
		NextDeliveryAt:   nextAt,
		DeliveryError:    nullStrPtr(delivErrStr),
		ExternalID:       nullStrPtr(extStr),
		CreatedAt:        createdAt,
	}, nil
}

// EnqueuePendingMessage appends an inbound message for a busy serialized agent to coalesce into its next turn.
func (d *Database) EnqueuePendingMessage(ctx context.Context, agentID fleet.AgentID, body string, replyChannel *string) (fleet.PendingMessage, error) {
	createdAt := fleet.Now()
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO pending_messages (agent_id, body, reply_channel, created_at)
		VALUES (?, ?, ?, ?)
	`, string(agentID), body, replyChannel, createdAt)
	if err != nil {
		return fleet.PendingMessage{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	return fleet.PendingMessage{
		ID:           id,
		AgentID:      agentID,
		Body:         body,
		ReplyChannel: replyChannel,
		CreatedAt:    createdAt,
	}, nil
}

// ClaimPendingMessages atomically reads and removes all queued inbound messages for agentID in FIFO order.
func (d *Database) ClaimPendingMessages(ctx context.Context, agentID fleet.AgentID) ([]fleet.PendingMessage, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	msgs, err := readPendingMessages(ctx, tx, agentID)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	lastID := msgs[len(msgs)-1].ID
	if _, err := tx.ExecContext(ctx, "DELETE FROM pending_messages WHERE agent_id = ? AND thread_id IS NULL AND id <= ?", string(agentID), lastID); err != nil {
		return nil, sqlErr(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, sqlErr(err)
	}
	return msgs, nil
}

func readPendingMessages(ctx context.Context, q queryer, agentID fleet.AgentID) ([]fleet.PendingMessage, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, agent_id, body, reply_channel, created_at
		FROM pending_messages
		WHERE agent_id = ? AND thread_id IS NULL
		ORDER BY id ASC
	`, string(agentID))
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []fleet.PendingMessage
	for rows.Next() {
		var (
			id                  int64
			aidStr, body, tsStr string
			replyChan           sql.NullString
		)
		if err := rows.Scan(&id, &aidStr, &body, &replyChan, &tsStr); err != nil {
			return nil, sqlErr(err)
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		ts, err := fleet.ParseTimestamp(tsStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid pending_message created_at", err)
		}
		msgs = append(msgs, fleet.PendingMessage{
			ID:           id,
			AgentID:      aid,
			Body:         body,
			ReplyChannel: nullStrPtr(replyChan),
			CreatedAt:    ts,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return msgs, nil
}

// ListAgentsWithPendingMessages returns distinct agents that have queued inbound messages waiting.
func (d *Database) ListAgentsWithPendingMessages(ctx context.Context) ([]fleet.AgentID, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT DISTINCT agent_id FROM pending_messages WHERE thread_id IS NULL ORDER BY agent_id ASC")
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var out []fleet.AgentID
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, sqlErr(err)
		}
		aid, err := fleet.ParseAgentID(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, aid)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// DeliveryCurrent rechecks a due row after the daemon reserves its ID.
// The scheduler may have read the row before another sender finished.
func (d *Database) DeliveryCurrent(ctx context.Context, id any, attempts int) (bool, error) {
	var query string
	switch id.(type) {
	case fleet.NotificationID:
		query = "SELECT 1 FROM notifications WHERE id = ?"
	case fleet.QuestionID:
		query = "SELECT 1 FROM questions WHERE id = ? AND status = 'pending'"
	case fleet.OutboundReplyID:
		query = "SELECT 1 FROM outbound_replies WHERE id = ?"
	default:
		return false, fmt.Errorf("unknown delivery ID %T", id)
	}
	var one int
	err := d.db.QueryRowContext(ctx, query+" AND delivery_attempts = ? AND next_delivery_at IS NOT NULL AND delivery_status IN ('pending','failed')", id, attempts).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, sqlErr(err)
}
