use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use fleet_core::agent::{
    AgentKind, DeliveryPolicy, NotifyPolicy, OverlapPolicy, ResolvedWorkspaceMode,
};
use fleet_core::briefing::{
    BRIEFING_MESSAGES, BriefingInput, FleetAgentBriefingItem, RoutineBriefingItem,
    SessionWithEvents, build_briefing, conversation_lines,
};
use fleet_core::caller::SessionAuth;
use fleet_core::config::{FleetConfig, expand_tilde};
use fleet_core::error::{FleetError, Result};
use fleet_core::events::DomainEvent;
use fleet_core::ids::{
    AgentId, QuestionId, RelMemoryPath, RoutineId, SessionId, is_dangerous_env_key,
};
use fleet_core::message::NotificationSource;
use fleet_core::session::{
    ExecutionSnapshot, SessionEventKind, SessionRecord, SessionStatus, TriggerKind, UsageDelta,
};
use fleet_harness::{ApprovalDecision, ApprovalRequest, PriorUsage, RunSpec, adapter_for};
use fleet_store::secrets::sanitize_search_path;
use fleet_store::{FinishSessionUpdate, NewQuestion, SecretsStore};
use tokio::sync::{mpsc, oneshot, watch};
use tokio::task::JoinSet;

use crate::process::{
    ControlSignal, OutputLine, PgidCallback, ProcessSpec, StopReason, output_channel_capacity,
    run_shell_check, run_supervised,
};
use crate::workspace::{AcquireWorkspaceRequest, ResumeWorkspaceRequest, WorkspaceLease};

use super::{FleetService, QueuedAnswer, SessionOpening, format_answer_resume_prompt};

const APPROVAL_TIMEOUT: Duration = Duration::from_secs(300);
const MAX_CONCURRENT_APPROVALS: usize = 8;

struct HarnessRunParams<'a> {
    session_id: &'a SessionId,
    agent_id: &'a AgentId,
    snapshot: &'a ExecutionSnapshot,
    lease: &'a WorkspaceLease,
    token: &'a str,
    cfg: &'a FleetConfig,
    spec: &'a RunSpec,
    prior: PriorUsage,
    log_path: &'a Path,
    control_tx: &'a watch::Sender<ControlSignal>,
}

struct OutputParserParams {
    session_id: SessionId,
    agent_id: AgentId,
    harness: fleet_core::agent::HarnessKind,
    max_turns: Option<i64>,
    max_budget_usd: Option<f64>,
    prior: PriorUsage,
    guardrail_tx: watch::Sender<ControlSignal>,
    control_rx: watch::Receiver<ControlSignal>,
    line_rx: mpsc::Receiver<OutputLine>,
    stdin_tx: Option<mpsc::Sender<String>>,
}

#[derive(Default)]
struct ParsedAggregate {
    session_id: Option<String>,
    summary: Option<String>,
    usage_delta: UsageDelta,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum PgidPersistence {
    MemoryOnly,
    PersistToDb,
}

enum SessionRunMode {
    New(SessionOpening),
    Resume(String),
}

impl FleetService {
    pub(crate) fn execute_new_session(
        self: Arc<Self>,
        session: SessionRecord,
        overlap: OverlapPolicy,
        opening: SessionOpening,
        control_tx: watch::Sender<ControlSignal>,
        control_rx: watch::Receiver<ControlSignal>,
        state_tx: watch::Sender<SessionStatus>,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = ()> + Send>> {
        Box::pin(async move {
            self.run_session_lifecycle(
                session,
                overlap,
                SessionRunMode::New(opening),
                control_tx,
                control_rx,
                state_tx,
            )
            .await;
        })
    }

    pub(crate) fn execute_resume_session(
        self: Arc<Self>,
        existing: SessionRecord,
        overlap: OverlapPolicy,
        followup_prompt: String,
        control_tx: watch::Sender<ControlSignal>,
        control_rx: watch::Receiver<ControlSignal>,
        state_tx: watch::Sender<SessionStatus>,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = ()> + Send>> {
        Box::pin(async move {
            self.run_session_lifecycle(
                existing,
                overlap,
                SessionRunMode::Resume(followup_prompt),
                control_tx,
                control_rx,
                state_tx,
            )
            .await;
        })
    }

    async fn run_session_lifecycle(
        self: Arc<Self>,
        session: SessionRecord,
        overlap: OverlapPolicy,
        mode: SessionRunMode,
        control_tx: watch::Sender<ControlSignal>,
        mut control_rx: watch::Receiver<ControlSignal>,
        state_tx: watch::Sender<SessionStatus>,
    ) {
        let is_human_message =
            matches!(session.trigger, TriggerKind::Message | TriggerKind::Handoff);
        let _queue_guard = if overlap == OverlapPolicy::Queue && !is_human_message {
            if let Some(guard) = self
                .wait_for_queue_cancellable(
                    &session.agent_id,
                    session.routine_id.as_ref(),
                    &mut control_rx,
                )
                .await
            {
                Some(guard)
            } else {
                let reason = match mode {
                    SessionRunMode::New(_) => "cancelled while queued",
                    SessionRunMode::Resume(_) => "cancelled while queued for resume",
                };
                let _ = self
                    .db
                    .transition_session(
                        session.id.clone(),
                        SessionStatus::Cancelled,
                        Some(reason.to_owned()),
                    )
                    .await;
                self.emit(DomainEvent::SessionUpdated {
                    session_id: session.id.clone(),
                    agent_id: session.agent_id.clone(),
                    status: SessionStatus::Cancelled,
                });
                self.cleanup_active(&session.id, SessionStatus::Cancelled, &state_tx)
                    .await;
                return;
            }
        } else {
            None
        };

        let result = match &mode {
            SessionRunMode::New(opening) => {
                Arc::clone(&self)
                    .run_pipeline_new(&session, opening, &control_tx, control_rx, &state_tx)
                    .await
            }
            SessionRunMode::Resume(prompt) => {
                Arc::clone(&self)
                    .run_pipeline_resume(&session, prompt, &control_tx, control_rx, &state_tx)
                    .await
            }
        };

        let final_status = self
            .handle_pipeline_result(&session.id, &session.agent_id, &session.snapshot, result)
            .await;

        let queued_answer = self
            .cleanup_active(&session.id, final_status, &state_tx)
            .await;
        self.maybe_resume_queued_answer(&session.id, final_status, queued_answer)
            .await;
    }

    async fn run_pre_check(
        &self,
        session: &SessionRecord,
        pre_cmd: &str,
        repo_path: Option<&Path>,
        token: &str,
        cfg: &FleetConfig,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Result<bool> {
        let check_dir = repo_path.unwrap_or(self.paths.home.as_path());
        let mut check_env = self
            .build_session_env(
                &session.id,
                &session.agent_id,
                token,
                &session.snapshot,
                None,
                cfg,
            )
            .await?;
        strip_agent_credentials(&mut check_env);
        let check_res = run_shell_check(
            pre_cmd,
            check_dir,
            &check_env,
            Duration::from_secs(120),
            control_rx,
            Some(self.make_pgid_callback(&session.id, PgidPersistence::MemoryOnly)),
        )
        .await;
        self.clear_active_pgid(&session.id);
        let outcome = check_res?;
        let _ = self
            .db
            .append_event(
                session.id.clone(),
                SessionEventKind::PreCheck {
                    output: outcome.output.clone(),
                },
            )
            .await;
        if outcome.timed_out {
            return Err(FleetError::Internal(
                "pre_check timed out after 120s".to_owned(),
            ));
        }
        if outcome.exit_code != 0 {
            let code = outcome.exit_code;
            let summary = if outcome.output.is_empty() {
                format!("pre_check exited with {code}; skipped")
            } else {
                format!("pre_check exited with {code}: {}", outcome.output)
            };
            self.db
                .finish_session(
                    session.id.clone(),
                    FinishSessionUpdate {
                        status: SessionStatus::Skipped,
                        native_session_id: None,
                        summary: Some(summary),
                        error: None,
                        exit_code: Some(code),
                        usage_delta: UsageDelta::default(),
                        duration_ms: 0,
                        post_check_passed: None,
                        pr_url: None,
                    },
                )
                .await?;
            self.emit(DomainEvent::SessionUpdated {
                session_id: session.id.clone(),
                agent_id: session.agent_id.clone(),
                status: SessionStatus::Skipped,
            });
            return Ok(false);
        }
        Ok(true)
    }

    async fn wait_for_queue_cancellable(
        &self,
        agent_id: &AgentId,
        routine_id: Option<&RoutineId>,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Option<tokio::sync::OwnedMutexGuard<()>> {
        let acquire = self.acquire_agent_queue_slot(agent_id, routine_id);
        tokio::pin!(acquire);
        loop {
            if matches!(*control_rx.borrow(), ControlSignal::Cancel) {
                return None;
            }
            tokio::select! {
                guard = &mut acquire => return Some(guard),
                changed = control_rx.changed() => {
                    if changed.is_err() {
                        return Some(acquire.await);
                    }
                }
            }
        }
    }

    async fn handle_pipeline_result(
        &self,
        session_id: &SessionId,
        agent_id: &AgentId,
        snapshot: &ExecutionSnapshot,
        result: Result<SessionStatus>,
    ) -> SessionStatus {
        match result {
            Ok(status) => status,
            Err(err) => {
                let err_str = err.to_string();
                let is_cancel = matches!(err, fleet_core::error::FleetError::Cancelled(_));
                let status = if is_cancel {
                    SessionStatus::Cancelled
                } else {
                    tracing::error!(session = %session_id, agent = %agent_id, error = %err_str, "session failed");
                    SessionStatus::Failed
                };
                let _ = self
                    .db
                    .transition_session(session_id.clone(), status, Some(err_str.clone()))
                    .await;
                let _ = self
                    .db
                    .append_event(
                        session_id.clone(),
                        SessionEventKind::Error {
                            text: err_str.clone(),
                        },
                    )
                    .await;
                self.emit(DomainEvent::SessionUpdated {
                    session_id: session_id.clone(),
                    agent_id: agent_id.clone(),
                    status,
                });
                self.apply_circuit_outcome(session_id, agent_id, snapshot, status, Some(&err_str))
                    .await;
                self.dispatch_completion_notification(
                    session_id,
                    agent_id,
                    snapshot.notify,
                    status,
                    None,
                    Some(&err_str),
                )
                .await;
                status
            }
        }
    }

    async fn cleanup_active(
        &self,
        session_id: &SessionId,
        final_status: SessionStatus,
        state_tx: &watch::Sender<SessionStatus>,
    ) -> Option<QueuedAnswer> {
        let queued = {
            let mut active = self.active_sessions.lock().await;
            active
                .remove(session_id)
                .and_then(|handle| handle.pending_answer)
        };
        self.clear_active_pgid(session_id);
        self.session_quotas.lock().await.remove(session_id);
        {
            let mut tokens = self.session_tokens.write().await;
            tokens.retain(|_, auth| &auth.session_id != session_id);
        }
        let _ = state_tx.send(final_status);
        queued
    }

    fn clear_active_pgid(&self, session_id: &SessionId) {
        match self.active_pgids.write() {
            Ok(mut map) => {
                map.remove(session_id);
            }
            Err(poisoned) => {
                poisoned.into_inner().remove(session_id);
            }
        }
    }

    fn make_pgid_callback(
        &self,
        session_id: &SessionId,
        persistence: PgidPersistence,
    ) -> PgidCallback {
        let pgids = Arc::clone(&self.active_pgids);
        let sid = session_id.clone();
        let db = self.db.clone();
        Box::new(move |pgid, started_epoch| {
            match pgids.write() {
                Ok(mut map) => {
                    map.insert(sid.clone(), pgid);
                }
                Err(poisoned) => {
                    poisoned.into_inner().insert(sid.clone(), pgid);
                }
            }
            if persistence == PgidPersistence::PersistToDb {
                tokio::spawn(async move {
                    let _ = db.update_session_pgid(sid, Some(pgid), started_epoch).await;
                });
            }
        })
    }

    async fn maybe_resume_queued_answer(
        self: &Arc<Self>,
        session_id: &SessionId,
        final_status: SessionStatus,
        queued: Option<QueuedAnswer>,
    ) {
        if self.shutdown.is_cancelled() || final_status != SessionStatus::Parked {
            return;
        }
        let Some(qa) = queued else {
            return;
        };
        let prompt = format_answer_resume_prompt(&qa.question_body, &qa.answer);
        if let Err(err) = self
            .resume_session_internal(
                session_id,
                &prompt,
                SessionEventKind::Answer {
                    question_id: qa.question_id,
                    question: qa.question_body,
                    answer: qa.answer,
                },
            )
            .await
        {
            tracing::error!(session = %session_id, error = %err, "failed to auto-resume parked session with queued answer");
        }
    }

    async fn run_pipeline_new(
        self: Arc<Self>,
        session: &SessionRecord,
        opening: &SessionOpening,
        control_tx: &watch::Sender<ControlSignal>,
        mut control_rx: watch::Receiver<ControlSignal>,
        state_tx: &watch::Sender<SessionStatus>,
    ) -> Result<SessionStatus> {
        let cfg = self.config();
        let snap = &session.snapshot;
        let repo_path = resolve_repo_path(snap.repo.as_deref())?;
        let token = self
            .issue_session_token(SessionAuth {
                session_id: session.id.clone(),
                agent_id: session.agent_id.clone(),
                capabilities: snap.capabilities.clone(),
            })
            .await;

        self.db
            .transition_session(session.id.clone(), SessionStatus::Preparing, None)
            .await?;
        let _ = state_tx.send(SessionStatus::Preparing);

        // 1. Optional cancellable deterministic pre_check before allocating a worktree lane.
        if let Some(pre_cmd) = &snap.pre_check
            && !self
                .run_pre_check(
                    session,
                    pre_cmd,
                    repo_path.as_deref(),
                    &token,
                    &cfg,
                    &mut control_rx,
                )
                .await?
        {
            return Ok(SessionStatus::Skipped);
        }

        // 2. Acquire workspace lease (lane / main lock / readonly).
        let branch_name = format!("fleet-{}-{}", session.agent_id, session.id.short());
        let lane_wait = Duration::from_secs(snap.guardrails.timeout_secs.min(600));
        let lease = self
            .workspaces
            .acquire(
                &AcquireWorkspaceRequest {
                    repo: repo_path.as_deref(),
                    fallback_workdir: &self.paths.home,
                    policy: snap.workspace_policy,
                    delivery: snap.delivery,
                    branch_name: &branch_name,
                    daemon_path: cfg.daemon_path.as_deref(),
                    lane_wait_timeout: lane_wait,
                },
                &mut control_rx,
            )
            .await?;

        self.db
            .mark_session_running(
                session.id.clone(),
                lease.workdir.display().to_string(),
                lease.lane_branch.clone(),
                lease.effective_mode,
            )
            .await?;
        let _ = state_tx.send(SessionStatus::Running);
        self.emit(DomainEvent::SessionUpdated {
            session_id: session.id.clone(),
            agent_id: session.agent_id.clone(),
            status: SessionStatus::Running,
        });

        let runtime_context = self
            .assemble_runtime_context(session, &lease, opening)
            .await;

        let spec = RunSpec {
            instructions: snap.instructions.clone(),
            prompt: session.prompt.clone(),
            workdir: lease.workdir.clone(),
            model: snap.model.clone(),
            effort: snap.effort.clone(),
            permissions: snap.permissions,
            max_budget_usd: snap.guardrails.max_budget_usd,
            extra_args: snap.extra_args.clone(),
            resume_session_id: None,
            runtime_context: Some(runtime_context),
            message: opening.message.clone(),
        };

        self.run_harness_and_finalize(
            HarnessRunParams {
                session_id: &session.id,
                agent_id: &session.agent_id,
                snapshot: snap,
                lease: &lease,
                token: &token,
                cfg: &cfg,
                spec: &spec,
                prior: PriorUsage::default(),
                log_path: Path::new(&session.log_path),
                control_tx,
            },
            control_rx,
            state_tx,
        )
        .await
    }

    async fn run_pipeline_resume(
        self: Arc<Self>,
        existing: &SessionRecord,
        followup_prompt: &str,
        control_tx: &watch::Sender<ControlSignal>,
        mut control_rx: watch::Receiver<ControlSignal>,
        state_tx: &watch::Sender<SessionStatus>,
    ) -> Result<SessionStatus> {
        let cfg = self.config();
        // Intersect snapshotted privileges with current AgentDef so revoked permissions,
        // capabilities, or secrets cannot be resurrected by resuming an older session.
        let effective_snap = match self.agents.get(&existing.agent_id).await {
            Ok(current) => existing.snapshot.intersected_with(&current),
            Err(_) => existing.snapshot.clone(),
        };
        let snap = &effective_snap;
        let repo_path = resolve_repo_path(snap.repo.as_deref())?;
        let token = self
            .issue_session_token(SessionAuth {
                session_id: existing.id.clone(),
                agent_id: existing.agent_id.clone(),
                capabilities: snap.capabilities.clone(),
            })
            .await;

        let fallback_branch = format!("fleet-{}-{}", existing.agent_id, existing.id.short());
        let lease = self
            .workspaces
            .resume_lease(
                &ResumeWorkspaceRequest {
                    workdir: Path::new(&existing.workdir),
                    primary_repo: repo_path.as_deref(),
                    lane_branch: existing.lane_branch.as_deref(),
                    fallback_branch: &fallback_branch,
                    mode: existing.workspace_mode,
                    daemon_path: cfg.daemon_path.as_deref(),
                    lane_wait_timeout: Duration::from_secs(snap.guardrails.timeout_secs.min(600)),
                },
                &mut control_rx,
            )
            .await?;

        if lease.workdir_recreated {
            let _ = self
                .db
                .update_session_workspace(
                    existing.id.clone(),
                    lease.workdir.display().to_string(),
                    lease.lane_branch.clone(),
                )
                .await;
            let _ = self
                .db
                .append_event(
                    existing.id.clone(),
                    SessionEventKind::Workspace {
                        text: format!(
                            "re-provisioned clean worktree lane '{}' at {}",
                            lease.lane_branch.as_deref().unwrap_or(&fallback_branch),
                            lease.workdir.display()
                        ),
                    },
                )
                .await;
        }

        // If a torn-down lane had to be re-provisioned at a new path, do not pass a path-coupled
        // native session ID; instead continue cleanly with prior summary + standing instructions.
        let native_id_for_resume = if lease.workdir_recreated {
            None
        } else {
            existing.native_session_id.as_ref()
        };
        let (resume_session_id, effective_prompt, runtime_context) = if let Some(sid) =
            native_id_for_resume
        {
            (Some(sid.clone()), followup_prompt.to_owned(), None)
        } else {
            use std::fmt::Write as _;
            let prev = existing
                .summary
                .as_deref()
                .unwrap_or("(no prior summary recorded)");
            let mut ctx = Self::build_base_runtime_context(&existing.agent_id, snap, &lease);
            if !snap.instructions.trim().is_empty() {
                let _ = write!(
                    ctx,
                    "\n\n## Your standing instructions\n{}",
                    snap.instructions.trim()
                );
            }
            (
                None,
                format!(
                    "Continuing prior session {} of agent '{}'.\n\nPrevious summary:\n{prev}\n\nFollow-up instruction:\n{followup_prompt}",
                    existing.id.short(),
                    existing.agent_id
                ),
                Some(ctx),
            )
        };

        let spec = RunSpec {
            instructions: snap.instructions.clone(),
            prompt: effective_prompt,
            workdir: lease.workdir.clone(),
            model: existing.model.clone().or_else(|| snap.model.clone()),
            effort: snap.effort.clone(),
            permissions: snap.permissions,
            max_budget_usd: snap.guardrails.max_budget_usd,
            extra_args: snap.extra_args.clone(),
            resume_session_id,
            runtime_context,
            message: Some(followup_prompt.to_owned()),
        };

        let prior = PriorUsage {
            input_tokens: existing.input_tokens,
            output_tokens: existing.output_tokens,
            cost_usd: existing.cost_usd.unwrap_or(0.0),
            turns: existing.turns,
        };

        self.run_harness_and_finalize(
            HarnessRunParams {
                session_id: &existing.id,
                agent_id: &existing.agent_id,
                snapshot: snap,
                lease: &lease,
                token: &token,
                cfg: &cfg,
                spec: &spec,
                prior,
                log_path: Path::new(&existing.log_path),
                control_tx,
            },
            control_rx,
            state_tx,
        )
        .await
    }

    async fn run_harness_and_finalize(
        self: Arc<Self>,
        params: HarnessRunParams<'_>,
        mut control_rx: watch::Receiver<ControlSignal>,
        state_tx: &watch::Sender<SessionStatus>,
    ) -> Result<SessionStatus> {
        let adapter = adapter_for(params.snapshot.harness);
        let cmd_spec = adapter.build_headless(params.spec);
        let mut env = self
            .build_session_env(
                params.session_id,
                params.agent_id,
                params.token,
                params.snapshot,
                Some(params.lease),
                params.cfg,
            )
            .await?;
        env.extend(cmd_spec.env);

        let interactive_stdin = cmd_spec.interactive_stdin;
        let proc_spec = ProcessSpec {
            program: cmd_spec.program,
            args: cmd_spec.args,
            workdir: params.lease.workdir.clone(),
            env: env.clone(),
            stdin_payload: cmd_spec.stdin_payload,
            interactive_stdin,
            timeout: Duration::from_secs(params.snapshot.guardrails.timeout_secs),
        };

        let (stdin_tx, stdin_rx) = if interactive_stdin {
            let (tx, rx) = mpsc::channel::<String>(32);
            (Some(tx), Some(rx))
        } else {
            (None, None)
        };

        let (line_tx, line_rx) = mpsc::channel::<OutputLine>(output_channel_capacity());
        let parse_task = Arc::clone(&self).spawn_output_parser(OutputParserParams {
            session_id: params.session_id.clone(),
            agent_id: params.agent_id.clone(),
            harness: params.snapshot.harness,
            max_turns: params.snapshot.guardrails.max_turns.map(i64::from),
            max_budget_usd: params.snapshot.guardrails.max_budget_usd,
            prior: params.prior,
            guardrail_tx: params.control_tx.clone(),
            control_rx: control_rx.clone(),
            line_rx,
            stdin_tx,
        });

        let outcome = run_supervised(
            &proc_spec,
            params.log_path,
            line_tx,
            control_rx.clone(),
            stdin_rx,
            Some(self.make_pgid_callback(params.session_id, PgidPersistence::PersistToDb)),
        )
        .await?;
        let agg = parse_task.await.unwrap_or_default();

        let (mut status, exit_code, mut error) =
            classify_stop_reason(outcome.stop_reason, &agg, params.snapshot);

        // Optional deterministic post_check (cancellable, stripped of agent credentials, PGID-tracked).
        let mut post_check_passed = None;
        if status == SessionStatus::Completed
            && let Some(post_cmd) = &params.snapshot.post_check
        {
            let _ = self
                .db
                .transition_session(params.session_id.clone(), SessionStatus::Finalizing, None)
                .await;
            let _ = state_tx.send(SessionStatus::Finalizing);
            let mut post_env = env.clone();
            strip_agent_credentials(&mut post_env);
            let post_res = run_shell_check(
                post_cmd,
                &params.lease.workdir,
                &post_env,
                Duration::from_secs(300),
                &mut control_rx,
                Some(self.make_pgid_callback(params.session_id, PgidPersistence::MemoryOnly)),
            )
            .await;
            self.clear_active_pgid(params.session_id);
            match post_res {
                Ok(check_out) => {
                    let _ = self
                        .db
                        .append_event(
                            params.session_id.clone(),
                            SessionEventKind::PostCheck {
                                output: check_out.output.clone(),
                            },
                        )
                        .await;
                    let ok = !check_out.timed_out && check_out.exit_code == 0;
                    post_check_passed = Some(ok);
                    if !ok {
                        status = SessionStatus::Failed;
                        error = Some(if check_out.timed_out {
                            "post_check timed out after 300s".to_owned()
                        } else {
                            format!(
                                "post_check failed (exit {}): {}",
                                check_out.exit_code, check_out.output
                            )
                        });
                    }
                }
                Err(FleetError::Cancelled(reason)) => {
                    // Preserve harness usage, summary, and native_session_id when cancelled during post_check.
                    status = SessionStatus::Cancelled;
                    error = Some(reason);
                }
                Err(err) => return Err(err),
            }
        }

        // Clean up untouched worktree lanes on clean completion.
        if status == SessionStatus::Completed
            && params.lease.effective_mode == ResolvedWorkspaceMode::Lane
            && let (Some(primary), Some(branch)) = (
                params.lease.primary_repo.as_deref(),
                params.lease.lane_branch.as_deref(),
            )
        {
            match self
                .workspaces
                .teardown_lane_if_unchanged(
                    primary,
                    &params.lease.workdir,
                    branch,
                    params.cfg.daemon_path.as_deref(),
                )
                .await
            {
                Ok(true) => {
                    let _ = self
                        .db
                        .append_event(
                            params.session_id.clone(),
                            SessionEventKind::Workspace {
                                text: format!("tore down clean unchanged lane '{branch}'"),
                            },
                        )
                        .await;
                }
                Ok(false) => {}
                Err(err) => {
                    tracing::warn!(session = %params.session_id, branch, error = %err, "lane teardown failed");
                }
            }
        }

        self.db
            .finish_session(
                params.session_id.clone(),
                FinishSessionUpdate {
                    status,
                    native_session_id: agg.session_id,
                    summary: agg.summary.clone(),
                    error: error.clone(),
                    exit_code,
                    usage_delta: agg.usage_delta,
                    duration_ms: outcome.duration_ms,
                    post_check_passed,
                    pr_url: None,
                },
            )
            .await?;

        self.emit(DomainEvent::SessionUpdated {
            session_id: params.session_id.clone(),
            agent_id: params.agent_id.clone(),
            status,
        });

        self.apply_circuit_outcome(
            params.session_id,
            params.agent_id,
            params.snapshot,
            status,
            error.as_deref(),
        )
        .await;

        self.dispatch_completion_notification(
            params.session_id,
            params.agent_id,
            params.snapshot.notify,
            status,
            agg.summary.as_deref(),
            error.as_deref(),
        )
        .await;

        Ok(status)
    }

    fn spawn_output_parser(
        self: Arc<Self>,
        params: OutputParserParams,
    ) -> tokio::task::JoinHandle<ParsedAggregate> {
        let OutputParserParams {
            session_id,
            agent_id,
            harness,
            max_turns,
            max_budget_usd,
            prior,
            guardrail_tx,
            control_rx,
            mut line_rx,
            mut stdin_tx,
        } = params;
        let db = self.db.clone();
        let events_tx = self.events_tx.clone();
        let fleet_home = self.paths.home.clone();

        tokio::spawn(async move {
            let mut parser = adapter_for(harness).new_parser(prior);
            let mut agg = ParsedAggregate::default();
            // Evaluate guardrails per invocation so resumed conversational threads do not
            // permanently poison subsequent exchanges once cumulative turns cross a calibrated limit.
            let mut run_turns: i64 = 0;
            let mut run_cost: f64 = 0.0;
            let mut turn_completed = false;
            let mut approval_tasks: JoinSet<()> = JoinSet::new();

            let mut pending_db_events: Vec<SessionEventKind> = Vec::new();
            let mut flush_tick = tokio::time::interval(Duration::from_millis(50));
            flush_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);

            loop {
                tokio::select! {
                    biased;
                    maybe_item = line_rx.recv() => {
                        let Some(item) = maybe_item else {
                            break;
                        };
                        match item {
                            OutputLine::Stdout(line) => {
                                let parsed = parser.parse_line(&line);
                                if let Some(sid) = parsed.session_id {
                                    agg.session_id = Some(sid.clone());
                                    let _ = db.update_session_native_id(session_id.clone(), sid).await;
                                }
                                agg.usage_delta.input_tokens += parsed.usage_delta.input_tokens;
                                agg.usage_delta.output_tokens += parsed.usage_delta.output_tokens;
                                agg.usage_delta.turns += parsed.usage_delta.turns;
                                run_turns += parsed.usage_delta.turns;
                                if let Some(c) = parsed.usage_delta.cost_usd {
                                    agg.usage_delta.cost_usd =
                                        Some(agg.usage_delta.cost_usd.unwrap_or(0.0) + c);
                                    run_cost += c;
                                }

                                if let Some(limit) = max_turns
                                    && run_turns > limit
                                {
                                    let _ = guardrail_tx.send(ControlSignal::GuardrailExceeded(format!(
                                        "session exceeded max_turns guardrail ({run_turns} > {limit})"
                                    )));
                                }
                                if let Some(limit) = max_budget_usd
                                    && run_cost > limit
                                {
                                    let _ = guardrail_tx.send(ControlSignal::GuardrailExceeded(format!(
                                        "session exceeded max_budget_usd guardrail (${run_cost:.3} > ${limit:.2})"
                                    )));
                                }

                                if let Some(sum) = parsed.final_summary {
                                    agg.summary = Some(sum);
                                }
                                for ev in parsed.events {
                                    if !ev.is_ephemeral_delta() {
                                        pending_db_events.push(ev.clone());
                                    }
                                    let _ = events_tx.send(DomainEvent::SessionOutput {
                                        session_id: session_id.clone(),
                                        agent_id: agent_id.clone(),
                                        event: ev,
                                    });
                                }

                                for req in parsed.approval_requests {
                                    if let Some(reason) = check_approval_policy(&fleet_home, &req) {
                                        let warn_ev = SessionEventKind::Warning {
                                            text: format!(
                                                "Auto-denied tool approval ({}): {reason}",
                                                req.summary
                                            ),
                                        };
                                        pending_db_events.push(warn_ev.clone());
                                        let _ = events_tx.send(DomainEvent::SessionOutput {
                                            session_id: session_id.clone(),
                                            agent_id: agent_id.clone(),
                                            event: warn_ev,
                                        });
                                        if let Some(tx) = &stdin_tx
                                            && let Some(wire) = adapter_for(harness)
                                                .format_approval_response(
                                                    &req,
                                                    &ApprovalDecision::Deny { reason },
                                                )
                                        {
                                            let _ = tx.send(wire).await;
                                        }
                                    } else if let Some(tx) = stdin_tx.clone() {
                                        if approval_tasks.len() >= MAX_CONCURRENT_APPROVALS {
                                            let reason = "too many concurrent pending tool approvals".to_owned();
                                            if let Some(wire) = adapter_for(harness)
                                                .format_approval_response(
                                                    &req,
                                                    &ApprovalDecision::Deny { reason },
                                                )
                                            {
                                                let _ = tx.send(wire).await;
                                            }
                                        } else {
                                            let svc = Arc::clone(&self);
                                            let sid = session_id.clone();
                                            let aid = agent_id.clone();
                                            let ctrl = control_rx.clone();
                                            approval_tasks.spawn(async move {
                                                svc.forward_tool_approval(
                                                    sid, aid, harness, req, tx, ctrl,
                                                )
                                                .await;
                                            });
                                        }
                                    }
                                }

                                if parsed.turn_completed {
                                    turn_completed = true;
                                    if approval_tasks.is_empty() {
                                        stdin_tx.take();
                                    }
                                }
                            }
                            OutputLine::Stderr(line) => {
                                let ev = SessionEventKind::Stderr { text: line };
                                pending_db_events.push(ev.clone());
                                let _ = events_tx.send(DomainEvent::SessionOutput {
                                    session_id: session_id.clone(),
                                    agent_id: agent_id.clone(),
                                    event: ev,
                                });
                            }
                        }
                        if pending_db_events.len() >= 32 {
                            let batch = std::mem::take(&mut pending_db_events);
                            let _ = db.append_events_batch(session_id.clone(), batch).await;
                        }
                    }
                    Some(_) = approval_tasks.join_next(), if !approval_tasks.is_empty() => {
                        if turn_completed && approval_tasks.is_empty() {
                            stdin_tx.take();
                        }
                    }
                    _ = flush_tick.tick(), if !pending_db_events.is_empty() => {
                        let batch = std::mem::take(&mut pending_db_events);
                        let _ = db.append_events_batch(session_id.clone(), batch).await;
                    }
                }
            }
            approval_tasks.abort_all();
            stdin_tx.take();
            if !pending_db_events.is_empty() {
                let _ = db
                    .append_events_batch(session_id.clone(), pending_db_events)
                    .await;
            }

            if agg.summary.is_none() {
                agg.summary = parser.fallback_summary();
            }
            agg
        })
    }

    async fn forward_tool_approval(
        &self,
        session_id: SessionId,
        agent_id: AgentId,
        harness: fleet_core::agent::HarnessKind,
        req: ApprovalRequest,
        stdin_tx: mpsc::Sender<String>,
        mut control_rx: watch::Receiver<ControlSignal>,
    ) {
        let question_id = QuestionId::generate();
        let body = format!("Approve tool call?\n{}", req.summary);
        let options = vec!["Allow".to_owned(), "Deny".to_owned()];

        let record = match self
            .db
            .create_question(NewQuestion {
                id: question_id.clone(),
                session_id: Some(session_id.clone()),
                agent_id: Some(agent_id.clone()),
                body: body.clone(),
                options: options.clone(),
            })
            .await
        {
            Ok(rec) => rec,
            Err(err) => {
                tracing::error!(session = %session_id, error = %err, "failed to create approval gate question");
                let decision = ApprovalDecision::Deny {
                    reason: "failed to create operator approval gate".to_owned(),
                };
                if let Some(wire) = adapter_for(harness).format_approval_response(&req, &decision) {
                    let _ = stdin_tx.send(wire).await;
                }
                return;
            }
        };

        let (tx, rx) = oneshot::channel::<String>();
        self.inline_waiters
            .lock()
            .await
            .insert(question_id.clone(), tx);

        self.emit(DomainEvent::QuestionCreated { question: record });
        self.deliver_question_outbound(&question_id, Some(&agent_id), &body, &options)
            .await;

        let shutdown = self.shutdown.clone();
        let wait_cancelled = async {
            let _ = control_rx
                .wait_for(|s| {
                    matches!(
                        s,
                        ControlSignal::Cancel | ControlSignal::GuardrailExceeded(_)
                    )
                })
                .await;
        };
        let decision = tokio::select! {
            ans = rx => match ans {
                Ok(text) => classify_approval_answer(&text),
                Err(_) => ApprovalDecision::Deny {
                    reason: "approval channel closed".to_owned(),
                },
            },
            () = tokio::time::sleep(APPROVAL_TIMEOUT) => {
                self.inline_waiters.lock().await.remove(&question_id);
                let _ = self.db.expire_question(question_id.clone()).await;
                ApprovalDecision::Deny {
                    reason: format!("operator approval timed out after {}s", APPROVAL_TIMEOUT.as_secs()),
                }
            }
            () = wait_cancelled => {
                self.inline_waiters.lock().await.remove(&question_id);
                let _ = self.db.expire_question(question_id.clone()).await;
                ApprovalDecision::Deny {
                    reason: "session cancelled".to_owned(),
                }
            }
            () = shutdown.cancelled() => {
                self.inline_waiters.lock().await.remove(&question_id);
                let _ = self.db.expire_question(question_id.clone()).await;
                ApprovalDecision::Deny {
                    reason: "daemon shutting down".to_owned(),
                }
            }
        };

        let answer_label = match &decision {
            ApprovalDecision::Allow => "Allow".to_owned(),
            ApprovalDecision::Deny { reason } => format!("Deny ({reason})"),
        };
        let ev = SessionEventKind::Answer {
            question_id,
            question: body,
            answer: answer_label,
        };
        let _ = self.db.append_event(session_id.clone(), ev.clone()).await;
        self.emit(DomainEvent::SessionOutput {
            session_id,
            agent_id,
            event: ev,
        });

        if let Some(wire) = adapter_for(harness).format_approval_response(&req, &decision) {
            let _ = stdin_tx.send(wire).await;
        }
    }

    async fn apply_circuit_outcome(
        &self,
        session_id: &SessionId,
        agent_id: &AgentId,
        snapshot: &ExecutionSnapshot,
        status: SessionStatus,
        error: Option<&str>,
    ) {
        let Ok(res) = self
            .db
            .record_circuit_outcome(
                agent_id.clone(),
                snapshot.routine_id.clone(),
                status,
                snapshot.guardrails.max_consecutive_failures,
                error.map(str::to_owned),
            )
            .await
        else {
            return;
        };

        if res.newly_tripped {
            let (target, kind) = match &snapshot.routine_id {
                Some(rid) => (format!("{agent_id}:{rid}"), "Routine"),
                None => (agent_id.to_string(), "Agent"),
            };
            let msg = format!(
                "Circuit breaker tripped for '{target}' after {} consecutive failures (latest: {}). {kind} auto-paused until unpaused.",
                res.runtime.schedule_state.consecutive_failures(),
                error.unwrap_or("unknown")
            );
            let _ = self
                .send_notification_internal(
                    Some(session_id.clone()),
                    Some(agent_id.clone()),
                    NotificationSource::Daemon,
                    &msg,
                )
                .await;
        }
    }

    async fn dispatch_completion_notification(
        &self,
        session_id: &SessionId,
        agent_id: &AgentId,
        policy: NotifyPolicy,
        status: SessionStatus,
        summary: Option<&str>,
        error: Option<&str>,
    ) {
        match policy {
            NotifyPolicy::Always if status != SessionStatus::Parked => {
                let text = format!(
                    "Finished with status `{status}`.\n{}",
                    summary.unwrap_or("")
                );
                let _ = self
                    .send_notification_internal(
                        Some(session_id.clone()),
                        Some(agent_id.clone()),
                        NotificationSource::Daemon,
                        text.trim(),
                    )
                    .await;
            }
            NotifyPolicy::Quiet if status.is_failure() => {
                let detail = error.unwrap_or("unknown failure");
                let _ = self
                    .send_notification_internal(
                        Some(session_id.clone()),
                        Some(agent_id.clone()),
                        NotificationSource::Daemon,
                        &format!("Session failed ({status}): {detail}"),
                    )
                    .await;
            }
            NotifyPolicy::Never | NotifyPolicy::Always | NotifyPolicy::Quiet => {}
        }
    }

    async fn assemble_runtime_context(
        &self,
        session: &SessionRecord,
        lease: &WorkspaceLease,
        opening: &SessionOpening,
    ) -> String {
        use std::fmt::Write as _;
        let mut ctx = Self::build_base_runtime_context(&session.agent_id, &session.snapshot, lease);

        if !session.snapshot.instructions.trim().is_empty() {
            match session.trigger {
                TriggerKind::Message => {
                    let _ = write!(
                        ctx,
                        "\n\n## Your standing instructions\nThese define your role. The user has sent you a message; answer it, and only run the full routine below if they ask for it.\n\n{}",
                        session.snapshot.instructions.trim()
                    );
                }
                TriggerKind::Handoff => {
                    let _ = write!(
                        ctx,
                        "\n\n## Your standing instructions\nFollow these repository and agent instructions while completing the handoff below.\n\n{}",
                        session.snapshot.instructions.trim()
                    );
                }
                _ => {}
            }
        }

        let notes_path = RelMemoryPath::for_agent(&session.agent_id);
        let agent_notes = self.memory.read_optional(&notes_path).await.ok().flatten();
        let shared_memory = self.memory.load_shared_context().await.ok();
        let (routines, fleet_agents) = self.load_briefing_topology(&session.agent_id).await;

        let recent = self
            .db
            .list_sessions(Some(session.agent_id.clone()), 40)
            .await
            .unwrap_or_default();
        let events_map = self.load_briefing_events(&session.id, &recent).await;

        let bundled: Vec<SessionWithEvents<'_>> = recent
            .iter()
            .map(|s| SessionWithEvents {
                session: s,
                events: events_map.get(&s.id).map_or(&[][..], Vec::as_slice),
            })
            .collect();

        let briefing = build_briefing(&BriefingInput {
            agent_id: &session.agent_id,
            current_session_id: &session.id,
            agent_notes_path: notes_path.as_str(),
            agent_notes: agent_notes.as_deref(),
            shared_memory: shared_memory.as_deref(),
            routines: &routines,
            fleet_agents: &fleet_agents,
            recent_sessions: &bundled,
        });

        if !briefing.text.is_empty() {
            ctx.push_str("\n\n");
            ctx.push_str(&briefing.text);
        }

        let summary = briefing.summary();
        let ev = SessionEventKind::Briefing {
            summary,
            carried_messages: briefing.carried_messages,
            running: briefing.running,
            memory_files: briefing.memory_files,
            reset_reason: opening.reset_reason.clone(),
        };
        let _ = self.db.append_event(session.id.clone(), ev.clone()).await;
        self.emit(DomainEvent::SessionOutput {
            session_id: session.id.clone(),
            agent_id: session.agent_id.clone(),
            event: ev,
        });

        ctx
    }

    /// Fetch events incrementally newest-first until enough conversational lines are gathered
    /// for the briefing, avoiding eager loading of 40 × 2,000 events on every new session.
    async fn load_briefing_events(
        &self,
        current_session_id: &SessionId,
        recent: &[SessionRecord],
    ) -> std::collections::HashMap<SessionId, Vec<fleet_core::session::SessionEvent>> {
        let mut events_map = std::collections::HashMap::new();
        let running_ids: Vec<SessionId> = recent
            .iter()
            .filter(|s| &s.id != current_session_id && s.status.is_executing())
            .map(|s| s.id.clone())
            .collect();
        if !running_ids.is_empty()
            && let Ok(batch) = self.db.list_events_batch(running_ids, 200).await
        {
            events_map.extend(batch);
        }

        let history_ids: Vec<SessionId> = recent
            .iter()
            .filter(|s| &s.id != current_session_id && !s.status.is_executing())
            .map(|s| s.id.clone())
            .collect();
        let mut collected_lines = 0usize;
        for chunk in history_ids.chunks(4) {
            if collected_lines >= BRIEFING_MESSAGES {
                break;
            }
            let Ok(batch) = self.db.list_events_batch(chunk.to_vec(), 400).await else {
                break;
            };
            for sid in chunk {
                if let Some(evs) = batch.get(sid) {
                    collected_lines += conversation_lines(evs).len();
                }
            }
            events_map.extend(batch);
        }
        events_map
    }

    async fn load_briefing_topology(
        &self,
        agent_id: &AgentId,
    ) -> (Vec<RoutineBriefingItem>, Vec<FleetAgentBriefingItem>) {
        let Ok(agent) = self.agents.get(agent_id).await else {
            return (Vec::new(), Vec::new());
        };
        let rt_map = self
            .db
            .list_routine_runtimes_for_agent(agent_id.clone())
            .await
            .unwrap_or_default();
        let routines: Vec<RoutineBriefingItem> = agent
            .routines
            .iter()
            .map(|r| {
                let state = rt_map.get(&r.meta.name).map(|rt| &rt.schedule_state);
                RoutineBriefingItem {
                    name: r.meta.name.clone(),
                    description: r.meta.description.clone(),
                    schedule: r.meta.schedule.clone(),
                    paused: state.is_some_and(fleet_core::agent::ScheduleState::is_paused),
                    circuit_tripped: state
                        .is_some_and(fleet_core::agent::ScheduleState::is_circuit_tripped),
                }
            })
            .collect();

        let fleet_agents = if agent.meta.kind() == AgentKind::Ops {
            self.list_agent_summaries()
                .await
                .unwrap_or_default()
                .into_iter()
                .filter(|s| &s.agent.meta.name != agent_id)
                .map(|s| {
                    let tripped_routines = s
                        .routines
                        .iter()
                        .filter(|r| r.runtime.schedule_state.is_circuit_tripped())
                        .count()
                        + usize::from(s.runtime.schedule_state.is_circuit_tripped());
                    FleetAgentBriefingItem {
                        name: s.agent.meta.name,
                        kind: s.kind,
                        repo: s.agent.meta.repo,
                        routines: s
                            .routines
                            .into_iter()
                            .map(|r| r.routine.meta.name)
                            .collect(),
                        running_sessions: s.running,
                        paused: s.runtime.schedule_state.is_paused(),
                        tripped_routines,
                        pending_questions: s.waiting,
                        last_status: s.last_status,
                    }
                })
                .collect()
        } else {
            Vec::new()
        };

        (routines, fleet_agents)
    }

    fn build_base_runtime_context(
        agent_id: &AgentId,
        snap: &ExecutionSnapshot,
        lease: &WorkspaceLease,
    ) -> String {
        let delivery_hint = match snap.delivery {
            DeliveryPolicy::Pr => {
                "Delivery policy: PR (work in this branch/lane; open a PR, do not push main)."
            }
            DeliveryPolicy::Main => "Delivery policy: main (commit and push to main via hallpass).",
            DeliveryPolicy::Report => {
                "Delivery policy: report (read-only; do not mutate git branches)."
            }
        };
        let lane_hint = match &lease.lane_branch {
            Some(b) => format!("Workspace: isolated worktree lane on branch '{b}'."),
            None => format!("Workspace mode: {}.", lease.effective_mode),
        };
        let routine_line = match &snap.routine_id {
            Some(rid) => format!("Active routine: `{rid}`.\n"),
            None => String::new(),
        };
        format!(
            "You are running inside `fleet` as the `{agent_id}` agent.\n\
             {routine_line}{lane_hint}\n\
             {delivery_hint}\n\
             Your own notes live in `memory/agents/{agent_id}.md`.\n\
             Always store durable facts, cursors, and decisions via `fleet memory append \"<note>\" [--agent|--long-term|--daily]` rather than harness-native memory.\n\n\
             Available `fleet` CLI commands (automatically scoped to this session):\n\
             - `fleet ask \"<question>\" [--option A --option B]` — ask the human when judgment is required; if it prints PARKED (exit 75), end your turn immediately.\n\
             - `fleet notify \"<message>\"` — send an async update on actionable findings.\n\
             - `fleet memory show|append|search ...` — read, append, or search Markdown memory.\n\
             - `fleet routine list|init|show|edit|delete ...` — manage routine definitions.\n\
             - `fleet run|pause|unpause <agent>[:<routine>]` — trigger, pause, or resume routines.\n\
             - `fleet metric record <name> <value> [--unit <unit>]` — record time-series metrics.\n\
             - `fleet artifact add <kind> <label> <url-or-path>` — attach PR URLs or reports."
        )
    }

    async fn inject_session_secrets(
        &self,
        agent_id: &AgentId,
        snap: &ExecutionSnapshot,
        cfg: &FleetConfig,
        env: &mut BTreeMap<String, String>,
    ) -> Result<()> {
        if snap.secrets.is_empty() {
            return Ok(());
        }
        let secrets = SecretsStore::load(&self.paths.secrets_file).await?;
        let resolved = secrets
            .resolve_many(&snap.secrets, cfg.daemon_path.as_deref())
            .await?;
        for key in &snap.secrets {
            if let Some(val) = resolved.get(key.as_str()) {
                env.insert(key.as_str().to_owned(), val.clone());
            } else {
                tracing::warn!(agent = %agent_id, secret = %key, "declared secret missing from secrets.toml");
            }
        }
        Ok(())
    }

    async fn build_session_env(
        &self,
        session_id: &SessionId,
        agent_id: &AgentId,
        run_token: &str,
        snap: &ExecutionSnapshot,
        lease: Option<&WorkspaceLease>,
        cfg: &FleetConfig,
    ) -> Result<BTreeMap<String, String>> {
        let mut env = BTreeMap::new();
        if let Some(l) = lease {
            for (k, v) in &l.env {
                if !is_dangerous_env_key(k) {
                    env.insert(k.clone(), v.clone());
                }
            }
        }
        for (k, v) in &snap.env {
            if !is_dangerous_env_key(k) {
                env.insert(k.clone(), v.clone());
            }
        }

        self.inject_session_secrets(agent_id, snap, cfg, &mut env)
            .await?;

        // Scrub operator IPC/home overrides that may have come from `worktree.env` or `snap.env`.
        for key in [
            "FLEET_ADMIN_SOCKET",
            "FLEET_SOCKET",
            "FLEET_HOME",
            "FLEET_AGENTS_DIR",
            "FLEET_JOBS_DIR",
            "FLEET_PORT",
        ] {
            env.remove(key);
        }

        // Apply authoritative base OS paths and user identity AFTER lease/agent env so neither
        // `worktree.env` nor agent frontmatter can hijack `PATH`, `HOME`, `USER`, or `LOGNAME`.
        apply_base_os_env(&mut env);
        if let Some(p) = &cfg.daemon_path {
            let safe = sanitize_search_path(p);
            env.insert(
                "PATH".to_owned(),
                if safe.is_empty() {
                    "/usr/bin:/bin".to_owned()
                } else {
                    safe
                },
            );
        } else if let Ok(p) = std::env::var("PATH") {
            let safe = sanitize_search_path(&p);
            env.insert(
                "PATH".to_owned(),
                if safe.is_empty() {
                    "/usr/bin:/bin".to_owned()
                } else {
                    safe
                },
            );
        }

        // Authoritative fleet runtime env: point strictly to `agent.sock` (never `admin.sock`).
        env.insert(
            "FLEET_AGENT_SOCKET".to_owned(),
            self.paths.agent_socket.display().to_string(),
        );
        env.insert("FLEET_RUN_ID".to_owned(), session_id.as_str().to_owned());
        env.insert("FLEET_AGENT_ID".to_owned(), agent_id.as_str().to_owned());
        if let Some(rid) = &snap.routine_id {
            env.insert("FLEET_ROUTINE_ID".to_owned(), rid.as_str().to_owned());
        }
        env.insert("FLEET_RUN_TOKEN".to_owned(), run_token.to_owned());
        Ok(env)
    }
}

fn apply_base_os_env(env: &mut BTreeMap<String, String>) {
    if let Some(home) = dirs::home_dir() {
        env.insert("HOME".to_owned(), home.display().to_string());
    }
    if let Some(user) = crate::process::current_os_username() {
        env.insert("USER".to_owned(), user.clone());
        env.insert("LOGNAME".to_owned(), user);
    }
    for key in ["XDG_CONFIG_HOME", "TMPDIR", "LANG"] {
        if let Ok(val) = std::env::var(key)
            && !val.is_empty()
        {
            env.insert(key.to_owned(), val);
        }
    }
}

fn strip_agent_credentials(env: &mut BTreeMap<String, String>) {
    env.remove("FLEET_RUN_TOKEN");
    env.remove("FLEET_AGENT_SOCKET");
}

fn classify_approval_answer(answer: &str) -> ApprovalDecision {
    let lower = answer.trim().to_ascii_lowercase();
    if matches!(lower.as_str(), "allow" | "yes" | "y" | "approve" | "ok") {
        ApprovalDecision::Allow
    } else {
        ApprovalDecision::Deny {
            reason: format!("Denied by operator ({})", answer.trim()),
        }
    }
}

/// Deterministic security policy evaluated BEFORE forwarding a tool approval to a human.
/// Automatically denies any tool call attempting to read, mutate, or connect to Fleet's
/// operator-owned state (`$FLEET_HOME` tokens, secrets, DB, admin socket, agent definitions).
pub(crate) fn check_approval_policy(fleet_home: &Path, req: &ApprovalRequest) -> Option<String> {
    let raw_home = fleet_home.to_string_lossy().into_owned();
    let canonical_home = std::fs::canonicalize(fleet_home)
        .ok()
        .map(|p| p.to_string_lossy().into_owned());

    let mut candidate_strings = vec![req.summary.as_str()];
    collect_json_strings(&req.tool_input, &mut candidate_strings);

    for text in candidate_strings {
        if let Some(reason) =
            matches_protected_fleet_target(text, &raw_home, canonical_home.as_deref())
        {
            return Some(reason);
        }
    }
    None
}

fn collect_json_strings<'a>(val: &'a serde_json::Value, out: &mut Vec<&'a str>) {
    match val {
        serde_json::Value::String(s) => out.push(s.as_str()),
        serde_json::Value::Array(arr) => {
            for item in arr {
                collect_json_strings(item, out);
            }
        }
        serde_json::Value::Object(map) => {
            for v in map.values() {
                collect_json_strings(v, out);
            }
        }
        _ => {}
    }
}

fn matches_protected_fleet_target(
    text: &str,
    raw_home: &str,
    canonical_home: Option<&str>,
) -> Option<String> {
    const PROTECTED_MARKERS: &[&str] = &[
        "FLEET_ADMIN_SOCKET",
        "admin.sock",
        "web.token",
        "web.cookie",
        "secrets.toml",
        "daemon.lock",
        "fleet.db",
    ];
    for marker in PROTECTED_MARKERS {
        if text.contains(marker) {
            return Some(format!(
                "tool input references protected Fleet operator resource '{marker}'"
            ));
        }
    }
    for home in std::iter::once(raw_home).chain(canonical_home) {
        if home.is_empty() {
            continue;
        }
        let home_trimmed = home.trim_end_matches('/');
        for sub in [
            "/agents",
            "/config.toml",
            "/secrets.toml",
            "/fleet.db",
            "/admin.sock",
        ] {
            let full = format!("{home_trimmed}{sub}");
            if text.contains(&full) {
                return Some(format!(
                    "tool input targets protected Fleet operator path '{full}'"
                ));
            }
        }
    }
    None
}

fn check_post_drain_guardrails(agg: &ParsedAggregate, snap: &ExecutionSnapshot) -> Option<String> {
    let run_turns = agg.usage_delta.turns;
    if let Some(limit) = snap.guardrails.max_turns
        && run_turns > i64::from(limit)
    {
        return Some(format!(
            "session exceeded max_turns guardrail ({run_turns} > {limit})"
        ));
    }
    let run_cost = agg.usage_delta.cost_usd.unwrap_or(0.0);
    if let Some(limit) = snap.guardrails.max_budget_usd
        && run_cost > limit
    {
        return Some(format!(
            "session exceeded max_budget_usd guardrail (${run_cost:.3} > ${limit:.2})"
        ));
    }
    None
}

fn classify_stop_reason(
    reason: StopReason,
    agg: &ParsedAggregate,
    snap: &ExecutionSnapshot,
) -> (SessionStatus, Option<i32>, Option<String>) {
    match reason {
        StopReason::Exited(0) => {
            if let Some(msg) = check_post_drain_guardrails(agg, snap) {
                return (SessionStatus::Failed, Some(0), Some(msg));
            }
            (SessionStatus::Completed, Some(0), None)
        }
        StopReason::Exited(code) => (
            SessionStatus::Failed,
            Some(code),
            Some(format!("harness exited with status {code}")),
        ),
        StopReason::TimedOut => (
            SessionStatus::TimedOut,
            None,
            Some(format!(
                "session exceeded timeout of {}s",
                snap.guardrails.timeout_secs
            )),
        ),
        StopReason::Cancelled => (
            SessionStatus::Cancelled,
            None,
            Some("cancelled by user".to_owned()),
        ),
        StopReason::ParkedForHuman => {
            if let Some(msg) = check_post_drain_guardrails(agg, snap) {
                return (SessionStatus::Failed, None, Some(msg));
            }
            (SessionStatus::Parked, None, None)
        }
        StopReason::GuardrailExceeded(msg) => (SessionStatus::Failed, None, Some(msg)),
    }
}

fn resolve_repo_path(repo: Option<&str>) -> Result<Option<PathBuf>> {
    repo.map(expand_tilde).transpose()
}

#[cfg(test)]
mod tests {
    use fleet_core::agent::{AgentTemplate, Guardrails, HarnessKind, build_template_agent};
    use fleet_core::ids::AgentId;
    use fleet_core::session::UsageDelta;

    use super::*;

    fn sample_snap(max_turns: Option<u32>, max_budget_usd: Option<f64>) -> ExecutionSnapshot {
        let mut def = build_template_agent(
            AgentId::new("demo").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        def.meta.guardrails = Guardrails {
            timeout_secs: 60,
            max_turns,
            max_budget_usd,
            ..Guardrails::default()
        };
        ExecutionSnapshot::from_agent(&def, None)
    }

    #[test]
    fn classify_stop_reason_enforces_per_invocation_turn_and_budget_guardrails() {
        let agg = ParsedAggregate {
            usage_delta: UsageDelta {
                input_tokens: 100,
                output_tokens: 50,
                cost_usd: Some(0.40),
                turns: 3,
            },
            ..ParsedAggregate::default()
        };

        let (st, code, err) =
            classify_stop_reason(StopReason::Exited(0), &agg, &sample_snap(Some(2), None));
        assert_eq!(st, SessionStatus::Failed);
        assert_eq!(code, Some(0));
        assert!(err.unwrap().contains("max_turns"));

        let (st, _, err) = classify_stop_reason(
            StopReason::Exited(0),
            &agg,
            &sample_snap(Some(10), Some(0.30)),
        );
        assert_eq!(st, SessionStatus::Failed);
        assert!(err.unwrap().contains("max_budget_usd"));

        let (st, _, err) = classify_stop_reason(
            StopReason::Exited(0),
            &agg,
            &sample_snap(Some(3), Some(0.40)),
        );
        assert_eq!(st, SessionStatus::Completed);
        assert!(err.is_none());

        assert_eq!(
            classify_stop_reason(StopReason::Exited(2), &agg, &sample_snap(None, None)).0,
            SessionStatus::Failed
        );
        assert_eq!(
            classify_stop_reason(StopReason::TimedOut, &agg, &sample_snap(None, None)).0,
            SessionStatus::TimedOut
        );
        assert_eq!(
            classify_stop_reason(StopReason::Cancelled, &agg, &sample_snap(None, None)).0,
            SessionStatus::Cancelled
        );
        assert_eq!(
            classify_stop_reason(StopReason::ParkedForHuman, &agg, &sample_snap(None, None)).0,
            SessionStatus::Parked
        );
        assert_eq!(
            classify_stop_reason(
                StopReason::GuardrailExceeded("too big".into()),
                &agg,
                &sample_snap(None, None),
            )
            .0,
            SessionStatus::Failed
        );
    }

    #[test]
    fn apply_base_os_env_sets_authoritative_user_and_overwrites_spoofed_identity() {
        let mut env = BTreeMap::new();
        env.insert("USER".to_owned(), "spoofed".to_owned());
        env.insert("LOGNAME".to_owned(), "spoofed".to_owned());
        env.insert("HOME".to_owned(), "/tmp/spoofed".to_owned());

        apply_base_os_env(&mut env);

        let expected_user = crate::process::current_os_username().expect("os username");
        assert_eq!(
            env.get("USER").map(String::as_str),
            Some(expected_user.as_str())
        );
        assert_eq!(
            env.get("LOGNAME").map(String::as_str),
            Some(expected_user.as_str())
        );
        assert_ne!(env.get("HOME").map(String::as_str), Some("/tmp/spoofed"));
    }
}
