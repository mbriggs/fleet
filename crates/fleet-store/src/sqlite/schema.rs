use std::str::FromStr;

use chrono::{DateTime, SecondsFormat, Utc};
use fleet_core::agent::{
    HandoffMode, HarnessKind, ResolvedWorkspaceMode, RuntimeState, ScheduleState,
};
use fleet_core::error::{FleetError, Result};
use fleet_core::health::OpsWatchdogState;
use fleet_core::ids::{
    AgentId, NotificationId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId,
};
use fleet_core::message::{
    ArtifactRecord, DeliveryStatus, MetricPoint, NotificationRecord, NotificationSource,
    OneShotSchedule, OneShotStatus, QuestionRecord, QuestionStatus,
};
use fleet_core::session::{
    ExecutionSnapshot, SessionEvent, SessionEventKind, SessionRecord, SessionStatus, TriggerKind,
};
use rusqlite::{Connection, Row};

pub(crate) const SCHEMA_VERSION: i64 = 6;

pub(crate) const SCHEMA_SQL: &str = r"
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
    created_at TEXT NOT NULL,
    answered_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_questions_status ON questions(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_questions_session ON questions(session_id);
CREATE INDEX IF NOT EXISTS idx_questions_external ON questions(external_id);

CREATE TABLE IF NOT EXISTS notifications (
    id TEXT PRIMARY KEY,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    agent_id TEXT,
    source TEXT NOT NULL DEFAULT 'agent',
    delivery_status TEXT NOT NULL DEFAULT 'local_only',
    delivery_error TEXT,
    body TEXT NOT NULL,
    external_id TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notifications_created ON notifications(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_agent_created ON notifications(agent_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_delivery_created ON notifications(delivery_status, created_at DESC);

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
";

pub(crate) const SESSION_COLUMNS: &str = "id, agent_id, routine_id, trigger_kind, handoff_mode, status, snapshot_json, harness, model, native_session_id, workdir, lane_branch, workspace_mode, pgid, prompt, summary, error, exit_code, input_tokens, output_tokens, cost_usd, turns, duration_ms, post_check_passed, pr_url, rating, feedback_note, log_path, created_at, started_at, finished_at";

pub(crate) fn migrate(conn: &mut Connection) -> Result<()> {
    let mut version: i64 = conn
        .pragma_query_value(None, "user_version", |row| row.get(0))
        .map_err(sql_err)?;
    if version > SCHEMA_VERSION {
        return Err(FleetError::Store(format!(
            "database schema version {version} is newer than supported version {SCHEMA_VERSION}"
        )));
    }
    if version > 0 && version < 3 {
        return Err(FleetError::Store(format!(
            "database uses legacy schema version {version} (current is {SCHEMA_VERSION}); \
             move aside fleet.db before starting the daemon"
        )));
    }
    if version == 0 {
        let tx = conn.transaction().map_err(sql_err)?;
        tx.execute_batch(SCHEMA_SQL).map_err(sql_err)?;
        tx.pragma_update(None, "user_version", SCHEMA_VERSION)
            .map_err(sql_err)?;
        tx.commit().map_err(sql_err)?;
        return Ok(());
    }
    while version < SCHEMA_VERSION {
        apply_migration_step(conn, version)?;
        version += 1;
    }
    Ok(())
}

fn apply_migration_step(conn: &mut Connection, from_version: i64) -> Result<()> {
    let tx = conn.transaction().map_err(sql_err)?;
    match from_version {
        3 => {
            tx.execute_batch(
                "CREATE INDEX IF NOT EXISTS idx_notifications_agent_created
                 ON notifications(agent_id, created_at DESC);",
            )
            .map_err(sql_err)?;
        }
        4 => {
            add_column_if_missing(&tx, "sessions", "routine_id", "TEXT")?;
            add_column_if_missing(&tx, "one_shots", "routine_id", "TEXT")?;
            tx.execute_batch(
                "CREATE INDEX IF NOT EXISTS idx_sessions_agent_routine_created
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
                 );",
            )
            .map_err(sql_err)?;
            let has_legacy_table: i64 = tx
                .query_row(
                    "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'agent_runtime'",
                    [],
                    |r| r.get(0),
                )
                .map_err(sql_err)?;
            if has_legacy_table > 0 {
                tx.execute_batch(
                    "INSERT OR IGNORE INTO schedule_runtime
                         (agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at)
                     SELECT agent_id, '', schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at
                     FROM agent_runtime;
                     DROP TABLE agent_runtime;",
                )
                .map_err(sql_err)?;
            }
        }
        5 => {
            add_column_if_missing(
                &tx,
                "notifications",
                "source",
                "TEXT NOT NULL DEFAULT 'agent'",
            )?;
            let added_delivery_status = add_column_if_missing(
                &tx,
                "notifications",
                "delivery_status",
                "TEXT NOT NULL DEFAULT 'local_only'",
            )?;
            add_column_if_missing(&tx, "notifications", "delivery_error", "TEXT")?;
            if added_delivery_status {
                tx.execute(
                    "UPDATE notifications
                     SET delivery_status = 'delivered'
                     WHERE external_id IS NOT NULL AND TRIM(external_id) != ''",
                    [],
                )
                .map_err(sql_err)?;
            }
            tx.execute_batch(
                "CREATE INDEX IF NOT EXISTS idx_notifications_delivery_created
                     ON notifications(delivery_status, created_at DESC);
                 CREATE TABLE IF NOT EXISTS ops_watchdog_state (
                     id INTEGER PRIMARY KEY CHECK (id = 1),
                     consecutive_alerts INTEGER NOT NULL DEFAULT 0,
                     last_alert_at TEXT,
                     next_alert_at TEXT,
                     last_reason TEXT,
                     last_ok_at TEXT,
                     updated_at TEXT NOT NULL
                 );",
            )
            .map_err(sql_err)?;
        }
        other => {
            return Err(FleetError::Store(format!(
                "no migration path from schema version {other} to {SCHEMA_VERSION}"
            )));
        }
    }
    tx.pragma_update(None, "user_version", from_version + 1)
        .map_err(sql_err)?;
    tx.commit().map_err(sql_err)?;
    Ok(())
}

fn add_column_if_missing(
    tx: &rusqlite::Transaction<'_>,
    table: &str,
    column: &str,
    col_type: &str,
) -> Result<bool> {
    let mut stmt = tx
        .prepare(&format!("PRAGMA table_info({table})"))
        .map_err(sql_err)?;
    let existing = stmt
        .query_map([], |r| r.get::<_, String>(1))
        .map_err(sql_err)?
        .collect::<std::result::Result<Vec<_>, _>>()
        .map_err(sql_err)?;
    if !existing.iter().any(|c| c == column) {
        tx.execute(
            &format!("ALTER TABLE {table} ADD COLUMN {column} {col_type}"),
            [],
        )
        .map_err(sql_err)?;
        return Ok(true);
    }
    Ok(false)
}

/// Fixed-width UTC RFC3339 timestamp with millisecond precision for monotonic SQLite ordering.
pub(crate) fn fmt_ts(ts: DateTime<Utc>) -> String {
    ts.to_rfc3339_opts(SecondsFormat::Millis, true)
}

pub(crate) fn parse_ts(raw: &str) -> Result<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(raw)
        .map(|dt| dt.with_timezone(&Utc))
        .map_err(|e| FleetError::Store(format!("invalid timestamp '{raw}': {e}")))
}

#[expect(
    clippy::needless_pass_by_value,
    reason = "passed by value as a `.map_err(sql_err)` callback"
)]
pub(crate) fn sql_err(err: rusqlite::Error) -> FleetError {
    FleetError::Store(err.to_string())
}

pub(crate) fn escape_like_prefix(prefix: &str) -> String {
    let mut out = String::with_capacity(prefix.len() + 1);
    for ch in prefix.chars() {
        if matches!(ch, '%' | '_' | '\\') {
            out.push('\\');
        }
        out.push(ch);
    }
    out.push('%');
    out
}

pub(crate) fn row_to_session(row: &Row<'_>) -> Result<SessionRecord> {
    let head = decode_session_head(row)?;
    let exec = decode_session_exec(row)?;
    let outcome = decode_session_outcome(row)?;
    let usage = decode_session_usage(row)?;
    let timing = decode_session_timing(row)?;

    Ok(SessionRecord {
        id: head.id,
        agent_id: head.agent_id,
        routine_id: head.routine_id,
        trigger: head.trigger,
        handoff_mode: head.handoff_mode,
        status: head.status,
        snapshot: head.snapshot,
        harness: exec.harness,
        model: exec.model,
        native_session_id: exec.native_session_id,
        workdir: exec.workdir,
        lane_branch: exec.lane_branch,
        workspace_mode: exec.workspace_mode,
        pgid: exec.pgid,
        prompt: outcome.prompt,
        summary: outcome.summary,
        error: outcome.error,
        exit_code: outcome.exit_code,
        input_tokens: usage.input_tokens,
        output_tokens: usage.output_tokens,
        cost_usd: usage.cost_usd,
        turns: usage.turns,
        duration_ms: usage.duration_ms,
        post_check_passed: outcome.post_check_passed,
        pr_url: outcome.pr_url,
        rating: outcome.rating,
        feedback_note: outcome.feedback_note,
        log_path: timing.log_path,
        created_at: timing.created_at,
        started_at: timing.started_at,
        finished_at: timing.finished_at,
    })
}

struct SessionHead {
    id: SessionId,
    agent_id: AgentId,
    routine_id: Option<RoutineId>,
    trigger: TriggerKind,
    handoff_mode: Option<HandoffMode>,
    status: SessionStatus,
    snapshot: ExecutionSnapshot,
}

struct SessionExec {
    harness: HarnessKind,
    model: Option<String>,
    native_session_id: Option<String>,
    workdir: String,
    lane_branch: Option<String>,
    workspace_mode: ResolvedWorkspaceMode,
    pgid: Option<i32>,
}

struct SessionOutcome {
    prompt: String,
    summary: Option<String>,
    error: Option<String>,
    exit_code: Option<i32>,
    post_check_passed: Option<bool>,
    pr_url: Option<String>,
    rating: Option<i32>,
    feedback_note: Option<String>,
}

struct SessionUsage {
    input_tokens: i64,
    output_tokens: i64,
    cost_usd: Option<f64>,
    turns: i64,
    duration_ms: Option<i64>,
}

struct SessionTiming {
    log_path: String,
    created_at: chrono::DateTime<chrono::Utc>,
    started_at: Option<chrono::DateTime<chrono::Utc>>,
    finished_at: Option<chrono::DateTime<chrono::Utc>>,
}

fn decode_session_head(row: &Row<'_>) -> Result<SessionHead> {
    let id = SessionId::parse(row.get::<_, String>("id").map_err(sql_err)?)?;
    let agent_id = AgentId::new(row.get::<_, String>("agent_id").map_err(sql_err)?)?;
    let routine_id = row
        .get::<_, Option<String>>("routine_id")
        .map_err(sql_err)?
        .map(RoutineId::new)
        .transpose()?;
    let trigger = TriggerKind::from_str(&row.get::<_, String>("trigger_kind").map_err(sql_err)?)?;
    let handoff_mode = row
        .get::<_, Option<String>>("handoff_mode")
        .map_err(sql_err)?
        .map(|s| HandoffMode::from_str(&s))
        .transpose()?;
    let status = SessionStatus::from_str(&row.get::<_, String>("status").map_err(sql_err)?)?;
    let snapshot_raw: String = row.get("snapshot_json").map_err(sql_err)?;
    let snapshot: ExecutionSnapshot = serde_json::from_str(&snapshot_raw)
        .map_err(|e| FleetError::Store(format!("corrupt session snapshot for {id}: {e}")))?;
    Ok(SessionHead {
        id,
        agent_id,
        routine_id,
        trigger,
        handoff_mode,
        status,
        snapshot,
    })
}

fn decode_session_exec(row: &Row<'_>) -> Result<SessionExec> {
    Ok(SessionExec {
        harness: HarnessKind::from_str(&row.get::<_, String>("harness").map_err(sql_err)?)?,
        model: row.get("model").map_err(sql_err)?,
        native_session_id: row.get("native_session_id").map_err(sql_err)?,
        workdir: row.get("workdir").map_err(sql_err)?,
        lane_branch: row.get("lane_branch").map_err(sql_err)?,
        workspace_mode: ResolvedWorkspaceMode::from_str(
            &row.get::<_, String>("workspace_mode").map_err(sql_err)?,
        )?,
        pgid: row.get("pgid").map_err(sql_err)?,
    })
}

fn decode_session_outcome(row: &Row<'_>) -> Result<SessionOutcome> {
    let post_check_passed = row
        .get::<_, Option<i64>>("post_check_passed")
        .map_err(sql_err)?
        .map(|v| v != 0);
    Ok(SessionOutcome {
        prompt: row.get("prompt").map_err(sql_err)?,
        summary: row.get("summary").map_err(sql_err)?,
        error: row.get("error").map_err(sql_err)?,
        exit_code: row.get("exit_code").map_err(sql_err)?,
        post_check_passed,
        pr_url: row.get("pr_url").map_err(sql_err)?,
        rating: row.get("rating").map_err(sql_err)?,
        feedback_note: row.get("feedback_note").map_err(sql_err)?,
    })
}

fn decode_session_usage(row: &Row<'_>) -> Result<SessionUsage> {
    Ok(SessionUsage {
        input_tokens: row.get("input_tokens").map_err(sql_err)?,
        output_tokens: row.get("output_tokens").map_err(sql_err)?,
        cost_usd: row.get("cost_usd").map_err(sql_err)?,
        turns: row.get("turns").map_err(sql_err)?,
        duration_ms: row.get("duration_ms").map_err(sql_err)?,
    })
}

fn decode_session_timing(row: &Row<'_>) -> Result<SessionTiming> {
    let log_path = row.get("log_path").map_err(sql_err)?;
    let created_at = parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?;
    let started_at = row
        .get::<_, Option<String>>("started_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    let finished_at = row
        .get::<_, Option<String>>("finished_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    Ok(SessionTiming {
        log_path,
        created_at,
        started_at,
        finished_at,
    })
}

pub(crate) fn row_to_event(row: &Row<'_>) -> Result<SessionEvent> {
    let id: i64 = row.get("id").map_err(sql_err)?;
    let session_id = SessionId::parse(row.get::<_, String>("session_id").map_err(sql_err)?)?;
    let seq: i64 = row.get("seq").map_err(sql_err)?;
    let event_raw: String = row.get("event_json").map_err(sql_err)?;
    let event: SessionEventKind = serde_json::from_str(&event_raw)
        .map_err(|e| FleetError::Store(format!("corrupt session_event {id}: {e}")))?;
    let created_at = parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?;
    Ok(SessionEvent {
        id,
        session_id,
        seq,
        event,
        created_at,
    })
}

pub(crate) fn row_to_question(row: &Row<'_>) -> Result<QuestionRecord> {
    let id = QuestionId::parse(row.get::<_, String>("id").map_err(sql_err)?)?;
    let session_id = row
        .get::<_, Option<String>>("session_id")
        .map_err(sql_err)?
        .map(SessionId::parse)
        .transpose()?;
    let agent_id = row
        .get::<_, Option<String>>("agent_id")
        .map_err(sql_err)?
        .map(AgentId::new)
        .transpose()?;
    let status = QuestionStatus::from_str(&row.get::<_, String>("status").map_err(sql_err)?)?;
    let options_raw: String = row.get("options_json").map_err(sql_err)?;
    let options: Vec<String> = serde_json::from_str(&options_raw)
        .map_err(|e| FleetError::Store(format!("corrupt options_json for question {id}: {e}")))?;
    let created_at = parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?;
    let answered_at = row
        .get::<_, Option<String>>("answered_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;

    Ok(QuestionRecord {
        id,
        session_id,
        agent_id,
        status,
        body: row.get("body").map_err(sql_err)?,
        options,
        answer: row.get("answer").map_err(sql_err)?,
        external_id: row.get("external_id").map_err(sql_err)?,
        created_at,
        answered_at,
    })
}

pub(crate) fn row_to_notification(row: &Row<'_>) -> Result<NotificationRecord> {
    let source = NotificationSource::from_str(&row.get::<_, String>("source").map_err(sql_err)?)
        .unwrap_or(NotificationSource::Agent);
    let delivery_status =
        DeliveryStatus::from_str(&row.get::<_, String>("delivery_status").map_err(sql_err)?)
            .unwrap_or(DeliveryStatus::LocalOnly);
    Ok(NotificationRecord {
        id: NotificationId::parse(row.get::<_, String>("id").map_err(sql_err)?)?,
        session_id: row
            .get::<_, Option<String>>("session_id")
            .map_err(sql_err)?
            .map(SessionId::parse)
            .transpose()?,
        agent_id: row
            .get::<_, Option<String>>("agent_id")
            .map_err(sql_err)?
            .map(AgentId::new)
            .transpose()?,
        source,
        delivery_status,
        delivery_error: row.get("delivery_error").map_err(sql_err)?,
        body: row.get("body").map_err(sql_err)?,
        external_id: row.get("external_id").map_err(sql_err)?,
        created_at: parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?,
    })
}

pub(crate) fn row_to_watchdog_state(row: &Row<'_>) -> Result<OpsWatchdogState> {
    let consecutive_alerts = u32::try_from(
        row.get::<_, i64>("consecutive_alerts")
            .map_err(sql_err)?
            .max(0),
    )
    .unwrap_or(u32::MAX);
    let last_alert_at = row
        .get::<_, Option<String>>("last_alert_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    let next_alert_at = row
        .get::<_, Option<String>>("next_alert_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    let last_ok_at = row
        .get::<_, Option<String>>("last_ok_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    let updated_at = parse_ts(&row.get::<_, String>("updated_at").map_err(sql_err)?)?;
    Ok(OpsWatchdogState {
        consecutive_alerts,
        last_alert_at,
        next_alert_at,
        last_reason: row.get("last_reason").map_err(sql_err)?,
        last_ok_at,
        updated_at,
    })
}

pub(crate) fn row_to_metric(row: &Row<'_>) -> Result<MetricPoint> {
    let tags_raw: Option<String> = row.get("tags_json").map_err(sql_err)?;
    let tags = tags_raw
        .map(|raw| {
            serde_json::from_str(&raw)
                .map_err(|e| FleetError::Store(format!("corrupt metric tags_json: {e}")))
        })
        .transpose()?;
    Ok(MetricPoint {
        id: row.get("id").map_err(sql_err)?,
        agent_id: AgentId::new(row.get::<_, String>("agent_id").map_err(sql_err)?)?,
        session_id: row
            .get::<_, Option<String>>("session_id")
            .map_err(sql_err)?
            .map(SessionId::parse)
            .transpose()?,
        name: row.get("name").map_err(sql_err)?,
        value: row.get("value").map_err(sql_err)?,
        unit: row.get("unit").map_err(sql_err)?,
        tags,
        recorded_at: parse_ts(&row.get::<_, String>("recorded_at").map_err(sql_err)?)?,
    })
}

pub(crate) fn row_to_artifact(row: &Row<'_>) -> Result<ArtifactRecord> {
    Ok(ArtifactRecord {
        id: row.get("id").map_err(sql_err)?,
        session_id: SessionId::parse(row.get::<_, String>("session_id").map_err(sql_err)?)?,
        agent_id: AgentId::new(row.get::<_, String>("agent_id").map_err(sql_err)?)?,
        kind: row.get("kind").map_err(sql_err)?,
        label: row.get("label").map_err(sql_err)?,
        location: row.get("location").map_err(sql_err)?,
        created_at: parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?,
    })
}

pub(crate) fn row_to_one_shot(row: &Row<'_>) -> Result<OneShotSchedule> {
    Ok(OneShotSchedule {
        id: OneShotId::parse(row.get::<_, String>("id").map_err(sql_err)?)?,
        agent_id: AgentId::new(row.get::<_, String>("agent_id").map_err(sql_err)?)?,
        routine_id: row
            .get::<_, Option<String>>("routine_id")
            .map_err(sql_err)?
            .map(RoutineId::new)
            .transpose()?,
        prompt_override: row.get("prompt_override").map_err(sql_err)?,
        run_at: parse_ts(&row.get::<_, String>("run_at").map_err(sql_err)?)?,
        status: OneShotStatus::from_str(&row.get::<_, String>("status").map_err(sql_err)?)?,
        session_id: row
            .get::<_, Option<String>>("session_id")
            .map_err(sql_err)?
            .map(SessionId::parse)
            .transpose()?,
        created_at: parse_ts(&row.get::<_, String>("created_at").map_err(sql_err)?)?,
    })
}

fn decode_schedule_state(row: &Row<'_>, label: &str) -> Result<ScheduleState> {
    let state_str: String = row.get("schedule_state").map_err(sql_err)?;
    let consecutive_failures = u32::try_from(
        row.get::<_, i64>("consecutive_failures")
            .map_err(sql_err)?
            .max(0),
    )
    .unwrap_or(u32::MAX);
    let tripped_error: Option<String> = row.get("tripped_error").map_err(sql_err)?;
    match state_str.as_str() {
        "active" => Ok(ScheduleState::Active {
            consecutive_failures,
        }),
        "paused" => Ok(ScheduleState::PausedByOperator {
            consecutive_failures,
        }),
        "circuit_tripped" => Ok(ScheduleState::CircuitTripped {
            consecutive_failures,
            last_error: tripped_error,
        }),
        other => Err(FleetError::Store(format!(
            "invalid schedule_state '{other}' for {label}"
        ))),
    }
}

pub(crate) fn row_to_runtime(row: &Row<'_>) -> Result<RuntimeState> {
    let agent_id = AgentId::new(row.get::<_, String>("agent_id").map_err(sql_err)?)?;
    let raw_routine: String = row.get("routine_id").map_err(sql_err)?;
    let routine_id = if raw_routine.is_empty() {
        None
    } else {
        Some(RoutineId::new(raw_routine)?)
    };
    let label = match &routine_id {
        Some(rid) => format!("routine '{agent_id}:{rid}'"),
        None => format!("agent '{agent_id}'"),
    };
    let schedule_state = decode_schedule_state(row, &label)?;
    let last_scheduled_at = row
        .get::<_, Option<String>>("last_scheduled_at")
        .map_err(sql_err)?
        .map(|s| parse_ts(&s))
        .transpose()?;
    let updated_at = parse_ts(&row.get::<_, String>("updated_at").map_err(sql_err)?)?;

    Ok(RuntimeState {
        agent_id,
        routine_id,
        schedule_state,
        last_scheduled_at,
        updated_at,
    })
}

pub(crate) fn row_to_memory_hit(row: &Row<'_>) -> Result<fleet_core::message::MemorySearchHit> {
    let path = RelMemoryPath::parse(row.get::<_, String>("path").map_err(sql_err)?)?;
    let scope: String = row.get("scope").map_err(sql_err)?;
    let snippet: String = row.get("snippet").map_err(sql_err)?;
    Ok(fleet_core::message::MemorySearchHit {
        path,
        scope,
        snippet,
    })
}
