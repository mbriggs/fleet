mod exec;
mod health;
mod queries;

pub use health::DoctorCheck;

use std::collections::HashMap;
use std::future::Future;
use std::pin::Pin;
use std::sync::{Arc, RwLock as StdRwLock};
use std::time::{Duration, Instant};

use chrono::{DateTime, Utc};
use fleet_core::agent::{
    AgentDef, AgentKind, AgentTemplate, CalibrationSuggestion, DeliveryPolicy, HandoffMode,
    HarnessKind, OverlapPolicy, PauseAction, ResolvedWorkspaceMode, RuntimeState, WorkspacePolicy,
    build_template_agent, suggest_guardrails,
};
use fleet_core::briefing::LastLine;
use fleet_core::caller::{Caller, SessionAuth};
use fleet_core::config::{FleetConfig, FleetPaths, expand_tilde};
use fleet_core::error::{FleetError, Result};
use fleet_core::events::{ChangeScope, DomainEvent};
use fleet_core::health::{OpsWatchdogState, SchedulerHealth, TelegramHealthState};
use fleet_core::ids::{
    AgentId, NotificationId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId,
    validate_artifact_location,
};
use fleet_core::message::{
    ArtifactRecord, AskOutcome, DeliveryStatus, MemoryFileSummary, MemoryMetricChart,
    MemorySearchHit, MemoryTarget, MetricPoint, NotificationRecord, NotificationSource,
    OneShotSchedule, OneShotStatus, QuestionRecord, QuestionStatus,
};
use fleet_core::routine::{
    RoutineDef, RoutineTemplate, build_template_routine, parse_routine_markdown,
    validate_routine_mutation,
};
use fleet_core::session::{
    ExecutionSnapshot, SessionEvent, SessionEventKind, SessionRecord, SessionStatus, TriggerKind,
};
use fleet_store::{AgentStore, Database, MemoryStore, NewNotification, NewQuestion, NewSession};
use tokio::sync::{Mutex, OwnedMutexGuard, RwLock, broadcast, oneshot, watch};
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::macos;
use crate::process::{ControlSignal, reap_orphaned_pgid};
use crate::workspace::WorkspaceManager;

/// Optional outbound channel adapter (e.g. Telegram) plugged in at daemon boot.
pub trait OutboundChannel: Send + Sync {
    fn send_notification<'a>(
        &'a self,
        agent_id: Option<&'a AgentId>,
        body: &'a str,
    ) -> Pin<Box<dyn Future<Output = Result<Option<String>>> + Send + 'a>>;

    fn send_question<'a>(
        &'a self,
        question_id: &'a QuestionId,
        agent_id: Option<&'a AgentId>,
        body: &'a str,
        options: &'a [String],
    ) -> Pin<Box<dyn Future<Output = Result<Option<String>>> + Send + 'a>>;
}

/// Parameters for creating a new agent via [`FleetService::create_agent`].
#[derive(Debug, Clone)]
pub struct CreateAgentInput {
    pub name: AgentId,
    pub template: AgentTemplate,
    pub harness: Option<HarnessKind>,
    pub repo: Option<String>,
    pub description: Option<String>,
    pub workspace: Option<WorkspacePolicy>,
    pub delivery: Option<DeliveryPolicy>,
    pub post_check: Option<String>,
}

/// Parameters for creating a new routine under an agent via [`FleetService::create_routine`].
#[derive(Debug, Clone)]
pub struct CreateRoutineInput {
    pub name: RoutineId,
    pub template: RoutineTemplate,
    pub schedule: Option<String>,
    pub description: Option<String>,
    pub instructions: Option<String>,
}

/// Aggregated status summary for one routine owned by an agent.
#[derive(Debug, Clone)]
pub struct RoutineSummary {
    pub routine: RoutineDef,
    pub runtime: RuntimeState,
    pub next_run_at: Option<DateTime<Utc>>,
}

/// Aggregated roster summary for one agent.
#[derive(Debug, Clone)]
pub struct AgentSummary {
    pub agent: AgentDef,
    pub kind: AgentKind,
    pub runtime: RuntimeState,
    pub routines: Vec<RoutineSummary>,
    pub next_run_at: Option<DateTime<Utc>>,
    pub running: usize,
    pub waiting: usize,
    pub last_status: Option<SessionStatus>,
    pub last_activity_at: Option<DateTime<Utc>>,
    pub last_line: Option<LastLine>,
    pub notes_path: RelMemoryPath,
}

/// Full drill-in detail for one agent.
#[derive(Debug, Clone)]
pub struct AgentDetail {
    pub summary: AgentSummary,
    pub calibration: Option<CalibrationSuggestion>,
    pub one_shots: Vec<OneShotSchedule>,
    pub sessions: Vec<SessionRecord>,
}

/// One session bundled with its events, questions, and notifications.
#[derive(Debug, Clone)]
pub struct ConversationSession {
    pub session: SessionRecord,
    pub events: Vec<SessionEvent>,
    pub questions: Vec<QuestionRecord>,
    pub notifications: Vec<NotificationRecord>,
}

/// High-level daemon health snapshot.
#[derive(Debug, Clone)]
pub struct HealthSummary {
    pub agents_count: usize,
    pub running_sessions: usize,
    pub parked_sessions: usize,
    pub pending_questions: usize,
    pub started_at: DateTime<Utc>,
    pub uptime_secs: u64,
    pub interrupted_on_boot: usize,
    pub tripped_circuits: usize,
    pub failed_notifications: usize,
    pub telegram: TelegramHealthState,
    pub scheduler: SchedulerHealth,
    pub ops_watchdog: Option<OpsWatchdogState>,
}

/// Bounded raw-log tail slice.
#[derive(Debug, Clone)]
pub struct RawLogSlice {
    pub raw: String,
    pub log_path: String,
    pub truncated: bool,
}

/// Pending answer queued while a session is still inside its `Parking` grace window.
#[derive(Debug, Clone)]
pub(crate) struct QueuedAnswer {
    pub question_id: QuestionId,
    pub question_body: String,
    pub answer: String,
}

#[derive(Debug)]
pub(crate) struct ActiveSessionHandle {
    pub control_tx: watch::Sender<ControlSignal>,
    pub state_tx: watch::Sender<SessionStatus>,
    /// Set only while this session is inside its `Parking` grace window for a specific question.
    pub parking_question: Option<QuestionId>,
    pub pending_answer: Option<QueuedAnswer>,
}

const MAX_CONCURRENT_SESSIONS: usize = 16;
const MAX_ASK_WAIT_SECS: u64 = 600;
const MAX_MESSAGE_BYTES: usize = 16 * 1024;
const MAX_QUESTION_OPTIONS: usize = 20;
const MAX_QUESTION_OPTION_CHARS: usize = 200;
const MAX_NOTIF_PER_SESSION: u32 = 50;
const MAX_ASK_PER_SESSION: u32 = 20;
const MAX_METRICS_PER_SESSION: u32 = 200;
const MAX_ARTIFACTS_PER_SESSION: u32 = 50;
const WEB_AUTH_NONCE_TTL: Duration = Duration::from_secs(30);
const MAX_WEB_AUTH_NONCES: usize = 64;

#[derive(Debug, Default)]
pub(crate) struct SessionQuota {
    pub notifications: u32,
    pub asks: u32,
    pub metrics: u32,
    pub artifacts: u32,
}

#[derive(Debug, Clone, Default)]
pub(crate) struct SessionOpening {
    pub message: Option<String>,
    pub reset_reason: Option<String>,
}

type QueueKey = (AgentId, Option<RoutineId>);

/// Deep capability facade owning every domain invariant, session actor, and state transition.
/// Transports (`fleet-web`, `fleet-cli`, `fleet-telegram`, `scheduler`) call only this surface.
pub struct FleetService {
    pub(crate) paths: FleetPaths,
    pub(crate) config: StdRwLock<FleetConfig>,
    pub(crate) db: Database,
    pub(crate) agents: AgentStore,
    pub(crate) memory: MemoryStore,
    pub(crate) workspaces: WorkspaceManager,
    pub(crate) events_tx: broadcast::Sender<DomainEvent>,
    pub(crate) outbound: Option<Arc<dyn OutboundChannel>>,
    pub(crate) active_sessions: Mutex<HashMap<SessionId, ActiveSessionHandle>>,
    pub(crate) active_pgids: Arc<StdRwLock<HashMap<SessionId, i32>>>,
    pub(crate) session_quotas: Mutex<HashMap<SessionId, SessionQuota>>,
    pub(crate) agent_queues: Mutex<HashMap<QueueKey, Arc<Mutex<()>>>>,
    pub(crate) session_tokens: RwLock<HashMap<String, SessionAuth>>,
    pub(crate) inline_waiters: Mutex<HashMap<QuestionId, oneshot::Sender<String>>>,
    pub(crate) web_auth_nonces: Mutex<HashMap<String, Instant>>,
    pub(crate) tasks: Mutex<JoinSet<()>>,
    pub(crate) telemetry: StdRwLock<health::DaemonTelemetry>,
    pub(crate) shutdown: CancellationToken,
    _instance_lock: std::fs::File,
}

impl std::fmt::Debug for FleetService {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("FleetService")
            .field("paths", &self.paths)
            .finish_non_exhaustive()
    }
}

impl FleetService {
    /// Boot the service after acquiring an exclusive instance lock on `$FLEET_HOME`,
    /// recover any interrupted sessions from a prior crash, and index memory.
    pub async fn boot(
        paths: FleetPaths,
        config: FleetConfig,
        outbound: Option<Arc<dyn OutboundChannel>>,
    ) -> Result<Arc<Self>> {
        fleet_store::atomic_fs::ensure_owner_dir(&paths.home)?;
        paths.ensure_dirs()?;
        let lock_file = acquire_instance_lock(&paths.home)?;

        let db = Database::open(&paths.db_path)?;
        let agents = AgentStore::new(paths.agents_dir.clone());
        let memory = MemoryStore::new(paths.memory_dir.clone(), db.clone());

        if let Err(err) = memory.sync_fts().await {
            tracing::warn!(error = %err, "initial memory FTS sync failed");
        }

        let interrupted = db.recover_interrupted_sessions().await?;
        for row in &interrupted {
            if let Some(p) = row.pgid {
                reap_orphaned_pgid(p, row.pgid_started_at);
            }
            tracing::warn!(session = %row.session_id, "marked interrupted session from prior daemon lifecycle");
        }

        let started_at = Utc::now();
        let interrupted_count = interrupted.len();
        let initial_telegram = if outbound.is_some() {
            TelegramHealthState::Connected {
                last_poll_ok_at: None,
                failed_deliveries: 0,
            }
        } else if config.telegram.enabled {
            TelegramHealthState::init_failed(
                "Telegram enabled in config.toml but client failed to initialize (check secrets.toml)",
            )
        } else {
            TelegramHealthState::Disabled
        };
        let (events_tx, _) = broadcast::channel::<DomainEvent>(512);
        let svc = Arc::new(Self {
            paths,
            config: StdRwLock::new(config),
            db,
            agents,
            memory,
            workspaces: WorkspaceManager::new(),
            events_tx,
            outbound,
            active_sessions: Mutex::new(HashMap::new()),
            active_pgids: Arc::new(StdRwLock::new(HashMap::new())),
            session_quotas: Mutex::new(HashMap::new()),
            agent_queues: Mutex::new(HashMap::new()),
            session_tokens: RwLock::new(HashMap::new()),
            inline_waiters: Mutex::new(HashMap::new()),
            web_auth_nonces: Mutex::new(HashMap::new()),
            tasks: Mutex::new(JoinSet::new()),
            telemetry: StdRwLock::new(health::DaemonTelemetry::new(
                started_at,
                interrupted_count,
                initial_telegram,
            )),
            shutdown: CancellationToken::new(),
            _instance_lock: lock_file,
        });

        if interrupted_count > 0 {
            let ids: Vec<String> = interrupted.iter().map(|r| r.session_id.short()).collect();
            let msg = format!(
                "Daemon restarted and recovered {interrupted_count} interrupted session(s): {}",
                ids.join(", ")
            );
            let svc_bg = Arc::clone(&svc);
            svc.tasks.lock().await.spawn(async move {
                let _ = svc_bg
                    .send_notification_internal(None, None, NotificationSource::Daemon, &msg)
                    .await;
            });
        }
        Ok(svc)
    }

    #[must_use]
    pub const fn paths(&self) -> &FleetPaths {
        &self.paths
    }

    #[must_use]
    pub fn config(&self) -> FleetConfig {
        match self.config.read() {
            Ok(g) => g.clone(),
            Err(poisoned) => poisoned.into_inner().clone(),
        }
    }

    #[must_use]
    pub fn subscribe_events(&self) -> broadcast::Receiver<DomainEvent> {
        self.events_tx.subscribe()
    }

    #[must_use]
    pub fn shutdown_token(&self) -> CancellationToken {
        self.shutdown.clone()
    }

    pub(crate) fn emit(&self, event: DomainEvent) {
        let _ = self.events_tx.send(event);
    }

    async fn spawn_task(
        &self,
        fut: std::pin::Pin<Box<dyn std::future::Future<Output = ()> + Send>>,
    ) {
        let mut tasks = self.tasks.lock().await;
        // Reap finished session handles so long-running daemons never leak JoinSet entries.
        while tasks.try_join_next().is_some() {}
        tasks.spawn(fut);
    }

    /// Gracefully cancel every active session and wait for all spawned actor tasks to exit.
    pub async fn shutdown(&self) {
        self.shutdown.cancel();
        {
            let map = self.active_sessions.lock().await;
            for handle in map.values() {
                let _ = handle.control_tx.send(ControlSignal::Cancel);
            }
        }
        // Swap out the JoinSet before joining so a finishing task cannot deadlock on `self.tasks`.
        loop {
            let mut set = std::mem::take(&mut *self.tasks.lock().await);
            if set.is_empty() {
                break;
            }
            while set.join_next().await.is_some() {}
        }
    }

    /// Authenticate a bearer token presented on `agent.sock`.
    pub async fn authenticate_agent_token(&self, token: &str) -> Option<SessionAuth> {
        self.session_tokens.read().await.get(token).cloned()
    }

    /// True if `pgid` belongs to a currently executing supervised agent process group.
    /// Used by `admin.sock` peer-credential checks so agent processes can never escalate to operator.
    #[must_use]
    pub fn is_active_session_pgid(&self, pgid: i32) -> bool {
        if pgid <= 1 {
            return false;
        }
        match self.active_pgids.read() {
            Ok(map) => map.values().any(|&p| p == pgid),
            Err(poisoned) => poisoned.into_inner().values().any(|&p| p == pgid),
        }
    }

    /// Issue a short-lived, single-use browser auth nonce for `fleet open` (operator only).
    pub async fn issue_web_auth_nonce(&self, caller: &Caller) -> Result<String> {
        caller.require_operator()?;
        let now = Instant::now();
        let mut nonces = self.web_auth_nonces.lock().await;
        nonces.retain(|_, exp| *exp > now);
        if nonces.len() >= MAX_WEB_AUTH_NONCES {
            return Err(FleetError::Conflict(
                "too many pending dashboard auth nonces; try again shortly".to_owned(),
            ));
        }
        let nonce = format!("{}{}", Uuid::new_v4().simple(), Uuid::new_v4().simple());
        nonces.insert(nonce.clone(), now + WEB_AUTH_NONCE_TTL);
        Ok(nonce)
    }

    /// Consume a single-use browser auth nonce if it exists and has not expired.
    pub async fn consume_web_auth_nonce(&self, nonce: &str) -> bool {
        let now = Instant::now();
        let mut nonces = self.web_auth_nonces.lock().await;
        nonces.retain(|_, exp| *exp > now);
        nonces.remove(nonce).is_some_and(|exp| exp > now)
    }

    // --- Agent management ---

    pub async fn create_agent(&self, caller: &Caller, input: CreateAgentInput) -> Result<AgentDef> {
        caller.require_operator()?;
        let cfg = self.config();
        let harness = input.harness.unwrap_or(cfg.default_harness);
        let mut draft = build_template_agent(
            input.name,
            input.template,
            harness,
            input.repo,
            input.description,
            self.agents.dir(),
        );
        if let Some(ws) = input.workspace {
            draft.meta.workspace = ws;
        }
        if let Some(del) = input.delivery {
            draft.meta.delivery = del;
        }
        if let Some(pc) = input.post_check {
            draft.meta.post_check = Some(pc);
        }
        let created = self.agents.create(&draft).await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(created)
    }

    pub async fn agent_avatar(&self, caller: &Caller, id: &AgentId) -> Result<Vec<u8>> {
        caller.require_operator()?;
        self.agents.avatar(id).await
    }

    pub async fn set_agent_avatar(
        &self,
        caller: &Caller,
        id: &AgentId,
        pixels: Option<Vec<u8>>,
    ) -> Result<()> {
        caller.require_operator()?;
        self.agents.set_avatar(id, pixels).await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(())
    }

    pub async fn get_agent_source(
        &self,
        caller: &Caller,
        id: &AgentId,
    ) -> Result<(String, String)> {
        caller.require_operator()?;
        let (path, content) = self.agents.read_source(id).await?;
        Ok((path.display().to_string(), content))
    }

    pub async fn update_agent_source(
        &self,
        caller: &Caller,
        id: &AgentId,
        content: &str,
    ) -> Result<AgentDef> {
        caller.require_operator()?;
        let updated = self.agents.save_source(id, content).await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(updated)
    }

    pub async fn delete_agent(&self, caller: &Caller, id: &AgentId) -> Result<()> {
        caller.require_operator()?;
        self.agents.delete(id).await?;
        let _ = self.db.delete_runtime(id.clone(), None).await;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(())
    }

    /// Pause or unpause an agent (master switch across all its routines) or one specific routine.
    pub async fn set_paused(
        &self,
        caller: &Caller,
        agent_id: &AgentId,
        routine_id: Option<&RoutineId>,
        action: PauseAction,
    ) -> Result<RuntimeState> {
        if let Some(rid) = routine_id {
            caller.authorize_agent_scope(agent_id)?;
            let _ = self.agents.get_routine(agent_id, rid).await?;
        } else {
            caller.require_schedule_management()?;
            if let Caller::Agent(auth) = caller
                && auth.agent_id != *agent_id
            {
                caller.require_dispatch()?;
            }
            let _ = self.agents.get(agent_id).await?;
        }
        // Only an operator may clear a tripped circuit breaker.
        if matches!(caller, Caller::Agent(_)) && action == PauseAction::Unpause {
            let current = self
                .db
                .get_runtime(agent_id.clone(), routine_id.cloned())
                .await?;
            if current.schedule_state.is_circuit_tripped() {
                let target = match routine_id {
                    Some(rid) => format!("routine '{agent_id}:{rid}'"),
                    None => format!("agent '{agent_id}'"),
                };
                return Err(FleetError::Forbidden(format!(
                    "only an operator may unpause circuit-tripped {target}"
                )));
            }
        }
        let state = self
            .db
            .set_paused(agent_id.clone(), routine_id.cloned(), action)
            .await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(state)
    }

    pub async fn calibrate_agent(
        &self,
        caller: &Caller,
        id: &AgentId,
        apply: CalibrationMode,
    ) -> Result<CalibrationSuggestion> {
        caller.require_operator()?;
        let mut agent = self.agents.get(id).await?;
        let sessions = self.db.list_sessions(Some(id.clone()), 25).await?;
        let suggestion =
            suggest_guardrails(id, &sessions, agent.meta.guardrails.ask_park_grace_secs)?;
        if apply == CalibrationMode::Apply {
            agent.meta.guardrails = suggestion.suggested.clone();
            self.agents.save(&agent).await?;
            self.emit(DomainEvent::Changed {
                scope: ChangeScope::Agents,
            });
        }
        Ok(suggestion)
    }

    /// Find the agent bound to `ChannelBinding::TelegramDefault` (`ops`), if any.
    pub async fn find_telegram_ops(&self) -> Result<Option<AgentDef>> {
        let all = self.agents.list().await?;
        Ok(all
            .into_iter()
            .find(|a| a.meta.channel == Some(fleet_core::agent::ChannelBinding::TelegramDefault)))
    }

    // --- Routine management (operator, self-scoped agent, or `ops`) ---

    pub async fn create_routine(
        &self,
        caller: &Caller,
        agent_id: &AgentId,
        input: CreateRoutineInput,
    ) -> Result<RoutineDef> {
        caller.authorize_agent_scope(agent_id)?;
        let parent = self.agents.get(agent_id).await?;
        let mut draft = build_template_routine(
            input.name,
            input.template,
            input.schedule,
            input.description,
            &self.agents.routines_dir_for(agent_id),
        );
        if let Some(instructions) = input.instructions {
            draft.instructions = instructions;
        }
        validate_routine_mutation(caller, &parent.meta, &draft, None)?;
        let created = self.agents.create_routine(agent_id, &draft).await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(created)
    }

    pub async fn get_routine_source(
        &self,
        caller: &Caller,
        agent_id: &AgentId,
        routine_id: &RoutineId,
    ) -> Result<(String, String)> {
        caller.authorize_agent_scope(agent_id)?;
        let (path, content) = self
            .agents
            .read_routine_source(agent_id, routine_id)
            .await?;
        Ok((path.display().to_string(), content))
    }

    pub async fn update_routine_source(
        &self,
        caller: &Caller,
        agent_id: &AgentId,
        routine_id: &RoutineId,
        content: &str,
    ) -> Result<RoutineDef> {
        caller.authorize_agent_scope(agent_id)?;
        let parent = self.agents.get(agent_id).await?;
        let existing = parent.routine(routine_id);
        let path = self.agents.routine_path_for(agent_id, routine_id);
        let parsed = parse_routine_markdown(content, &path)?;
        if &parsed.meta.name != routine_id {
            return Err(FleetError::InvalidInput(format!(
                "frontmatter name '{}' must match routine '{routine_id}'",
                parsed.meta.name
            )));
        }
        validate_routine_mutation(caller, &parent.meta, &parsed, existing)?;
        let updated = self
            .agents
            .save_routine_source(agent_id, routine_id, content)
            .await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(updated)
    }

    pub async fn delete_routine(
        &self,
        caller: &Caller,
        agent_id: &AgentId,
        routine_id: &RoutineId,
    ) -> Result<()> {
        caller.authorize_agent_scope(agent_id)?;
        self.agents.delete_routine(agent_id, routine_id).await?;
        let _ = self
            .db
            .delete_runtime(agent_id.clone(), Some(routine_id.clone()))
            .await;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(())
    }

    // --- Triggering, messaging & resuming sessions ---

    pub async fn trigger_agent(
        self: &Arc<Self>,
        caller: &Caller,
        agent_id: &AgentId,
        trigger: TriggerKind,
        prompt_override: Option<String>,
    ) -> Result<SessionRecord> {
        caller.require_dispatch()?;
        let agent = self.agents.get(agent_id).await?;
        let effective_trigger = match caller {
            Caller::Operator => trigger,
            Caller::Agent(_) => {
                let rt = self.db.get_runtime(agent_id.clone(), None).await?;
                if !rt.schedule_state.allows_scheduled_run() {
                    return Err(FleetError::Forbidden(format!(
                        "cannot dispatch paused or circuit-tripped agent '{agent_id}'"
                    )));
                }
                TriggerKind::Manual
            }
        };
        let prompt = prompt_override.unwrap_or_else(|| agent.instructions.clone());
        let snapshot = ExecutionSnapshot::from_agent(&agent, None);
        let overlap = agent.meta.overlap;
        self.enqueue_session(
            agent,
            snapshot,
            overlap,
            effective_trigger,
            None,
            prompt,
            SessionOpening::default(),
            None,
        )
        .await
    }

    /// Trigger a specific named routine belonging to `agent_id`.
    /// Operators, `ops` (`DispatchAgents`), and the owning agent itself may trigger its routines.
    pub async fn trigger_routine(
        self: &Arc<Self>,
        caller: &Caller,
        agent_id: &AgentId,
        routine_id: &RoutineId,
        trigger: TriggerKind,
        prompt_override: Option<String>,
    ) -> Result<SessionRecord> {
        caller.authorize_agent_scope(agent_id)?;
        let agent = self.agents.get(agent_id).await?;
        let routine = agent
            .routine(routine_id)
            .ok_or_else(|| FleetError::not_found("routine", format!("{agent_id}:{routine_id}")))?
            .clone();
        let effective_trigger = match caller {
            Caller::Operator => trigger,
            Caller::Agent(_) => {
                let rt = self
                    .db
                    .get_runtime(agent_id.clone(), Some(routine_id.clone()))
                    .await?;
                if rt.schedule_state.is_circuit_tripped() {
                    return Err(FleetError::Forbidden(format!(
                        "cannot trigger circuit-tripped routine '{agent_id}:{routine_id}'"
                    )));
                }
                TriggerKind::Manual
            }
        };
        let prompt = prompt_override.unwrap_or_else(|| routine.instructions.clone());
        let snapshot = ExecutionSnapshot::from_routine(&agent, &routine);
        let overlap = routine.meta.overlap;
        self.enqueue_session(
            agent,
            snapshot,
            overlap,
            effective_trigger,
            None,
            prompt,
            SessionOpening::default(),
            None,
        )
        .await
    }

    /// Atomically claim a pending one-shot schedule and enqueue its session in one SQLite transaction.
    pub(crate) async fn trigger_one_shot(
        self: &Arc<Self>,
        one_shot_id: OneShotId,
        agent_id: &AgentId,
        routine_id: Option<&RoutineId>,
        prompt_override: Option<String>,
    ) -> Result<SessionRecord> {
        let agent = self.agents.get(agent_id).await?;
        let (snapshot, overlap, prompt) = if let Some(rid) = routine_id {
            let routine = agent
                .routine(rid)
                .ok_or_else(|| FleetError::not_found("routine", format!("{agent_id}:{rid}")))?;
            let snap = ExecutionSnapshot::from_routine(&agent, routine);
            let ov = routine.meta.overlap;
            let p = prompt_override.unwrap_or_else(|| routine.instructions.clone());
            (snap, ov, p)
        } else {
            let snap = ExecutionSnapshot::from_agent(&agent, None);
            let ov = agent.meta.overlap;
            let p = prompt_override.unwrap_or_else(|| agent.instructions.clone());
            (snap, ov, p)
        };
        self.enqueue_session(
            agent,
            snapshot,
            overlap,
            TriggerKind::OneShot,
            None,
            prompt,
            SessionOpening::default(),
            Some(one_shot_id),
        )
        .await
    }

    /// Send a human message to an agent.
    /// Repo-backed workspace agents start a handoff session; `ops` and repo-less agents continue
    /// their latest resumable non-routine session if idle within `conversation_idle_minutes`.
    pub async fn send_message(
        self: &Arc<Self>,
        caller: &Caller,
        agent_id: &AgentId,
        text: &str,
        mode: Option<HandoffMode>,
    ) -> Result<SessionRecord> {
        caller.require_dispatch()?;
        let trimmed = text.trim();
        if trimmed.is_empty() {
            return Err(FleetError::InvalidInput(
                "message cannot be empty".to_owned(),
            ));
        }
        let agent = self.agents.get(agent_id).await?;

        if agent.meta.repo.is_some() || mode.is_some() {
            let handoff_mode = mode
                .or(agent.meta.handoff_default)
                .unwrap_or(HandoffMode::Send);
            let prompt = format_handoff_prompt(handoff_mode, trimmed);
            let snapshot = ExecutionSnapshot::from_agent(&agent, Some(handoff_mode));
            let overlap = agent.meta.overlap;
            return self
                .enqueue_session(
                    agent,
                    snapshot,
                    overlap,
                    TriggerKind::Handoff,
                    Some(handoff_mode),
                    prompt,
                    SessionOpening {
                        message: Some(trimmed.to_owned()),
                        reset_reason: None,
                    },
                    None,
                )
                .await;
        }

        let (resumed, reset_reason) = self.try_resume_recent_thread(agent_id, trimmed).await?;
        if let Some(session) = resumed {
            return Ok(session);
        }

        let snapshot = ExecutionSnapshot::from_agent(&agent, None);
        let overlap = agent.meta.overlap;
        self.enqueue_session(
            agent,
            snapshot,
            overlap,
            TriggerKind::Message,
            None,
            trimmed.to_owned(),
            SessionOpening {
                message: Some(trimmed.to_owned()),
                reset_reason,
            },
            None,
        )
        .await
    }

    pub async fn resume_session(
        self: &Arc<Self>,
        caller: &Caller,
        id_or_prefix: &str,
        prompt: &str,
    ) -> Result<SessionRecord> {
        caller.require_operator()?;
        let existing = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        self.resume_session_internal(
            &existing.id,
            prompt,
            SessionEventKind::Resume {
                text: prompt.to_owned(),
            },
        )
        .await
    }

    pub(crate) async fn resume_session_internal(
        self: &Arc<Self>,
        session_id: &SessionId,
        followup_prompt: &str,
        opening_event: SessionEventKind,
    ) -> Result<SessionRecord> {
        let existing = self
            .db
            .get_session(session_id.clone())
            .await?
            .ok_or_else(|| FleetError::not_found("session", session_id.as_str()))?;
        if !existing.status.is_resumable() {
            return Err(FleetError::Conflict(format!(
                "session '{}' is '{}' and cannot be resumed",
                existing.id, existing.status
            )));
        }
        if existing.workspace_mode != ResolvedWorkspaceMode::Lane
            && tokio::fs::metadata(&existing.workdir).await.is_err()
        {
            return Err(FleetError::Workspace(format!(
                "session workdir '{}' no longer exists; cannot resume",
                existing.workdir
            )));
        }

        let overlap = self
            .agents
            .get(&existing.agent_id)
            .await
            .map_or(OverlapPolicy::Allow, |a| match &existing.routine_id {
                Some(rid) => a.routine(rid).map_or(a.meta.overlap, |r| r.meta.overlap),
                None => a.meta.overlap,
            });

        let (control_tx, control_rx) = watch::channel(ControlSignal::Running);
        let (state_tx, _) = watch::channel(SessionStatus::Running);
        {
            let mut active = self.active_sessions.lock().await;
            if active.contains_key(&existing.id) {
                return Err(FleetError::Conflict(format!(
                    "session '{}' is already executing",
                    existing.id
                )));
            }
            if active.len() >= MAX_CONCURRENT_SESSIONS {
                return Err(FleetError::Conflict(format!(
                    "maximum concurrent sessions ({MAX_CONCURRENT_SESSIONS}) reached"
                )));
            }
            active.insert(
                existing.id.clone(),
                ActiveSessionHandle {
                    control_tx: control_tx.clone(),
                    state_tx: state_tx.clone(),
                    parking_question: None,
                    pending_answer: None,
                },
            );
        }

        let marked = match self
            .db
            .mark_session_running(
                existing.id.clone(),
                existing.workdir.clone(),
                existing.lane_branch.clone(),
                existing.workspace_mode,
            )
            .await
        {
            Ok(rec) => rec,
            Err(err) => {
                // Clean up active handle on DB failure so the session is never stranded.
                self.active_sessions.lock().await.remove(&existing.id);
                return Err(err);
            }
        };

        let _ = self
            .db
            .append_event(existing.id.clone(), opening_event)
            .await;
        self.emit(DomainEvent::SessionUpdated {
            session_id: existing.id.clone(),
            agent_id: existing.agent_id.clone(),
            status: SessionStatus::Running,
        });

        let svc = Arc::clone(self);
        let prompt = followup_prompt.to_owned();
        let fut =
            svc.execute_resume_session(existing, overlap, prompt, control_tx, control_rx, state_tx);
        self.spawn_task(fut).await;

        Ok(marked)
    }

    #[expect(
        clippy::too_many_arguments,
        reason = "internal session enqueue helper bundling session creation parameters"
    )]
    async fn enqueue_session(
        self: &Arc<Self>,
        agent: AgentDef,
        snapshot: ExecutionSnapshot,
        overlap: OverlapPolicy,
        trigger: TriggerKind,
        handoff_mode: Option<HandoffMode>,
        prompt: String,
        opening: SessionOpening,
        one_shot_id: Option<OneShotId>,
    ) -> Result<SessionRecord> {
        let is_human_message = matches!(trigger, TriggerKind::Message | TriggerKind::Handoff);
        let atomic_skip_if_executing = !is_human_message
            && overlap == OverlapPolicy::Skip
            && matches!(trigger, TriggerKind::Schedule | TriggerKind::OneShot);
        if !is_human_message && overlap == OverlapPolicy::CancelPrevious {
            let active = self
                .db
                .list_executing_sessions_for_routine(
                    agent.meta.name.clone(),
                    snapshot.routine_id.clone(),
                )
                .await?;
            for prev in &active {
                let _ = self.cancel_session_internal(&prev.id).await;
                let _ = self.wait_for_session(&prev.id).await;
            }
        }

        if self.active_sessions.lock().await.len() >= MAX_CONCURRENT_SESSIONS {
            return Err(FleetError::Conflict(format!(
                "maximum concurrent sessions ({MAX_CONCURRENT_SESSIONS}) reached"
            )));
        }

        let session_id = SessionId::generate();
        let log_path = self
            .paths
            .runs_dir
            .join(session_id.as_str())
            .join("raw.log");
        let initial_workdir = match snapshot.repo.as_deref() {
            Some(r) => expand_tilde(r)?.display().to_string(),
            None => self.paths.home.display().to_string(),
        };
        let initial_mode = match snapshot.workspace_policy {
            WorkspacePolicy::Lane => ResolvedWorkspaceMode::Lane,
            WorkspacePolicy::Main => ResolvedWorkspaceMode::Main,
            WorkspacePolicy::Readonly | WorkspacePolicy::Auto => ResolvedWorkspaceMode::Readonly,
        };

        let new_session = NewSession {
            id: session_id.clone(),
            agent_id: agent.meta.name.clone(),
            trigger,
            handoff_mode,
            snapshot,
            workdir: initial_workdir,
            lane_branch: None,
            workspace_mode: initial_mode,
            prompt: prompt.clone(),
            log_path: log_path.display().to_string(),
            one_shot_id,
        };
        let record = if atomic_skip_if_executing {
            self.db.insert_session_if_idle(new_session).await?
        } else {
            self.db.insert_session(new_session).await?
        };

        let (control_tx, control_rx) = watch::channel(ControlSignal::Running);
        let (state_tx, _) = watch::channel(SessionStatus::Queued);
        {
            self.active_sessions.lock().await.insert(
                session_id.clone(),
                ActiveSessionHandle {
                    control_tx: control_tx.clone(),
                    state_tx: state_tx.clone(),
                    parking_question: None,
                    pending_answer: None,
                },
            );
        }

        let open_event = match &opening.message {
            Some(text) => SessionEventKind::User { text: text.clone() },
            None => SessionEventKind::Trigger {
                trigger,
                prompt: prompt.clone(),
            },
        };
        let _ = self.db.append_event(session_id.clone(), open_event).await;
        self.emit(DomainEvent::SessionUpdated {
            session_id: record.id.clone(),
            agent_id: record.agent_id.clone(),
            status: record.status,
        });

        let svc = Arc::clone(self);
        let record_clone = record.clone();
        self.spawn_task(svc.execute_new_session(
            record_clone,
            overlap,
            opening,
            control_tx,
            control_rx,
            state_tx,
        ))
        .await;

        Ok(record)
    }

    /// Wait until an executing session reaches `Parked` or a terminal state.
    /// Uses `watch::Receiver::wait_for` so completion wakeups can NEVER be missed.
    pub async fn wait_for_session(&self, session_id: &SessionId) -> Result<SessionRecord> {
        let maybe_rx = {
            let map = self.active_sessions.lock().await;
            map.get(session_id).map(|h| h.state_tx.subscribe())
        };
        if let Some(mut rx) = maybe_rx {
            let _ = rx.wait_for(|status| !status.is_executing()).await;
        }
        self.db
            .get_session(session_id.clone())
            .await?
            .ok_or_else(|| FleetError::not_found("session", session_id.as_str()))
    }

    pub async fn cancel_session(
        &self,
        caller: &Caller,
        id_or_prefix: &str,
    ) -> Result<SessionRecord> {
        caller.require_operator()?;
        let session = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        self.cancel_session_internal(&session.id).await
    }

    async fn cancel_session_internal(&self, session_id: &SessionId) -> Result<SessionRecord> {
        let maybe_tx = {
            let map = self.active_sessions.lock().await;
            map.get(session_id).map(|h| h.control_tx.clone())
        };
        if let Some(tx) = maybe_tx {
            let _ = tx.send(ControlSignal::Cancel);
            return self
                .db
                .get_session(session_id.clone())
                .await?
                .ok_or_else(|| FleetError::not_found("session", session_id.as_str()));
        }
        // Not actively executing in memory: CAS-transition only if Parked/Queued (never overwrites Completed).
        let current = self
            .db
            .get_session(session_id.clone())
            .await?
            .ok_or_else(|| FleetError::not_found("session", session_id.as_str()))?;
        if current.status.is_terminal() {
            return Ok(current);
        }
        let updated = self
            .db
            .transition_session(
                session_id.clone(),
                SessionStatus::Cancelled,
                Some("cancelled by user".to_owned()),
            )
            .await?;
        self.emit(DomainEvent::SessionUpdated {
            session_id: updated.id.clone(),
            agent_id: updated.agent_id.clone(),
            status: updated.status,
        });
        Ok(updated)
    }

    pub async fn rate_session(
        &self,
        caller: &Caller,
        id_or_prefix: &str,
        rating: i32,
        note: Option<String>,
    ) -> Result<SessionRecord> {
        caller.require_operator()?;
        let session = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        self.db.rate_session(session.id, rating, note).await
    }

    // --- Human-in-the-loop questions & notifications ---

    pub async fn ask(
        &self,
        caller: &Caller,
        body: &str,
        options: Vec<String>,
        wait_secs_override: Option<u64>,
    ) -> Result<AskOutcome> {
        let trimmed = body.trim();
        if trimmed.is_empty() {
            return Err(FleetError::InvalidInput(
                "question body cannot be empty".to_owned(),
            ));
        }
        if trimmed.len() > MAX_MESSAGE_BYTES {
            return Err(FleetError::InvalidInput(format!(
                "question body exceeds maximum length of {MAX_MESSAGE_BYTES} bytes"
            )));
        }
        if options.len() > MAX_QUESTION_OPTIONS
            || options
                .iter()
                .any(|o| o.chars().count() > MAX_QUESTION_OPTION_CHARS)
        {
            return Err(FleetError::InvalidInput(format!(
                "question options exceed limits (max {MAX_QUESTION_OPTIONS} options, {MAX_QUESTION_OPTION_CHARS} chars each)"
            )));
        }
        let (session_id, agent_id) = match caller {
            Caller::Agent(auth) => {
                {
                    let active = self.active_sessions.lock().await;
                    if active
                        .get(&auth.session_id)
                        .is_some_and(|h| h.parking_question.is_some())
                    {
                        return Err(FleetError::Conflict(
                            "session is already parking for a pending question".to_owned(),
                        ));
                    }
                }
                self.check_session_quota(&auth.session_id, QuotaKind::Ask)
                    .await?;
                (Some(auth.session_id.clone()), Some(auth.agent_id.clone()))
            }
            Caller::Operator => (None, None),
        };

        let question_id = QuestionId::generate();
        let record = self
            .db
            .create_question(NewQuestion {
                id: question_id.clone(),
                session_id: session_id.clone(),
                agent_id: agent_id.clone(),
                body: trimmed.to_owned(),
                options: options.clone(),
            })
            .await?;

        let (tx, rx) = oneshot::channel::<String>();
        self.inline_waiters
            .lock()
            .await
            .insert(question_id.clone(), tx);

        self.emit(DomainEvent::QuestionCreated {
            question: record.clone(),
        });
        self.deliver_question_outbound(&question_id, agent_id.as_ref(), trimmed, &options)
            .await;

        let wait_secs = wait_secs_override
            .unwrap_or_else(|| self.config().ask_inline_wait_secs)
            .min(MAX_ASK_WAIT_SECS);
        if wait_secs > 0
            && let Ok(Ok(answer)) = tokio::time::timeout(Duration::from_secs(wait_secs), rx).await
        {
            return Ok(AskOutcome::Answered {
                question_id,
                answer,
            });
        }

        // Atomically transition from inline-waiting to `Parking` (holding both locks briefly in
        // fixed order: `inline_waiters` -> `active_sessions`) so `answer_question` either delivers
        // inline OR queues onto a `Parking` session — never both and never dropped.
        let grace_secs = if let Some(sid) = &session_id {
            self.db
                .get_session(sid.clone())
                .await?
                .map_or(fleet_core::agent::DEFAULT_ASK_PARK_GRACE_SECS, |s| {
                    s.snapshot.guardrails.ask_park_grace_secs
                })
        } else {
            fleet_core::agent::DEFAULT_ASK_PARK_GRACE_SECS
        };

        let (answered_in_race, park_control_tx) = {
            let mut waiters = self.inline_waiters.lock().await;
            let removed_by_answer = waiters.remove(&question_id).is_none();
            let mut ctrl = None;
            if !removed_by_answer && let Some(sid) = &session_id {
                let mut active = self.active_sessions.lock().await;
                if let Some(handle) = active.get_mut(sid) {
                    handle.parking_question = Some(question_id.clone());
                    let _ = handle.state_tx.send(SessionStatus::Parking);
                    ctrl = Some(handle.control_tx.clone());
                }
            }
            (removed_by_answer, ctrl)
        };
        if answered_in_race
            && let Some(q) = self.db.get_question(question_id.clone()).await?
            && let Some(answer) = q.answer
        {
            return Ok(AskOutcome::Answered {
                question_id,
                answer,
            });
        }

        // Transition SQLite to `Parking` BEFORE sending `ParkForHuman` to the child process
        // so an immediate clean exit always observes a valid `Parking -> Parked` transition.
        if let Some(sid) = session_id {
            let _ = self
                .db
                .transition_session(sid.clone(), SessionStatus::Parking, None)
                .await;
            if let Some(aid) = agent_id {
                self.emit(DomainEvent::SessionUpdated {
                    session_id: sid.clone(),
                    agent_id: aid,
                    status: SessionStatus::Parking,
                });
            }
        }
        if let Some(ctrl) = park_control_tx {
            let _ = ctrl.send(ControlSignal::ParkForHuman { grace_secs });
        }

        Ok(AskOutcome::Parked { question_id })
    }

    /// Answer a pending question. Atomically delivers inline, queues for a `Parking` session
    /// waiting on this exact question, or immediately resumes a `Parked` session.
    pub async fn answer_question(
        self: &Arc<Self>,
        caller: &Caller,
        question_id: &QuestionId,
        answer: &str,
    ) -> Result<(QuestionRecord, Option<SessionRecord>)> {
        caller.require_operator()?;
        let trimmed = answer.trim();
        if trimmed.is_empty() {
            return Err(FleetError::InvalidInput(
                "answer cannot be empty".to_owned(),
            ));
        }

        let updated = self
            .db
            .answer_question(question_id.clone(), trimmed.to_owned())
            .await?;

        self.emit(DomainEvent::QuestionAnswered {
            question_id: updated.id.clone(),
            answer: trimmed.to_owned(),
        });

        // 1 & 2. Acquire `inline_waiters` -> `active_sessions` in the same lock order as `ask()`
        //        so inline delivery and `Parking` queueing are mutually exclusive.
        {
            let mut waiters = self.inline_waiters.lock().await;
            if let Some(tx) = waiters.remove(question_id) {
                // If `rx` is still alive, deliver inline immediately. If `rx` was dropped
                // (e.g. HTTP client disconnected before timeout), fall through so any
                // `Parking`/`Parked` session can still receive the answer.
                if tx.send(trimmed.to_owned()).is_ok() {
                    return Ok((updated, None));
                }
            }
            if let Some(sid) = &updated.session_id {
                let mut active = self.active_sessions.lock().await;
                if let Some(handle) = active.get_mut(sid)
                    && handle.parking_question.as_ref() == Some(&updated.id)
                {
                    handle.pending_answer = Some(QueuedAnswer {
                        question_id: updated.id.clone(),
                        question_body: updated.body.clone(),
                        answer: trimmed.to_owned(),
                    });
                    return Ok((updated, None));
                }
            }
        }

        let Some(sid) = updated.session_id.clone() else {
            return Ok((updated, None));
        };

        // 3. Otherwise if already `Parked`, resume immediately.
        let Some(session) = self.db.get_session(sid.clone()).await? else {
            return Ok((updated, None));
        };
        if session.status == SessionStatus::Parked {
            let prompt = format_answer_resume_prompt(&updated.body, trimmed);
            let resumed = self
                .resume_session_internal(
                    &sid,
                    &prompt,
                    SessionEventKind::Answer {
                        question_id: updated.id.clone(),
                        question: updated.body.clone(),
                        answer: trimmed.to_owned(),
                    },
                )
                .await?;
            return Ok((updated, Some(resumed)));
        }

        Ok((updated, None))
    }

    pub async fn notify(
        &self,
        caller: &Caller,
        agent_override: Option<AgentId>,
        body: &str,
    ) -> Result<NotificationId> {
        let trimmed = body.trim();
        if trimmed.is_empty() {
            return Err(FleetError::InvalidInput(
                "notification body cannot be empty".to_owned(),
            ));
        }
        if trimmed.len() > MAX_MESSAGE_BYTES {
            return Err(FleetError::InvalidInput(format!(
                "notification body exceeds maximum length of {MAX_MESSAGE_BYTES} bytes"
            )));
        }
        let (session_id, agent_id) = match caller {
            Caller::Agent(auth) => {
                self.check_session_quota(&auth.session_id, QuotaKind::Notify)
                    .await?;
                (Some(auth.session_id.clone()), Some(auth.agent_id.clone()))
            }
            Caller::Operator => (None, agent_override),
        };
        self.send_notification_internal(session_id, agent_id, NotificationSource::Agent, trimmed)
            .await
    }

    pub(crate) async fn send_notification_internal(
        &self,
        session_id: Option<SessionId>,
        agent_id: Option<AgentId>,
        source: NotificationSource,
        body: &str,
    ) -> Result<NotificationId> {
        let id = NotificationId::generate();
        let mut external_id = None;
        let mut delivery_status = DeliveryStatus::LocalOnly;
        let mut delivery_error = None;
        if let Some(outbound) = &self.outbound {
            match outbound.send_notification(agent_id.as_ref(), body).await {
                Ok(ext) => {
                    external_id = ext;
                    delivery_status = DeliveryStatus::Delivered;
                    self.report_telegram_delivery_ok();
                }
                Err(err) => {
                    let err_str = err.to_string();
                    tracing::warn!(error = %err_str, "outbound notification delivery failed");
                    delivery_status = DeliveryStatus::Failed;
                    delivery_error = Some(err_str.clone());
                    self.report_telegram_delivery_failure(&err_str);
                }
            }
        } else if self.config().telegram.enabled {
            let err_str =
                "Telegram enabled in config.toml but client is unavailable (check secrets.toml)";
            tracing::warn!(error = %err_str, "outbound notification delivery failed");
            delivery_status = DeliveryStatus::Failed;
            delivery_error = Some(err_str.to_owned());
            self.report_telegram_delivery_failure(err_str);
        }
        let force_macos_fallback = should_force_macos_fallback(source, delivery_status);
        if self.config().macos_notifications || force_macos_fallback {
            let title = agent_id
                .as_ref()
                .map_or_else(|| "fleet".to_owned(), |a| format!("fleet · {a}"));
            macos::send_notification(&title, body).await;
        }
        let notification = self
            .db
            .create_notification(NewNotification {
                id: id.clone(),
                session_id,
                agent_id,
                source,
                delivery_status,
                delivery_error,
                body: body.to_owned(),
                external_id,
            })
            .await?;
        self.emit(DomainEvent::NotificationCreated { notification });
        Ok(id)
    }

    // --- Memory, metrics, artifacts, schedules ---

    pub async fn list_memory(&self) -> Result<Vec<MemoryFileSummary>> {
        self.memory.list().await
    }

    pub async fn list_memory_charts(&self) -> Result<Vec<MemoryMetricChart>> {
        self.memory.list_charts().await
    }

    pub async fn read_memory(&self, rel: &RelMemoryPath) -> Result<String> {
        self.memory.read(rel).await
    }

    pub async fn write_memory(
        &self,
        caller: &Caller,
        rel: &RelMemoryPath,
        content: &str,
    ) -> Result<()> {
        caller.authorize_memory_write(rel)?;
        self.memory.write(rel, content).await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Memory,
        });
        Ok(())
    }

    pub async fn append_memory(
        &self,
        caller: &Caller,
        target: &MemoryTarget,
        note: &str,
    ) -> Result<RelMemoryPath> {
        let caller_agent = caller.agent_auth().map(|a| &a.agent_id);
        let rel = MemoryStore::resolve_target(target, caller_agent)?;
        caller.authorize_memory_write(&rel)?;
        self.memory.append(&rel, note).await?;
        if let Some(auth) = caller.agent_auth() {
            let _ = self
                .db
                .append_event(
                    auth.session_id.clone(),
                    SessionEventKind::Memory {
                        path: rel.as_str().to_owned(),
                        text: note.trim().to_owned(),
                    },
                )
                .await;
        }
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Memory,
        });
        Ok(rel)
    }

    pub async fn search_memory(&self, query: &str, limit: usize) -> Result<Vec<MemorySearchHit>> {
        self.memory.search(query, limit).await
    }

    pub async fn record_metric(
        &self,
        caller: &Caller,
        agent_override: Option<AgentId>,
        name: &str,
        value: f64,
        unit: Option<String>,
        tags: Option<serde_json::Value>,
    ) -> Result<MetricPoint> {
        let trimmed = name.trim();
        if trimmed.is_empty() || trimmed.len() > 128 || !value.is_finite() {
            return Err(FleetError::InvalidInput(
                "metric name must be 1..=128 chars and value must be finite".to_owned(),
            ));
        }
        if unit.as_ref().is_some_and(|u| u.len() > 32) {
            return Err(FleetError::InvalidInput(
                "metric unit exceeds 32 bytes".to_owned(),
            ));
        }
        if let Some(t) = &tags
            && serde_json::to_string(t).is_ok_and(|s| s.len() > 4_096)
        {
            return Err(FleetError::InvalidInput(
                "metric tags exceed 4096 bytes".to_owned(),
            ));
        }
        let (agent_id, session_id) = match caller {
            Caller::Agent(auth) => {
                self.check_session_quota(&auth.session_id, QuotaKind::Metric)
                    .await?;
                (auth.agent_id.clone(), Some(auth.session_id.clone()))
            }
            Caller::Operator => {
                let aid = agent_override.ok_or_else(|| {
                    FleetError::InvalidInput("agent_id is required for operator metrics".to_owned())
                })?;
                (aid, None)
            }
        };
        let point = self
            .db
            .record_metric(agent_id, session_id, trimmed.to_owned(), value, unit, tags)
            .await?;
        self.emit(DomainEvent::MetricRecorded {
            metric: point.clone(),
        });
        Ok(point)
    }

    pub async fn list_metrics(
        &self,
        caller: &Caller,
        agent_id: Option<AgentId>,
        metric_name: Option<String>,
        limit: usize,
    ) -> Result<Vec<MetricPoint>> {
        let effective_agent = match caller {
            Caller::Operator => agent_id,
            Caller::Agent(auth) if auth.has(fleet_core::agent::AgentCapability::DispatchAgents) => {
                agent_id
            }
            Caller::Agent(auth) => Some(auth.agent_id.clone()),
        };
        self.db
            .list_metrics(effective_agent, metric_name, limit)
            .await
    }

    pub async fn add_artifact(
        &self,
        caller: &Caller,
        kind: &str,
        label: &str,
        location: &str,
    ) -> Result<ArtifactRecord> {
        let auth = caller.agent_auth().ok_or_else(|| {
            FleetError::InvalidInput("artifact add requires an active agent session".to_owned())
        })?;
        let kind_trimmed = kind.trim();
        let label_trimmed = label.trim();
        if kind_trimmed.is_empty() || kind_trimmed.len() > 64 {
            return Err(FleetError::InvalidInput(
                "artifact kind must be 1..=64 chars".to_owned(),
            ));
        }
        if label_trimmed.is_empty() || label_trimmed.len() > 256 {
            return Err(FleetError::InvalidInput(
                "artifact label must be 1..=256 chars".to_owned(),
            ));
        }
        let clean_loc = validate_artifact_location(location)?;
        self.check_session_quota(&auth.session_id, QuotaKind::Artifact)
            .await?;
        self.db
            .add_artifact(
                auth.session_id.clone(),
                auth.agent_id.clone(),
                kind_trimmed.to_owned(),
                label_trimmed.to_owned(),
                clean_loc,
            )
            .await
    }

    pub async fn list_artifacts(&self, id_or_prefix: &str) -> Result<Vec<ArtifactRecord>> {
        let session = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        self.db.list_artifacts(session.id).await
    }

    pub async fn add_one_shot(
        &self,
        caller: &Caller,
        agent_id: AgentId,
        routine_id: Option<RoutineId>,
        run_at: DateTime<Utc>,
        prompt_override: Option<String>,
    ) -> Result<OneShotSchedule> {
        caller.authorize_agent_scope(&agent_id)?;
        let agent = self.agents.get(&agent_id).await?;
        if let Some(rid) = &routine_id
            && agent.routine(rid).is_none()
        {
            return Err(FleetError::not_found(
                "routine",
                format!("{agent_id}:{rid}"),
            ));
        }
        let sched = self
            .db
            .add_one_shot(
                OneShotId::generate(),
                agent_id,
                routine_id,
                prompt_override,
                run_at,
            )
            .await?;
        self.emit(DomainEvent::Changed {
            scope: ChangeScope::Agents,
        });
        Ok(sched)
    }

    pub async fn list_one_shots(
        &self,
        status: Option<OneShotStatus>,
    ) -> Result<Vec<OneShotSchedule>> {
        self.db.list_one_shots(status).await
    }

    pub async fn cancel_one_shot(&self, caller: &Caller, id: &OneShotId) -> Result<bool> {
        if let Caller::Agent(_) = caller {
            let pending = self.db.list_one_shots(Some(OneShotStatus::Pending)).await?;
            if let Some(target) = pending.into_iter().find(|os| &os.id == id) {
                caller.authorize_agent_scope(&target.agent_id)?;
            } else {
                return Ok(false);
            }
        }
        let cancelled = self.db.cancel_one_shot(id.clone()).await?;
        if cancelled {
            self.emit(DomainEvent::Changed {
                scope: ChangeScope::Agents,
            });
        }
        Ok(cancelled)
    }

    pub async fn list_questions(
        &self,
        status: Option<QuestionStatus>,
        limit: usize,
    ) -> Result<Vec<QuestionRecord>> {
        self.db.list_questions(status, limit).await
    }

    pub async fn get_question(&self, id: &QuestionId) -> Result<Option<QuestionRecord>> {
        self.db.get_question(id.clone()).await
    }

    pub async fn find_question_by_external_id(
        &self,
        external_id: &str,
    ) -> Result<Option<QuestionRecord>> {
        self.db
            .find_question_by_external_id(external_id.to_owned())
            .await
    }

    pub async fn get_telegram_offset(&self) -> Result<i64> {
        self.db.get_telegram_offset().await
    }

    pub async fn set_telegram_offset(&self, offset: i64) -> Result<()> {
        self.db.set_telegram_offset(offset).await
    }

    pub(crate) async fn acquire_agent_queue_slot(
        &self,
        agent_id: &AgentId,
        routine_id: Option<&RoutineId>,
    ) -> OwnedMutexGuard<()> {
        let key = (agent_id.clone(), routine_id.cloned());
        let mutex = {
            let mut map = self.agent_queues.lock().await;
            Arc::clone(map.entry(key).or_insert_with(|| Arc::new(Mutex::new(()))))
        };
        mutex.lock_owned().await
    }

    pub(crate) async fn issue_session_token(&self, auth: SessionAuth) -> String {
        let token = format!("flt_{}", Uuid::new_v4().simple());
        self.session_tokens
            .write()
            .await
            .insert(token.clone(), auth);
        token
    }

    async fn try_resume_recent_thread(
        self: &Arc<Self>,
        agent_id: &AgentId,
        trimmed: &str,
    ) -> Result<(Option<SessionRecord>, Option<String>)> {
        let cfg = self.config();
        let idle_secs =
            i64::try_from(cfg.conversation_idle_minutes.saturating_mul(60)).unwrap_or(43_200);
        let Some(prev) = self
            .db
            .list_sessions(Some(agent_id.clone()), 10)
            .await?
            .into_iter()
            .find(|s| s.routine_id.is_none())
        else {
            return Ok((None, None));
        };
        let is_recent = prev
            .finished_at
            .is_some_and(|t| (Utc::now() - t).num_seconds() <= idle_secs);
        let workdir_exists = tokio::fs::metadata(&prev.workdir).await.is_ok();
        if prev.status.is_resumable()
            && !prev.status.is_failure()
            && prev.native_session_id.is_some()
            && is_recent
            && workdir_exists
        {
            match self
                .resume_session_internal(
                    &prev.id,
                    trimmed,
                    SessionEventKind::User {
                        text: trimmed.to_owned(),
                    },
                )
                .await
            {
                Ok(resumed) => return Ok((Some(resumed), None)),
                Err(FleetError::Conflict(_) | FleetError::Workspace(_)) => return Ok((None, None)),
                Err(err) => return Err(err),
            }
        }
        let reset_reason = if prev.finished_at.is_some() && !is_recent {
            Some(format!(
                "Previous session was idle for over {}m; started a fresh thread with memory.",
                cfg.conversation_idle_minutes
            ))
        } else if !workdir_exists && prev.native_session_id.is_some() {
            Some(
                "Previous workspace was cleaned up; started a fresh thread with memory.".to_owned(),
            )
        } else {
            None
        };
        Ok((None, reset_reason))
    }

    async fn check_session_quota(&self, session_id: &SessionId, kind: QuotaKind) -> Result<()> {
        let mut map = self.session_quotas.lock().await;
        let q = map.entry(session_id.clone()).or_default();
        let (counter, limit, label) = match kind {
            QuotaKind::Notify => (&mut q.notifications, MAX_NOTIF_PER_SESSION, "notifications"),
            QuotaKind::Ask => (&mut q.asks, MAX_ASK_PER_SESSION, "questions"),
            QuotaKind::Metric => (&mut q.metrics, MAX_METRICS_PER_SESSION, "metrics"),
            QuotaKind::Artifact => (&mut q.artifacts, MAX_ARTIFACTS_PER_SESSION, "artifacts"),
        };
        if *counter >= limit {
            return Err(FleetError::Forbidden(format!(
                "session exceeded per-session quota of {limit} {label}"
            )));
        }
        *counter += 1;
        Ok(())
    }

    pub(crate) async fn deliver_question_outbound(
        &self,
        question_id: &QuestionId,
        agent_id: Option<&AgentId>,
        body: &str,
        options: &[String],
    ) {
        if let Some(outbound) = &self.outbound {
            match outbound
                .send_question(question_id, agent_id, body, options)
                .await
            {
                Ok(Some(ext_id)) => {
                    self.report_telegram_delivery_ok();
                    let _ = self
                        .db
                        .set_question_external_id(question_id.clone(), ext_id)
                        .await;
                }
                Ok(None) => {
                    self.report_telegram_delivery_ok();
                }
                Err(err) => {
                    let err_str = err.to_string();
                    tracing::warn!(error = %err_str, "outbound question delivery failed");
                    self.report_telegram_delivery_failure(&err_str);
                }
            }
        } else if self.config().telegram.enabled {
            self.report_telegram_delivery_failure(
                "Telegram enabled in config.toml but client is unavailable (check secrets.toml)",
            );
        }
        if self.config().macos_notifications {
            let title =
                agent_id.map_or_else(|| "fleet question".to_owned(), |a| format!("fleet · {a}"));
            macos::send_notification(&title, body).await;
        }
    }
}

pub(crate) const fn should_force_macos_fallback(
    source: NotificationSource,
    delivery_status: DeliveryStatus,
) -> bool {
    matches!(delivery_status, DeliveryStatus::Failed)
        && matches!(
            source,
            NotificationSource::Daemon | NotificationSource::Watchdog
        )
}

#[derive(Debug, Clone, Copy)]
enum QuotaKind {
    Notify,
    Ask,
    Metric,
    Artifact,
}

/// Whether `calibrate_agent` computes only or applies the suggested guardrails to disk.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CalibrationMode {
    DryRun,
    Apply,
}

pub(crate) fn format_answer_resume_prompt(question: &str, answer: &str) -> String {
    format!(
        "The user answered your question.\n\nQuestion: {question}\nAnswer: {answer}\n\nContinue the task using this answer."
    )
}

fn format_handoff_prompt(mode: HandoffMode, brief: &str) -> String {
    match mode {
        HandoffMode::Send => format!(
            "Handoff mode: SEND (autonomous execution).\n\
             Complete the task below end-to-end and finish with a concise plain-English status report.\n\n\
             {brief}"
        ),
        HandoffMode::Ask => format!(
            "Handoff mode: ASK (read-only research & Q&A).\n\
             Investigate without modifying files, answer concisely, and cite exact files/lines.\n\n\
             {brief}"
        ),
        HandoffMode::Design => format!(
            "Handoff mode: DESIGN (interactive alignment then implementation).\n\
             Before writing code, resolve any open product or architectural decisions one at a time via `fleet ask`.\n\
             Once aligned, implement and finish with a concise status report.\n\n\
             {brief}"
        ),
    }
}

fn acquire_instance_lock(home: &std::path::Path) -> Result<std::fs::File> {
    let lock_path = home.join("daemon.lock");
    let mut opts = std::fs::OpenOptions::new();
    opts.create(true).read(true).write(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600).custom_flags(libc::O_NOFOLLOW);
    }
    let file = opts
        .open(&lock_path)
        .map_err(|e| FleetError::io(format!("opening {}", lock_path.display()), e))?;
    match file.try_lock() {
        Ok(()) => Ok(file),
        Err(std::fs::TryLockError::WouldBlock) => Err(FleetError::Conflict(format!(
            "another fleet daemon already holds {}",
            lock_path.display()
        ))),
        Err(std::fs::TryLockError::Error(err)) => Err(FleetError::io(
            format!("locking {}", lock_path.display()),
            err,
        )),
    }
}

#[cfg(test)]
mod tests {
    use fleet_core::agent::{AgentTemplate, HarnessKind};
    use fleet_core::config::{FleetConfig, FleetPaths};

    use super::*;

    #[tokio::test]
    async fn service_send_message_resumes_recent_thread_and_calibrates_and_records_metrics() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let id = AgentId::new("helper").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

        let md = "---\nname: helper\ndescription: Helper\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SESSION_ID=native-1\"\necho \"FLEET_SUMMARY=ok\"\n";
        svc.update_agent_source(&Caller::Operator, &id, md)
            .await
            .unwrap();

        let s1 = svc
            .send_message(&Caller::Operator, &id, "first hello", None)
            .await
            .unwrap();
        let s1_done = svc.wait_for_session(&s1.id).await.unwrap();
        assert_eq!(s1_done.status, SessionStatus::Completed);

        // Second message within idle window resumes the same session.
        let s2 = svc
            .send_message(&Caller::Operator, &id, "follow up", None)
            .await
            .unwrap();
        assert_eq!(s2.id, s1.id);
        let s2_done = svc.wait_for_session(&s2.id).await.unwrap();
        assert_eq!(s2_done.status, SessionStatus::Completed);

        // Calibrate (dry run + apply) succeeds on completed session.
        let dry = svc
            .calibrate_agent(&Caller::Operator, &id, CalibrationMode::DryRun)
            .await
            .unwrap();
        assert!(dry.sample_sessions >= 1);
        svc.calibrate_agent(&Caller::Operator, &id, CalibrationMode::Apply)
            .await
            .unwrap();

        // Cancel on already-completed session is a safe no-op returning Completed.
        let still_done = svc
            .cancel_session(&Caller::Operator, s1.id.as_str())
            .await
            .unwrap();
        assert_eq!(still_done.status, SessionStatus::Completed);

        // Metric, notification, detail, and conversation queries all work end-to-end.
        svc.record_metric(
            &Caller::Operator,
            Some(id.clone()),
            "latency_ms",
            42.0,
            Some("ms".to_owned()),
            None,
        )
        .await
        .unwrap();
        svc.notify(&Caller::Operator, Some(id.clone()), "ready")
            .await
            .unwrap();
        let detail = svc.get_agent_detail(&id).await.unwrap();
        assert_eq!(detail.sessions.len(), 1);
        let conv = svc.get_conversation(&id, 5).await.unwrap();
        assert_eq!(conv.len(), 1);

        // Artifact validation and persistence.
        assert!(
            svc.add_artifact(&Caller::Operator, "pr", "PR #1", "https://example.com/1")
                .await
                .is_err()
        );
        let agent_caller = Caller::Agent(fleet_core::caller::SessionAuth {
            session_id: s1.id.clone(),
            agent_id: id.clone(),
            capabilities: vec![fleet_core::agent::AgentCapability::ManageSchedules],
        });
        assert!(
            svc.add_artifact(&agent_caller, "   ", "PR #1", "https://example.com/1")
                .await
                .is_err()
        );
        assert!(
            svc.add_artifact(&agent_caller, "pr", "   ", "https://example.com/1")
                .await
                .is_err()
        );
        let art = svc
            .add_artifact(&agent_caller, "pr", "PR #1", "https://example.com/1")
            .await
            .unwrap();
        assert_eq!(art.kind, "pr");
        let arts = svc.list_artifacts(s1.id.as_str()).await.unwrap();
        assert_eq!(arts.len(), 1);

        // One-shot schedule cancellation enforces cross-agent dispatch capability.
        let other_id = AgentId::new("other-agent").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: other_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
        let own_os = svc
            .add_one_shot(
                &Caller::Operator,
                id.clone(),
                None,
                Utc::now() + chrono::Duration::hours(1),
                None,
            )
            .await
            .unwrap();
        let other_os = svc
            .add_one_shot(
                &Caller::Operator,
                other_id.clone(),
                None,
                Utc::now() + chrono::Duration::hours(1),
                None,
            )
            .await
            .unwrap();
        assert!(
            svc.cancel_one_shot(&agent_caller, &other_os.id)
                .await
                .is_err()
        );
        assert!(
            svc.cancel_one_shot(&agent_caller, &own_os.id)
                .await
                .unwrap()
        );
        assert!(
            svc.cancel_one_shot(&Caller::Operator, &other_os.id)
                .await
                .unwrap()
        );
        assert!(
            !svc.cancel_one_shot(&Caller::Operator, &other_os.id)
                .await
                .unwrap()
        );
    }

    #[tokio::test]
    async fn workspace_agent_and_ops_manage_routines_with_scope_and_permission_guards() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let gs = AgentId::new("gs").unwrap();
        let fleet_ws = AgentId::new("fleet-ws").unwrap();
        let ops = AgentId::new("ops").unwrap();
        for (name, template, repo) in [
            (
                &gs,
                AgentTemplate::Workspace,
                Some(tmp.path().display().to_string()),
            ),
            (
                &fleet_ws,
                AgentTemplate::Workspace,
                Some(tmp.path().display().to_string()),
            ),
            (&ops, AgentTemplate::Ops, None),
        ] {
            svc.create_agent(
                &Caller::Operator,
                CreateAgentInput {
                    name: name.clone(),
                    template,
                    harness: Some(HarnessKind::Script),
                    repo,
                    description: None,
                    workspace: Some(WorkspacePolicy::Readonly),
                    delivery: Some(DeliveryPolicy::Report),
                    post_check: None,
                },
            )
            .await
            .unwrap();
        }

        let gs_caller = Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: gs.clone(),
            capabilities: Vec::new(),
        });
        let ops_caller = Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: ops.clone(),
            capabilities: vec![
                fleet_core::agent::AgentCapability::DispatchAgents,
                fleet_core::agent::AgentCapability::ManageSchedules,
                fleet_core::agent::AgentCapability::WriteSharedMemory,
            ],
        });

        let r_id = RoutineId::new("perf").unwrap();
        // Workspace agent can create, edit, pause/unpause, and trigger its OWN routine.
        let created = svc
            .create_routine(
                &gs_caller,
                &gs,
                CreateRoutineInput {
                    name: r_id.clone(),
                    template: RoutineTemplate::PerfMonitor,
                    schedule: Some("0 7 * * *".to_owned()),
                    description: None,
                    instructions: Some("echo \"FLEET_SUMMARY=perf ok\"\n".to_owned()),
                },
            )
            .await
            .unwrap();
        assert_eq!(created.meta.name, r_id);
        assert_eq!(created.meta.schedule.as_deref(), Some("0 7 * * *"));

        // Workspace agent CANNOT create or touch another workspace's routines.
        assert!(matches!(
            svc.create_routine(
                &gs_caller,
                &fleet_ws,
                CreateRoutineInput {
                    name: r_id.clone(),
                    template: RoutineTemplate::Default,
                    schedule: None,
                    description: None,
                    instructions: Some("echo hi".to_owned()),
                },
            )
            .await,
            Err(FleetError::Forbidden(_))
        ));

        // `ops` CAN create and manage routines on any workspace agent.
        let ops_created = svc
            .create_routine(
                &ops_caller,
                &fleet_ws,
                CreateRoutineInput {
                    name: r_id.clone(),
                    template: RoutineTemplate::Default,
                    schedule: None,
                    description: Some("Created by ops".to_owned()),
                    instructions: Some("echo \"FLEET_SUMMARY=ops routine ok\"\n".to_owned()),
                },
            )
            .await
            .unwrap();
        assert_eq!(ops_created.meta.name, r_id);

        // Self-trigger runs the routine session tagged with `routine_id`.
        let sess = svc
            .trigger_routine(&gs_caller, &gs, &r_id, TriggerKind::Manual, None)
            .await
            .unwrap();
        assert_eq!(sess.routine_id.as_ref(), Some(&r_id));
        let done = svc.wait_for_session(&sess.id).await.unwrap();
        assert_eq!(done.status, SessionStatus::Completed);

        // Self-scoped source read/edit.
        let (_, r_src) = svc
            .get_routine_source(&gs_caller, &gs, &r_id)
            .await
            .unwrap();
        let edited_src = r_src.replace("perf ok", "perf updated");
        svc.update_routine_source(&gs_caller, &gs, &r_id, &edited_src)
            .await
            .unwrap();

        // Routine pause / unpause + summary visibility.
        svc.set_paused(&gs_caller, &gs, Some(&r_id), PauseAction::Pause)
            .await
            .unwrap();
        let detail = svc.get_agent_detail(&gs).await.unwrap();
        assert_eq!(detail.summary.kind, AgentKind::Workspace);
        assert_eq!(detail.summary.routines.len(), 1);
        assert!(
            detail.summary.routines[0]
                .runtime
                .schedule_state
                .is_paused()
        );

        svc.set_paused(&gs_caller, &gs, Some(&r_id), PauseAction::Unpause)
            .await
            .unwrap();

        // Routine delete removes file + runtime row.
        svc.delete_routine(&gs_caller, &gs, &r_id).await.unwrap();
        assert!(
            svc.get_agent_detail(&gs)
                .await
                .unwrap()
                .summary
                .routines
                .is_empty()
        );
    }
}
