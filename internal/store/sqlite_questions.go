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
	ID             fleet.QuestionID
	SessionID      *fleet.SessionID
	AgentID        *fleet.AgentID
	Body           string
	Options        []string
	DeliveryStatus fleet.DeliveryStatus
	NextDeliveryAt *fleet.Timestamp
	ToolApproval   *fleet.ToolApprovalMeta
}

// NewNotification records an immutable notification.
type NewNotification struct {
	ID               fleet.NotificationID
	SessionID        *fleet.SessionID
	AgentID          *fleet.AgentID
	Source           fleet.NotificationSource
	DeliveryStatus   fleet.DeliveryStatus
	DeliveryAttempts int
	NextDeliveryAt   *fleet.Timestamp
	DeliveryError    *string
	Body             string
	ExternalID       *string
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
	var approvalArg any
	if req.ToolApproval != nil {
		b, err := json.Marshal(req.ToolApproval)
		if err != nil {
			return fleet.QuestionRecord{}, fleet.StoreErr("serializing tool approval", err)
		}
		approvalArg = string(b)
	}
	delivStatus := req.DeliveryStatus
	if delivStatus == "" {
		delivStatus = fleet.DeliveryLocalOnly
	}
	var sidArg, aidArg, nextArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if req.NextDeliveryAt != nil {
		nextArg = *req.NextDeliveryAt
	}
	if _, err := d.db.ExecContext(ctx, `
		INSERT INTO questions (
			id, session_id, agent_id, status, body, options_json,
			delivery_status, delivery_attempts, next_delivery_at, approval_json, created_at
		) VALUES (?, ?, ?, 'pending', ?, ?, ?, 0, ?, ?, ?)
	`, string(req.ID), sidArg, aidArg, req.Body, string(optsJSON), string(delivStatus), nextArg, approvalArg, createdAt); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return fleet.QuestionRecord{
		ID:             req.ID,
		SessionID:      req.SessionID,
		AgentID:        req.AgentID,
		Status:         fleet.QuestionPending,
		Body:           req.Body,
		Options:        opts,
		DeliveryStatus: delivStatus,
		NextDeliveryAt: req.NextDeliveryAt,
		ToolApproval:   req.ToolApproval,
		CreatedAt:      createdAt,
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
		UPDATE questions SET status = 'answered', answer = ?, answered_at = ?, next_delivery_at = NULL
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
	// Reserve the parked attempt for resume before another pending question
	// can expire it. MarkSessionRunning clears the reservation.
	if q.SessionID != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET pending_answer_id=? WHERE id=? AND status IN ('parking','parked')", q.ID, *q.SessionID); err != nil {
			return fleet.QuestionRecord{}, sqlErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	return q, nil
}

func (d *Database) ExpireQuestion(ctx context.Context, id fleet.QuestionID) (bool, error) {
	res, err := d.db.ExecContext(ctx, "UPDATE questions SET status = 'expired', next_delivery_at = NULL WHERE id = ? AND status = 'pending'", string(id))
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
	return insertNotification(ctx, d.db, req)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertNotification(ctx context.Context, db execer, req NewNotification) (fleet.NotificationRecord, error) {
	createdAt := fleet.Now()
	var sidArg, aidArg, nextArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.AgentID != nil {
		aidArg = string(*req.AgentID)
	}
	if req.NextDeliveryAt != nil {
		nextArg = *req.NextDeliveryAt
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO notifications (
			id, session_id, agent_id, source, delivery_status, delivery_attempts, next_delivery_at, delivery_error, body, external_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(req.ID), sidArg, aidArg,
		string(req.Source), string(req.DeliveryStatus), req.DeliveryAttempts, nextArg, req.DeliveryError,
		req.Body, req.ExternalID, createdAt,
	); err != nil {
		return fleet.NotificationRecord{}, sqlErr(err)
	}
	return fleet.NotificationRecord{
		ID:               req.ID,
		SessionID:        req.SessionID,
		AgentID:          req.AgentID,
		Source:           req.Source,
		DeliveryStatus:   req.DeliveryStatus,
		DeliveryAttempts: req.DeliveryAttempts,
		NextDeliveryAt:   req.NextDeliveryAt,
		DeliveryError:    req.DeliveryError,
		Body:             req.Body,
		ExternalID:       req.ExternalID,
		CreatedAt:        createdAt,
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
		idStr, statusStr, body, optsRaw, delivStr, createdStr  string
		sidStr, aidStr, ansStr, extStr, nextAtStr, delivErrStr sql.NullString
		approvalRaw, ansAtStr                                  sql.NullString
		delivAttempts                                          int
	)
	if err := s.Scan(
		&idStr, &sidStr, &aidStr, &statusStr, &body, &optsRaw, &ansStr, &extStr,
		&delivStr, &delivAttempts, &nextAtStr, &delivErrStr, &approvalRaw,
		&createdStr, &ansAtStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.QuestionRecord{}, sql.ErrNoRows
		}
		return fleet.QuestionRecord{}, sqlErr(err)
	}
	qid, err := fleet.ParseQuestionID(idStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	sid, err := parseOptionalSessionID(sidStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	aid, err := parseOptionalAgentID(aidStr)
	if err != nil {
		return fleet.QuestionRecord{}, err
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
	deliv, err := fleet.ParseDeliveryStatus(delivStr)
	if err != nil {
		deliv = fleet.DeliveryLocalOnly
	}
	nextAt, err := parseOptionalTimestamp(nextAtStr, "question next_delivery_at")
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	var approval *fleet.ToolApprovalMeta
	if approvalRaw.Valid && approvalRaw.String != "" {
		var parsed fleet.ToolApprovalMeta
		if err := json.Unmarshal([]byte(approvalRaw.String), &parsed); err != nil {
			return fleet.QuestionRecord{}, fleet.StoreErr(fmt.Sprintf("corrupt approval_json for question %s", qid), err)
		}
		approval = &parsed
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.QuestionRecord{}, fleet.StoreErr("invalid question created_at", err)
	}
	answeredAt, err := parseOptionalTimestamp(ansAtStr, "question answered_at")
	if err != nil {
		return fleet.QuestionRecord{}, err
	}
	return fleet.QuestionRecord{
		ID:               qid,
		SessionID:        sid,
		AgentID:          aid,
		Status:           status,
		Body:             body,
		Options:          opts,
		Answer:           nullStrPtr(ansStr),
		ExternalID:       nullStrPtr(extStr),
		DeliveryStatus:   deliv,
		DeliveryAttempts: delivAttempts,
		NextDeliveryAt:   nextAt,
		DeliveryError:    nullStrPtr(delivErrStr),
		ToolApproval:     approval,
		CreatedAt:        createdAt,
		AnsweredAt:       answeredAt,
	}, nil
}

func parseOptionalSessionID(s sql.NullString) (*fleet.SessionID, error) {
	if !s.Valid {
		return nil, nil
	}
	parsed, err := fleet.ParseSessionID(s.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func parseOptionalAgentID(s sql.NullString) (*fleet.AgentID, error) {
	if !s.Valid {
		return nil, nil
	}
	parsed, err := fleet.ParseAgentID(s.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func parseOptionalTimestamp(s sql.NullString, label string) (*fleet.Timestamp, error) {
	if !s.Valid || s.String == "" {
		return nil, nil
	}
	ts, err := fleet.ParseTimestamp(s.String)
	if err != nil {
		return nil, fleet.StoreErr("invalid "+label, err)
	}
	return &ts, nil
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
			idStr, srcStr, delivStr, body, createdStr      string
			sidStr, aidStr, nextAtStr, delivErrStr, extStr sql.NullString
			delivAttempts                                  int
		)
		if err := rows.Scan(
			&idStr, &sidStr, &aidStr, &srcStr, &delivStr, &delivAttempts, &nextAtStr, &delivErrStr, &body, &extStr, &createdStr,
		); err != nil {
			return nil, sqlErr(err)
		}
		nid, err := fleet.ParseNotificationID(idStr)
		if err != nil {
			return nil, err
		}
		sid, err := parseOptionalSessionID(sidStr)
		if err != nil {
			return nil, err
		}
		aid, err := parseOptionalAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		src, err := fleet.ParseNotificationSource(srcStr)
		if err != nil {
			src = fleet.NotifySourceAgent
		}
		deliv, err := fleet.ParseDeliveryStatus(delivStr)
		if err != nil {
			deliv = fleet.DeliveryLocalOnly
		}
		nextAt, err := parseOptionalTimestamp(nextAtStr, "notification next_delivery_at")
		if err != nil {
			return nil, err
		}
		createdAt, err := fleet.ParseTimestamp(createdStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid notification created_at", err)
		}
		out = append(out, fleet.NotificationRecord{
			ID:               nid,
			SessionID:        sid,
			AgentID:          aid,
			Source:           src,
			DeliveryStatus:   deliv,
			DeliveryAttempts: delivAttempts,
			NextDeliveryAt:   nextAt,
			DeliveryError:    nullStrPtr(delivErrStr),
			Body:             body,
			ExternalID:       nullStrPtr(extStr),
			CreatedAt:        createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// ExpireParked closes a scheduled session only if every outstanding question
// has aged out. Serialize against AnswerQuestion so an answer cannot be lost.
func (d *Database) ExpireParked(ctx context.Context, agent fleet.AgentID, routine fleet.RoutineID, cutoff fleet.Timestamp) ([]fleet.SessionID, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `UPDATE sessions SET status='cancelled',error='question expired',finished_at=?
 WHERE status='parked' AND trigger_kind IN ('schedule','one_shot') AND pending_answer_id IS NULL AND agent_id=? AND routine_id=?
 AND id IN (SELECT session_id FROM questions WHERE status='pending' GROUP BY session_id HAVING max(created_at)<=?)
 RETURNING id`, fleet.Now(), agent, routine, cutoff)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []fleet.SessionID
	for rows.Next() {
		var id fleet.SessionID
		if err := rows.Scan(&id); err != nil {
			return nil, sqlErr(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE questions SET status='expired',next_delivery_at=NULL WHERE session_id=? AND status='pending'", id); err != nil {
			return nil, sqlErr(err)
		}
	}
	return ids, sqlErr(tx.Commit())
}

// PendingAnswers recovers the answer that requested a resume, even after
// restart. Only parked sessions are eligible for replay.
func (d *Database) PendingAnswers(ctx context.Context) ([]fleet.QuestionRecord, error) {
	return queryQuestions(ctx, d.db, "SELECT "+questionColumns+` FROM questions WHERE id IN (
 SELECT pending_answer_id FROM sessions WHERE status='parked' AND pending_answer_id IS NOT NULL)`)
}
