use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::{Arc, RwLock as StdRwLock};
use std::time::Duration;

use anyhow::{Context, Result, bail};
use tokio::sync::{Mutex, Notify, OwnedMutexGuard, RwLock, mpsc, oneshot, watch};

use crate::channel::ChannelHub;
use crate::config::{FleetConfig, FleetPaths, SecretsStore, expand_tilde};
use crate::db::{Database, FinishRunUpdate, NewRun};
use crate::domain::{
    DashboardEvent, DeliveryPolicy, JobDef, NotifyPolicy, OverlapPolicy, ResolvedWorkspaceMode,
    RunRecord, RunStatus, TriggerKind, WorkspacePolicy,
};
use crate::harness::{RunSpec, UsageAccounting, adapter_for};
use crate::jobs;
use crate::process::{
    ControlSignal, OutputLine, ProcessSpec, StopReason, run_shell_check, run_supervised,
};
use crate::workspace::{AcquireWorkspaceRequest, WorkspaceLease, WorkspaceManager};

/// Scoped authorization token granted to a running job process.
#[derive(Debug, Clone)]
pub struct ScopedRunAuth {
    pub run_id: String,
    pub job_name: String,
}

/// How a new session was opened: shown as the first entry of its conversation.
#[derive(Debug, Clone, Default)]
pub struct SessionOpening {
    /// What the human said, when a message opened this session.
    pub message: Option<String>,
    /// Why the previous thread of this conversation ended (shown on the reset marker).
    pub reset_reason: Option<String>,
}

impl SessionOpening {
    #[must_use]
    pub fn message(text: &str) -> Self {
        Self {
            message: Some(text.to_owned()),
            reset_reason: None,
        }
    }
}

/// Result returned to `fleet ask` CLI.
#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum AskOutcome {
    Answered { message_id: String, answer: String },
    Parked { message_id: String },
}

#[derive(Debug)]
struct ActiveRunHandle {
    control_tx: watch::Sender<ControlSignal>,
    done: Arc<Notify>,
}

/// Core orchestration engine shared by IPC, Scheduler, Web UI, and Telegram.
pub struct Runner {
    paths: FleetPaths,
    config: StdRwLock<FleetConfig>,
    db: Database,
    channels: ChannelHub,
    workspaces: WorkspaceManager,
    active_runs: Mutex<HashMap<String, ActiveRunHandle>>,
    job_queues: Mutex<HashMap<String, Arc<Mutex<()>>>>,
    run_tokens: RwLock<HashMap<String, ScopedRunAuth>>,
    active_pgids: RwLock<HashMap<i32, ScopedRunAuth>>,
}

impl std::fmt::Debug for Runner {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Runner")
            .field("paths", &self.paths)
            .finish_non_exhaustive()
    }
}

impl Runner {
    #[must_use]
    pub fn new(
        paths: FleetPaths,
        config: FleetConfig,
        db: Database,
        channels: ChannelHub,
    ) -> Self {
        Self {
            paths,
            config: StdRwLock::new(config),
            db,
            channels,
            workspaces: WorkspaceManager::new(),
            active_runs: Mutex::new(HashMap::new()),
            job_queues: Mutex::new(HashMap::new()),
            run_tokens: RwLock::new(HashMap::new()),
            active_pgids: RwLock::new(HashMap::new()),
        }
    }

    #[must_use]
    pub const fn paths(&self) -> &FleetPaths {
        &self.paths
    }

    #[must_use]
    pub const fn db(&self) -> &Database {
        &self.db
    }

    #[must_use]
    pub const fn channels(&self) -> &ChannelHub {
        &self.channels
    }

    #[must_use]
    pub const fn workspaces(&self) -> &WorkspaceManager {
        &self.workspaces
    }

    #[must_use]
    pub fn config(&self) -> FleetConfig {
        match self.config.read() {
            Ok(guard) => guard.clone(),
            Err(poisoned) => poisoned.into_inner().clone(),
        }
    }

    pub fn reload_config(&self) -> Result<FleetConfig> {
        let loaded = FleetConfig::load(&self.paths.config_file)?;
        let mut guard = match self.config.write() {
            Ok(g) => g,
            Err(poisoned) => poisoned.into_inner(),
        };
        *guard = loaded.clone();
        Ok(loaded)
    }

    pub async fn validate_run_token(&self, token: &str) -> Option<ScopedRunAuth> {
        let guard = self.run_tokens.read().await;
        guard.get(token).cloned()
    }

    /// Look up an active run by its kernel-verified child process group ID (PGID).
    pub async fn lookup_run_by_pgid(&self, pgid: i32) -> Option<ScopedRunAuth> {
        let guard = self.active_pgids.read().await;
        guard.get(&pgid).cloned()
    }

    async fn acquire_job_queue_slot(&self, job_name: &str) -> OwnedMutexGuard<()> {
        let mutex = {
            let mut map = self.job_queues.lock().await;
            Arc::clone(
                map.entry(job_name.to_owned())
                    .or_insert_with(|| Arc::new(Mutex::new(()))),
            )
        };
        mutex.lock_owned().await
    }

    pub async fn active_run_ids(&self) -> Vec<String> {
        let guard = self.active_runs.lock().await;
        guard.keys().cloned().collect()
    }

    /// Trigger a new run for `job_name` asynchronously and return the created `RunRecord`.
    pub async fn trigger_job(
        self: &Arc<Self>,
        job_name: &str,
        trigger: TriggerKind,
        prompt_override: Option<String>,
    ) -> Result<RunRecord> {
        let job = jobs::load_job_by_name(&self.paths.jobs_dir, job_name)?;
        let prompt = prompt_override.unwrap_or_else(|| job.prompt.clone());
        self.enqueue_job_run(job, trigger, prompt, SessionOpening::default())
            .await
    }

    /// Start a fresh session of `job_name` opened by a human message. The message is the
    /// prompt; the job's standing instructions and the briefing ride along as context.
    pub async fn start_session_with_message(
        self: &Arc<Self>,
        job_name: &str,
        text: &str,
        opening: SessionOpening,
    ) -> Result<RunRecord> {
        let job = jobs::load_job_by_name(&self.paths.jobs_dir, job_name)?;
        self.enqueue_job_run(job, TriggerKind::Message, text.to_owned(), opening)
            .await
    }

    /// Send a human message to an agent. Repo agents get a new handoff session; job agents
    /// continue their latest session when it is idle and recent, or start a parallel one.
    pub async fn message_agent(
        self: &Arc<Self>,
        agent: &str,
        text: &str,
        mode: Option<crate::domain::HandoffMode>,
    ) -> Result<RunRecord> {
        if text.trim().is_empty() {
            bail!("message cannot be empty");
        }
        let cfg = self.config();
        if agent == cfg.telegram.concierge_job {
            return crate::concierge::converse(self, text).await;
        }
        if jobs::load_job_by_name(&self.paths.jobs_dir, agent).is_err() {
            return self
                .trigger_handoff(crate::domain::HandoffRequest {
                    workspace: agent.to_owned(),
                    mode: mode.unwrap_or_default(),
                    prompt: text.to_owned(),
                    harness: None,
                    model: None,
                    workspace_mode: None,
                    delivery: None,
                })
                .await;
        }
        let idle_secs = i64::try_from(cfg.telegram.concierge_idle_minutes.saturating_mul(60))
            .unwrap_or(43_200);
        let latest = self.db.list_runs(Some(agent), 1)?.into_iter().next();
        if let Some(prev) = latest
            && prev.status.is_resumable()
            && prev.native_session_id.is_some()
            && prev
                .finished_at
                .is_some_and(|t| (chrono::Utc::now() - t).num_seconds() <= idle_secs)
        {
            return self.resume_run_as(&prev.id, text, "user", text, None).await;
        }
        self.start_session_with_message(agent, text, SessionOpening::message(text))
            .await
    }

    /// Launch a one-off handoff (`send`, `ask`, or `design`) against a registered workspace.
    pub async fn trigger_handoff(
        self: &Arc<Self>,
        req: crate::domain::HandoffRequest,
    ) -> Result<RunRecord> {
        if req.prompt.trim().is_empty() {
            bail!("handoff prompt cannot be empty");
        }
        let registry = crate::workspaces::WorkspaceRegistry::load(&self.paths.workspaces_file)?;
        let ws = registry
            .get(&req.workspace)
            .with_context(|| {
                format!(
                    "workspace '{}' is not registered (register it with `fleet workspace add {} <path>`)",
                    req.workspace, req.workspace
                )
            })?
            .clone();
        let cfg = self.config();
        // Workspace memory reaches the session through the briefing, not the prompt.
        let (job, prompt) =
            crate::workspaces::build_handoff_job(&ws, &req, cfg.default_harness, None);
        self.enqueue_job_run(
            job,
            TriggerKind::Handoff,
            prompt,
            SessionOpening::message(&req.prompt),
        )
        .await
    }

    async fn enqueue_job_run(
        self: &Arc<Self>,
        job: JobDef,
        trigger: TriggerKind,
        prompt: String,
        opening: SessionOpening,
    ) -> Result<RunRecord> {
        // Enforce overlap policy for scheduled/automatic triggers. A human message always gets
        // its own parallel session instead of being skipped, queued, or cancelling work.
        let active = if trigger == TriggerKind::Message {
            Vec::new()
        } else {
            self.db.list_active_runs_for_job(&job.meta.name)?
        };
        if !active.is_empty() {
            match job.meta.overlap {
                OverlapPolicy::Skip if matches!(trigger, TriggerKind::Schedule) => {
                    bail!(
                        "job '{}' already has {} active run(s); skipped per overlap=skip",
                        job.meta.name,
                        active.len()
                    );
                }
                OverlapPolicy::CancelPrevious => {
                    for prev in &active {
                        let _ = self.cancel_run(&prev.id).await;
                    }
                }
                OverlapPolicy::Skip | OverlapPolicy::Queue | OverlapPolicy::Allow => {}
            }
        }

        let run_id = uuid::Uuid::new_v4().to_string();
        let run_dir = self.paths.runs_dir.join(&run_id);
        let log_path = run_dir.join("raw.log");
        let initial_workdir = resolve_repo_path(job.meta.repo.as_deref())?
            .map_or_else(|| self.paths.home.display().to_string(), |p| p.display().to_string());

        let initial_mode = match job.meta.workspace {
            WorkspacePolicy::Lane => ResolvedWorkspaceMode::Lane,
            WorkspacePolicy::Main => ResolvedWorkspaceMode::Main,
            WorkspacePolicy::Readonly | WorkspacePolicy::Auto => ResolvedWorkspaceMode::Readonly,
        };

        let record = self.db.insert_run(&NewRun {
            id: run_id.clone(),
            job_name: job.meta.name.clone(),
            trigger,
            status: RunStatus::Queued,
            harness: job.meta.harness,
            model: job.meta.model.clone(),
            workdir: initial_workdir,
            lane_branch: None,
            workspace_mode: initial_mode,
            prompt: prompt.clone(),
            log_path: log_path.display().to_string(),
        })?;

        match &opening.message {
            Some(text) => {
                let _ = self.db.append_event(&run_id, "user", Some(text), None);
            }
            None => {
                let payload = serde_json::json!({ "trigger": trigger.as_str() }).to_string();
                let _ = self
                    .db
                    .append_event(&run_id, "trigger", Some(&prompt), Some(&payload));
            }
        }

        self.channels.emit_dashboard(DashboardEvent::RunUpdated {
            run_id: record.id.clone(),
            job_name: record.job_name.clone(),
            status: record.status,
        });

        let (control_tx, control_rx) = watch::channel(ControlSignal::Running);
        let done = Arc::new(Notify::new());
        {
            let mut map = self.active_runs.lock().await;
            map.insert(
                run_id.clone(),
                ActiveRunHandle {
                    control_tx: control_tx.clone(),
                    done: Arc::clone(&done),
                },
            );
        }

        let runner = Arc::clone(self);
        let queued = QueuedNewRun {
            run_id,
            job,
            trigger,
            prompt,
            opening,
            log_path,
        };
        tokio::spawn(async move {
            runner
                .execute_new_run(queued, control_tx, control_rx, done)
                .await;
        });

        Ok(record)
    }

    /// Resume an existing run (parked on `fleet ask`, completed, failed, or interrupted).
    pub async fn resume_run(
        self: &Arc<Self>,
        id_or_prefix: &str,
        followup_prompt: &str,
    ) -> Result<RunRecord> {
        self.resume_run_as(id_or_prefix, followup_prompt, "resume", followup_prompt, None)
            .await
    }

    /// Resume a run, recording the follow-up in its conversation as `event_kind`/`event_text`
    /// (e.g. the bare answer to a question rather than the full prompt sent to the harness).
    pub async fn resume_run_as(
        self: &Arc<Self>,
        id_or_prefix: &str,
        followup_prompt: &str,
        event_kind: &str,
        event_text: &str,
        event_payload: Option<&serde_json::Value>,
    ) -> Result<RunRecord> {
        let existing = self.db.resolve_run(id_or_prefix)?;
        if !existing.status.is_resumable() {
            bail!(
                "run '{}' is currently '{}' and cannot be resumed",
                existing.id,
                existing.status
            );
        }

        let job = jobs::load_job_by_name(&self.paths.jobs_dir, &existing.job_name)
            .unwrap_or_else(|_| fallback_job_from_run(&existing, &self.paths.jobs_dir));

        let run_id = existing.id.clone();
        let (control_tx, control_rx) = watch::channel(ControlSignal::Running);
        let done = Arc::new(Notify::new());
        {
            let mut map = self.active_runs.lock().await;
            if map.contains_key(&run_id) {
                bail!("run '{run_id}' is already executing");
            }
            map.insert(
                run_id.clone(),
                ActiveRunHandle {
                    control_tx: control_tx.clone(),
                    done: Arc::clone(&done),
                },
            );
        }

        self.db.mark_run_started(
            &run_id,
            &existing.workdir,
            existing.lane_branch.as_deref(),
            existing.workspace_mode,
        )?;
        let payload = event_payload.map(ToString::to_string);
        let _ = self
            .db
            .append_event(&run_id, event_kind, Some(event_text), payload.as_deref());
        self.channels.emit_dashboard(DashboardEvent::RunUpdated {
            run_id: run_id.clone(),
            job_name: existing.job_name.clone(),
            status: RunStatus::Running,
        });

        let runner = Arc::clone(self);
        let prompt = followup_prompt.to_owned();
        let existing_clone = existing.clone();
        tokio::spawn(async move {
            runner
                .execute_resume_run(existing_clone, job, prompt, control_tx, control_rx, done)
                .await;
        });

        self.db
            .get_run(&run_id)?
            .with_context(|| format!("run '{run_id}' missing after resume"))
    }

    /// Wait until an active run finishes (or return immediately if it is already inactive).
    pub async fn wait_for_run(&self, run_id: &str) -> Result<RunRecord> {
        let notify = {
            let map = self.active_runs.lock().await;
            map.get(run_id).map(|h| Arc::clone(&h.done))
        };
        if let Some(n) = notify {
            n.notified().await;
        }
        self.db
            .get_run(run_id)?
            .with_context(|| format!("run '{run_id}' not found"))
    }

    /// Cancel an active run (kills the entire harness process group).
    pub async fn cancel_run(&self, id_or_prefix: &str) -> Result<RunRecord> {
        let run = self.db.resolve_run(id_or_prefix)?;
        let maybe_tx = {
            let map = self.active_runs.lock().await;
            map.get(&run.id).map(|h| h.control_tx.clone())
        };
        if let Some(tx) = maybe_tx {
            let _ = tx.send(ControlSignal::Cancel);
        } else if run.status.is_active() {
            self.db
                .update_run_status(&run.id, RunStatus::Cancelled, Some("cancelled by user"))?;
            self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                run_id: run.id.clone(),
                job_name: run.job_name.clone(),
                status: RunStatus::Cancelled,
            });
        }
        self.db
            .get_run(&run.id)?
            .with_context(|| format!("run '{}' missing", run.id))
    }

    /// Called when an agent invokes `fleet ask` inside a run.
    /// Waits briefly for an inline answer; if none arrives, parks the run in `waiting_for_human`.
    pub async fn ask_from_run(
        &self,
        run_id: Option<&str>,
        job_name: Option<&str>,
        body: &str,
        options: &[String],
        wait_secs_override: Option<u64>,
    ) -> Result<AskOutcome> {
        let (msg, rx) = self.channels.ask(run_id, job_name, body, options).await?;
        let wait_secs = wait_secs_override.unwrap_or_else(|| self.config().ask_inline_wait_secs);

        if wait_secs > 0
            && let Ok(Ok(answer)) = tokio::time::timeout(Duration::from_secs(wait_secs), rx).await
        {
            return Ok(AskOutcome::Answered {
                message_id: msg.id,
                answer,
            });
        }

        self.channels.drop_inline_waiter(&msg.id).await;

        if let Some(rid) = run_id {
            let grace_secs = job_name
                .and_then(|jn| jobs::load_job_by_name(&self.paths.jobs_dir, jn).ok())
                .map_or(20, |j| j.meta.guardrails.ask_park_grace_secs);
            let _ = self
                .db
                .update_run_status(rid, RunStatus::WaitingForHuman, None);
            self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                run_id: rid.to_owned(),
                job_name: job_name.unwrap_or("unknown").to_owned(),
                status: RunStatus::WaitingForHuman,
            });
            let maybe_tx = {
                let map = self.active_runs.lock().await;
                map.get(rid).map(|h| h.control_tx.clone())
            };
            if let Some(tx) = maybe_tx {
                let _ = tx.send(ControlSignal::ParkForHuman { grace_secs });
            }
        }

        Ok(AskOutcome::Parked { message_id: msg.id })
    }

    /// Answer a pending `fleet ask` message (from Dashboard, CLI, or Telegram).
    /// If the run was already parked, automatically resumes it with the answer.
    pub async fn answer_question(
        self: &Arc<Self>,
        message_id: &str,
        answer: &str,
    ) -> Result<Option<RunRecord>> {
        let (msg, delivered_inline) = self.channels.deliver_answer(message_id, answer).await?;
        if delivered_inline {
            return Ok(None);
        }
        let Some(run_id) = msg.run_id else {
            return Ok(None);
        };
        let Some(run) = self.db.get_run(&run_id)? else {
            return Ok(None);
        };
        if run.status == RunStatus::WaitingForHuman {
            // Wait briefly if the parked process is still winding down inside its grace window.
            let done_notify = {
                let map = self.active_runs.lock().await;
                map.get(&run_id).map(|h| Arc::clone(&h.done))
            };
            if let Some(n) = done_notify {
                let _ = tokio::time::timeout(Duration::from_secs(30), n.notified()).await;
            }
            let prompt = format!(
                "The user answered your question.\n\nQuestion: {}\nAnswer: {}\n\nContinue the task using this answer.",
                msg.body, answer
            );
            let payload = serde_json::json!({ "question": msg.body, "message_id": msg.id });
            let resumed = self
                .resume_run_as(&run_id, &prompt, "answer", answer, Some(&payload))
                .await?;
            return Ok(Some(resumed));
        }
        Ok(None)
    }

    async fn execute_new_run(
        self: Arc<Self>,
        queued: QueuedNewRun,
        control_tx: watch::Sender<ControlSignal>,
        mut control_rx: watch::Receiver<ControlSignal>,
        done: Arc<Notify>,
    ) {
        let QueuedNewRun {
            run_id,
            job,
            trigger,
            prompt,
            opening,
            log_path,
        } = queued;
        // Real per-job serialization when overlap=queue (and while waiting, honor cancellation).
        let _queue_guard = if job.meta.overlap == OverlapPolicy::Queue
            && trigger != TriggerKind::Message
        {
            let acquire = self.acquire_job_queue_slot(&job.meta.name);
            tokio::select! {
                guard = acquire => Some(guard),
                _ = control_rx.changed() => {
                    if matches!(*control_rx.borrow(), ControlSignal::Cancel) {
                        let _ = self.db.update_run_status(
                            &run_id,
                            RunStatus::Cancelled,
                            Some("cancelled while queued"),
                        );
                        self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                            run_id: run_id.clone(),
                            job_name: job.meta.name.clone(),
                            status: RunStatus::Cancelled,
                        });
                        self.cleanup_active(&run_id, &done).await;
                        return;
                    }
                    Some(self.acquire_job_queue_slot(&job.meta.name).await)
                }
            }
        } else {
            None
        };

        let result = self
            .run_pipeline_new(
                NewSession {
                    run_id: &run_id,
                    job: &job,
                    trigger,
                    prompt: &prompt,
                    opening: &opening,
                    log_path: &log_path,
                },
                &control_tx,
                control_rx,
            )
            .await;

        if let Err(err) = result {
            let err_str = format!("{err:#}");
            tracing::error!(run_id = %run_id, job = %job.meta.name, error = %err_str, "run failed");
            let _ = self
                .db
                .update_run_status(&run_id, RunStatus::Failed, Some(&err_str));
            let _ = self.db.append_event(&run_id, "error", Some(&err_str), None);
            self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                run_id: run_id.clone(),
                job_name: job.meta.name.clone(),
                status: RunStatus::Failed,
            });
            self.record_circuit_outcome(&job, RunStatus::Failed, &run_id, Some(&err_str))
                .await;
        }

        self.cleanup_active(&run_id, &done).await;
    }

    async fn execute_resume_run(
        self: Arc<Self>,
        existing: RunRecord,
        job: JobDef,
        followup_prompt: String,
        control_tx: watch::Sender<ControlSignal>,
        control_rx: watch::Receiver<ControlSignal>,
        done: Arc<Notify>,
    ) {
        let run_id = existing.id.clone();
        let result = self
            .run_pipeline_resume(&existing, &job, &followup_prompt, &control_tx, control_rx)
            .await;

        if let Err(err) = result {
            let err_str = format!("{err:#}");
            tracing::error!(run_id = %run_id, job = %job.meta.name, error = %err_str, "resumed run failed");
            let _ = self
                .db
                .update_run_status(&run_id, RunStatus::Failed, Some(&err_str));
            let _ = self.db.append_event(&run_id, "error", Some(&err_str), None);
            self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                run_id: run_id.clone(),
                job_name: job.meta.name.clone(),
                status: RunStatus::Failed,
            });
        }

        self.cleanup_active(&run_id, &done).await;
    }

    async fn cleanup_active(&self, run_id: &str, done: &Notify) {
        {
            let mut map = self.active_runs.lock().await;
            map.remove(run_id);
        }
        {
            let mut tokens = self.run_tokens.write().await;
            tokens.retain(|_, v| v.run_id != run_id);
        }
        {
            let mut pgids = self.active_pgids.write().await;
            pgids.retain(|_, v| v.run_id != run_id);
        }
        done.notify_waiters();
    }

    async fn run_pipeline_new(
        &self,
        session: NewSession<'_>,
        control_tx: &watch::Sender<ControlSignal>,
        mut control_rx: watch::Receiver<ControlSignal>,
    ) -> Result<()> {
        let NewSession {
            run_id,
            job,
            trigger,
            prompt,
            opening,
            log_path,
        } = session;
        let cfg = self.config();
        let repo_path = resolve_repo_path(job.meta.repo.as_deref())?;
        let token = self.issue_run_token(run_id, &job.meta.name).await;

        // 1. Optional deterministic pre-check before allocating a lane or invoking an LLM.
        if let Some(pre_cmd) = &job.meta.pre_check {
            let check_dir = repo_path
                .as_deref()
                .unwrap_or(self.paths.home.as_path());
            let env = self.build_run_env(run_id, &job.meta.name, &token, job, None, &cfg)?;
            let (code, output) =
                run_shell_check(pre_cmd, check_dir, &env, Duration::from_secs(120)).await?;
            let _ = self
                .db
                .append_event(run_id, "pre_check", Some(&output), None);
            if code != 0 {
                let summary = if output.is_empty() {
                    format!("pre_check exited with {code}; skipped")
                } else {
                    format!("pre_check exited with {code}: {output}")
                };
                self.db.finish_run(
                    run_id,
                    &FinishRunUpdate {
                        status: RunStatus::Skipped,
                        native_session_id: None,
                        summary: Some(summary),
                        error: None,
                        exit_code: Some(code),
                        usage_accounting: UsageAccounting::Delta,
                        input_tokens: 0,
                        output_tokens: 0,
                        cost_usd: None,
                        turns: 0,
                        duration_ms: 0,
                        post_check_passed: None,
                        pr_url: None,
                    },
                )?;
                self.channels.emit_dashboard(DashboardEvent::RunUpdated {
                    run_id: run_id.to_owned(),
                    job_name: job.meta.name.clone(),
                    status: RunStatus::Skipped,
                });
                self.record_circuit_outcome(job, RunStatus::Skipped, run_id, None)
                    .await;
                return Ok(());
            }
        }

        // 2. Acquire workspace (lane with wait on exit 75 / main lock / readonly).
        let short_id = &run_id[..run_id.len().min(8)];
        let branch_name = format!("fleet-{}-{short_id}", job.meta.name);
        let lane_wait = Duration::from_secs(job.meta.guardrails.timeout_secs.min(600));
        let lease = self
            .workspaces
            .acquire(
                &AcquireWorkspaceRequest {
                    repo: repo_path.as_deref(),
                    fallback_workdir: &self.paths.home,
                    policy: job.meta.workspace,
                    delivery: job.meta.delivery,
                    branch_name: &branch_name,
                    daemon_path: cfg.daemon_path.as_deref(),
                    lane_wait_timeout: lane_wait,
                },
                &mut control_rx,
            )
            .await?;

        self.db.mark_run_started(
            run_id,
            &lease.workdir.display().to_string(),
            lease.lane_branch.as_deref(),
            lease.effective_mode,
        )?;
        self.channels.emit_dashboard(DashboardEvent::RunUpdated {
            run_id: run_id.to_owned(),
            job_name: job.meta.name.clone(),
            status: RunStatus::Running,
        });

        let mut runtime_context = self.build_runtime_context(job, &lease);
        if trigger == TriggerKind::Message {
            runtime_context.push_str(&format!(
                "\n\n## Your standing instructions\nThese define your role. The user has sent you a message; answer it, and only run the full routine below if they ask for it.\n\n{}",
                job.prompt.trim()
            ));
        }
        let agent = crate::agents::agent_for_job(&job.meta.name).to_owned();
        let kind = if agent == job.meta.name {
            crate::agents::AgentKind::Routine
        } else {
            crate::agents::AgentKind::Repo
        };
        let notes = crate::agents::notes_path(kind, &agent);
        match crate::agents::build_briefing(&self.db, &self.paths.memory_dir, &agent, &notes, run_id) {
            Ok(briefing) => {
                if !briefing.text.is_empty() {
                    runtime_context.push_str("\n\n");
                    runtime_context.push_str(&briefing.text);
                }
                let mut payload = serde_json::to_value(&briefing).unwrap_or_default();
                if let Some(reason) = &opening.reset_reason {
                    payload["reset_reason"] = serde_json::Value::String(reason.clone());
                }
                let summary = briefing_summary(&briefing);
                let _ = self.db.append_event(
                    run_id,
                    "briefing",
                    Some(&summary),
                    Some(&payload.to_string()),
                );
                self.channels.emit_dashboard(DashboardEvent::RunOutput {
                    run_id: run_id.to_owned(),
                    kind: "briefing".to_owned(),
                    text: summary,
                });
            }
            Err(err) => tracing::warn!(run_id, error = %format!("{err:#}"), "could not build session briefing"),
        }
        // The script harness runs its own instructions; a message reaches it as `FLEET_MESSAGE`.
        let harness_prompt = if job.meta.harness == crate::domain::HarnessKind::Script {
            job.prompt.clone()
        } else {
            prompt.to_owned()
        };
        let spec = RunSpec {
            prompt: harness_prompt,
            message: opening.message.clone(),
            workdir: lease.workdir.clone(),
            model: job.meta.model.clone(),
            effort: job.meta.effort.clone(),
            permissions: job.meta.permissions,
            max_budget_usd: job.meta.guardrails.max_budget_usd,
            extra_args: job.meta.extra_args.clone(),
            resume_session_id: None,
            runtime_context: Some(runtime_context),
        };

        self.run_harness_and_finalize(
            HarnessRunContext {
                run_id,
                job,
                lease: &lease,
                token: &token,
                cfg: &cfg,
                spec: &spec,
                log_path,
                control_tx,
            },
            control_rx,
        )
        .await
    }

    async fn run_pipeline_resume(
        &self,
        existing: &RunRecord,
        job: &JobDef,
        followup_prompt: &str,
        control_tx: &watch::Sender<ControlSignal>,
        control_rx: watch::Receiver<ControlSignal>,
    ) -> Result<()> {
        let cfg = self.config();
        let repo_path = resolve_repo_path(job.meta.repo.as_deref())?;
        let token = self.issue_run_token(&existing.id, &job.meta.name).await;
        let lease = self
            .workspaces
            .resume_lease(
                Path::new(&existing.workdir),
                repo_path.as_deref(),
                existing.lane_branch.as_deref(),
                existing.workspace_mode,
            )
            .await?;

        // For the shell script harness, re-run the job's script with the follow-up message in env.
        // For LLM harnesses, resume natively if we have a session ID or synthesize a handoff prompt.
        let (resume_session_id, effective_prompt, resume_context) =
            if job.meta.harness == crate::domain::HarnessKind::Script {
                (
                    existing.native_session_id.clone(),
                    job.prompt.clone(),
                    Some(followup_prompt.to_owned()),
                )
            } else {
                match &existing.native_session_id {
                    Some(sid) => (Some(sid.clone()), followup_prompt.to_owned(), None),
                    None => {
                        let prev = existing
                            .summary
                            .as_deref()
                            .unwrap_or("(no prior summary recorded)");
                        (
                            None,
                            format!(
                                "Continuing prior run {} of job '{}'.\n\nPrevious summary:\n{}\n\nFollow-up instruction:\n{}",
                                existing.id, existing.job_name, prev, followup_prompt
                            ),
                            None,
                        )
                    }
                }
            };

        let spec = RunSpec {
            prompt: effective_prompt,
            workdir: lease.workdir.clone(),
            model: existing.model.clone().or_else(|| job.meta.model.clone()),
            effort: job.meta.effort.clone(),
            permissions: job.meta.permissions,
            max_budget_usd: job.meta.guardrails.max_budget_usd,
            extra_args: job.meta.extra_args.clone(),
            resume_session_id,
            runtime_context: resume_context,
            message: Some(followup_prompt.to_owned()),
        };

        self.run_harness_and_finalize(
            HarnessRunContext {
                run_id: &existing.id,
                job,
                lease: &lease,
                token: &token,
                cfg: &cfg,
                spec: &spec,
                log_path: Path::new(&existing.log_path),
                control_tx,
            },
            control_rx,
        )
        .await
    }

    async fn run_harness_and_finalize(
        &self,
        ctx: HarnessRunContext<'_>,
        control_rx: watch::Receiver<ControlSignal>,
    ) -> Result<()> {
        let HarnessRunContext {
            run_id,
            job,
            lease,
            token,
            cfg,
            spec,
            log_path,
            control_tx,
        } = ctx;
        let adapter = adapter_for(job.meta.harness);
        let cmd_spec = adapter.build_headless(spec);
        let mut env = self.build_run_env(run_id, &job.meta.name, token, job, Some(lease), cfg)?;
        env.extend(cmd_spec.env);

        let proc_spec = ProcessSpec {
            program: cmd_spec.program,
            args: cmd_spec.args,
            workdir: lease.workdir.clone(),
            env: env.clone(),
            stdin_payload: cmd_spec.stdin_payload,
            timeout: Duration::from_secs(job.meta.guardrails.timeout_secs),
        };

        let (line_tx, mut line_rx) = mpsc::unbounded_channel::<OutputLine>();
        let db_clone = self.db.clone();
        let channels_clone = self.channels.clone();
        let run_id_owned = run_id.to_owned();
        let harness_kind = job.meta.harness;
        let max_turns = job.meta.guardrails.max_turns.map(i64::from);
        let max_budget_usd = job.meta.guardrails.max_budget_usd;
        let guardrail_tx = control_tx.clone();

        let parse_task = tokio::spawn(async move {
            let parser = adapter_for(harness_kind);
            let mut session_id: Option<String> = None;
            let mut last_summary: Option<String> = None;
            let mut last_stdout_lines: Vec<String> = Vec::new();
            let mut usage_accounting = UsageAccounting::Delta;
            let mut input_tokens: i64 = 0;
            let mut output_tokens: i64 = 0;
            let mut cost_usd: Option<f64> = None;
            let mut turns: i64 = 0;

            while let Some(item) = line_rx.recv().await {
                match item {
                    OutputLine::Stdout(line) => {
                        let parsed = parser.parse_stdout_line(&line);
                        if let Some(sid) = parsed.session_id {
                            session_id = Some(sid.clone());
                            let _ = db_clone.update_run_session(&run_id_owned, &sid);
                        }
                        if parsed.usage_accounting == UsageAccounting::Cumulative {
                            usage_accounting = UsageAccounting::Cumulative;
                            if parsed.input_tokens > 0 {
                                input_tokens = input_tokens.max(parsed.input_tokens);
                            }
                            if parsed.output_tokens > 0 {
                                output_tokens = output_tokens.max(parsed.output_tokens);
                            }
                            if parsed.turns > 0 {
                                turns = turns.max(parsed.turns);
                            }
                            if let Some(c) = parsed.cost_usd {
                                cost_usd = Some(c);
                            }
                        } else {
                            input_tokens += parsed.input_tokens;
                            output_tokens += parsed.output_tokens;
                            turns += parsed.turns;
                            if let Some(c) = parsed.cost_usd {
                                cost_usd = Some(cost_usd.unwrap_or(0.0) + c);
                            }
                        }

                        // Enforce max_turns & max_budget_usd live across all harnesses.
                        if let Some(limit) = max_turns
                            && turns > limit
                        {
                            let _ = guardrail_tx.send(ControlSignal::GuardrailExceeded(format!(
                                "run exceeded max_turns guardrail ({turns} > {limit})"
                            )));
                        }
                        if let (Some(limit), Some(spent)) = (max_budget_usd, cost_usd)
                            && spent > limit
                        {
                            let _ = guardrail_tx.send(ControlSignal::GuardrailExceeded(format!(
                                "run exceeded max_budget_usd guardrail (${spent:.3} > ${limit:.2})"
                            )));
                        }

                        if let Some(sum) = parsed.final_summary {
                            last_summary = Some(sum);
                        }
                        if !parsed.items.is_empty() {
                            if let Some(text) = &parsed.text
                                && !text.trim().is_empty()
                            {
                                if last_stdout_lines.len() >= 12 {
                                    last_stdout_lines.remove(0);
                                }
                                last_stdout_lines.push(text.clone());
                            }
                            for item in parsed.items {
                                let payload = item.payload.as_ref().map(ToString::to_string);
                                let _ = db_clone.append_event(
                                    &run_id_owned,
                                    &item.kind,
                                    item.text.as_deref(),
                                    payload.as_deref(),
                                );
                                channels_clone.emit_dashboard(DashboardEvent::RunOutput {
                                    run_id: run_id_owned.clone(),
                                    kind: item.kind,
                                    text: item.text.unwrap_or_default(),
                                });
                            }
                        } else if let Some(text) = parsed.text {
                            if !parsed.is_stream_delta && !text.trim().is_empty() {
                                if last_stdout_lines.len() >= 12 {
                                    last_stdout_lines.remove(0);
                                }
                                last_stdout_lines.push(text.clone());
                            }
                            let kind = parsed.event_kind.unwrap_or_else(|| "stdout".to_owned());
                            // Persist non-delta milestones to SQLite (full output stays in raw.log).
                            if !parsed.is_stream_delta {
                                let _ =
                                    db_clone.append_event(&run_id_owned, &kind, Some(&text), None);
                            }
                            channels_clone.emit_dashboard(DashboardEvent::RunOutput {
                                run_id: run_id_owned.clone(),
                                kind,
                                text,
                            });
                        }
                    }
                    OutputLine::Stderr(line) => {
                        let _ = db_clone.append_event(&run_id_owned, "stderr", Some(&line), None);
                        channels_clone.emit_dashboard(DashboardEvent::RunOutput {
                            run_id: run_id_owned.clone(),
                            kind: "stderr".to_owned(),
                            text: line,
                        });
                    }
                }
            }

            let summary = last_summary.or_else(|| {
                if last_stdout_lines.is_empty() {
                    None
                } else {
                    Some(last_stdout_lines.join("\n"))
                }
            });

            ParsedRunAggregate {
                session_id,
                summary,
                usage_accounting,
                input_tokens,
                output_tokens,
                cost_usd,
                turns,
            }
        });

        let (pgid_tx, pgid_rx) = oneshot::channel::<i32>();
        let pgid_reg_task = {
            let auth = ScopedRunAuth {
                run_id: run_id.to_owned(),
                job_name: job.meta.name.clone(),
            };
            async move {
                if let Ok(pgid) = pgid_rx.await {
                    let mut guard = self.active_pgids.write().await;
                    guard.insert(pgid, auth);
                }
            }
        };

        let (outcome_res, ()) = tokio::join!(
            run_supervised(&proc_spec, log_path, line_tx, control_rx, Some(pgid_tx)),
            pgid_reg_task,
        );
        let outcome = outcome_res?;

        let agg = parse_task.await.unwrap_or_default();

        let (mut status, exit_code, mut error) = match outcome.stop_reason {
            StopReason::Exited(0) => (RunStatus::Completed, Some(0), None),
            StopReason::Exited(code) => (
                RunStatus::Failed,
                Some(code),
                Some(format!("harness exited with status {code}")),
            ),
            StopReason::TimedOut => (
                RunStatus::TimedOut,
                None,
                Some(format!(
                    "run exceeded timeout of {}s",
                    job.meta.guardrails.timeout_secs
                )),
            ),
            StopReason::Cancelled => (
                RunStatus::Cancelled,
                None,
                Some("cancelled by user".to_owned()),
            ),
            StopReason::ParkedForHuman => (RunStatus::WaitingForHuman, None, None),
            StopReason::GuardrailExceeded(reason) => (RunStatus::Failed, None, Some(reason)),
        };

        // Optional deterministic post-check when the harness exited cleanly.
        let mut post_check_passed = None;
        if status == RunStatus::Completed
            && let Some(post_cmd) = &job.meta.post_check
        {
            let (code, out) =
                run_shell_check(post_cmd, &lease.workdir, &env, Duration::from_secs(300)).await?;
            let _ = self.db.append_event(run_id, "post_check", Some(&out), None);
            let ok = code == 0;
            post_check_passed = Some(ok);
            if !ok {
                status = RunStatus::Failed;
                error = Some(format!("post_check failed (exit {code}): {out}"));
            }
        }

        // Clean up untouched lanes immediately when a run finishes cleanly.
        if status == RunStatus::Completed
            && lease.effective_mode == ResolvedWorkspaceMode::Lane
            && let (Some(primary), Some(branch)) =
                (lease.primary_repo.as_deref(), lease.lane_branch.as_deref())
        {
            match self
                .workspaces
                .teardown_lane_if_unchanged(
                    primary,
                    &lease.workdir,
                    branch,
                    cfg.daemon_path.as_deref(),
                )
                .await
            {
                Ok(true) => {
                    let _ = self.db.append_event(
                        run_id,
                        "workspace",
                        Some(&format!("tore down clean unchanged lane '{branch}'")),
                        None,
                    );
                }
                Ok(false) => {}
                Err(e) => {
                    tracing::warn!(run_id, branch, error = %e, "failed clean lane teardown");
                }
            }
        }

        self.db.finish_run(
            run_id,
            &FinishRunUpdate {
                status,
                native_session_id: agg.session_id,
                summary: agg.summary.clone(),
                error: error.clone(),
                exit_code,
                usage_accounting: agg.usage_accounting,
                input_tokens: agg.input_tokens,
                output_tokens: agg.output_tokens,
                cost_usd: agg.cost_usd,
                turns: agg.turns,
                duration_ms: outcome.duration_ms,
                post_check_passed,
                pr_url: None,
            },
        )?;

        self.channels.emit_dashboard(DashboardEvent::RunUpdated {
            run_id: run_id.to_owned(),
            job_name: job.meta.name.clone(),
            status,
        });

        self.record_circuit_outcome(job, status, run_id, error.as_deref())
            .await;

        // Completion notifications follow NotifyPolicy (default: quiet on healthy runs).
        match job.meta.notify {
            NotifyPolicy::Never => {}
            NotifyPolicy::Always => {
                if status != RunStatus::WaitingForHuman {
                    let text = format!(
                        "Finished with status `{status}`.\n{}",
                        agg.summary.as_deref().unwrap_or("")
                    );
                    let _ = self
                        .channels
                        .notify(Some(run_id), Some(&job.meta.name), text.trim())
                        .await;
                }
            }
            NotifyPolicy::Quiet => {
                if status.is_failure() {
                    let detail = error.as_deref().unwrap_or("unknown failure");
                    let _ = self
                        .channels
                        .notify(
                            Some(run_id),
                            Some(&job.meta.name),
                            &format!("Run failed ({status}): {detail}"),
                        )
                        .await;
                }
            }
        }

        Ok(())
    }

    async fn record_circuit_outcome(
        &self,
        job: &JobDef,
        status: RunStatus,
        run_id: &str,
        error: Option<&str>,
    ) {
        let Ok(mut rt) = self.db.get_job_runtime(&job.meta.name) else {
            return;
        };
        if status.is_failure() {
            rt.consecutive_failures = rt.consecutive_failures.saturating_add(1);
            if job.meta.guardrails.max_consecutive_failures > 0
                && rt.consecutive_failures >= job.meta.guardrails.max_consecutive_failures
                && !rt.circuit_tripped
            {
                rt.circuit_tripped = true;
                let msg = format!(
                    "Circuit breaker tripped for '{}' after {} consecutive failures (latest: {}). Job auto-paused until resumed.",
                    job.meta.name,
                    rt.consecutive_failures,
                    error.unwrap_or("unknown")
                );
                let _ = self
                    .channels
                    .notify(Some(run_id), Some(&job.meta.name), &msg)
                    .await;
            }
        } else if matches!(status, RunStatus::Completed | RunStatus::Skipped) {
            rt.consecutive_failures = 0;
            rt.circuit_tripped = false;
        }
        let _ = self.db.upsert_job_runtime(&rt);
    }

    async fn issue_run_token(&self, run_id: &str, job_name: &str) -> String {
        let token = format!("flt_{}", uuid::Uuid::new_v4().simple());
        let mut guard = self.run_tokens.write().await;
        guard.insert(
            token.clone(),
            ScopedRunAuth {
                run_id: run_id.to_owned(),
                job_name: job_name.to_owned(),
            },
        );
        token
    }

    fn build_run_env(
        &self,
        run_id: &str,
        job_name: &str,
        run_token: &str,
        job: &JobDef,
        lease: Option<&WorkspaceLease>,
        cfg: &FleetConfig,
    ) -> Result<BTreeMap<String, String>> {
        let mut env = BTreeMap::new();
        if let Some(home) = dirs::home_dir() {
            env.insert("HOME".to_owned(), home.display().to_string());
        }
        if let Ok(xdg) = std::env::var("XDG_CONFIG_HOME") {
            env.insert("XDG_CONFIG_HOME".to_owned(), xdg);
        }
        if let Some(p) = &cfg.daemon_path {
            env.insert("PATH".to_owned(), p.clone());
        }
        // Apply lane `worktree.env` first so codex/agy get full lane isolation.
        if let Some(l) = lease {
            env.extend(l.env.clone());
        }
        // Job-specific static env vars.
        env.extend(job.meta.env.clone());
        // Inject ONLY secrets explicitly declared by this job (resolving op:// refs in one batch).
        if !job.meta.secrets.is_empty() {
            let secrets = SecretsStore::load(&self.paths.secrets_file)?;
            let key_refs: Vec<&str> = job.meta.secrets.iter().map(String::as_str).collect();
            let resolved = secrets.resolve_many(&key_refs, cfg.daemon_path.as_deref())?;
            for key in &job.meta.secrets {
                if let Some(val) = resolved.get(key) {
                    env.insert(key.clone(), val.clone());
                } else {
                    tracing::warn!(job = job_name, secret = %key, "declared secret missing from secrets.toml");
                }
            }
        }

        // Fleet runtime env vars (always authoritative).
        // Disable Claude Code's built-in auto-memory so runs always persist to `fleet memory` instead.
        env.insert("CLAUDE_CODE_DISABLE_AUTO_MEMORY".to_owned(), "1".to_owned());
        env.insert(
            "FLEET_HOME".to_owned(),
            self.paths.home.display().to_string(),
        );
        env.insert(
            "FLEET_SOCKET".to_owned(),
            self.paths.socket_path.display().to_string(),
        );
        env.insert("FLEET_RUN_ID".to_owned(), run_id.to_owned());
        env.insert("FLEET_JOB_NAME".to_owned(), job_name.to_owned());
        env.insert("FLEET_RUN_TOKEN".to_owned(), run_token.to_owned());
        Ok(env)
    }

    fn build_runtime_context(&self, job: &JobDef, lease: &WorkspaceLease) -> String {
        let job_mem_hint = format!(
            "Your own notes live in `memory/jobs/{}.md` (see the briefing below when present).",
            job.meta.name
        );
        let delivery_hint = match job.meta.delivery {
            DeliveryPolicy::Pr => "Delivery policy: PR (work in this branch/lane; open a PR, do not push main).",
            DeliveryPolicy::Main => "Delivery policy: main (commit and push to main via hallpass).",
            DeliveryPolicy::Report => "Delivery policy: report (read-only; do not mutate git branches).",
        };
        let lane_hint = match &lease.lane_branch {
            Some(b) => format!("Workspace: isolated worktree lane on branch '{b}'."),
            None => format!("Workspace mode: {}.", lease.effective_mode),
        };
        let skills_hint = discover_global_skills_hint();

        format!(
            "You are running inside a `fleet` automation (job: `{}`).\n{lane_hint}\n{delivery_hint}\n{job_mem_hint}\n{skills_hint}\nMemory rule: NEVER use harness-native memory files (~/.claude/projects/.../memory/ or built-in auto-memory). Always store durable facts, preferences, cursors, and decisions in `fleet`'s Markdown memory via `fleet memory append \"<note>\" [--job|--long-term|--workspace <name>]` (daily log by default, `--job` for this job's `jobs/{}.md`, `--long-term` for enduring user facts in `MEMORY.md`).\n\nAvailable `fleet` CLI commands (automatically scoped to this run):\n- `fleet ask \"<question>\" [--option A --option B]` — ask the human when a decision is required; if the command prints PARKED, end your turn immediately.\n- `fleet notify \"<message>\"` — send an async update when something is actionable or reporting final status.\n- `fleet memory show|append|search ...` — read, append to, or search Markdown memory (`MEMORY.md`, daily logs, `jobs/*.md`, `workspaces/*.md`).\n- `fleet workspace list` / `fleet handoff <workspace> \"<brief>\" --mode send|ask|design` — inspect registered workspaces and dispatch one-off runs.\n- `fleet metric record <name> <value> [--unit <unit>]` — record time-series metrics for the dashboard.\n- `fleet artifact add <kind> <label> <url-or-path>` — attach PR URLs or reports to this run.",
            job.meta.name,
            job.meta.name
        )
    }
}

fn discover_global_skills_hint() -> String {
    let Some(home) = dirs::home_dir() else {
        return String::new();
    };
    let candidates = [
        home.join(".claude/skills"),
        home.join(".agents/skills"),
        home.join(".gemini/config/skills"),
    ];
    let Some(dir) = candidates.into_iter().find(|p| p.is_dir()) else {
        return String::new();
    };
    let mut names: Vec<String> = std::fs::read_dir(&dir)
        .ok()
        .into_iter()
        .flatten()
        .flatten()
        .filter_map(|e| {
            let p = e.path();
            if p.join("SKILL.md").is_file() {
                e.file_name().to_str().map(str::to_owned)
            } else {
                None
            }
        })
        .collect();
    names.sort();
    if names.is_empty() {
        return String::new();
    }
    format!(
        "Global skills directory: {} (available skills: {}). Read and apply relevant SKILL.md files (e.g. `ketchup` for status reports, `decisions` for back-and-forth alignment, `standards-*`, `testing`, `debugging`, `prove-it-works`).",
        dir.display(),
        names.join(", ")
    )
}

struct QueuedNewRun {
    run_id: String,
    job: JobDef,
    trigger: TriggerKind,
    prompt: String,
    opening: SessionOpening,
    log_path: PathBuf,
}

struct NewSession<'a> {
    run_id: &'a str,
    job: &'a JobDef,
    trigger: TriggerKind,
    prompt: &'a str,
    opening: &'a SessionOpening,
    log_path: &'a Path,
}

fn briefing_summary(b: &crate::agents::Briefing) -> String {
    let mut parts = Vec::new();
    if b.carried_messages > 0 {
        parts.push(format!(
            "carried over the last {} message{}",
            b.carried_messages,
            if b.carried_messages == 1 { "" } else { "s" }
        ));
    }
    if !b.running.is_empty() {
        parts.push(format!(
            "knows about {} session{} running alongside",
            b.running.len(),
            if b.running.len() == 1 { "" } else { "s" }
        ));
    }
    if !b.memory_files.is_empty() {
        parts.push("loaded memory".to_owned());
    }
    if parts.is_empty() {
        "Fresh start: no earlier conversation or memory".to_owned()
    } else {
        let mut s = parts.join(", ");
        if let Some(first) = s.get_mut(0..1) {
            first.make_ascii_uppercase();
        }
        s
    }
}

#[derive(Default)]
struct ParsedRunAggregate {
    session_id: Option<String>,
    summary: Option<String>,
    usage_accounting: UsageAccounting,
    input_tokens: i64,
    output_tokens: i64,
    cost_usd: Option<f64>,
    turns: i64,
}

struct HarnessRunContext<'a> {
    run_id: &'a str,
    job: &'a JobDef,
    lease: &'a WorkspaceLease,
    token: &'a str,
    cfg: &'a FleetConfig,
    spec: &'a RunSpec,
    log_path: &'a Path,
    control_tx: &'a watch::Sender<ControlSignal>,
}

fn resolve_repo_path(repo: Option<&str>) -> Result<Option<PathBuf>> {
    repo.map(expand_tilde).transpose()
}

fn fallback_job_from_run(run: &RunRecord, jobs_dir: &Path) -> JobDef {
    let policy = match run.workspace_mode {
        ResolvedWorkspaceMode::Lane => WorkspacePolicy::Lane,
        ResolvedWorkspaceMode::Main => WorkspacePolicy::Main,
        ResolvedWorkspaceMode::Readonly => WorkspacePolicy::Readonly,
    };
    JobDef {
        meta: crate::domain::JobFrontmatter {
            name: run.job_name.clone(),
            description: String::new(),
            enabled: false,
            schedule: None,
            harness: run.harness,
            model: run.model.clone(),
            effort: None,
            repo: Some(run.workdir.clone()),
            workspace: policy,
            delivery: DeliveryPolicy::Report,
            permissions: crate::domain::PermissionMode::WorkspaceWrite,
            overlap: OverlapPolicy::Skip,
            missed_schedule: crate::domain::MissedSchedulePolicy::Coalesce,
            notify: if run.job_name.starts_with("handoff:") {
                NotifyPolicy::Always
            } else {
                NotifyPolicy::Quiet
            },
            pre_check: None,
            post_check: None,
            secrets: Vec::new(),
            env: BTreeMap::new(),
            guardrails: crate::domain::Guardrails::default(),
            extra_args: Vec::new(),
        },
        prompt: run.prompt.clone(),
        source_path: jobs_dir.join(format!("{}.md", run.job_name)),
    }
}
