package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const threadColumns = "id, agent_id, key, title, disposition, revision, source_thread_id, lane_branch, lane_workdir, created_at, updated_at, closed_at"

// NewThread describes a durable thread to create atomically (optionally with its opening post).
type NewThread struct {
	ID             fleet.ThreadID
	AgentID        fleet.AgentID
	Key            *string
	Title          string
	Disposition    fleet.ThreadDisposition
	SourceThreadID *fleet.ThreadID
	InitialPost    *NewThreadPost
}

// NewThreadPost describes an append-only post on an existing thread.
type NewThreadPost struct {
	ThreadID         fleet.ThreadID
	SessionID        *fleet.SessionID
	AuthorKind       fleet.ThreadAuthorKind
	AuthorID         string
	Kind             fleet.ThreadPostKind
	Disposition      *fleet.ThreadDisposition
	Body             string
	Payload          json.RawMessage
	ExpectedRevision int64 // 0 disables CAS check
}

// UpsertKeyedThreadPost creates or updates a keyed (agent_id, key) thread and appends a post.
type UpsertKeyedThreadPost struct {
	AgentID     fleet.AgentID
	Key         string
	Title       string
	SessionID   *fleet.SessionID
	AuthorKind  fleet.ThreadAuthorKind
	AuthorID    string
	Kind        fleet.ThreadPostKind
	Disposition fleet.ThreadDisposition
	Body        string
	Payload     json.RawMessage
}

// ThreadFilter is an alias for fleet.ThreadFilter.
type ThreadFilter = fleet.ThreadFilter

// CreateThread creates a durable thread row and optional opening post in one transaction.
func (d *Database) CreateThread(ctx context.Context, req NewThread) (fleet.ThreadRecord, *fleet.ThreadPost, error) {
	if _, err := fleet.ParseAgentID(string(req.AgentID)); err != nil {
		return fleet.ThreadRecord{}, nil, err
	}
	keyArg, cleanKey, err := normalizeOptionalSlug(req.Key, "thread key")
	if err != nil {
		return fleet.ThreadRecord{}, nil, err
	}
	disp := req.Disposition
	if disp == "" {
		disp = fleet.ThreadOpen
	} else if _, err := fleet.ParseThreadDisposition(string(disp)); err != nil {
		return fleet.ThreadRecord{}, nil, err
	}
	id := req.ID
	if id == "" {
		id = fleet.NewThreadID()
	} else if _, err := fleet.ParseThreadID(string(id)); err != nil {
		return fleet.ThreadRecord{}, nil, err
	}

	var initBody string
	if req.InitialPost != nil {
		initBody = req.InitialPost.Body
	}
	var keyStr string
	if cleanKey != nil {
		keyStr = *cleanKey
	}
	title := fleet.DeriveThreadTitle(req.Title, keyStr, initBody)
	now := fleet.Now()
	var closedAt *fleet.Timestamp
	var closedArg any
	if disp.IsTerminal() {
		c := now
		closedAt = &c
		closedArg = c
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.ThreadRecord{}, nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO threads (id, agent_id, key, title, disposition, revision, source_thread_id, created_at, updated_at, closed_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, string(id), string(req.AgentID), keyArg, title, string(disp), threadIDArg(req.SourceThreadID), now, now, closedArg); err != nil {
		return fleet.ThreadRecord{}, nil, mapThreadInsertErr(err, req.AgentID, cleanKey)
	}

	rec := fleet.ThreadRecord{
		ID:             id,
		AgentID:        req.AgentID,
		Key:            cleanKey,
		Title:          title,
		Disposition:    disp,
		Revision:       1,
		SourceThreadID: req.SourceThreadID,
		CreatedAt:      now,
		UpdatedAt:      now,
		ClosedAt:       closedAt,
	}

	var post *fleet.ThreadPost
	if req.InitialPost != nil {
		p := *req.InitialPost
		p.ThreadID = id
		inserted, err := insertThreadPostTx(ctx, tx, p, now)
		if err != nil {
			return fleet.ThreadRecord{}, nil, err
		}
		post = &inserted
	}

	if err := tx.Commit(); err != nil {
		return fleet.ThreadRecord{}, nil, sqlErr(err)
	}
	return rec, post, nil
}

// GetThread returns a thread by exact ID.
func (d *Database) GetThread(ctx context.Context, id fleet.ThreadID) (fleet.ThreadRecord, bool, error) {
	return fetchThreadQuery(ctx, d.db, "SELECT "+threadColumns+" FROM threads WHERE id = ?", string(id))
}

// GetThreadByKey returns a thread owned by agentID with the given dedupe key.
func (d *Database) GetThreadByKey(ctx context.Context, agentID fleet.AgentID, key string) (fleet.ThreadRecord, bool, error) {
	clean, err := fleet.ValidateSlug(key, "thread key")
	if err != nil {
		return fleet.ThreadRecord{}, false, err
	}
	return fetchThreadQuery(ctx, d.db, "SELECT "+threadColumns+" FROM threads WHERE agent_id = ? AND key = ?", string(agentID), clean)
}

// ResolveThreadRef resolves an exact ThreadID, unique ID prefix, or "agent:key" reference.
func (d *Database) ResolveThreadRef(ctx context.Context, raw string) (fleet.ThreadRecord, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fleet.ThreadRecord{}, fleet.InvalidInput("thread reference cannot be empty")
	}
	if agentRaw, keyRaw, hasColon := strings.Cut(trimmed, ":"); hasColon {
		aid, err := fleet.ParseAgentID(agentRaw)
		if err != nil {
			return fleet.ThreadRecord{}, err
		}
		rec, found, err := d.GetThreadByKey(ctx, aid, keyRaw)
		if err != nil {
			return fleet.ThreadRecord{}, err
		}
		if !found {
			return fleet.ThreadRecord{}, fleet.NotFound("thread", trimmed)
		}
		return rec, nil
	}
	rec, found, err := fetchThreadQuery(ctx, d.db, "SELECT "+threadColumns+" FROM threads WHERE id = ?", trimmed)
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	if found {
		return rec, nil
	}
	return d.resolveThreadPrefix(ctx, trimmed)
}

func (d *Database) resolveThreadPrefix(ctx context.Context, prefix string) (fleet.ThreadRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		"SELECT "+threadColumns+" FROM threads WHERE id LIKE ? ESCAPE '\\' LIMIT 3",
		escapeLikePrefix(prefix),
	)
	if err != nil {
		return fleet.ThreadRecord{}, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var matches []fleet.ThreadRecord
	for rows.Next() {
		rec, err := scanThread(rows)
		if err != nil {
			return fleet.ThreadRecord{}, err
		}
		matches = append(matches, rec)
	}
	if err := rows.Err(); err != nil {
		return fleet.ThreadRecord{}, sqlErr(err)
	}
	if len(matches) == 0 {
		return fleet.ThreadRecord{}, fleet.NotFound("thread", prefix)
	}
	if len(matches) > 1 {
		return fleet.ThreadRecord{}, fleet.Conflict(fmt.Sprintf("thread prefix '%s' is ambiguous", prefix))
	}
	return matches[0], nil
}

// AppendThreadPost atomically appends a post and updates thread revision/disposition/timestamps.
func (d *Database) AppendThreadPost(ctx context.Context, req NewThreadPost) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	if req.Disposition != nil {
		if _, err := fleet.ParseThreadDisposition(string(*req.Disposition)); err != nil {
			return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
		}
	}
	now := fleet.Now()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, found, err := fetchThreadQuery(ctx, tx, "SELECT "+threadColumns+" FROM threads WHERE id = ?", string(req.ThreadID))
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if !found {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, fleet.NotFound("thread", string(req.ThreadID))
	}
	if req.ExpectedRevision != 0 && cur.Revision != req.ExpectedRevision {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, fleet.Conflict("Thread changed. Review the latest updates before modifying it.")
	}

	nextDisp := cur.Disposition
	if req.Disposition != nil {
		nextDisp = *req.Disposition
	}
	updated, post, err := commitThreadUpdateTx(ctx, tx, cur, nextDisp, req, now)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if err := tx.Commit(); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	return updated, post, nil
}

// UpsertKeyedThread atomically creates or updates a keyed (agent_id, key) thread and appends a post.
func (d *Database) UpsertKeyedThread(ctx context.Context, req UpsertKeyedThreadPost) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	if _, err := fleet.ParseAgentID(string(req.AgentID)); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	cleanKey, err := fleet.ValidateSlug(req.Key, "thread key")
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if _, err := fleet.ParseThreadDisposition(string(req.Disposition)); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	now := fleet.Now()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, found, err := fetchThreadQuery(ctx, tx, "SELECT "+threadColumns+" FROM threads WHERE agent_id = ? AND key = ?", string(req.AgentID), cleanKey)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	dispCopy := req.Disposition
	postReq := NewThreadPost{
		SessionID:   req.SessionID,
		AuthorKind:  req.AuthorKind,
		AuthorID:    req.AuthorID,
		Kind:        req.Kind,
		Disposition: &dispCopy,
		Body:        req.Body,
		Payload:     req.Payload,
	}

	var updated fleet.ThreadRecord
	var post fleet.ThreadPost
	if !found {
		updated, post, err = createKeyedThreadTx(ctx, tx, req, cleanKey, postReq, now)
	} else {
		postReq.ThreadID = cur.ID
		if cleanTitle := strings.TrimSpace(req.Title); cleanTitle != "" {
			cur.Title = fleet.DeriveThreadTitle(cleanTitle, cleanKey, req.Body)
		}
		updated, post, err = commitThreadUpdateTx(ctx, tx, cur, req.Disposition, postReq, now)
	}
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if err := tx.Commit(); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	return updated, post, nil
}

func createKeyedThreadTx(
	ctx context.Context,
	tx *sql.Tx,
	req UpsertKeyedThreadPost,
	cleanKey string,
	postReq NewThreadPost,
	now fleet.Timestamp,
) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	id := fleet.NewThreadID()
	title := fleet.DeriveThreadTitle(req.Title, cleanKey, req.Body)
	var closedAt *fleet.Timestamp
	var closedArg any
	if req.Disposition.IsTerminal() {
		c := now
		closedAt = &c
		closedArg = c
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO threads (id, agent_id, key, title, disposition, revision, created_at, updated_at, closed_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, string(id), string(req.AgentID), cleanKey, title, string(req.Disposition), now, now, closedArg); err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	postReq.ThreadID = id
	post, err := insertThreadPostTx(ctx, tx, postReq, now)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	keyCopy := cleanKey
	return fleet.ThreadRecord{
		ID:          id,
		AgentID:     req.AgentID,
		Key:         &keyCopy,
		Title:       title,
		Disposition: req.Disposition,
		Revision:    1,
		CreatedAt:   now,
		UpdatedAt:   now,
		ClosedAt:    closedAt,
	}, post, nil
}

func commitThreadUpdateTx(
	ctx context.Context,
	tx *sql.Tx,
	cur fleet.ThreadRecord,
	nextDisp fleet.ThreadDisposition,
	postReq NewThreadPost,
	now fleet.Timestamp,
) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	closedAt := nextClosedAt(cur.ClosedAt, nextDisp, now)
	var closedArg any
	if closedAt != nil {
		closedArg = *closedAt
	}
	nextRev := cur.Revision + 1
	res, err := tx.ExecContext(ctx, `
		UPDATE threads
		SET title = ?, disposition = ?, revision = ?, updated_at = ?, closed_at = ?
		WHERE id = ? AND revision = ?
	`, cur.Title, string(nextDisp), nextRev, now, closedArg, string(cur.ID), cur.Revision)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, fleet.Conflict("Thread changed. Review the latest updates before modifying it.")
	}
	post, err := insertThreadPostTx(ctx, tx, postReq, now)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	cur.Disposition = nextDisp
	cur.Revision = nextRev
	cur.UpdatedAt = now
	cur.ClosedAt = closedAt
	return cur, post, nil
}

func nextClosedAt(prev *fleet.Timestamp, disp fleet.ThreadDisposition, now fleet.Timestamp) *fleet.Timestamp {
	if !disp.IsTerminal() {
		return nil
	}
	if prev != nil {
		v := *prev
		return &v
	}
	v := now
	return &v
}

// ResolveThread records a terminal operator decision (verified or dismissed) with optimistic concurrency.
func (d *Database) ResolveThread(
	ctx context.Context,
	threadID fleet.ThreadID,
	disposition fleet.ThreadDisposition,
	reason, authorID string,
	expectedRevision int64,
) (fleet.ThreadRecord, fleet.ThreadPost, error) {
	if !disposition.IsTerminal() {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, fleet.InvalidInput("thread resolution requires verified or dismissed")
	}
	cleanReason, err := fleet.ValidateThreadBody(reason)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.ThreadPost{}, err
	}
	if strings.TrimSpace(authorID) == "" {
		authorID = "operator"
	}
	dispCopy := disposition
	return d.AppendThreadPost(ctx, NewThreadPost{
		ThreadID:         threadID,
		AuthorKind:       fleet.AuthorOperator,
		AuthorID:         authorID,
		Kind:             fleet.PostResolution,
		Disposition:      &dispCopy,
		Body:             cleanReason,
		ExpectedRevision: expectedRevision,
	})
}

// SetThreadLane updates the reusable worktree lane hint stored on a thread.
func (d *Database) SetThreadLane(ctx context.Context, threadID fleet.ThreadID, branch, workdir *string) error {
	res, err := d.db.ExecContext(ctx, `
		UPDATE threads SET lane_branch = ?, lane_workdir = ? WHERE id = ?
	`, branch, workdir, string(threadID))
	if err != nil {
		return sqlErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fleet.NotFound("thread", string(threadID))
	}
	return nil
}

// ListThreads returns threads with live derived execution, gate, post, and PR state in one query.
func (d *Database) ListThreads(ctx context.Context, filter ThreadFilter) ([]fleet.ThreadSummary, error) {
	lim := clampLimit(filter.Limit, 100, 500)
	var where []string
	var args []any
	if filter.NeedsReview {
		where = append(where, reviewEligible)
	}
	if filter.AgentID != nil {
		where = append(where, "t.agent_id = ?")
		args = append(args, string(*filter.AgentID))
	}
	if filter.OnlyDisposition != nil {
		where = append(where, "t.disposition = ?")
		args = append(args, string(*filter.OnlyDisposition))
	} else if !filter.IncludeClosed {
		where = append(where, "t.disposition NOT IN ('verified', 'dismissed')")
	}

	query := fmt.Sprintf(`
		SELECT
			t.id, t.agent_id, t.key, t.title, t.disposition, t.revision,
			t.source_thread_id, t.lane_branch, t.lane_workdir, t.created_at, t.updated_at, t.closed_at,
			EXISTS(SELECT 1 FROM sessions s WHERE s.thread_id = t.id AND s.status IN (%s)) AS working,
			(SELECT COUNT(*) FROM questions q JOIN sessions s ON s.id = q.session_id
			  WHERE s.thread_id = t.id AND q.status = 'pending' AND q.approval_json IS NULL) AS pending_questions,
			(SELECT COUNT(*) FROM questions q JOIN sessions s ON s.id = q.session_id
			  WHERE s.thread_id = t.id AND q.status = 'pending' AND q.approval_json IS NOT NULL) AS pending_approvals,
			COALESCE((SELECT CASE WHEN s.status IN ('failed', 'timed_out', 'interrupted') THEN 1 ELSE 0 END
			  FROM sessions s WHERE s.thread_id = t.id ORDER BY s.created_at DESC, s.rowid DESC LIMIT 1), 0) AS last_failed,
			(SELECT COUNT(*) FROM thread_posts p WHERE p.thread_id = t.id) AS post_count,
			(SELECT p.body FROM thread_posts p WHERE p.thread_id = t.id ORDER BY p.id DESC LIMIT 1) AS latest_post_body,
			(SELECT p.created_at FROM thread_posts p WHERE p.thread_id = t.id ORDER BY p.id DESC LIMIT 1) AS latest_post_at,
			(SELECT a.location FROM artifacts a WHERE a.thread_id = t.id AND a.kind = 'pr' ORDER BY a.id DESC LIMIT 1) AS pr_url,
			COALESCE((SELECT p.author_kind FROM thread_posts p WHERE p.thread_id = t.id ORDER BY p.id ASC LIMIT 1), '') AS opened_by_kind,
            (SELECT json_set(a.payload,'$.id',a.id,'$.result',coalesce((SELECT result FROM ops_results WHERE decision=a.id),'unconfirmed')) FROM ops_actions a WHERE a.thread_id=t.id AND a.revision=t.revision AND a.is_review=1
             AND NOT EXISTS (SELECT 1 FROM ops_actions c WHERE c.parent=a.id AND c.action='correct'))
		FROM threads t
	`, fleet.ExecutingStatusesSQL)
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY t.updated_at DESC, t.id ASC LIMIT ?"
	args = append(args, lim)

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.ThreadSummary{}
	for rows.Next() {
		sum, err := scanThreadSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, sqlErr(rows.Err())
}

// ListThreadPosts returns the latest posts on threadID, oldest first.
func (d *Database) ListThreadPosts(ctx context.Context, threadID fleet.ThreadID, limit int) ([]fleet.ThreadPost, error) {
	lim := clampLimit(limit, 200, 1000)
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, thread_id, session_id, author_kind, author_id, post_kind, disposition, body, payload_json, created_at
		FROM thread_posts
		WHERE thread_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, string(threadID), lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.ThreadPost{}
	for rows.Next() {
		post, err := scanThreadPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, post)
	}
	slices.Reverse(out)
	return out, sqlErr(rows.Err())
}

// FindExecutingThreadSession returns the currently executing session on threadID, if any.
func (d *Database) FindExecutingThreadSession(ctx context.Context, threadID fleet.ThreadID) (*fleet.SessionRecord, error) {
	q := fmt.Sprintf(
		"SELECT %s FROM sessions WHERE thread_id = ? AND status IN (%s) ORDER BY created_at DESC LIMIT 1",
		sessionColumns, fleet.ExecutingStatusesSQL,
	)
	rec, err := scanSession(d.db.QueryRowContext(ctx, q, string(threadID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// ListThreadSessions returns sessions belonging to threadID or referenced by posts on threadID.
func (d *Database) ListThreadSessions(ctx context.Context, threadID fleet.ThreadID, limit int) ([]fleet.SessionRecord, error) {
	lim := clampLimit(limit, 50, 200)
	q := fmt.Sprintf(`
		SELECT %s FROM sessions
		WHERE thread_id = ?
		   OR id IN (SELECT DISTINCT session_id FROM thread_posts WHERE thread_id = ? AND session_id IS NOT NULL)
		ORDER BY created_at ASC
		LIMIT ?
	`, sessionColumns)
	return querySessions(ctx, d.db, q, string(threadID), string(threadID), lim)
}

// ListThreadArtifacts returns artifacts explicitly associated with threadID.
func (d *Database) ListThreadArtifacts(ctx context.Context, threadID fleet.ThreadID) ([]fleet.ArtifactRecord, error) {
	return queryArtifacts(ctx, d.db, `
		SELECT id, session_id, agent_id, thread_id, kind, label, location, created_at
		FROM artifacts
		WHERE thread_id = ?
		ORDER BY id ASC
		LIMIT 200
	`, string(threadID))
}

// EnqueueThreadPendingMessage queues a follow-up message on a busy thread for FIFO coalescing.
func (d *Database) EnqueueThreadPendingMessage(
	ctx context.Context,
	agentID fleet.AgentID,
	threadID fleet.ThreadID,
	body string,
	replyChannel *string,
	mode *fleet.HandoffMode,
) (fleet.PendingMessage, error) {
	createdAt := fleet.Now()
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO pending_messages (agent_id, thread_id, body, reply_channel, created_at, handoff_mode)
		VALUES (?, ?, ?, ?, ?, ?)
	`, string(agentID), string(threadID), body, replyChannel, createdAt, mode)
	if err != nil {
		return fleet.PendingMessage{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	tidCopy := threadID
	return fleet.PendingMessage{
		ID:           id,
		AgentID:      agentID,
		ThreadID:     &tidCopy,
		Body:         body,
		ReplyChannel: replyChannel,
		Mode:         mode,
		CreatedAt:    createdAt,
	}, nil
}

// ClaimThreadPendingMessages atomically reads and deletes queued messages for threadID in FIFO order.
func (d *Database) ClaimThreadPendingMessages(ctx context.Context, threadID fleet.ThreadID) ([]fleet.PendingMessage, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	msgs, err := readThreadPendingMessages(ctx, tx, threadID)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	lastID := msgs[len(msgs)-1].ID
	if _, err := tx.ExecContext(ctx, "DELETE FROM pending_messages WHERE thread_id = ? AND id <= ?", string(threadID), lastID); err != nil {
		return nil, sqlErr(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, sqlErr(err)
	}
	return msgs, nil
}

// ListThreadsWithPendingMessages returns distinct thread IDs that have queued inbound replies waiting.
func (d *Database) ListThreadsWithPendingMessages(ctx context.Context) ([]fleet.ThreadID, error) {
	rows, err := d.db.QueryContext(ctx,
		"SELECT DISTINCT thread_id FROM pending_messages WHERE thread_id IS NOT NULL ORDER BY thread_id ASC",
	)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var out []fleet.ThreadID
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, sqlErr(err)
		}
		tid, err := fleet.ParseThreadID(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, tid)
	}
	return out, sqlErr(rows.Err())
}

// RecordTelegramMessages persists outbound Telegram chunk IDs idempotently for reply routing.
func (d *Database) RecordTelegramMessages(ctx context.Context, records []fleet.TelegramMessageRecord) error {
	if len(records) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	now := fleet.Now()
	for _, rec := range records {
		if err := insertTelegramMessageTx(ctx, tx, rec, now); err != nil {
			return err
		}
	}
	return sqlErr(tx.Commit())
}

func insertTelegramMessageTx(ctx context.Context, tx *sql.Tx, rec fleet.TelegramMessageRecord, fallbackNow fleet.Timestamp) error {
	msgID := strings.TrimSpace(rec.MessageID)
	if msgID == "" {
		return fleet.InvalidInput("telegram message id cannot be empty")
	}
	if _, err := fleet.ParseTelegramMessageKind(string(rec.Kind)); err != nil {
		return err
	}
	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = fallbackNow
	}
	var qArg, pArg any
	if rec.QuestionID != nil {
		qArg = string(*rec.QuestionID)
	}
	if rec.PostID != nil {
		pArg = *rec.PostID
	}
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO telegram_messages (message_id, thread_id, question_id, post_id, kind, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, msgID, threadIDArg(rec.ThreadID), qArg, pArg, string(rec.Kind), createdAt)
	return sqlErr(err)
}

// LookupTelegramMessage resolves a Telegram message_id back to its Fleet thread/question target.
func (d *Database) LookupTelegramMessage(ctx context.Context, messageID string) (*fleet.TelegramMessageRecord, error) {
	trimmed := strings.TrimSpace(messageID)
	if trimmed == "" {
		return nil, nil
	}
	var (
		rec            fleet.TelegramMessageRecord
		tidStr, qidStr sql.NullString
		postID         sql.NullInt64
		kindStr, tsStr string
	)
	err := d.db.QueryRowContext(ctx, `
		SELECT message_id, thread_id, question_id, post_id, kind, created_at
		FROM telegram_messages
		WHERE message_id = ?
	`, trimmed).Scan(&rec.MessageID, &tidStr, &qidStr, &postID, &kindStr, &tsStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, sqlErr(err)
	}
	return parseTelegramMessageRow(rec.MessageID, tidStr, qidStr, postID, kindStr, tsStr)
}

func parseTelegramMessageRow(
	msgID string,
	tidStr, qidStr sql.NullString,
	postID sql.NullInt64,
	kindStr, tsStr string,
) (*fleet.TelegramMessageRecord, error) {
	kind, err := fleet.ParseTelegramMessageKind(kindStr)
	if err != nil {
		return nil, err
	}
	ts, err := fleet.ParseTimestamp(tsStr)
	if err != nil {
		return nil, fleet.StoreErr("invalid telegram_messages created_at", err)
	}
	out := &fleet.TelegramMessageRecord{
		MessageID: msgID,
		Kind:      kind,
		CreatedAt: ts,
	}
	if tidStr.Valid && tidStr.String != "" {
		tid, err := fleet.ParseThreadID(tidStr.String)
		if err != nil {
			return nil, err
		}
		out.ThreadID = &tid
	}
	if qidStr.Valid && qidStr.String != "" {
		qid, err := fleet.ParseQuestionID(qidStr.String)
		if err != nil {
			return nil, err
		}
		out.QuestionID = &qid
	}
	if postID.Valid {
		v := postID.Int64
		out.PostID = &v
	}
	return out, nil
}

func insertThreadPostTx(ctx context.Context, tx *sql.Tx, req NewThreadPost, now fleet.Timestamp) (fleet.ThreadPost, error) {
	body, err := fleet.ValidateThreadBody(req.Body)
	if err != nil {
		return fleet.ThreadPost{}, err
	}
	if _, err := fleet.ParseThreadAuthorKind(string(req.AuthorKind)); err != nil {
		return fleet.ThreadPost{}, err
	}
	if _, err := fleet.ParseThreadPostKind(string(req.Kind)); err != nil {
		return fleet.ThreadPost{}, err
	}
	authorID := strings.TrimSpace(req.AuthorID)
	if authorID == "" {
		authorID = string(req.AuthorKind)
	}
	var sidArg, dispArg, payloadArg any
	if req.SessionID != nil {
		sidArg = string(*req.SessionID)
	}
	if req.Disposition != nil {
		dispArg = string(*req.Disposition)
	}
	var cleanPayload json.RawMessage
	if len(req.Payload) > 0 && string(req.Payload) != "null" {
		if !json.Valid(req.Payload) {
			return fleet.ThreadPost{}, fleet.InvalidInput("thread post payload must be valid JSON")
		}
		payloadArg = string(req.Payload)
		cleanPayload = append(json.RawMessage(nil), req.Payload...)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO thread_posts (thread_id, session_id, author_kind, author_id, post_kind, disposition, body, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, string(req.ThreadID), sidArg, string(req.AuthorKind), authorID, string(req.Kind), dispArg, body, payloadArg, now)
	if err != nil {
		return fleet.ThreadPost{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	return fleet.ThreadPost{
		ID:          id,
		ThreadID:    req.ThreadID,
		SessionID:   req.SessionID,
		AuthorKind:  req.AuthorKind,
		AuthorID:    authorID,
		Kind:        req.Kind,
		Disposition: req.Disposition,
		Body:        body,
		Payload:     cleanPayload,
		CreatedAt:   now,
	}, nil
}

func fetchThreadQuery(ctx context.Context, q queryer, query string, args ...any) (fleet.ThreadRecord, bool, error) {
	rec, err := scanThread(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return fleet.ThreadRecord{}, false, nil
	}
	if err != nil {
		return fleet.ThreadRecord{}, false, err
	}
	return rec, true, nil
}

func scanThread(s rowScanner) (fleet.ThreadRecord, error) {
	var (
		idStr, aidStr, title, dispStr, createdStr, updatedStr string
		keyStr, srcStr, branchStr, workdirStr, closedStr      sql.NullString
		revision                                              int64
	)
	if err := s.Scan(
		&idStr, &aidStr, &keyStr, &title, &dispStr, &revision,
		&srcStr, &branchStr, &workdirStr, &createdStr, &updatedStr, &closedStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fleet.ThreadRecord{}, sql.ErrNoRows
		}
		return fleet.ThreadRecord{}, sqlErr(err)
	}
	return buildThreadRecord(idStr, aidStr, keyStr, title, dispStr, revision, srcStr, branchStr, workdirStr, createdStr, updatedStr, closedStr)
}

func scanThreadSummary(s rowScanner) (fleet.ThreadSummary, error) {
	var review sql.NullString
	var (
		idStr, aidStr, title, dispStr, createdStr, updatedStr string
		keyStr, srcStr, branchStr, workdirStr, closedStr      sql.NullString
		revision                                              int64
		workingInt, pendingQ, pendingApp, lastFailed, postCnt int
		latestBody, latestAtStr, prURL                        sql.NullString
		openedByKind                                          string
	)
	if err := s.Scan(
		&idStr, &aidStr, &keyStr, &title, &dispStr, &revision,
		&srcStr, &branchStr, &workdirStr, &createdStr, &updatedStr, &closedStr,
		&workingInt, &pendingQ, &pendingApp, &lastFailed, &postCnt,
		&latestBody, &latestAtStr, &prURL, &openedByKind, &review,
	); err != nil {
		return fleet.ThreadSummary{}, sqlErr(err)
	}
	rec, err := buildThreadRecord(idStr, aidStr, keyStr, title, dispStr, revision, srcStr, branchStr, workdirStr, createdStr, updatedStr, closedStr)
	if err != nil {
		return fleet.ThreadSummary{}, err
	}
	latestAt, err := parseNullableTimestamp(latestAtStr, "latest_post_at")
	if err != nil {
		return fleet.ThreadSummary{}, err
	}
	var decision *fleet.OpsDecision
	if review.Valid {
		if err := json.Unmarshal([]byte(review.String), &decision); err != nil {
			return fleet.ThreadSummary{}, sqlErr(err)
		}
	}
	return fleet.ThreadSummary{
		Review:           decision,
		ThreadRecord:     rec,
		OpenedByKind:     fleet.ThreadAuthorKind(openedByKind),
		Working:          workingInt != 0,
		NeedsYou:         pendingQ+pendingApp > 0,
		PendingQuestions: pendingQ,
		PendingApprovals: pendingApp,
		LastFailed:       lastFailed != 0,
		PostCount:        postCnt,
		LatestPostBody:   nullStrPtr(latestBody),
		LatestPostAt:     latestAt,
		PRURL:            nullStrPtr(prURL),
	}, nil
}

func buildThreadRecord(
	idStr, aidStr string,
	keyStr sql.NullString,
	title, dispStr string,
	revision int64,
	srcStr, branchStr, workdirStr sql.NullString,
	createdStr, updatedStr string,
	closedStr sql.NullString,
) (fleet.ThreadRecord, error) {
	id, err := fleet.ParseThreadID(idStr)
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	aid, err := fleet.ParseAgentID(aidStr)
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	disp, err := fleet.ParseThreadDisposition(dispStr)
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	createdAt, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.StoreErr("invalid thread created_at", err)
	}
	updatedAt, err := fleet.ParseTimestamp(updatedStr)
	if err != nil {
		return fleet.ThreadRecord{}, fleet.StoreErr("invalid thread updated_at", err)
	}
	closedAt, err := parseNullableTimestamp(closedStr, "thread closed_at")
	if err != nil {
		return fleet.ThreadRecord{}, err
	}
	var srcID *fleet.ThreadID
	if srcStr.Valid && srcStr.String != "" {
		parsed, err := fleet.ParseThreadID(srcStr.String)
		if err != nil {
			return fleet.ThreadRecord{}, err
		}
		srcID = &parsed
	}
	return fleet.ThreadRecord{
		ID:             id,
		AgentID:        aid,
		Key:            nullStrPtr(keyStr),
		Title:          title,
		Disposition:    disp,
		Revision:       revision,
		SourceThreadID: srcID,
		LaneBranch:     nullStrPtr(branchStr),
		LaneWorkdir:    nullStrPtr(workdirStr),
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
		ClosedAt:       closedAt,
	}, nil
}

func scanThreadPost(s rowScanner) (fleet.ThreadPost, error) {
	var (
		id                                             int64
		tidStr, authorKindStr, authorID, kindStr, body string
		sidStr, dispStr, payloadStr                    sql.NullString
		createdStr                                     string
	)
	if err := s.Scan(&id, &tidStr, &sidStr, &authorKindStr, &authorID, &kindStr, &dispStr, &body, &payloadStr, &createdStr); err != nil {
		return fleet.ThreadPost{}, sqlErr(err)
	}
	return parseThreadPostRow(id, tidStr, sidStr, authorKindStr, authorID, kindStr, dispStr, body, payloadStr, createdStr)
}

func parseThreadPostRow(
	id int64,
	tidStr string,
	sidStr sql.NullString,
	authorKindStr, authorID, kindStr string,
	dispStr sql.NullString,
	body string,
	payloadStr sql.NullString,
	createdStr string,
) (fleet.ThreadPost, error) {
	tid, err := fleet.ParseThreadID(tidStr)
	if err != nil {
		return fleet.ThreadPost{}, err
	}
	ak, err := fleet.ParseThreadAuthorKind(authorKindStr)
	if err != nil {
		return fleet.ThreadPost{}, err
	}
	pk, err := fleet.ParseThreadPostKind(kindStr)
	if err != nil {
		return fleet.ThreadPost{}, err
	}
	ts, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.ThreadPost{}, fleet.StoreErr("invalid thread_post created_at", err)
	}
	post := fleet.ThreadPost{
		ID:         id,
		ThreadID:   tid,
		AuthorKind: ak,
		AuthorID:   authorID,
		Kind:       pk,
		Body:       body,
		CreatedAt:  ts,
	}
	if sidStr.Valid && sidStr.String != "" {
		sid, err := fleet.ParseSessionID(sidStr.String)
		if err != nil {
			return fleet.ThreadPost{}, err
		}
		post.SessionID = &sid
	}
	if dispStr.Valid && dispStr.String != "" {
		disp, err := fleet.ParseThreadDisposition(dispStr.String)
		if err != nil {
			return fleet.ThreadPost{}, err
		}
		post.Disposition = &disp
	}
	if payloadStr.Valid && payloadStr.String != "" {
		if !json.Valid([]byte(payloadStr.String)) {
			return fleet.ThreadPost{}, fleet.StoreErr("corrupt thread_post payload_json", nil)
		}
		post.Payload = json.RawMessage(payloadStr.String)
	}
	return post, nil
}

func readThreadPendingMessages(ctx context.Context, q queryer, threadID fleet.ThreadID) ([]fleet.PendingMessage, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, agent_id, thread_id, body, reply_channel, created_at, handoff_mode
		FROM pending_messages
		WHERE thread_id = ?
		ORDER BY id ASC
	`, string(threadID))
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []fleet.PendingMessage
	for rows.Next() {
		var (
			id                          int64
			aidStr, tidStr, body, tsStr string
			replyChan                   sql.NullString
		)
		var mode *fleet.HandoffMode
		if err := rows.Scan(&id, &aidStr, &tidStr, &body, &replyChan, &tsStr, &mode); err != nil {
			return nil, sqlErr(err)
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		tid, err := fleet.ParseThreadID(tidStr)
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
			ThreadID:     &tid,
			Body:         body,
			ReplyChannel: nullStrPtr(replyChan),
			Mode:         mode,
			CreatedAt:    ts,
		})
	}
	return msgs, sqlErr(rows.Err())
}

func normalizeOptionalSlug(raw *string, label string) (any, *string, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil, nil
	}
	clean, err := fleet.ValidateSlug(*raw, label)
	if err != nil {
		return nil, nil, err
	}
	return clean, &clean, nil
}

func threadIDArg(id *fleet.ThreadID) any {
	if id == nil {
		return nil
	}
	return string(*id)
}

func mapThreadInsertErr(err error, agentID fleet.AgentID, key *string) error {
	if key != nil && strings.Contains(strings.ToLower(err.Error()), "unique") {
		return fleet.Conflict(fmt.Sprintf("thread '%s:%s' already exists", agentID, *key))
	}
	return sqlErr(err)
}

func parseNullableTimestamp(raw sql.NullString, label string) (*fleet.Timestamp, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	ts, err := fleet.ParseTimestamp(raw.String)
	if err != nil {
		return nil, fleet.StoreErr("invalid "+label, err)
	}
	return &ts, nil
}
