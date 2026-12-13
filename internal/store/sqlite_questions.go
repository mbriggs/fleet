package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mbriggs/fleet/internal/fleet"
)

// NewQuestion creates a pending human question.
type NewQuestion struct {
	ID        fleet.QuestionID
	SessionID *fleet.SessionID
	AgentID   *fleet.AgentID
	Body      string
	Options   []string
}

// NewNotification records an immutable notification.
type NewNotification struct {
	ID             fleet.NotificationID
	SessionID      *fleet.SessionID
	AgentID        *fleet.AgentID
	Source         fleet.NotificationSource
	DeliveryStatus fleet.DeliveryStatus
	DeliveryError  *string
	Body           string
	ExternalID     *string
}

func (d *Database) CreateQuestion(ctx context.Context, req NewQuestion) (fleet.QuestionRecord, error) {
	createdAt := fleet.Now()
	opts := req.Options
	if opts == nil {
		opts = []string{}
	}
	optsJSON, err := json.Marshal(opts)
	if err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr("serializing options", err)
	}
	var sidArg, aidArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO questions (id, session_id, agent_id, status, body, options_json, created_at)
		VALUES (?, ?, ?, 'pending', ?, ?, ?)
	`, string(req.ID), sidArg, aidArg, req.Body, string(optsJSON), createdAt); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return fleet.QuestionRecord{
		ID:        req.ID,
		SessionID: req.SessionID,
		AgentID:   req.AgentID,
		Status:    fleet.QuestionPending,
		Body:      req.Body,
		Options:   opts,
		CreatedAt: createdAt,
	}, nil
}

func (d *Database) SetQuestionExternalID(ctx context.Context, id fleet.QuestionID, externalID string) error {
	_, err := d.db.ExecContext(ctx, "UPDATE questions SET external_id = ? WHERE id = ?", externalID, string(id))
	return sqlErr(err)
}

func (d *Database) AnswerQuestion(ctx context.Context, id fleet.QuestionID, answer string) (fleet.QuestionRecord, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	var statusStr string
	err = tx.QueryRowContext(ctx, "SELECT status FROM questions WHERE id = ?", string(id)).Scan(&statusStr)
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, fleet.NotFound("question", string(id))
	}
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	status, err := fleet.ParseQuestionStatus(statusStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	if status != fleet.QuestionPending {
		return fleet.QuestionRecord{}, fleet.InvalidTransition("question", string(id), string(status), string(fleet.QuestionAnswered))
	}

	now := fleet.Now()
	res, err := tx.ExecContext(ctx, `
		UPDATE questions SET status = 'answered', answer = ?, answered_at = ?
		WHERE id = ? AND status = 'pending'
	`, answer, now, string(id))
	if err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.QuestionRecord{}, fleet.InvalidTransition("question", string(id), string(status), string(fleet.QuestionAnswered))
	}
	q, found, err := fetchQuestionQuery(ctx, tx, id)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	if !found {
		return fleet.QuestionRecord{}, fleet.NotFound("question", string(id))
	}
	if err := tx.Commit(); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return q, nil
}

func (d *Database) ExpireQuestion(ctx context.Context, id fleet.QuestionID) (bool, error) {
	res, err := d.db.ExecContext(ctx, "UPDATE questions SET status = 'expired' WHERE id = ? AND status = 'pending'", string(id))
	if err != nil {
		return false, sqlErr(err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (d *Database) FindQuestionByExternalID(ctx context.Context, externalID string) (fleet.QuestionRecord, bool, error) {
	q := "SELECT " + questionColumns + " FROM questions WHERE external_id = ? LIMIT 1"
	rec, err := scanQuestion(d.db.QueryRowContext(ctx, q, externalID))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, false, nil
	}
	if err != nil {
		return fleet.QuestionRecord{}, false, err
	}
	return rec, true, nil
}

func (d *Database) GetQuestion(ctx context.Context, id fleet.QuestionID) (fleet.QuestionRecord, bool, error) {
	return fetchQuestionQuery(ctx, d.db, id)
}

func (d *Database) ListQuestions(ctx context.Context, status *fleet.QuestionStatus, limit int) ([]fleet.QuestionRecord, error) {
	lim := clampLimit(limit, 100, 500)
	if status != nil {
		q := "SELECT " + questionColumns + " FROM questions WHERE status = ? ORDER BY created_at DESC LIMIT ?"
		return queryQuestions(ctx, d.db, q, string(*status), lim)
	}
	q := "SELECT " + questionColumns + " FROM questions ORDER BY created_at DESC LIMIT ?"
	return queryQuestions(ctx, d.db, q, lim)
}

func (d *Database) ListQuestionsForSessions(ctx context.Context, sessionIDs []fleet.SessionID) (map[fleet.SessionID][]fleet.QuestionRecord, error) {
	out := make(map[fleet.SessionID][]fleet.QuestionRecord, len(sessionIDs))
	q := "SELECT " + questionColumns + " FROM questions WHERE session_id = ? ORDER BY created_at ASC LIMIT 200"
	for _, sid := range sessionIDs {
		list, err := queryQuestions(ctx, d.db, q, string(sid))
		if err != nil {
			return nil, err
		}
		out[sid] = list
	}
	return out, nil
}

func (d *Database) CreateNotification(ctx context.Context, req NewNotification) (fleet.NotificationRecord, error) {
	createdAt := fleet.Now()
	var sidArg, aidArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO notifications (id, session_id, agent_id, source, delivery_status, delivery_error, body, external_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(req.ID), sidArg, aidArg,
		string(req.Source), string(req.DeliveryStatus), req.DeliveryError,
		req.Body, req.ExternalID, createdAt,
	); err != nil {
		return fleet.NotificationRecord{}, sqlErr(err)
	}
	return fleet.NotificationRecord{
		ID:             req.ID,
		SessionID:      req.SessionID,
		AgentID:        req.AgentID,
		Source:         req.Source,
		DeliveryStatus: req.DeliveryStatus,
		DeliveryError:  req.DeliveryError,
		Body:           req.Body,
		ExternalID:     req.ExternalID,
		CreatedAt:      createdAt,
	}, nil
}

func (d *Database) ListNotificationsForAgent(ctx context.Context, agentID fleet.AgentID, limit int) ([]fleet.NotificationRecord, error) {
	lim := clampLimit(limit, 100, 500)
	q := fmt.Sprintf(`
		SELECT %s FROM (
			SELECT %s FROM notifications WHERE agent_id = ? ORDER BY created_at DESC LIMIT ?
		) ORDER BY created_at ASC
	`, notificationColumns, notificationColumns)
	return queryNotifications(ctx, d.db, q, string(agentID), lim)
}

func (d *Database) ListNotifications(ctx context.Context, agentID *fleet.AgentID, since *fleet.Timestamp, limit int) ([]fleet.NotificationRecord, error) {
	lim := clampLimit(limit, 100, 500)
	var aidArg, sinceArg any
	if agentID != nil {
		aidArg = string(*agentID)
	}
	if since != nil {
		sinceArg = *since
	}
	q := fmt.Sprintf(`
		SELECT %s FROM notifications
		WHERE (? IS NULL OR agent_id = ?)
		  AND (? IS NULL OR created_at >= ?)
		ORDER BY created_at DESC
		LIMIT ?
	`, notificationColumns)
	return queryNotifications(ctx, d.db, q, aidArg, aidArg, sinceArg, sinceArg, lim)
}

func fetchQuestionQuery(ctx context.Context, q queryer, id fleet.QuestionID) (fleet.QuestionRecord, bool, error) {
	sqlStr := "SELECT " + questionColumns + " FROM questions WHERE id = ?"
	rec, err := scanQuestion(q.QueryRowContext(ctx, sqlStr, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.QuestionRecord{}, false, nil
	}
	if err != nil {
		return fleet.QuestionRecord{}, false, err
	}
	return rec, true, nil
}

func queryQuestions(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.QuestionRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.QuestionRecord{}
	for rows.Next() {
		rec, err := scanQuestion(rows)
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

func scanQuestion(s rowScanner) (fleet.QuestionRecord, error) {
	var (
		idStr, statusStr, body, optsRaw, createdStr string
		sidStr, aidStr, ansStr, extStr, ansAtStr    sql.NullString
	)
	if err := s.Scan(&idStr, &sidStr, &aidStr, &statusStr, &body, &optsRaw, &ansStr, &extStr, &createdStr, &ansAtStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.QuestionRecord{}, sql.ErrNoRows
		}
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	qid, err := fleet.ParseQuestionID(idStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	var sid *fleet.SessionID
	if sidStr.Valid {
		parsed, err := fleet.ParseSessionID(sidStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, err
		}
		sid = &parsed
	}
	var aid *fleet.AgentID
	if aidStr.Valid {
		parsed, err := fleet.ParseAgentID(aidStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, err
		}
		aid = &parsed
	}
	status, err := fleet.ParseQuestionStatus(statusStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	var opts []string
	if err := json.Unmarshal([]byte(optsRaw), &opts); err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr(fmt.Sprintf("corrupt options_json for question %s", qid), err)
	}
	if opts == nil {
		opts = []string{}
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr("invalid question created_at", err)
	}
	var answeredAt *fleet.Timestamp
	if ansAtStr.Valid {
		ts, err := fleet.ParseTimestamp(ansAtStr.String)
		if err != nil {
			return fleet.QuestionRecord{}, fleet.StoreErr("invalid question answered_at", err)
		}
		answeredAt = &ts
	}
	return fleet.QuestionRecord{
		ID:         qid,
		SessionID:  sid,
		AgentID:    aid,
		Status:     status,
		Body:       body,
		Options:    opts,
		Answer:     nullStrPtr(ansStr),
		ExternalID: nullStrPtr(extStr),
		CreatedAt:  createdAt,
		AnsweredAt: answeredAt,
	}, nil
}

func queryNotifications(ctx context.Context, q queryer, sqlStr string, args ...any) ([]fleet.NotificationRecord, error) {
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.NotificationRecord{}
	for rows.Next() {
		var (
			idStr, srcStr, delivStr, body, createdStr string
			sidStr, aidStr, delivErrStr, extStr       sql.NullString
		)
		if err := rows.Scan(&idStr, &sidStr, &aidStr, &srcStr, &delivStr, &delivErrStr, &body, &extStr, &createdStr); err != nil {
			return nil, sqlErr(err)
		}
		nid, err := fleet.ParseNotificationID(idStr)
		if err != nil {
			return nil, err
		}
		var sid *fleet.SessionID
		if sidStr.Valid {
			parsed, err := fleet.ParseSessionID(sidStr.String)
			if err != nil {
				return nil, err
			}
			sid = &parsed
		}
		var aid *fleet.AgentID
		if aidStr.Valid {
			parsed, err := fleet.ParseAgentID(aidStr.String)
			if err != nil {
				return nil, err
			}
			aid = &parsed
		}
		src, err := fleet.ParseNotificationSource(srcStr)
		if err != nil {
			src = fleet.NotifySourceAgent
		}
		deliv, err := fleet.ParseDeliveryStatus(delivStr)
		if err != nil {
			deliv = fleet.DeliveryLocalOnly
		}
		createdAt, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid notification created_at", err)
		}
		out = append(out, fleet.NotificationRecord{
			ID:             nid,
			SessionID:      sid,
			AgentID:        aid,
			Source:         src,
			DeliveryStatus: deliv,
			DeliveryError:  nullStrPtr(delivErrStr),
			Body:           body,
			ExternalID:     nullStrPtr(extStr),
			CreatedAt:      createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}
