mod ops;
mod schema;

use std::collections::HashMap;
use std::path::Path;

use chrono::{DateTime, Utc};
use fleet_core::agent::{HandoffMode, PauseAction, ResolvedWorkspaceMode, RuntimeState};
use fleet_core::error::{FleetError, Result};
use fleet_core::health::OpsWatchdogState;
use fleet_core::ids::{
    AgentId, NotificationId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId,
};
use fleet_core::message::{
    ArtifactRecord, DeliveryStatus, MemorySearchHit, MetricPoint, NotificationRecord,
    NotificationSource, OneShotSchedule, OneShotStatus, QuestionRecord, QuestionStatus,
};
use fleet_core::session::{
    ExecutionSnapshot, SessionEvent, SessionEventKind, SessionRecord, SessionStatus, TriggerKind,
    UsageDelta,
};
use rusqlite::Connection;
use tokio::sync::{mpsc, oneshot};

const COMMAND_QUEUE_CAP: usize = 512;

/// Input to create a new session row.
#[derive(Debug, Clone)]
pub struct NewSession {
    pub id: SessionId,
    pub agent_id: AgentId,
    pub trigger: TriggerKind,
    pub handoff_mode: Option<HandoffMode>,
    pub snapshot: ExecutionSnapshot,
    pub workdir: String,
    pub lane_branch: Option<String>,
    pub workspace_mode: ResolvedWorkspaceMode,
    pub prompt: String,
    pub log_path: String,
    pub one_shot_id: Option<OneShotId>,
}

/// Update applied when finalizing (or parking) a session execution.
#[derive(Debug, Clone)]
pub struct FinishSessionUpdate {
    pub status: SessionStatus,
    pub native_session_id: Option<String>,
    pub summary: Option<String>,
    pub error: Option<String>,
    pub exit_code: Option<i32>,
    pub usage_delta: UsageDelta,
    pub duration_ms: i64,
    pub post_check_passed: Option<bool>,
    pub pr_url: Option<String>,
}

/// Input to create a pending human question.
#[derive(Debug, Clone)]
pub struct NewQuestion {
    pub id: QuestionId,
    pub session_id: Option<SessionId>,
    pub agent_id: Option<AgentId>,
    pub body: String,
    pub options: Vec<String>,
}

/// Input to record an immutable notification.
#[derive(Debug, Clone)]
pub struct NewNotification {
    pub id: NotificationId,
    pub session_id: Option<SessionId>,
    pub agent_id: Option<AgentId>,
    pub source: NotificationSource,
    pub delivery_status: DeliveryStatus,
    pub delivery_error: Option<String>,
    pub body: String,
    pub external_id: Option<String>,
}

/// Lightweight health counters fetched in one SQLite actor round-trip.
#[derive(Debug, Clone)]
pub struct HealthDbCounts {
    pub running_sessions: usize,
    pub parked_sessions: usize,
    pub pending_questions: usize,
    pub tripped_circuits: usize,
    pub failed_notifications: usize,
    pub last_ops_completed_at: Option<DateTime<Utc>>,
    pub watchdog_state: Option<OpsWatchdogState>,
}

/// Interrupted session returned during boot-time crash recovery.
#[derive(Debug, Clone)]
pub struct InterruptedSession {
    pub session_id: SessionId,
    pub pgid: Option<i32>,
    pub pgid_started_at: Option<i64>,
}

/// Result of recording a session outcome against the circuit breaker.
#[derive(Debug, Clone)]
pub struct OutcomeCircuitResult {
    pub runtime: RuntimeState,
    pub newly_tripped: bool,
}

/// Aggregated per-agent roster snapshot fetched in a single SQLite actor round-trip.
#[derive(Debug, Clone)]
pub struct AgentRosterStats {
    pub runtime: RuntimeState,
    pub routine_runtimes: HashMap<RoutineId, RuntimeState>,
    pub running: usize,
    pub waiting: usize,
    pub latest_session: Option<SessionRecord>,
    pub latest_events: Vec<SessionEvent>,
}

type BoxedOp = Box<dyn FnOnce(&mut Connection) + Send + 'static>;

/// Async handle to the dedicated single-writer WAL SQLite actor thread.
/// Never blocks Tokio worker threads and never holds a `std::sync::Mutex` across `.await`.
#[derive(Clone)]
pub struct Database {
    tx: mpsc::Sender<BoxedOp>,
}

impl std::fmt::Debug for Database {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Database").finish_non_exhaustive()
    }
}

impl Database {
    pub fn open(path: &Path) -> Result<Self> {
        if let Some(parent) = path.parent() {
            crate::atomic_fs::ensure_owner_dir(parent)?;
        }
        if let Ok(meta) = std::fs::symlink_metadata(path)
            && meta.file_type().is_symlink()
        {
            return Err(FleetError::Forbidden(format!(
                "refusing to open symlinked database {}",
                path.display()
            )));
        }
        let conn = Connection::open(path).map_err(schema::sql_err)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600));
        }
        let db = Self::spawn_actor(conn)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            for suffix in ["-wal", "-shm"] {
                let mut sidecar = path.as_os_str().to_os_string();
                sidecar.push(suffix);
                let p = std::path::PathBuf::from(sidecar);
                if p.exists() {
                    let _ = std::fs::set_permissions(&p, std::fs::Permissions::from_mode(0o600));
                }
            }
        }
        Ok(db)
    }

    pub fn open_in_memory() -> Result<Self> {
        let conn = Connection::open_in_memory().map_err(schema::sql_err)?;
        Self::spawn_actor(conn)
    }

    fn spawn_actor(mut conn: Connection) -> Result<Self> {
        conn.execute_batch(
            "PRAGMA journal_mode = WAL;
             PRAGMA synchronous = NORMAL;
             PRAGMA busy_timeout = 5000;
             PRAGMA foreign_keys = ON;",
        )
        .map_err(schema::sql_err)?;
        schema::migrate(&mut conn)?;

        let (tx, mut rx) = mpsc::channel::<BoxedOp>(COMMAND_QUEUE_CAP);
        std::thread::Builder::new()
            .name("fleet-sqlite".to_owned())
            .spawn(move || {
                while let Some(op) = rx.blocking_recv() {
                    op(&mut conn);
                }
            })
            .map_err(|e| FleetError::io("spawning fleet-sqlite worker thread", e))?;

        Ok(Self { tx })
    }

    async fn exec<T: Send + 'static>(
        &self,
        f: impl FnOnce(&mut Connection) -> Result<T> + Send + 'static,
    ) -> Result<T> {
        let (reply_tx, reply_rx) = oneshot::channel();
        let job: BoxedOp = Box::new(move |conn| {
            let _ = reply_tx.send(f(conn));
        });
        self.tx
            .send(job)
            .await
            .map_err(|_| FleetError::Store("sqlite worker thread shut down".to_owned()))?;
        reply_rx
            .await
            .map_err(|_| FleetError::Store("sqlite worker dropped reply".to_owned()))?
    }

    pub async fn recover_interrupted_sessions(&self) -> Result<Vec<InterruptedSession>> {
        self.exec(ops::recover_interrupted).await
    }

    pub async fn insert_session(&self, req: NewSession) -> Result<SessionRecord> {
        self.exec(move |c| ops::insert_session(c, req, ops::InsertOverlapGuard::AllowConcurrent))
            .await
    }

    /// Atomically check that the agent has no executing sessions and insert the new session
    /// inside a single serialized SQLite transaction (eliminating `OverlapPolicy::Skip` TOCTOU).
    pub async fn insert_session_if_idle(&self, req: NewSession) -> Result<SessionRecord> {
        self.exec(move |c| ops::insert_session(c, req, ops::InsertOverlapGuard::RejectIfExecuting))
            .await
    }

    pub async fn transition_session(
        &self,
        id: SessionId,
        next: SessionStatus,
        error: Option<String>,
    ) -> Result<SessionRecord> {
        self.exec(move |c| ops::transition_session(c, &id, next, error.as_deref()))
            .await
    }

    pub async fn mark_session_running(
        &self,
        id: SessionId,
        workdir: String,
        lane_branch: Option<String>,
        workspace_mode: ResolvedWorkspaceMode,
    ) -> Result<SessionRecord> {
        self.exec(move |c| {
            ops::mark_session_running(c, &id, &workdir, lane_branch.as_deref(), workspace_mode)
        })
        .await
    }

    pub async fn finish_session(
        &self,
        id: SessionId,
        update: FinishSessionUpdate,
    ) -> Result<SessionRecord> {
        self.exec(move |c| ops::finish_session(c, &id, &update))
            .await
    }

    pub async fn update_session_native_id(&self, id: SessionId, native_id: String) -> Result<()> {
        self.exec(move |c| ops::update_session_native_id(c, &id, &native_id))
            .await
    }

    pub async fn update_session_workspace(
        &self,
        id: SessionId,
        workdir: String,
        lane_branch: Option<String>,
    ) -> Result<()> {
        self.exec(move |c| ops::update_session_workspace(c, &id, &workdir, lane_branch.as_deref()))
            .await
    }

    pub async fn update_session_pgid(
        &self,
        id: SessionId,
        pgid: Option<i32>,
        pgid_started_at: Option<i64>,
    ) -> Result<()> {
        self.exec(move |c| ops::update_session_pgid(c, &id, pgid, pgid_started_at))
            .await
    }

    pub async fn rate_session(
        &self,
        id: SessionId,
        rating: i32,
        note: Option<String>,
    ) -> Result<SessionRecord> {
        self.exec(move |c| ops::rate_session(c, &id, rating, note.as_deref()))
            .await
    }

    pub async fn get_session(&self, id: SessionId) -> Result<Option<SessionRecord>> {
        self.exec(move |c| ops::fetch_session(c, &id)).await
    }

    pub async fn resolve_session(&self, id_or_prefix: String) -> Result<SessionRecord> {
        self.exec(move |c| ops::resolve_session(c, &id_or_prefix))
            .await
    }

    pub async fn list_sessions(
        &self,
        agent_id: Option<AgentId>,
        limit: usize,
    ) -> Result<Vec<SessionRecord>> {
        self.exec(move |c| ops::list_sessions(c, agent_id.as_ref(), limit))
            .await
    }

    pub async fn list_executing_sessions(&self, agent_id: AgentId) -> Result<Vec<SessionRecord>> {
        self.exec(move |c| ops::list_executing_sessions(c, &agent_id))
            .await
    }

    pub async fn list_executing_sessions_for_routine(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
    ) -> Result<Vec<SessionRecord>> {
        self.exec(move |c| {
            ops::list_executing_sessions_for_routine(c, &agent_id, routine_id.as_ref())
        })
        .await
    }

    pub async fn count_sessions_by_status(&self) -> Result<(usize, usize)> {
        self.exec(|c| ops::count_sessions_by_status(c)).await
    }

    pub async fn append_event(
        &self,
        session_id: SessionId,
        event: SessionEventKind,
    ) -> Result<SessionEvent> {
        self.exec(move |c| ops::append_event(c, &session_id, event))
            .await
    }

    pub async fn append_events_batch(
        &self,
        session_id: SessionId,
        events: Vec<SessionEventKind>,
    ) -> Result<Vec<SessionEvent>> {
        self.exec(move |c| ops::append_events_batch(c, &session_id, events))
            .await
    }

    pub async fn list_agent_roster_stats(
        &self,
        agent_ids: Vec<AgentId>,
    ) -> Result<HashMap<AgentId, AgentRosterStats>> {
        self.exec(move |c| ops::list_agent_roster_stats(c, &agent_ids))
            .await
    }

    pub async fn list_events(
        &self,
        session_id: SessionId,
        limit: usize,
    ) -> Result<Vec<SessionEvent>> {
        self.exec(move |c| ops::list_events(c, &session_id, limit))
            .await
    }

    pub async fn list_events_batch(
        &self,
        session_ids: Vec<SessionId>,
        per_session_limit: usize,
    ) -> Result<HashMap<SessionId, Vec<SessionEvent>>> {
        self.exec(move |c| ops::list_events_batch(c, &session_ids, per_session_limit))
            .await
    }

    pub async fn create_question(&self, req: NewQuestion) -> Result<QuestionRecord> {
        self.exec(move |c| ops::create_question(c, req)).await
    }

    pub async fn set_question_external_id(
        &self,
        id: QuestionId,
        external_id: String,
    ) -> Result<()> {
        self.exec(move |c| ops::set_question_external_id(c, &id, &external_id))
            .await
    }

    pub async fn answer_question(&self, id: QuestionId, answer: String) -> Result<QuestionRecord> {
        self.exec(move |c| ops::answer_question(c, &id, &answer))
            .await
    }

    pub async fn expire_question(&self, id: QuestionId) -> Result<bool> {
        self.exec(move |c| ops::expire_question(c, &id)).await
    }

    pub async fn find_question_by_external_id(
        &self,
        external_id: String,
    ) -> Result<Option<QuestionRecord>> {
        self.exec(move |c| ops::find_question_by_external_id(c, &external_id))
            .await
    }

    pub async fn get_question(&self, id: QuestionId) -> Result<Option<QuestionRecord>> {
        self.exec(move |c| ops::get_question(c, &id)).await
    }

    pub async fn list_questions(
        &self,
        status: Option<QuestionStatus>,
        limit: usize,
    ) -> Result<Vec<QuestionRecord>> {
        self.exec(move |c| ops::list_questions(c, status, limit))
            .await
    }

    pub async fn list_questions_for_sessions(
        &self,
        session_ids: Vec<SessionId>,
    ) -> Result<HashMap<SessionId, Vec<QuestionRecord>>> {
        self.exec(move |c| ops::list_questions_for_sessions(c, &session_ids))
            .await
    }

    pub async fn create_notification(&self, req: NewNotification) -> Result<NotificationRecord> {
        self.exec(move |c| ops::create_notification(c, req)).await
    }

    pub async fn list_notifications_for_agent(
        &self,
        agent_id: AgentId,
        limit: usize,
    ) -> Result<Vec<NotificationRecord>> {
        self.exec(move |c| ops::list_notifications_for_agent(c, &agent_id, limit))
            .await
    }

    pub async fn list_notifications(
        &self,
        agent_id: Option<AgentId>,
        since: Option<DateTime<Utc>>,
        limit: usize,
    ) -> Result<Vec<NotificationRecord>> {
        self.exec(move |c| ops::list_notifications(c, agent_id.as_ref(), since, limit))
            .await
    }

    pub async fn get_ops_watchdog_state(&self) -> Result<Option<OpsWatchdogState>> {
        self.exec(|c| ops::get_ops_watchdog_state(c)).await
    }

    pub async fn save_ops_watchdog_state(&self, state: OpsWatchdogState) -> Result<()> {
        self.exec(move |c| ops::save_ops_watchdog_state(c, &state))
            .await
    }

    pub async fn collect_health_counts(
        &self,
        ops_agent_id: Option<AgentId>,
    ) -> Result<HealthDbCounts> {
        self.exec(move |c| ops::collect_health_counts(c, ops_agent_id.as_ref()))
            .await
    }

    pub async fn record_metric(
        &self,
        agent_id: AgentId,
        session_id: Option<SessionId>,
        name: String,
        value: f64,
        unit: Option<String>,
        tags: Option<serde_json::Value>,
    ) -> Result<MetricPoint> {
        self.exec(move |c| {
            ops::record_metric(
                c,
                &agent_id,
                session_id.as_ref(),
                &name,
                value,
                unit.as_deref(),
                tags.as_ref(),
            )
        })
        .await
    }

    pub async fn list_metrics(
        &self,
        agent_id: Option<AgentId>,
        metric_name: Option<String>,
        limit: usize,
    ) -> Result<Vec<MetricPoint>> {
        self.exec(move |c| ops::list_metrics(c, agent_id.as_ref(), metric_name.as_deref(), limit))
            .await
    }

    pub async fn add_artifact(
        &self,
        session_id: SessionId,
        agent_id: AgentId,
        kind: String,
        label: String,
        location: String,
    ) -> Result<ArtifactRecord> {
        self.exec(move |c| ops::add_artifact(c, &session_id, &agent_id, &kind, &label, &location))
            .await
    }

    pub async fn list_artifacts(&self, session_id: SessionId) -> Result<Vec<ArtifactRecord>> {
        self.exec(move |c| ops::list_artifacts(c, &session_id))
            .await
    }

    pub async fn add_one_shot(
        &self,
        id: OneShotId,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
        prompt_override: Option<String>,
        run_at: DateTime<Utc>,
    ) -> Result<OneShotSchedule> {
        self.exec(move |c| ops::add_one_shot(c, id, agent_id, routine_id, prompt_override, run_at))
            .await
    }

    pub async fn list_one_shots(
        &self,
        status: Option<OneShotStatus>,
    ) -> Result<Vec<OneShotSchedule>> {
        self.exec(move |c| ops::list_one_shots(c, status)).await
    }

    pub async fn list_due_one_shots(&self, now: DateTime<Utc>) -> Result<Vec<OneShotSchedule>> {
        self.exec(move |c| ops::list_due_one_shots(c, now)).await
    }

    pub async fn cancel_one_shot(&self, id: OneShotId) -> Result<bool> {
        self.exec(move |c| ops::cancel_one_shot(c, &id)).await
    }

    pub async fn get_runtime(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
    ) -> Result<RuntimeState> {
        self.exec(move |c| ops::get_runtime(c, &agent_id, routine_id.as_ref()))
            .await
    }

    pub async fn list_routine_runtimes_for_agent(
        &self,
        agent_id: AgentId,
    ) -> Result<HashMap<RoutineId, RuntimeState>> {
        self.exec(move |c| ops::list_routine_runtimes_for_agent(c, &agent_id))
            .await
    }

    pub async fn set_paused(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
        action: PauseAction,
    ) -> Result<RuntimeState> {
        self.exec(move |c| ops::set_paused(c, &agent_id, routine_id.as_ref(), action))
            .await
    }

    pub async fn set_last_scheduled_at(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
        at: DateTime<Utc>,
    ) -> Result<()> {
        self.exec(move |c| ops::set_last_scheduled_at(c, &agent_id, routine_id.as_ref(), at))
            .await
    }

    pub async fn record_circuit_outcome(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
        status: SessionStatus,
        max_consecutive_failures: u32,
        error: Option<String>,
    ) -> Result<OutcomeCircuitResult> {
        self.exec(move |c| {
            ops::record_circuit_outcome(
                c,
                &agent_id,
                routine_id.as_ref(),
                status,
                max_consecutive_failures,
                error.as_deref(),
            )
        })
        .await
    }

    pub async fn delete_runtime(
        &self,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
    ) -> Result<()> {
        self.exec(move |c| ops::delete_runtime(c, &agent_id, routine_id.as_ref()))
            .await
    }

    pub async fn get_telegram_offset(&self) -> Result<i64> {
        self.exec(|c| ops::get_telegram_offset(c)).await
    }

    pub async fn set_telegram_offset(&self, offset: i64) -> Result<()> {
        self.exec(move |c| ops::set_telegram_offset(c, offset))
            .await
    }

    pub async fn upsert_memory_doc(
        &self,
        path: RelMemoryPath,
        scope: String,
        content: String,
    ) -> Result<()> {
        self.exec(move |c| ops::upsert_memory_doc(c, &path, &scope, &content))
            .await
    }

    pub async fn apply_memory_fts_delta(
        &self,
        upserts: Vec<(RelMemoryPath, String, String)>,
        removals: Vec<RelMemoryPath>,
    ) -> Result<()> {
        self.exec(move |c| ops::apply_memory_fts_delta(c, &upserts, &removals))
            .await
    }

    pub async fn list_indexed_memory_paths(&self) -> Result<Vec<RelMemoryPath>> {
        self.exec(|c| ops::list_indexed_memory_paths(c)).await
    }

    pub async fn search_memory(&self, query: String, limit: usize) -> Result<Vec<MemorySearchHit>> {
        self.exec(move |c| ops::search_memory(c, &query, limit))
            .await
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use fleet_core::agent::{AgentTemplate, HarnessKind, build_template_agent};

    #[tokio::test]
    async fn cas_session_transitions_prevent_completed_overwrite() {
        let db = Database::open_in_memory().unwrap();
        let agent = AgentId::new("perf").unwrap();
        let def = build_template_agent(
            agent.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        let sid = SessionId::parse("sess-001").unwrap();
        db.insert_session(NewSession {
            id: sid.clone(),
            agent_id: agent,
            trigger: TriggerKind::Manual,
            handoff_mode: None,
            snapshot: ExecutionSnapshot::from_agent(&def, None),
            workdir: "/tmp".to_owned(),
            lane_branch: None,
            workspace_mode: ResolvedWorkspaceMode::Readonly,
            prompt: "hi".to_owned(),
            log_path: "/tmp/raw.log".to_owned(),
            one_shot_id: None,
        })
        .await
        .unwrap();

        db.transition_session(sid.clone(), SessionStatus::Preparing, None)
            .await
            .unwrap();
        db.mark_session_running(
            sid.clone(),
            "/tmp".to_owned(),
            None,
            ResolvedWorkspaceMode::Readonly,
        )
        .await
        .unwrap();
        db.finish_session(
            sid.clone(),
            FinishSessionUpdate {
                status: SessionStatus::Completed,
                native_session_id: Some("native-1".to_owned()),
                summary: Some("ok".to_owned()),
                error: None,
                exit_code: Some(0),
                usage_delta: UsageDelta {
                    input_tokens: 100,
                    output_tokens: 20,
                    cost_usd: Some(0.01),
                    turns: 1,
                },
                duration_ms: 42,
                post_check_passed: None,
                pr_url: None,
            },
        )
        .await
        .unwrap();

        let err = db
            .transition_session(
                sid.clone(),
                SessionStatus::Cancelled,
                Some("late cancel".to_owned()),
            )
            .await
            .unwrap_err();
        assert!(matches!(err, FleetError::InvalidTransition { .. }));
    }

    #[tokio::test]
    async fn question_answer_rejects_replay_and_one_shot_returns_triggered() {
        let db = Database::open_in_memory().unwrap();
        let qid = QuestionId::parse("q-1").unwrap();
        db.create_question(NewQuestion {
            id: qid.clone(),
            session_id: None,
            agent_id: Some(AgentId::new("triage").unwrap()),
            body: "proceed?".to_owned(),
            options: vec!["yes".to_owned(), "no".to_owned()],
        })
        .await
        .unwrap();

        let answered = db
            .answer_question(qid.clone(), "yes".to_owned())
            .await
            .unwrap();
        assert_eq!(answered.status, QuestionStatus::Answered);
        let replay = db.answer_question(qid, "no".to_owned()).await.unwrap_err();
        assert!(matches!(replay, FleetError::InvalidTransition { .. }));

        let due_at = Utc::now() - chrono::Duration::seconds(5);
        let os_id = OneShotId::parse("os-1").unwrap();
        let agent = AgentId::new("triage").unwrap();
        db.add_one_shot(os_id.clone(), agent.clone(), None, None, due_at)
            .await
            .unwrap();
        let due = db.list_due_one_shots(Utc::now()).await.unwrap();
        assert_eq!(due.len(), 1);
        assert_eq!(due[0].status, OneShotStatus::Pending);

        // Claiming atomically with insert_session transitions one_shot to triggered with session_id.
        let def = build_template_agent(
            agent.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        let sid = SessionId::parse("sess-os-1").unwrap();
        db.insert_session(NewSession {
            id: sid.clone(),
            agent_id: agent,
            trigger: TriggerKind::OneShot,
            handoff_mode: None,
            snapshot: ExecutionSnapshot::from_agent(&def, None),
            workdir: "/tmp".to_owned(),
            lane_branch: None,
            workspace_mode: ResolvedWorkspaceMode::Readonly,
            prompt: "run".to_owned(),
            log_path: "/tmp/os.log".to_owned(),
            one_shot_id: Some(os_id),
        })
        .await
        .unwrap();
        assert!(db.list_due_one_shots(Utc::now()).await.unwrap().is_empty());
        let triggered = db
            .list_one_shots(Some(OneShotStatus::Triggered))
            .await
            .unwrap();
        assert_eq!(triggered.len(), 1);
        assert_eq!(triggered[0].session_id.as_ref(), Some(&sid));
    }

    #[tokio::test]
    async fn metrics_artifacts_notifications_pause_resolution_and_fts_round_trip() {
        let db = Database::open_in_memory().unwrap();
        let agent = AgentId::new("perf").unwrap();
        let def = build_template_agent(
            agent.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        let sid1 = SessionId::parse("sess-abc1").unwrap();
        let sid2 = SessionId::parse("sess-abc2").unwrap();

        for sid in [&sid1, &sid2] {
            db.insert_session(NewSession {
                id: sid.clone(),
                agent_id: agent.clone(),
                trigger: TriggerKind::Manual,
                handoff_mode: None,
                snapshot: ExecutionSnapshot::from_agent(&def, None),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "bench".to_owned(),
                log_path: "/tmp/s.log".to_owned(),
                one_shot_id: None,
            })
            .await
            .unwrap();
        }

        // Exact + unique prefix resolve; ambiguous prefix errors cleanly.
        assert_eq!(
            db.resolve_session("sess-abc1".into()).await.unwrap().id,
            sid1
        );
        assert!(db.resolve_session("sess-abc".into()).await.is_err());
        assert!(db.resolve_session("nope".into()).await.is_err());

        // Pause / unpause preserves atomic schedule_runtime state.
        db.set_paused(agent.clone(), None, PauseAction::Pause)
            .await
            .unwrap();
        assert!(
            db.get_runtime(agent.clone(), None)
                .await
                .unwrap()
                .schedule_state
                .is_paused()
        );
        db.set_paused(agent.clone(), None, PauseAction::Unpause)
            .await
            .unwrap();
        assert!(
            !db.get_runtime(agent.clone(), None)
                .await
                .unwrap()
                .schedule_state
                .is_paused()
        );

        // Metrics, artifacts, notifications, questions-for-session, one-shots.
        db.record_metric(
            agent.clone(),
            Some(sid1.clone()),
            "p95_ms".into(),
            12.5,
            Some("ms".into()),
            Some(serde_json::json!({ "env": "local" })),
        )
        .await
        .unwrap();
        let metrics = db
            .list_metrics(Some(agent.clone()), Some("p95_ms".into()), 10)
            .await
            .unwrap();
        assert_eq!(metrics.len(), 1);
        assert_eq!(metrics[0].unit.as_deref(), Some("ms"));

        db.add_artifact(
            sid1.clone(),
            agent.clone(),
            "pr".into(),
            "Fix #1".into(),
            "https://example.test/pr/1".into(),
        )
        .await
        .unwrap();
        let arts = db.list_artifacts(sid1.clone()).await.unwrap();
        assert_eq!(arts.len(), 1);
        assert_eq!(arts[0].kind, "pr");

        db.create_notification(NewNotification {
            id: NotificationId::parse("n-1").unwrap(),
            session_id: Some(sid1.clone()),
            agent_id: Some(agent.clone()),
            source: NotificationSource::Daemon,
            delivery_status: DeliveryStatus::Delivered,
            delivery_error: None,
            body: "All clear".into(),
            external_id: Some("tg-1".into()),
        })
        .await
        .unwrap();
        let notifs = db
            .list_notifications_for_agent(agent.clone(), 10)
            .await
            .unwrap();
        assert_eq!(notifs.len(), 1);
        assert_eq!(notifs[0].body, "All clear");
        assert_eq!(notifs[0].source, NotificationSource::Daemon);
        assert_eq!(notifs[0].delivery_status, DeliveryStatus::Delivered);
        assert_eq!(
            db.list_notifications(None, None, 10).await.unwrap().len(),
            1
        );

        db.create_question(NewQuestion {
            id: QuestionId::parse("q-s1").unwrap(),
            session_id: Some(sid1.clone()),
            agent_id: Some(agent.clone()),
            body: "continue?".into(),
            options: vec!["yes".into()],
        })
        .await
        .unwrap();
        let qs = db
            .list_questions_for_sessions(vec![sid1.clone()])
            .await
            .unwrap();
        assert_eq!(qs.get(&sid1).map_or(0, Vec::len), 1);

        db.add_one_shot(
            OneShotId::parse("os-future").unwrap(),
            agent.clone(),
            None,
            Some("nightly".into()),
            Utc::now() + chrono::Duration::hours(1),
        )
        .await
        .unwrap();
        assert_eq!(
            db.list_one_shots(Some(OneShotStatus::Pending))
                .await
                .unwrap()
                .len(),
            1
        );
        assert_eq!(db.list_one_shots(None).await.unwrap().len(), 1);

        // Memory FTS incremental diff + search.
        let mem_path = RelMemoryPath::parse("agents/perf.md").unwrap();
        db.apply_memory_fts_delta(
            vec![(
                mem_path.clone(),
                mem_path.scope(),
                "p95 latency improved by 40%".into(),
            )],
            vec![],
        )
        .await
        .unwrap();
        let hits = db.search_memory("latency".into(), 5).await.unwrap();
        assert_eq!(hits.len(), 1);
        assert_eq!(hits[0].path.as_str(), "agents/perf.md");

        // Atomic overlap guard rejects concurrent insert when executing session exists.
        let dup = db
            .insert_session_if_idle(NewSession {
                id: SessionId::parse("sess-dup").unwrap(),
                agent_id: agent.clone(),
                trigger: TriggerKind::Schedule,
                handoff_mode: None,
                snapshot: ExecutionSnapshot::from_agent(&def, None),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "dup".to_owned(),
                log_path: "/tmp/dup.log".to_owned(),
                one_shot_id: None,
            })
            .await
            .unwrap_err();
        assert!(matches!(dup, FleetError::Conflict(_)));

        // Workspace update + batched event append + single-trip roster stats.
        db.update_session_workspace(
            sid1.clone(),
            "/tmp/new-lane".into(),
            Some("fleet-perf-new".into()),
        )
        .await
        .unwrap();
        let updated = db.get_session(sid1.clone()).await.unwrap().unwrap();
        assert_eq!(updated.workdir, "/tmp/new-lane");
        assert_eq!(updated.lane_branch.as_deref(), Some("fleet-perf-new"));

        let batch = db
            .append_events_batch(
                sid2.clone(),
                vec![
                    SessionEventKind::Assistant {
                        text: "first".into(),
                    },
                    SessionEventKind::Result {
                        text: "final".into(),
                    },
                ],
            )
            .await
            .unwrap();
        assert_eq!(batch.len(), 2);
        assert_eq!(batch[0].seq, 1);
        assert_eq!(batch[1].seq, 2);

        let roster = db
            .list_agent_roster_stats(vec![agent.clone()])
            .await
            .unwrap();
        let stats = roster.get(&agent).unwrap();
        assert_eq!(stats.running, 2);
        assert_eq!(stats.waiting, 1);
        assert_eq!(stats.latest_events.len(), 2);
    }

    #[tokio::test]
    async fn routine_runtime_and_scoped_overlap_allow_concurrent_routines() {
        use fleet_core::routine::{RoutineTemplate, build_template_routine};

        let db = Database::open_in_memory().unwrap();
        let agent = AgentId::new("gs").unwrap();
        let def = build_template_agent(
            agent.clone(),
            AgentTemplate::Workspace,
            HarnessKind::Script,
            Some("~/src/gs".to_owned()),
            None,
            Path::new("/tmp/agents"),
        );
        let r1 = build_template_routine(
            RoutineId::new("perf").unwrap(),
            RoutineTemplate::PerfMonitor,
            None,
            None,
            Path::new("/tmp/agents/gs/routines"),
        );
        let r2 = build_template_routine(
            RoutineId::new("triage").unwrap(),
            RoutineTemplate::IssueTriage,
            None,
            None,
            Path::new("/tmp/agents/gs/routines"),
        );

        // Start routine r1 via insert_session_if_idle.
        let s1 = db
            .insert_session_if_idle(NewSession {
                id: SessionId::parse("sess-r1-a").unwrap(),
                agent_id: agent.clone(),
                trigger: TriggerKind::Schedule,
                handoff_mode: None,
                snapshot: ExecutionSnapshot::from_routine(&def, &r1),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "perf".to_owned(),
                log_path: "/tmp/r1.log".to_owned(),
                one_shot_id: None,
            })
            .await
            .unwrap();
        assert_eq!(s1.routine_id.as_ref(), Some(&r1.meta.name));

        // Same routine r1 is rejected by overlap=skip.
        let dup = db
            .insert_session_if_idle(NewSession {
                id: SessionId::parse("sess-r1-b").unwrap(),
                agent_id: agent.clone(),
                trigger: TriggerKind::Schedule,
                handoff_mode: None,
                snapshot: ExecutionSnapshot::from_routine(&def, &r1),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "perf".to_owned(),
                log_path: "/tmp/r1b.log".to_owned(),
                one_shot_id: None,
            })
            .await
            .unwrap_err();
        assert!(matches!(dup, FleetError::Conflict(_)));

        // Different routine r2 on the same agent succeeds concurrently!
        let s2 = db
            .insert_session_if_idle(NewSession {
                id: SessionId::parse("sess-r2-a").unwrap(),
                agent_id: agent.clone(),
                trigger: TriggerKind::Schedule,
                handoff_mode: None,
                snapshot: ExecutionSnapshot::from_routine(&def, &r2),
                workdir: "/tmp".to_owned(),
                lane_branch: None,
                workspace_mode: ResolvedWorkspaceMode::Readonly,
                prompt: "triage".to_owned(),
                log_path: "/tmp/r2.log".to_owned(),
                one_shot_id: None,
            })
            .await
            .unwrap();
        assert_eq!(s2.routine_id.as_ref(), Some(&r2.meta.name));

        // Routine runtime pause / circuit breaker is independent per routine.
        db.set_paused(
            agent.clone(),
            Some(r1.meta.name.clone()),
            PauseAction::Pause,
        )
        .await
        .unwrap();
        assert!(
            db.get_runtime(agent.clone(), Some(r1.meta.name.clone()))
                .await
                .unwrap()
                .schedule_state
                .is_paused()
        );
        assert!(
            !db.get_runtime(agent.clone(), Some(r2.meta.name.clone()))
                .await
                .unwrap()
                .schedule_state
                .is_paused()
        );
        let trip = db
            .record_circuit_outcome(
                agent.clone(),
                Some(r2.meta.name.clone()),
                SessionStatus::Failed,
                1,
                Some("boom".to_owned()),
            )
            .await
            .unwrap();
        assert!(trip.newly_tripped);
        assert!(trip.runtime.schedule_state.is_circuit_tripped());
    }

    #[test]
    fn migrates_v3_database_stepwise_to_current_version() {
        let tmp = tempfile::tempdir().unwrap();
        let db_path = tmp.path().join("v3.db");
        {
            let conn = Connection::open(&db_path).unwrap();
            conn.execute_batch(schema::SCHEMA_SQL).unwrap();
            conn.execute_batch(
                "DROP INDEX IF EXISTS idx_notifications_agent_created;
                 DROP INDEX IF EXISTS idx_notifications_delivery_created;
                 DROP TABLE IF EXISTS notifications;
                 CREATE TABLE notifications (
                     id TEXT PRIMARY KEY,
                     session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
                     agent_id TEXT,
                     body TEXT NOT NULL,
                     external_id TEXT,
                     created_at TEXT NOT NULL
                 );
                 INSERT INTO notifications (id, session_id, agent_id, body, external_id, created_at)
                 VALUES
                     ('n-delivered', NULL, 'gs', 'sent via tg', 'tg-123', '2026-01-01T00:00:00Z'),
                     ('n-local', NULL, 'gs', 'local only', NULL, '2026-01-01T00:05:00Z');
                 DROP TABLE IF EXISTS ops_watchdog_state;
                 DROP TABLE IF EXISTS schedule_runtime;
                 CREATE TABLE agent_runtime (
                     agent_id TEXT PRIMARY KEY,
                     schedule_state TEXT NOT NULL DEFAULT 'active',
                     consecutive_failures INTEGER NOT NULL DEFAULT 0,
                     tripped_error TEXT,
                     last_scheduled_at TEXT,
                     updated_at TEXT NOT NULL
                 );
                 INSERT INTO agent_runtime (agent_id, schedule_state, consecutive_failures, updated_at)
                 VALUES ('gs', 'paused', 0, '2026-01-01T00:00:00Z');",
            )
            .unwrap();
            conn.pragma_update(None, "user_version", 3_i64).unwrap();
        }
        let _db = Database::open(&db_path).unwrap();
        let conn = Connection::open(&db_path).unwrap();
        let version: i64 = conn
            .pragma_query_value(None, "user_version", |r| r.get(0))
            .unwrap();
        assert_eq!(version, schema::SCHEMA_VERSION);
        let idx_count: i64 = conn
            .query_row(
                "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_notifications_agent_created'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(idx_count, 1);
        let migrated_state: String = conn
            .query_row(
                "SELECT schedule_state FROM schedule_runtime WHERE agent_id = 'gs' AND routine_id = ''",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(migrated_state, "paused");
        let wd_tbl: i64 = conn
            .query_row(
                "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'ops_watchdog_state'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(wd_tbl, 1);
        let (delivered_src, delivered_status): (String, String) = conn
            .query_row(
                "SELECT source, delivery_status FROM notifications WHERE id = 'n-delivered'",
                [],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .unwrap();
        assert_eq!(delivered_src, "agent");
        assert_eq!(delivered_status, "delivered");
        let local_status: String = conn
            .query_row(
                "SELECT delivery_status FROM notifications WHERE id = 'n-local'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(local_status, "local_only");
    }

    #[tokio::test]
    async fn watchdog_state_and_health_counts_round_trip() {
        let tmp = tempfile::tempdir().unwrap();
        let db_path = tmp.path().join("health.db");
        let db = Database::open(&db_path).unwrap();
        let ops_id = AgentId::new("ops").unwrap();
        let gs_id = AgentId::new("gs").unwrap();

        let now = Utc::now();
        let wd = OpsWatchdogState {
            consecutive_alerts: 2,
            last_alert_at: Some(now),
            next_alert_at: Some(now + chrono::Duration::hours(1)),
            last_reason: Some("ops overdue".to_owned()),
            last_ok_at: None,
            updated_at: now,
        };
        db.save_ops_watchdog_state(wd).await.unwrap();
        let loaded = db.get_ops_watchdog_state().await.unwrap().unwrap();
        assert_eq!(loaded.consecutive_alerts, 2);
        assert_eq!(loaded.last_reason.as_deref(), Some("ops overdue"));

        // Insert a stale (>24h) failed notification directly to verify it expires from health counts.
        {
            let conn = Connection::open(&db_path).unwrap();
            conn.execute(
                "INSERT INTO notifications (id, agent_id, source, delivery_status, delivery_error, body, created_at)
                 VALUES ('n-stale-fail', 'gs', 'daemon', 'failed', '502', 'old alert', '2020-01-01T00:00:00Z')",
                [],
            )
            .unwrap();
        }

        db.create_notification(NewNotification {
            id: NotificationId::parse("n-fail").unwrap(),
            session_id: None,
            agent_id: Some(gs_id),
            source: NotificationSource::Daemon,
            delivery_status: DeliveryStatus::Failed,
            delivery_error: Some("502".to_owned()),
            body: "alert".to_owned(),
            external_id: None,
        })
        .await
        .unwrap();

        // Completing an ops session must NOT hide prior failed notifications within the 24h window.
        let ops_def = build_template_agent(
            ops_id.clone(),
            AgentTemplate::Ops,
            HarnessKind::Script,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        let sid = SessionId::generate();
        db.insert_session(NewSession {
            id: sid.clone(),
            agent_id: ops_id.clone(),
            trigger: TriggerKind::Schedule,
            handoff_mode: None,
            snapshot: ExecutionSnapshot::from_agent(&ops_def, None),
            workdir: "/tmp".to_owned(),
            lane_branch: None,
            workspace_mode: ResolvedWorkspaceMode::Readonly,
            prompt: "patrol".to_owned(),
            log_path: "/tmp/ops.log".to_owned(),
            one_shot_id: None,
        })
        .await
        .unwrap();
        db.transition_session(sid.clone(), SessionStatus::Preparing, None)
            .await
            .unwrap();
        db.mark_session_running(
            sid.clone(),
            "/tmp".to_owned(),
            None,
            ResolvedWorkspaceMode::Readonly,
        )
        .await
        .unwrap();
        db.finish_session(
            sid,
            FinishSessionUpdate {
                status: SessionStatus::Completed,
                exit_code: Some(0),
                summary: Some("ok".to_owned()),
                error: None,
                native_session_id: None,
                usage_delta: UsageDelta::default(),
                duration_ms: 100,
                post_check_passed: None,
                pr_url: None,
            },
        )
        .await
        .unwrap();

        let counts = db.collect_health_counts(Some(ops_id)).await.unwrap();
        assert_eq!(counts.failed_notifications, 1);
        assert!(counts.last_ops_completed_at.is_some());
        assert_eq!(
            counts.watchdog_state.as_ref().map(|w| w.consecutive_alerts),
            Some(2)
        );
    }

    #[test]
    fn bundled_sqlite_meets_security_baseline() {
        assert!(
            rusqlite::version_number() >= 3_050_002,
            "bundled SQLite {} predates 3.50.2 (CVE-2025-6965)",
            rusqlite::version()
        );
    }
}
