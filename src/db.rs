use std::path::Path;
use std::str::FromStr;
use std::sync::{Arc, Mutex};

use anyhow::{Context, Result, anyhow};
use chrono::{DateTime, Utc};
use rusqlite::{Connection, OptionalExtension, params};

use crate::domain::{
    ArtifactRecord, HarnessKind, MemorySearchHit, MessageKind, MessageRecord, MessageStatus,
    MetricPoint, OneShotSchedule, OneShotStatus, ResolvedWorkspaceMode, RunEvent, RunRecord,
    RunStatus, TriggerKind,
};
use crate::harness::UsageAccounting;

const CURRENT_SCHEMA_VERSION: i64 = 2;

const SCHEMA_SQL: &str = r"
CREATE TABLE IF NOT EXISTS runs (
    id TEXT PRIMARY KEY,
    job_name TEXT NOT NULL,
    trigger_kind TEXT NOT NULL,
    status TEXT NOT NULL,
    harness TEXT NOT NULL,
    model TEXT,
    native_session_id TEXT,
    workdir TEXT NOT NULL,
    lane_branch TEXT,
    workspace_mode TEXT NOT NULL,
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
    finished_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_runs_job_created ON runs(job_name, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_status ON runs(status);

CREATE TABLE IF NOT EXISTS run_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    kind TEXT NOT NULL,
    text TEXT,
    payload_json TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_run_events_run_seq ON run_events(run_id, seq);

CREATE TABLE IF NOT EXISTS metrics (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    job_name TEXT NOT NULL,
    run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    value REAL NOT NULL,
    unit TEXT,
    tags_json TEXT,
    recorded_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_metrics_job_name_time ON metrics(job_name, name, recorded_at DESC);

CREATE TABLE IF NOT EXISTS job_state (
    job_name TEXT NOT NULL,
    state_key TEXT NOT NULL,
    state_value TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (job_name, state_key)
);

CREATE TABLE IF NOT EXISTS artifacts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    job_name TEXT NOT NULL,
    kind TEXT NOT NULL,
    label TEXT NOT NULL,
    location TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_artifacts_run ON artifacts(run_id);

CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
    job_name TEXT,
    kind TEXT NOT NULL,
    status TEXT NOT NULL,
    body TEXT NOT NULL,
    options_json TEXT NOT NULL DEFAULT '[]',
    answer TEXT,
    external_id TEXT,
    created_at TEXT NOT NULL,
    answered_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_messages_status ON messages(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_messages_external ON messages(external_id);

CREATE TABLE IF NOT EXISTS one_shots (
    id TEXT PRIMARY KEY,
    job_name TEXT NOT NULL,
    prompt_override TEXT,
    run_at TEXT NOT NULL,
    status TEXT NOT NULL,
    run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_one_shots_due ON one_shots(status, run_at);

CREATE TABLE IF NOT EXISTS job_runtime (
    job_name TEXT PRIMARY KEY,
    last_scheduled_at TEXT,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    circuit_tripped INTEGER NOT NULL DEFAULT 0,
    paused INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS kv_meta (
    meta_key TEXT PRIMARY KEY,
    meta_value TEXT NOT NULL
);
";

/// Per-job runtime bookkeeping stored in SQLite (circuit breaker, pause, last schedule tick).
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct JobRuntimeState {
    pub job_name: String,
    pub last_scheduled_at: Option<DateTime<Utc>>,
    pub consecutive_failures: u32,
    pub circuit_tripped: bool,
    pub paused: bool,
    pub updated_at: DateTime<Utc>,
}

/// Parameters for finalizing a completed/failed run.
#[derive(Debug, Clone)]
pub struct FinishRunUpdate {
    pub status: RunStatus,
    pub native_session_id: Option<String>,
    pub summary: Option<String>,
    pub error: Option<String>,
    pub exit_code: Option<i32>,
    pub usage_accounting: UsageAccounting,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cost_usd: Option<f64>,
    pub turns: i64,
    pub duration_ms: i64,
    pub post_check_passed: Option<bool>,
    pub pr_url: Option<String>,
}

/// Parameters for creating a new run row.
#[derive(Debug, Clone)]
pub struct NewRun {
    pub id: String,
    pub job_name: String,
    pub trigger: TriggerKind,
    pub status: RunStatus,
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub workdir: String,
    pub lane_branch: Option<String>,
    pub workspace_mode: ResolvedWorkspaceMode,
    pub prompt: String,
    pub log_path: String,
}

/// Parameters for creating a new message or question row.
#[derive(Debug, Clone)]
pub struct NewMessage<'a> {
    pub id: &'a str,
    pub run_id: Option<&'a str>,
    pub job_name: Option<&'a str>,
    pub kind: MessageKind,
    pub status: MessageStatus,
    pub body: &'a str,
    pub options: &'a [String],
}

/// Thread-safe handle to the daemon's WAL-mode SQLite database.
#[derive(Clone)]
pub struct Database {
    conn: Arc<Mutex<Connection>>,
}

impl std::fmt::Debug for Database {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Database").finish_non_exhaustive()
    }
}

impl Database {
    pub fn open(path: &Path) -> Result<Self> {
        if let Some(parent) = path.parent() {
            std::fs::create_dir_all(parent)
                .with_context(|| format!("creating parent dir for {}", path.display()))?;
        }
        let conn = Connection::open(path)
            .with_context(|| format!("opening SQLite db at {}", path.display()))?;
        Self::init(conn)
    }

    pub fn open_in_memory() -> Result<Self> {
        let conn = Connection::open_in_memory().context("opening in-memory SQLite db")?;
        Self::init(conn)
    }

    fn init(conn: Connection) -> Result<Self> {
        conn.execute_batch(
            "PRAGMA journal_mode = WAL;
             PRAGMA synchronous = NORMAL;
             PRAGMA busy_timeout = 5000;
             PRAGMA foreign_keys = ON;",
        )
        .context("configuring SQLite PRAGMAs")?;
        migrate(&conn)?;
        Ok(Self {
            conn: Arc::new(Mutex::new(conn)),
        })
    }

    fn with_conn<T>(&self, f: impl FnOnce(&Connection) -> Result<T>) -> Result<T> {
        let guard = self
            .conn
            .lock()
            .map_err(|e| anyhow!("database mutex poisoned: {e}"))?;
        f(&guard)
    }

    /// Mark any previously `running` or `queued` runs as `interrupted` after a daemon restart.
    pub fn recover_interrupted_runs(&self) -> Result<usize> {
        let now = Utc::now().to_rfc3339();
        self.with_conn(|conn| {
            let count = conn.execute(
                "UPDATE runs
                 SET status = 'interrupted',
                     error = COALESCE(error, 'daemon restarted while run was active'),
                     finished_at = COALESCE(finished_at, ?1)
                 WHERE status IN ('running', 'queued')",
                params![now],
            )?;
            Ok(count)
        })
    }

    pub fn insert_run(&self, new_run: &NewRun) -> Result<RunRecord> {
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO runs (
                    id, job_name, trigger_kind, status, harness, model,
                    workdir, lane_branch, workspace_mode, prompt, log_path, created_at
                ) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)",
                params![
                    new_run.id,
                    new_run.job_name,
                    new_run.trigger.as_str(),
                    new_run.status.as_str(),
                    new_run.harness.as_str(),
                    new_run.model,
                    new_run.workdir,
                    new_run.lane_branch,
                    new_run.workspace_mode.to_string(),
                    new_run.prompt,
                    new_run.log_path,
                    now_str,
                ],
            )?;
            fetch_run(conn, &new_run.id)?
                .ok_or_else(|| anyhow!("inserted run '{}' not found", new_run.id))
        })
    }

    pub fn mark_run_started(
        &self,
        run_id: &str,
        workdir: &str,
        lane_branch: Option<&str>,
        workspace_mode: ResolvedWorkspaceMode,
    ) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE runs
                 SET status = 'running',
                     workdir = ?2,
                     lane_branch = ?3,
                     workspace_mode = ?4,
                     started_at = COALESCE(started_at, ?5),
                     finished_at = NULL,
                     error = NULL
                 WHERE id = ?1",
                params![
                    run_id,
                    workdir,
                    lane_branch,
                    workspace_mode.to_string(),
                    now,
                ],
            )?;
            Ok(())
        })
    }

    pub fn update_run_session(&self, run_id: &str, native_session_id: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE runs SET native_session_id = ?2 WHERE id = ?1",
                params![run_id, native_session_id],
            )?;
            Ok(())
        })
    }

    pub fn update_run_status(&self, run_id: &str, status: RunStatus, error: Option<&str>) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        let finished = if status.is_active() { None } else { Some(now) };
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE runs
                 SET status = ?2,
                     error = COALESCE(?3, error),
                     finished_at = COALESCE(?4, finished_at)
                 WHERE id = ?1",
                params![run_id, status.as_str(), error, finished],
            )?;
            Ok(())
        })
    }

    pub fn finish_run(&self, run_id: &str, update: &FinishRunUpdate) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        let post_check = update.post_check_passed.map(i64::from);
        let finished = if update.status == RunStatus::WaitingForHuman {
            None
        } else {
            Some(now)
        };
        self.with_conn(|conn| {
            let sql = match update.usage_accounting {
                UsageAccounting::Delta => {
                    "UPDATE runs
                     SET status = ?2,
                         native_session_id = COALESCE(?3, native_session_id),
                         summary = COALESCE(?4, summary),
                         error = ?5,
                         exit_code = ?6,
                         input_tokens = input_tokens + ?7,
                         output_tokens = output_tokens + ?8,
                         cost_usd = CASE
                             WHEN ?9 IS NULL THEN cost_usd
                             ELSE COALESCE(cost_usd, 0.0) + ?9
                         END,
                         turns = turns + ?10,
                         duration_ms = COALESCE(duration_ms, 0) + ?11,
                         post_check_passed = COALESCE(?12, post_check_passed),
                         pr_url = COALESCE(?13, pr_url),
                         finished_at = ?14
                     WHERE id = ?1"
                }
                UsageAccounting::Cumulative => {
                    "UPDATE runs
                     SET status = ?2,
                         native_session_id = COALESCE(?3, native_session_id),
                         summary = COALESCE(?4, summary),
                         error = ?5,
                         exit_code = ?6,
                         input_tokens = MAX(input_tokens, ?7),
                         output_tokens = MAX(output_tokens, ?8),
                         cost_usd = COALESCE(?9, cost_usd),
                         turns = MAX(turns, ?10),
                         duration_ms = COALESCE(duration_ms, 0) + ?11,
                         post_check_passed = COALESCE(?12, post_check_passed),
                         pr_url = COALESCE(?13, pr_url),
                         finished_at = ?14
                     WHERE id = ?1"
                }
            };
            conn.execute(
                sql,
                params![
                    run_id,
                    update.status.as_str(),
                    update.native_session_id,
                    update.summary,
                    update.error,
                    update.exit_code,
                    update.input_tokens,
                    update.output_tokens,
                    update.cost_usd,
                    update.turns,
                    update.duration_ms,
                    post_check,
                    update.pr_url,
                    finished,
                ],
            )?;
            Ok(())
        })
    }

    pub fn set_run_pr_url(&self, run_id: &str, pr_url: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE runs SET pr_url = ?2 WHERE id = ?1",
                params![run_id, pr_url],
            )?;
            Ok(())
        })
    }

    pub fn rate_run(&self, run_id: &str, rating: Option<i32>, note: Option<&str>) -> Result<()> {
        self.with_conn(|conn| {
            let changed = conn.execute(
                "UPDATE runs SET rating = COALESCE(?2, rating), feedback_note = COALESCE(?3, feedback_note) WHERE id = ?1",
                params![run_id, rating, note],
            )?;
            if changed == 0 {
                anyhow::bail!("run '{run_id}' not found");
            }
            Ok(())
        })
    }

    pub fn get_run(&self, run_id: &str) -> Result<Option<RunRecord>> {
        self.with_conn(|conn| fetch_run(conn, run_id))
    }

    /// Resolve a full run ID or a unique prefix (like git short hashes).
    pub fn resolve_run(&self, id_or_prefix: &str) -> Result<RunRecord> {
        self.with_conn(|conn| {
            if let Some(exact) = fetch_run(conn, id_or_prefix)? {
                return Ok(exact);
            }
            let pattern = format!("{id_or_prefix}%");
            let mut stmt = conn.prepare(
                "SELECT id FROM runs WHERE id LIKE ?1 ORDER BY created_at DESC LIMIT 5",
            )?;
            let ids: Vec<String> = stmt
                .query_map(params![pattern], |r| r.get(0))?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            match ids.as_slice() {
                [] => anyhow::bail!("run '{id_or_prefix}' not found"),
                [only] => fetch_run(conn, only)?
                    .ok_or_else(|| anyhow!("run '{only}' disappeared")),
                many => anyhow::bail!(
                    "ambiguous run prefix '{id_or_prefix}' matches: {}",
                    many.join(", ")
                ),
            }
        })
    }

    pub fn list_runs(&self, job_name: Option<&str>, limit: usize) -> Result<Vec<RunRecord>> {
        let limit_i64 = i64::try_from(limit).unwrap_or(100);
        self.with_conn(|conn| {
            let mut out = Vec::new();
            if let Some(job) = job_name {
                let mut stmt = conn.prepare(
                    "SELECT id, job_name, trigger_kind, status, harness, model, native_session_id,
                            workdir, lane_branch, workspace_mode, prompt, summary, error, exit_code,
                            input_tokens, output_tokens, cost_usd, turns, duration_ms,
                            post_check_passed, pr_url, rating, feedback_note, log_path,
                            created_at, started_at, finished_at
                     FROM runs
                     WHERE job_name = ?1
                     ORDER BY created_at DESC
                     LIMIT ?2",
                )?;
                let rows = stmt.query_map(params![job, limit_i64], row_to_run)?;
                for r in rows {
                    out.push(r?);
                }
            } else {
                let mut stmt = conn.prepare(
                    "SELECT id, job_name, trigger_kind, status, harness, model, native_session_id,
                            workdir, lane_branch, workspace_mode, prompt, summary, error, exit_code,
                            input_tokens, output_tokens, cost_usd, turns, duration_ms,
                            post_check_passed, pr_url, rating, feedback_note, log_path,
                            created_at, started_at, finished_at
                     FROM runs
                     ORDER BY created_at DESC
                     LIMIT ?1",
                )?;
                let rows = stmt.query_map(params![limit_i64], row_to_run)?;
                for r in rows {
                    out.push(r?);
                }
            }
            Ok(out)
        })
    }

    /// Every session belonging to one agent: runs of the job itself plus handoffs to the
    /// workspace of the same name (`handoff:<agent>:<mode>`), newest first.
    pub fn list_runs_for_agent(&self, agent: &str, limit: usize) -> Result<Vec<RunRecord>> {
        let limit_i64 = i64::try_from(limit).unwrap_or(100);
        let lo = format!("handoff:{agent}:");
        let hi = format!("handoff:{agent};");
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, job_name, trigger_kind, status, harness, model, native_session_id,
                        workdir, lane_branch, workspace_mode, prompt, summary, error, exit_code,
                        input_tokens, output_tokens, cost_usd, turns, duration_ms,
                        post_check_passed, pr_url, rating, feedback_note, log_path,
                        created_at, started_at, finished_at
                 FROM runs
                 WHERE job_name = ?1 OR (job_name >= ?2 AND job_name < ?3)
                 ORDER BY created_at DESC
                 LIMIT ?4",
            )?;
            let rows = stmt.query_map(params![agent, lo, hi, limit_i64], row_to_run)?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn list_active_runs_for_job(&self, job_name: &str) -> Result<Vec<RunRecord>> {
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, job_name, trigger_kind, status, harness, model, native_session_id,
                        workdir, lane_branch, workspace_mode, prompt, summary, error, exit_code,
                        input_tokens, output_tokens, cost_usd, turns, duration_ms,
                        post_check_passed, pr_url, rating, feedback_note, log_path,
                        created_at, started_at, finished_at
                 FROM runs
                 WHERE job_name = ?1 AND status IN ('queued', 'running', 'waiting_for_human')
                 ORDER BY created_at DESC",
            )?;
            let rows = stmt.query_map(params![job_name], row_to_run)?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn append_event(
        &self,
        run_id: &str,
        kind: &str,
        text: Option<&str>,
        payload_json: Option<&str>,
    ) -> Result<RunEvent> {
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        self.with_conn(|conn| {
            let next_seq: i64 = conn.query_row(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM run_events WHERE run_id = ?1",
                params![run_id],
                |r| r.get(0),
            )?;
            conn.execute(
                "INSERT INTO run_events (run_id, seq, kind, text, payload_json, created_at)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6)",
                params![run_id, next_seq, kind, text, payload_json, now_str],
            )?;
            let id = conn.last_insert_rowid();
            Ok(RunEvent {
                id,
                run_id: run_id.to_owned(),
                seq: next_seq,
                kind: kind.to_owned(),
                text: text.map(str::to_owned),
                payload_json: payload_json.map(str::to_owned),
                created_at: now,
            })
        })
    }

    pub fn list_events(&self, run_id: &str, limit: usize) -> Result<Vec<RunEvent>> {
        let limit_i64 = i64::try_from(limit).unwrap_or(500);
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, run_id, seq, kind, text, payload_json, created_at
                 FROM run_events
                 WHERE run_id = ?1
                 ORDER BY seq ASC
                 LIMIT ?2",
            )?;
            let rows = stmt.query_map(params![run_id, limit_i64], |r| {
                let ts: String = r.get(6)?;
                Ok(RunEvent {
                    id: r.get(0)?,
                    run_id: r.get(1)?,
                    seq: r.get(2)?,
                    kind: r.get(3)?,
                    text: r.get(4)?,
                    payload_json: r.get(5)?,
                    created_at: parse_dt(&ts)?,
                })
            })?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn record_metric(
        &self,
        job_name: &str,
        run_id: Option<&str>,
        name: &str,
        value: f64,
        unit: Option<&str>,
        tags_json: Option<&str>,
    ) -> Result<MetricPoint> {
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO metrics (job_name, run_id, name, value, unit, tags_json, recorded_at)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                params![job_name, run_id, name, value, unit, tags_json, now_str],
            )?;
            let id = conn.last_insert_rowid();
            Ok(MetricPoint {
                id,
                job_name: job_name.to_owned(),
                run_id: run_id.map(str::to_owned),
                name: name.to_owned(),
                value,
                unit: unit.map(str::to_owned),
                tags_json: tags_json.map(str::to_owned),
                recorded_at: now,
            })
        })
    }

    pub fn list_metrics(
        &self,
        job_name: Option<&str>,
        metric_name: Option<&str>,
        limit: usize,
    ) -> Result<Vec<MetricPoint>> {
        let limit_i64 = i64::try_from(limit).unwrap_or(200);
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, job_name, run_id, name, value, unit, tags_json, recorded_at
                 FROM metrics
                 WHERE (?1 IS NULL OR job_name = ?1)
                   AND (?2 IS NULL OR name = ?2)
                 ORDER BY recorded_at DESC
                 LIMIT ?3",
            )?;
            let rows = stmt.query_map(params![job_name, metric_name, limit_i64], |r| {
                let ts: String = r.get(7)?;
                Ok(MetricPoint {
                    id: r.get(0)?,
                    job_name: r.get(1)?,
                    run_id: r.get(2)?,
                    name: r.get(3)?,
                    value: r.get(4)?,
                    unit: r.get(5)?,
                    tags_json: r.get(6)?,
                    recorded_at: parse_dt(&ts)?,
                })
            })?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    /// Drain any legacy SQLite `job_state` rows so they can be migrated once into `memory/jobs/*.md`.
    pub fn drain_legacy_job_state(&self) -> Result<Vec<(String, String, String)>> {
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT job_name, state_key, state_value
                 FROM job_state
                 ORDER BY job_name ASC, state_key ASC",
            )?;
            let rows = stmt
                .query_map([], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            if !rows.is_empty() {
                conn.execute("DELETE FROM job_state", [])?;
            }
            Ok(rows)
        })
    }

    pub fn add_artifact(
        &self,
        run_id: &str,
        job_name: &str,
        kind: &str,
        label: &str,
        location: &str,
    ) -> Result<ArtifactRecord> {
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO artifacts (run_id, job_name, kind, label, location, created_at)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6)",
                params![run_id, job_name, kind, label, location, now_str],
            )?;
            let id = conn.last_insert_rowid();
            if kind == "pr" || location.contains("/pull/") {
                let _ = conn.execute(
                    "UPDATE runs SET pr_url = ?2 WHERE id = ?1",
                    params![run_id, location],
                );
            }
            Ok(ArtifactRecord {
                id,
                run_id: run_id.to_owned(),
                job_name: job_name.to_owned(),
                kind: kind.to_owned(),
                label: label.to_owned(),
                location: location.to_owned(),
                created_at: now,
            })
        })
    }

    pub fn list_artifacts(&self, run_id: &str) -> Result<Vec<ArtifactRecord>> {
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, run_id, job_name, kind, label, location, created_at
                 FROM artifacts
                 WHERE run_id = ?1
                 ORDER BY id ASC",
            )?;
            let rows = stmt.query_map(params![run_id], |r| {
                let ts: String = r.get(6)?;
                Ok(ArtifactRecord {
                    id: r.get(0)?,
                    run_id: r.get(1)?,
                    job_name: r.get(2)?,
                    kind: r.get(3)?,
                    label: r.get(4)?,
                    location: r.get(5)?,
                    created_at: parse_dt(&ts)?,
                })
            })?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn create_message(&self, msg: &NewMessage<'_>) -> Result<MessageRecord> {
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        let options_json = serde_json::to_string(msg.options)?;
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO messages (
                    id, run_id, job_name, kind, status, body, options_json, created_at
                ) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)",
                params![
                    msg.id,
                    msg.run_id,
                    msg.job_name,
                    msg.kind.as_str(),
                    msg.status.as_str(),
                    msg.body,
                    options_json,
                    now_str,
                ],
            )?;
            Ok(MessageRecord {
                id: msg.id.to_owned(),
                run_id: msg.run_id.map(str::to_owned),
                job_name: msg.job_name.map(str::to_owned),
                kind: msg.kind,
                status: msg.status,
                body: msg.body.to_owned(),
                options: msg.options.to_vec(),
                answer: None,
                external_id: None,
                created_at: now,
                answered_at: None,
            })
        })
    }

    pub fn set_message_external_id(&self, message_id: &str, external_id: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE messages SET external_id = ?2 WHERE id = ?1",
                params![message_id, external_id],
            )?;
            Ok(())
        })
    }

    pub fn answer_message(&self, message_id: &str, answer: &str) -> Result<MessageRecord> {
        let now = Utc::now().to_rfc3339();
        self.with_conn(|conn| {
            let changed = conn.execute(
                "UPDATE messages
                 SET status = 'answered', answer = ?2, answered_at = ?3
                 WHERE id = ?1",
                params![message_id, answer, now],
            )?;
            if changed == 0 {
                anyhow::bail!("message '{message_id}' not found");
            }
            fetch_message(conn, message_id)?
                .ok_or_else(|| anyhow!("message '{message_id}' disappeared"))
        })
    }

    pub fn get_message(&self, message_id: &str) -> Result<Option<MessageRecord>> {
        self.with_conn(|conn| fetch_message(conn, message_id))
    }

    pub fn find_message_by_external_id(&self, external_id: &str) -> Result<Option<MessageRecord>> {
        self.with_conn(|conn| {
            let id: Option<String> = conn
                .query_row(
                    "SELECT id FROM messages WHERE external_id = ?1 ORDER BY created_at DESC LIMIT 1",
                    params![external_id],
                    |r| r.get(0),
                )
                .optional()?;
            match id {
                Some(id) => fetch_message(conn, &id),
                None => Ok(None),
            }
        })
    }

    pub fn list_messages(
        &self,
        status: Option<MessageStatus>,
        limit: usize,
    ) -> Result<Vec<MessageRecord>> {
        let limit_i64 = i64::try_from(limit).unwrap_or(100);
        let status_str = status.map(MessageStatus::as_str);
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, run_id, job_name, kind, status, body, options_json, answer,
                        external_id, created_at, answered_at
                 FROM messages
                 WHERE (?1 IS NULL OR status = ?1)
                 ORDER BY created_at DESC
                 LIMIT ?2",
            )?;
            let rows = stmt.query_map(params![status_str, limit_i64], row_to_message)?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn add_one_shot(
        &self,
        id: &str,
        job_name: &str,
        prompt_override: Option<&str>,
        run_at: DateTime<Utc>,
    ) -> Result<OneShotSchedule> {
        let now = Utc::now();
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO one_shots (id, job_name, prompt_override, run_at, status, created_at)
                 VALUES (?1, ?2, ?3, ?4, 'pending', ?5)",
                params![
                    id,
                    job_name,
                    prompt_override,
                    run_at.to_rfc3339(),
                    now.to_rfc3339(),
                ],
            )?;
            Ok(OneShotSchedule {
                id: id.to_owned(),
                job_name: job_name.to_owned(),
                prompt_override: prompt_override.map(str::to_owned),
                run_at,
                status: OneShotStatus::Pending,
                run_id: None,
                created_at: now,
            })
        })
    }

    pub fn list_one_shots(&self, only_pending: Option<OneShotStatus>) -> Result<Vec<OneShotSchedule>> {
        let status_str = only_pending.map(OneShotStatus::as_str);
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, job_name, prompt_override, run_at, status, run_id, created_at
                 FROM one_shots
                 WHERE (?1 IS NULL OR status = ?1)
                 ORDER BY run_at ASC",
            )?;
            let rows = stmt.query_map(params![status_str], row_to_one_shot)?;
            let mut out = Vec::new();
            for r in rows {
                out.push(r?);
            }
            Ok(out)
        })
    }

    pub fn take_due_one_shots(&self, now: DateTime<Utc>) -> Result<Vec<OneShotSchedule>> {
        let now_str = now.to_rfc3339();
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT id, job_name, prompt_override, run_at, status, run_id, created_at
                 FROM one_shots
                 WHERE status = 'pending' AND run_at <= ?1
                 ORDER BY run_at ASC",
            )?;
            let rows = stmt.query_map(params![now_str], row_to_one_shot)?;
            let mut due = Vec::new();
            for r in rows {
                due.push(r?);
            }
            for item in &due {
                conn.execute(
                    "UPDATE one_shots SET status = 'triggered' WHERE id = ?1",
                    params![item.id],
                )?;
            }
            Ok(due)
        })
    }

    pub fn set_one_shot_run_id(&self, one_shot_id: &str, run_id: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute(
                "UPDATE one_shots SET run_id = ?2 WHERE id = ?1",
                params![one_shot_id, run_id],
            )?;
            Ok(())
        })
    }

    pub fn cancel_one_shot(&self, one_shot_id: &str) -> Result<bool> {
        self.with_conn(|conn| {
            let changed = conn.execute(
                "UPDATE one_shots SET status = 'cancelled' WHERE id = ?1 AND status = 'pending'",
                params![one_shot_id],
            )?;
            Ok(changed > 0)
        })
    }

    pub fn get_job_runtime(&self, job_name: &str) -> Result<JobRuntimeState> {
        self.with_conn(|conn| {
            let found = conn
                .query_row(
                    "SELECT job_name, last_scheduled_at, consecutive_failures,
                            circuit_tripped, paused, updated_at
                     FROM job_runtime
                     WHERE job_name = ?1",
                    params![job_name],
                    |r| {
                        let last: Option<String> = r.get(1)?;
                        let updated: String = r.get(5)?;
                        let fails: i64 = r.get(2)?;
                        let tripped: i64 = r.get(3)?;
                        let paused: i64 = r.get(4)?;
                        Ok(JobRuntimeState {
                            job_name: r.get(0)?,
                            last_scheduled_at: last.as_deref().map(parse_dt).transpose()?,
                            consecutive_failures: u32::try_from(fails.max(0)).unwrap_or(u32::MAX),
                            circuit_tripped: tripped != 0,
                            paused: paused != 0,
                            updated_at: parse_dt(&updated)?,
                        })
                    },
                )
                .optional()?;
            Ok(found.unwrap_or_else(|| JobRuntimeState {
                job_name: job_name.to_owned(),
                last_scheduled_at: None,
                consecutive_failures: 0,
                circuit_tripped: false,
                paused: false,
                updated_at: Utc::now(),
            }))
        })
    }

    pub fn upsert_job_runtime(&self, state: &JobRuntimeState) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        let last = state.last_scheduled_at.map(|d| d.to_rfc3339());
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO job_runtime (
                    job_name, last_scheduled_at, consecutive_failures,
                    circuit_tripped, paused, updated_at
                 ) VALUES (?1, ?2, ?3, ?4, ?5, ?6)
                 ON CONFLICT(job_name) DO UPDATE SET
                    last_scheduled_at = excluded.last_scheduled_at,
                    consecutive_failures = excluded.consecutive_failures,
                    circuit_tripped = excluded.circuit_tripped,
                    paused = excluded.paused,
                    updated_at = excluded.updated_at",
                params![
                    state.job_name,
                    last,
                    i64::from(state.consecutive_failures),
                    i64::from(state.circuit_tripped),
                    i64::from(state.paused),
                    now,
                ],
            )?;
            Ok(())
        })
    }

    pub fn get_meta(&self, key: &str) -> Result<Option<String>> {
        self.with_conn(|conn| {
            conn.query_row(
                "SELECT meta_value FROM kv_meta WHERE meta_key = ?1",
                params![key],
                |r| r.get(0),
            )
            .optional()
            .map_err(Into::into)
        })
    }

    pub fn set_meta(&self, key: &str, value: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute(
                "INSERT INTO kv_meta (meta_key, meta_value) VALUES (?1, ?2)
                 ON CONFLICT(meta_key) DO UPDATE SET meta_value = excluded.meta_value",
                params![key, value],
            )?;
            Ok(())
        })
    }

    /// Upsert a single Markdown memory file into the SQLite FTS5 search index.
    pub fn upsert_memory_doc(&self, path: &str, scope: &str, content: &str) -> Result<()> {
        self.with_conn(|conn| {
            conn.execute("DELETE FROM memory_fts WHERE path = ?1", params![path])?;
            if !content.trim().is_empty() {
                conn.execute(
                    "INSERT INTO memory_fts (path, scope, content) VALUES (?1, ?2, ?3)",
                    params![path, scope, content],
                )?;
            }
            Ok(())
        })
    }

    /// Rebuild the FTS5 memory index from all Markdown files currently in `memory_dir`.
    pub fn reindex_memory_dir(&self, memory_dir: &Path) -> Result<usize> {
        let files = crate::memory::list_memory_files(memory_dir)?;
        let mut docs = Vec::with_capacity(files.len());
        for f in &files {
            if let Ok(content) = crate::memory::read_memory_file(memory_dir, &f.path) {
                docs.push((f.path.clone(), f.scope.clone(), content));
            }
        }
        self.with_conn(|conn| {
            conn.execute("DELETE FROM memory_fts", [])?;
            let mut count = 0usize;
            for (path, scope, content) in &docs {
                if !content.trim().is_empty() {
                    conn.execute(
                        "INSERT INTO memory_fts (path, scope, content) VALUES (?1, ?2, ?3)",
                        params![path, scope, content],
                    )?;
                    count = count.saturating_add(1);
                }
            }
            Ok(count)
        })
    }

    /// Search indexed Markdown memory files using SQLite FTS5 BM25 ranking.
    pub fn search_memory(&self, query: &str, limit: usize) -> Result<Vec<MemorySearchHit>> {
        let fts_query = sanitize_fts_query(query);
        if fts_query.is_empty() {
            return Ok(Vec::new());
        }
        let lim = i64::try_from(limit).unwrap_or(20);
        self.with_conn(|conn| {
            let mut stmt = conn.prepare(
                "SELECT path, scope, snippet(memory_fts, 2, '[', ']', '...', 24)
                 FROM memory_fts
                 WHERE memory_fts MATCH ?1
                 ORDER BY bm25(memory_fts)
                 LIMIT ?2",
            )?;
            let rows = stmt
                .query_map(params![fts_query, lim], |r| {
                    Ok(MemorySearchHit {
                        path: r.get(0)?,
                        scope: r.get(1)?,
                        snippet: r.get(2)?,
                    })
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            Ok(rows)
        })
    }
}

fn sanitize_fts_query(raw: &str) -> String {
    raw.split_whitespace()
        .filter_map(|tok| {
            let clean: String = tok
                .chars()
                .filter(|c| c.is_alphanumeric() || *c == '_' || *c == '-')
                .collect();
            if clean.is_empty() {
                None
            } else {
                Some(format!("\"{clean}\"*"))
            }
        })
        .collect::<Vec<_>>()
        .join(" AND ")
}

const SCHEMA_V2_SQL: &str = r"
CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(
    path UNINDEXED,
    scope UNINDEXED,
    content
);
";

fn migrate(conn: &Connection) -> Result<()> {
    let version: i64 = conn
        .query_row("PRAGMA user_version", [], |r| r.get(0))
        .context("reading SQLite user_version")?;
    if version > CURRENT_SCHEMA_VERSION {
        anyhow::bail!(
            "database schema version {version} is newer than this binary supports ({CURRENT_SCHEMA_VERSION})"
        );
    }
    if version < 1 {
        conn.execute_batch(SCHEMA_SQL)
            .context("applying v1 SQLite schema")?;
    }
    if version < 2 {
        conn.execute_batch(SCHEMA_V2_SQL)
            .context("applying v2 SQLite FTS5 memory schema")?;
    }
    if version < CURRENT_SCHEMA_VERSION {
        conn.execute_batch(&format!("PRAGMA user_version = {CURRENT_SCHEMA_VERSION};"))
            .context("setting SQLite user_version")?;
    }
    Ok(())
}

fn fetch_run(conn: &Connection, run_id: &str) -> Result<Option<RunRecord>> {
    conn.query_row(
        "SELECT id, job_name, trigger_kind, status, harness, model, native_session_id,
                workdir, lane_branch, workspace_mode, prompt, summary, error, exit_code,
                input_tokens, output_tokens, cost_usd, turns, duration_ms,
                post_check_passed, pr_url, rating, feedback_note, log_path,
                created_at, started_at, finished_at
         FROM runs WHERE id = ?1",
        params![run_id],
        row_to_run,
    )
    .optional()
    .map_err(Into::into)
}

fn row_to_run(r: &rusqlite::Row<'_>) -> rusqlite::Result<RunRecord> {
    let trigger_s: String = r.get(2)?;
    let status_s: String = r.get(3)?;
    let harness_s: String = r.get(4)?;
    let ws_s: String = r.get(9)?;
    let post_check: Option<i64> = r.get(19)?;
    let created_s: String = r.get(24)?;
    let started_s: Option<String> = r.get(25)?;
    let finished_s: Option<String> = r.get(26)?;

    let workspace_mode =
        ResolvedWorkspaceMode::from_str(&ws_s).map_err(sql_parse_err)?;

    Ok(RunRecord {
        id: r.get(0)?,
        job_name: r.get(1)?,
        trigger: TriggerKind::from_str(&trigger_s).map_err(sql_parse_err)?,
        status: RunStatus::from_str(&status_s).map_err(sql_parse_err)?,
        harness: HarnessKind::from_str(&harness_s).map_err(sql_parse_err)?,
        model: r.get(5)?,
        native_session_id: r.get(6)?,
        workdir: r.get(7)?,
        lane_branch: r.get(8)?,
        workspace_mode,
        prompt: r.get(10)?,
        summary: r.get(11)?,
        error: r.get(12)?,
        exit_code: r.get(13)?,
        input_tokens: r.get(14)?,
        output_tokens: r.get(15)?,
        cost_usd: r.get(16)?,
        turns: r.get(17)?,
        duration_ms: r.get(18)?,
        post_check_passed: post_check.map(|v| v != 0),
        pr_url: r.get(20)?,
        rating: r.get(21)?,
        feedback_note: r.get(22)?,
        log_path: r.get(23)?,
        created_at: parse_dt(&created_s)?,
        started_at: started_s.as_deref().map(parse_dt).transpose()?,
        finished_at: finished_s.as_deref().map(parse_dt).transpose()?,
    })
}

fn fetch_message(conn: &Connection, id: &str) -> Result<Option<MessageRecord>> {
    conn.query_row(
        "SELECT id, run_id, job_name, kind, status, body, options_json, answer,
                external_id, created_at, answered_at
         FROM messages WHERE id = ?1",
        params![id],
        row_to_message,
    )
    .optional()
    .map_err(Into::into)
}

fn row_to_message(r: &rusqlite::Row<'_>) -> rusqlite::Result<MessageRecord> {
    let kind_s: String = r.get(3)?;
    let status_s: String = r.get(4)?;
    let opts_json: String = r.get(6)?;
    let created_s: String = r.get(9)?;
    let answered_s: Option<String> = r.get(10)?;
    let options: Vec<String> = serde_json::from_str(&opts_json).unwrap_or_default();

    Ok(MessageRecord {
        id: r.get(0)?,
        run_id: r.get(1)?,
        job_name: r.get(2)?,
        kind: MessageKind::from_str(&kind_s).map_err(sql_parse_err)?,
        status: MessageStatus::from_str(&status_s).map_err(sql_parse_err)?,
        body: r.get(5)?,
        options,
        answer: r.get(7)?,
        external_id: r.get(8)?,
        created_at: parse_dt(&created_s)?,
        answered_at: answered_s.as_deref().map(parse_dt).transpose()?,
    })
}

fn row_to_one_shot(r: &rusqlite::Row<'_>) -> rusqlite::Result<OneShotSchedule> {
    let run_at_s: String = r.get(3)?;
    let status_s: String = r.get(4)?;
    let created_s: String = r.get(6)?;
    Ok(OneShotSchedule {
        id: r.get(0)?,
        job_name: r.get(1)?,
        prompt_override: r.get(2)?,
        run_at: parse_dt(&run_at_s)?,
        status: OneShotStatus::from_str(&status_s).map_err(sql_parse_err)?,
        run_id: r.get(5)?,
        created_at: parse_dt(&created_s)?,
    })
}

fn parse_dt(raw: &str) -> rusqlite::Result<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(raw)
        .map(|dt| dt.with_timezone(&Utc))
        .map_err(|e| sql_parse_err(format!("invalid rfc3339 '{raw}': {e}")))
}

fn sql_parse_err(msg: String) -> rusqlite::Error {
    rusqlite::Error::FromSqlConversionFailure(
        0,
        rusqlite::types::Type::Text,
        Box::new(std::io::Error::new(std::io::ErrorKind::InvalidData, msg)),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crud_runs_metrics_state_messages_and_one_shots() {
        let db = Database::open_in_memory().unwrap();
        let run = db
            .insert_run(&NewRun {
                id: "run-123456".to_owned(),
                job_name: "perf".to_owned(),
                trigger: TriggerKind::Manual,
                status: RunStatus::Queued,
                harness: HarnessKind::Claude,
                model: Some("sonnet".to_owned()),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "check perf".to_owned(),
                log_path: "/tmp/run.log".to_owned(),
            })
            .unwrap();
        assert_eq!(run.id, "run-123456");

        let resolved = db.resolve_run("run-123").unwrap();
        assert_eq!(resolved.id, "run-123456");

        db.mark_run_started("run-123456", "/tmp", None, ResolvedWorkspaceMode::Readonly)
            .unwrap();
        let recovered = db.recover_interrupted_runs().unwrap();
        assert_eq!(recovered, 1);
        assert_eq!(
            db.get_run("run-123456").unwrap().unwrap().status,
            RunStatus::Interrupted
        );

        db.upsert_memory_doc("jobs/perf.md", "job:perf", "# perf\n- baseline_p95: 120.5ms\n")
            .unwrap();
        let hits = db.search_memory("baseline_p95", 5).unwrap();
        assert_eq!(hits.len(), 1);
        assert_eq!(hits[0].path, "jobs/perf.md");

        db.record_metric("perf", Some("run-123456"), "p95_ms", 122.4, Some("ms"), None)
            .unwrap();
        assert_eq!(db.list_metrics(Some("perf"), None, 10).unwrap().len(), 1);

        let msg = db
            .create_message(&NewMessage {
                id: "msg-1",
                run_id: Some("run-123456"),
                job_name: Some("perf"),
                kind: MessageKind::Question,
                status: MessageStatus::Pending,
                body: "Open PR?",
                options: &["yes".to_owned(), "no".to_owned()],
            })
            .unwrap();
        assert_eq!(msg.status, MessageStatus::Pending);
        let answered = db.answer_message("msg-1", "yes").unwrap();
        assert_eq!(answered.status, MessageStatus::Answered);
        assert_eq!(answered.answer.as_deref(), Some("yes"));

        let past = Utc::now() - chrono::Duration::seconds(5);
        db.add_one_shot("os-1", "perf", None, past).unwrap();
        let due = db.take_due_one_shots(Utc::now()).unwrap();
        assert_eq!(due.len(), 1);
        assert_eq!(due[0].id, "os-1");
        assert!(db.take_due_one_shots(Utc::now()).unwrap().is_empty());
    }
}
