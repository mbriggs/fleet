package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const schemaVersion = 8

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
		if err := migrateReports(ctx, tx); err != nil {
			return err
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
