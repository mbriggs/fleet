package store

import (
	"context"

	"github.com/mbriggs/fleet/internal/fleet"
)

// EnqueuePendingMessage appends an inbound message for a busy serialized agent to coalesce into its next turn.
func (d *Database) EnqueuePendingMessage(ctx context.Context, agentID fleet.AgentID, body string) (fleet.PendingMessage, error) {
	createdAt := fleet.Now()
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO pending_messages (agent_id, body, created_at)
		VALUES (?, ?, ?)
	`, string(agentID), body, createdAt)
	if err != nil {
		return fleet.PendingMessage{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	return fleet.PendingMessage{
		ID:        id,
		AgentID:   agentID,
		Body:      body,
		CreatedAt: createdAt,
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
		SELECT id, agent_id, body, created_at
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
		)
		if err := rows.Scan(&id, &aidStr, &body, &tsStr); err != nil {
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
			ID:        id,
			AgentID:   aid,
			Body:      body,
			CreatedAt: ts,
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
