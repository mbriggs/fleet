package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const schemaVersion = 13

const workSchema = `
CREATE TABLE IF NOT EXISTS reports (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
 agent_id TEXT NOT NULL, kind TEXT NOT NULL, key TEXT NOT NULL,
 state TEXT NOT NULL, detail TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS reports_session ON reports(session_id,id);
CREATE INDEX IF NOT EXISTS reports_agent ON reports(agent_id,kind,key,id);
`

func migrateReports(ctx context.Context, tx *sql.Tx) error {
	for _, name := range []string{"outcome", "outcome_detail", "report_start"} {
		typ := "TEXT NOT NULL DEFAULT ''"
		if name == "report_start" {
			typ = "INTEGER NOT NULL DEFAULT 0"
		}
		if _, err := addColumnIfMissing(ctx, tx, "sessions", name, typ); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, workSchema); err != nil {
		return sqlErr(err)
	}
	return migrateCurrentWork(ctx, tx)
}

// Keep the hot read path proportional to open keys. Every writer (including
// pre-checks) updates the projection in the report's own transaction.
func migrateCurrentWork(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "artifact_start", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "pending_answer_id", "TEXT"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS work_items(
   agent_id TEXT NOT NULL, kind TEXT NOT NULL, key TEXT NOT NULL,
   report_id INTEGER NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
   last_healthy_at TEXT, PRIMARY KEY(agent_id,kind,key)
 ) WITHOUT ROWID;
 CREATE TRIGGER IF NOT EXISTS project_report AFTER INSERT ON reports
 WHEN NEW.key<>''
 BEGIN
   INSERT INTO work_items VALUES(NEW.agent_id,NEW.kind,NEW.key,NEW.id,
       CASE WHEN NEW.state='healthy' THEN NEW.created_at END)
   ON CONFLICT(agent_id,kind,key) DO UPDATE SET report_id=excluded.report_id,
       last_healthy_at=coalesce(excluded.last_healthy_at,work_items.last_healthy_at);
   DELETE FROM work_items WHERE NEW.state IN ('verified','dismissed','retired','acknowledged')
     AND agent_id=NEW.agent_id AND kind=NEW.kind AND key=NEW.key;
 END;
 `)
	return sqlErr(err)
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    routine_id TEXT,
    trigger_kind TEXT NOT NULL,
    handoff_mode TEXT,
    status TEXT NOT NULL,
    snapshot_json TEXT NOT NULL,
    harness TEXT NOT NULL,
    model TEXT,
    native_session_id TEXT,
    workdir TEXT NOT NULL,
    lane_branch TEXT,
    workspace_mode TEXT NOT NULL,
    pgid INTEGER,
    prompt TEXT NOT NULL,
    summary TEXT,
    error TEXT,
    exit_code INTEGER,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cost_usd REAL,
    turns INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER,
    post_check_passed INTEGER,
    pr_url TEXT,
    rating INTEGER,
    feedback_note TEXT,
    log_path TEXT NOT NULL,
    reply_channel TEXT,
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    pgid_started_at INTEGER
);

CREATE INDEX IF NOT EXISTS idx_sessions_agent_created ON sessions(agent_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_agent_routine_created ON sessions(agent_id, routine_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_status ON sessions(status);

CREATE TABLE IF NOT EXISTS session_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    event_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_session_events_session_seq ON session_events(session_id, seq);

CREATE TABLE IF NOT EXISTS questions (
    id TEXT PRIMARY KEY,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    agent_id TEXT,
    status TEXT NOT NULL,
    body TEXT NOT NULL,
    options_json TEXT NOT NULL DEFAULT '[]',
    answer TEXT,
    external_id TEXT,
    delivery_status TEXT NOT NULL DEFAULT 'local_only',
    delivery_attempts INTEGER NOT NULL DEFAULT 0,
    next_delivery_at TEXT,
    delivery_error TEXT,
    approval_json TEXT,
    created_at TEXT NOT NULL,
    answered_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_questions_status ON questions(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_questions_session ON questions(session_id);
CREATE INDEX IF NOT EXISTS idx_questions_external ON questions(external_id);
CREATE INDEX IF NOT EXISTS idx_questions_outbox_due ON questions(status, delivery_status, next_delivery_at);

CREATE TABLE IF NOT EXISTS notifications (
    id TEXT PRIMARY KEY,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    agent_id TEXT,
    source TEXT NOT NULL DEFAULT 'agent',
    delivery_status TEXT NOT NULL DEFAULT 'local_only',
    delivery_attempts INTEGER NOT NULL DEFAULT 0,
    next_delivery_at TEXT,
    delivery_error TEXT,
    body TEXT NOT NULL,
    external_id TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notifications_created ON notifications(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_agent_created ON notifications(agent_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_delivery_created ON notifications(delivery_status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_outbox_due ON notifications(delivery_status, next_delivery_at);

CREATE TABLE IF NOT EXISTS outbound_replies (
    id TEXT PRIMARY KEY,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    agent_id TEXT NOT NULL,
    body TEXT NOT NULL,
    delivery_status TEXT NOT NULL DEFAULT 'pending',
    delivery_attempts INTEGER NOT NULL DEFAULT 0,
    next_delivery_at TEXT,
    delivery_error TEXT,
    external_id TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_outbound_replies_due ON outbound_replies(delivery_status, next_delivery_at);

CREATE TABLE IF NOT EXISTS pending_messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    agent_id TEXT NOT NULL,
    body TEXT NOT NULL,
    reply_channel TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_pending_messages_agent ON pending_messages(agent_id, id);

CREATE TABLE IF NOT EXISTS metrics (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    agent_id TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    value REAL NOT NULL,
    unit TEXT,
    tags_json TEXT,
    recorded_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_metrics_agent_name_time ON metrics(agent_id, name, recorded_at DESC);

CREATE TABLE IF NOT EXISTS artifacts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    agent_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    label TEXT NOT NULL,
    location TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id);

CREATE TABLE IF NOT EXISTS one_shots (
    id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL,
    routine_id TEXT,
    prompt_override TEXT,
    run_at TEXT NOT NULL,
    status TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_one_shots_due ON one_shots(status, run_at);

CREATE TABLE IF NOT EXISTS schedule_runtime (
    agent_id TEXT NOT NULL,
    routine_id TEXT NOT NULL DEFAULT '',
    schedule_state TEXT NOT NULL DEFAULT 'active',
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    tripped_error TEXT,
    last_scheduled_at TEXT,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (agent_id, routine_id)
);

CREATE TABLE IF NOT EXISTS telegram_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    last_update_id INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ops_watchdog_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    consecutive_alerts INTEGER NOT NULL DEFAULT 0,
    last_alert_at TEXT,
    next_alert_at TEXT,
    last_reason TEXT,
    last_ok_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(
    path UNINDEXED,
    scope UNINDEXED,
    content
);
`

func migrateDB(ctx context.Context, db *sql.DB) error {
	var version int64
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return sqlErr(err)
	}
	if version > schemaVersion {
		return fleet.StoreErr(fmt.Sprintf("database schema version %d is newer than supported version %d", version, schemaVersion), nil)
	}
	if version > 0 && version < 3 {
		return fleet.StoreErr(fmt.Sprintf(
			"database uses legacy schema version %d (current is %d); move aside fleet.db before starting the daemon",
			version, schemaVersion,
		), nil)
	}

	if version == 0 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return sqlErr(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
			return sqlErr(err)
		}
		for _, step := range []func(context.Context, *sql.Tx) error{
			migrateReports, migrateV8ToV9, migrateOps, migrateOpsChecks, migrateFleetAccess, migrateSummaries,
		} {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return sqlErr(err)
		}
		return sqlErr(tx.Commit())
	}

	for version < schemaVersion {
		if err := applyMigrationStep(ctx, db, version); err != nil {
			return err
		}
		version++
	}

	// Ensure pgid_started_at exists even on DBs upgraded from v3..v5 by earlier binaries.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "pgid_started_at", "INTEGER"); err != nil {
		return err
	}
	return sqlErr(tx.Commit())
}

func applyMigrationStep(ctx context.Context, db *sql.DB, fromVersion int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	var stepErr error
	switch fromVersion {
	case 3:
		stepErr = migrateV3ToV4(ctx, tx)
	case 4:
		stepErr = migrateV4ToV5(ctx, tx)
	case 5:
		stepErr = migrateV5ToV6(ctx, tx)
	case 6:
		stepErr = migrateV6ToV7(ctx, tx)
	case 7:
		stepErr = migrateReports(ctx, tx)
	case 9:
		stepErr = migrateOps(ctx, tx)
	case 11:
		stepErr = migrateFleetAccess(ctx, tx)
	case 12:
		stepErr = migrateSummaries(ctx, tx)
	case 10:
		stepErr = migrateOpsChecks(ctx, tx)
	case 8:
		stepErr = migrateV8ToV9(ctx, tx)
	default:
		return fleet.StoreErr(fmt.Sprintf("no migration path from schema version %d to %d", fromVersion, schemaVersion), nil)
	}
	if stepErr != nil {
		return stepErr
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", fromVersion+1)); err != nil {
		return sqlErr(err)
	}
	return sqlErr(tx.Commit())
}

func migrateV3ToV4(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_notifications_agent_created
		ON notifications(agent_id, created_at DESC);
	`)
	return sqlErr(err)
}

func migrateV4ToV5(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "routine_id", "TEXT"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "one_shots", "routine_id", "TEXT"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_sessions_agent_routine_created
			ON sessions(agent_id, routine_id, created_at DESC);
		CREATE TABLE IF NOT EXISTS schedule_runtime (
			agent_id TEXT NOT NULL,
			routine_id TEXT NOT NULL DEFAULT '',
			schedule_state TEXT NOT NULL DEFAULT 'active',
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			tripped_error TEXT,
			last_scheduled_at TEXT,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (agent_id, routine_id)
		);
	`); err != nil {
		return sqlErr(err)
	}
	var hasLegacy int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'agent_runtime'",
	).Scan(&hasLegacy); err != nil {
		return sqlErr(err)
	}
	if hasLegacy > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO schedule_runtime
				(agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at)
			SELECT agent_id, '', schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at
			FROM agent_runtime;
			DROP TABLE agent_runtime;
		`); err != nil {
			return sqlErr(err)
		}
	}
	return nil
}

func migrateV5ToV6(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "notifications", "source", "TEXT NOT NULL DEFAULT 'agent'"); err != nil {
		return err
	}
	addedDelivery, err := addColumnIfMissing(ctx, tx, "notifications", "delivery_status", "TEXT NOT NULL DEFAULT 'local_only'")
	if err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "notifications", "delivery_error", "TEXT"); err != nil {
		return err
	}
	if addedDelivery {
		if _, err := tx.ExecContext(ctx, `
			UPDATE notifications
			SET delivery_status = 'delivered'
			WHERE external_id IS NOT NULL AND TRIM(external_id) != ''
		`); err != nil {
			return sqlErr(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_notifications_delivery_created
			ON notifications(delivery_status, created_at DESC);
		CREATE TABLE IF NOT EXISTS ops_watchdog_state (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			consecutive_alerts INTEGER NOT NULL DEFAULT 0,
			last_alert_at TEXT,
			next_alert_at TEXT,
			last_reason TEXT,
			last_ok_at TEXT,
			updated_at TEXT NOT NULL
		);
	`); err != nil {
		return sqlErr(err)
	}
	return nil
}

func migrateV6ToV7(ctx context.Context, tx *sql.Tx) error {
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "reply_channel", "TEXT"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "notifications", "delivery_attempts", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "notifications", "next_delivery_at", "TEXT"); err != nil {
		return err
	}
	addedQDelivery, err := addColumnIfMissing(ctx, tx, "questions", "delivery_status", "TEXT NOT NULL DEFAULT 'local_only'")
	if err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "questions", "delivery_attempts", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "questions", "next_delivery_at", "TEXT"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "questions", "delivery_error", "TEXT"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "questions", "approval_json", "TEXT"); err != nil {
		return err
	}
	if addedQDelivery {
		if _, err := tx.ExecContext(ctx, `
			UPDATE questions
			SET delivery_status = 'delivered'
			WHERE external_id IS NOT NULL AND TRIM(external_id) != ''
		`); err != nil {
			return sqlErr(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_notifications_outbox_due
			ON notifications(delivery_status, next_delivery_at);
		CREATE INDEX IF NOT EXISTS idx_questions_outbox_due
			ON questions(status, delivery_status, next_delivery_at);
		CREATE TABLE IF NOT EXISTS outbound_replies (
			id TEXT PRIMARY KEY,
			session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
			agent_id TEXT NOT NULL,
			body TEXT NOT NULL,
			delivery_status TEXT NOT NULL DEFAULT 'pending',
			delivery_attempts INTEGER NOT NULL DEFAULT 0,
			next_delivery_at TEXT,
			delivery_error TEXT,
			external_id TEXT,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_outbound_replies_due
			ON outbound_replies(delivery_status, next_delivery_at);
		CREATE TABLE IF NOT EXISTS pending_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			agent_id TEXT NOT NULL,
			body TEXT NOT NULL,
			reply_channel TEXT,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_pending_messages_agent
			ON pending_messages(agent_id, id);
	`); err != nil {
		return sqlErr(err)
	}
	return nil
}

const threadsSchema = `
CREATE TABLE IF NOT EXISTS threads (
	id TEXT PRIMARY KEY,
	agent_id TEXT NOT NULL,
	key TEXT,
	title TEXT NOT NULL,
	disposition TEXT NOT NULL DEFAULT 'open',
	revision INTEGER NOT NULL DEFAULT 1,
	source_thread_id TEXT REFERENCES threads(id) ON DELETE SET NULL,
	lane_branch TEXT,
	lane_workdir TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	closed_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_threads_agent_key
	ON threads(agent_id, key) WHERE key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_threads_agent_updated
	ON threads(agent_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_threads_disposition_updated
	ON threads(disposition, updated_at DESC);

CREATE TABLE IF NOT EXISTS thread_posts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	author_kind TEXT NOT NULL,
	author_id TEXT NOT NULL,
	post_kind TEXT NOT NULL,
	disposition TEXT,
	body TEXT NOT NULL,
	payload_json TEXT,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_thread_posts_thread_id
	ON thread_posts(thread_id, id);

CREATE TABLE IF NOT EXISTS telegram_messages (
	message_id TEXT PRIMARY KEY,
	thread_id TEXT REFERENCES threads(id) ON DELETE SET NULL,
	question_id TEXT REFERENCES questions(id) ON DELETE SET NULL,
	post_id INTEGER REFERENCES thread_posts(id) ON DELETE SET NULL,
	kind TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_telegram_messages_thread
	ON telegram_messages(thread_id);
CREATE INDEX IF NOT EXISTS idx_telegram_messages_question
	ON telegram_messages(question_id);
`

func migrateV8ToV9(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, threadsSchema); err != nil {
		return sqlErr(err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS artifacts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			agent_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			label TEXT NOT NULL,
			location TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id);
	`); err != nil {
		return sqlErr(err)
	}
	if _, err := addColumnIfMissing(ctx, tx, "sessions", "thread_id", "TEXT REFERENCES threads(id) ON DELETE SET NULL"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "artifacts", "thread_id", "TEXT REFERENCES threads(id) ON DELETE SET NULL"); err != nil {
		return err
	}
	if _, err := addColumnIfMissing(ctx, tx, "pending_messages", "thread_id", "TEXT REFERENCES threads(id) ON DELETE CASCADE"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_sessions_thread_created
			ON sessions(thread_id, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_artifacts_thread_id
			ON artifacts(thread_id, id);
		CREATE INDEX IF NOT EXISTS idx_pending_messages_thread_id
			ON pending_messages(thread_id, id);
	`); err != nil {
		return sqlErr(err)
	}
	return backfillWorkThreads(ctx, tx)
}

type legacyWorkReport struct {
	sessionID sql.NullString
	agentID   string
	key       string
	state     string
	detail    string
	createdAt string
}

func backfillWorkThreads(ctx context.Context, tx *sql.Tx) error {
	reports, err := loadLegacyWorkReports(ctx, tx)
	if err != nil {
		return err
	}
	for i := 0; i < len(reports); {
		j := i + 1
		for j < len(reports) && reports[j].agentID == reports[i].agentID && reports[j].key == reports[i].key {
			j++
		}
		if err := insertBackfilledThread(ctx, tx, reports[i:j]); err != nil {
			return err
		}
		i = j
	}
	return nil
}

func loadLegacyWorkReports(ctx context.Context, tx *sql.Tx) ([]legacyWorkReport, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT session_id, agent_id, key, state, detail, created_at
		FROM reports
		WHERE kind = 'work' AND key <> ''
		ORDER BY agent_id ASC, key ASC, id ASC
	`)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	var out []legacyWorkReport
	for rows.Next() {
		var r legacyWorkReport
		if err := rows.Scan(&r.sessionID, &r.agentID, &r.key, &r.state, &r.detail, &r.createdAt); err != nil {
			return nil, sqlErr(err)
		}
		out = append(out, r)
	}
	return out, sqlErr(rows.Err())
}

func insertBackfilledThread(ctx context.Context, tx *sql.Tx, group []legacyWorkReport) error {
	first := group[0]
	var exists int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM threads WHERE agent_id = ? AND key = ?",
		first.agentID, first.key,
	).Scan(&exists); err != nil {
		return sqlErr(err)
	}
	if exists > 0 {
		return nil
	}

	last := group[len(group)-1]
	finalDisp, ok := fleet.ThreadDispositionFromReport(fleet.ReportState(last.state))
	if !ok {
		finalDisp = fleet.ThreadOpen
	}
	var closedAt any
	if finalDisp.IsTerminal() {
		closedAt = last.createdAt
	}
	threadID := fleet.NewThreadID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO threads (id, agent_id, key, title, disposition, revision, created_at, updated_at, closed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, string(threadID), first.agentID, first.key, first.key, string(finalDisp), int64(len(group)), first.createdAt, last.createdAt, closedAt); err != nil {
		return sqlErr(err)
	}
	for _, r := range group {
		if err := insertBackfilledPost(ctx, tx, threadID, r); err != nil {
			return err
		}
	}
	return nil
}

func insertBackfilledPost(ctx context.Context, tx *sql.Tx, threadID fleet.ThreadID, r legacyWorkReport) error {
	disp, ok := fleet.ThreadDispositionFromReport(fleet.ReportState(r.state))
	var dispArg any
	if ok {
		dispArg = string(disp)
	}
	authorKind := fleet.AuthorMonitor
	authorID := r.agentID
	postKind := fleet.PostUpdate
	if !r.sessionID.Valid {
		authorKind = fleet.AuthorOperator
		authorID = "operator"
		if ok && disp.IsTerminal() {
			postKind = fleet.PostResolution
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO thread_posts (thread_id, session_id, author_kind, author_id, post_kind, disposition, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, string(threadID), r.sessionID, string(authorKind), authorID, string(postKind), dispArg, r.detail, r.createdAt)
	return sqlErr(err)
}

func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, column, colType string) (bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, sqlErr(err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, sqlErr(err)
	}
	if found {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, colType)); err != nil {
		return false, sqlErr(err)
	}
	return true, nil
}

func sqlErr(err error) error {
	if err == nil {
		return nil
	}
	return fleet.StoreErr("sqlite", err)
}

func escapeLikePrefix(prefix string) string {
	var b strings.Builder
	b.Grow(len(prefix) + 1)
	for _, ch := range prefix {
		if ch == '%' || ch == '_' || ch == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(ch)
	}
	b.WriteByte('%')
	return b.String()
}
