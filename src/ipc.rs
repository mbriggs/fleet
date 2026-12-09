use std::path::Path;
use std::sync::Arc;

use anyhow::{Context, Result, bail};
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::watch;

use crate::domain::{
    ArtifactRecord, CalibrationSuggestion, DashboardEvent, HandoffRequest, MemoryFileSummary,
    MemorySearchHit, MessageRecord, MessageStatus, MetricPoint, OneShotSchedule, OneShotStatus,
    RegisteredWorkspace, RunEvent, RunRecord, TriggerKind,
};
use crate::jobs;
use crate::memory::{self, MemoryTarget};
use crate::runner::{AskOutcome, Runner};
use crate::workspaces::WorkspaceRegistry;

/// Envelope sent from the `fleet` CLI to the daemon over the Unix socket.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IpcEnvelope {
    /// When set (inside a running job process), restricts the call to agent-scoped verbs
    /// bound strictly to that run's `run_id` and `job_name`.
    pub run_token: Option<String>,
    pub request: IpcRequest,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum IpcRequest {
    Ping,
    DaemonDoctor,
    TriggerJob {
        job_name: String,
        trigger: TriggerKind,
        prompt_override: Option<String>,
        wait: bool,
    },
    ResumeRun {
        run_id: String,
        prompt: String,
        wait: bool,
    },
    CancelRun {
        run_id: String,
    },
    ListRuns {
        job_name: Option<String>,
        limit: usize,
    },
    GetRun {
        run_id: String,
    },
    ListEvents {
        run_id: String,
        limit: usize,
    },
    RateRun {
        run_id: String,
        rating: i32,
        note: Option<String>,
    },
    PauseJob {
        job_name: String,
    },
    UnpauseJob {
        job_name: String,
    },
    CalibrateJob {
        job_name: String,
    },
    ScheduleAdd {
        job_name: String,
        run_at: DateTime<Utc>,
        prompt_override: Option<String>,
    },
    ScheduleList {
        only_pending: bool,
    },
    ScheduleCancel {
        id: String,
    },
    Ask {
        body: String,
        options: Vec<String>,
        wait_secs: Option<u64>,
    },
    Notify {
        body: String,
        job_name: Option<String>,
    },
    AnswerMessage {
        message_id: String,
        answer: String,
    },
    ListMessages {
        pending_only: bool,
        limit: usize,
    },
    MetricRecord {
        job_name: Option<String>,
        name: String,
        value: f64,
        unit: Option<String>,
        tags_json: Option<String>,
    },
    MetricList {
        job_name: Option<String>,
        metric_name: Option<String>,
        limit: usize,
    },
    ArtifactAdd {
        kind: String,
        label: String,
        location: String,
    },
    ArtifactList {
        run_id: String,
    },
    TriggerHandoff {
        request: HandoffRequest,
        wait: bool,
    },
    WorkspaceList,
    MemoryList,
    MemoryRead {
        path: String,
    },
    MemoryAppend {
        target: String,
        note: String,
    },
    MemorySearch {
        query: String,
        limit: usize,
    },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "status", rename_all = "snake_case")]
pub enum IpcResponse {
    Ok { payload: Box<IpcPayload> },
    Err { message: String },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum IpcPayload {
    Pong {
        version: String,
        web_url: String,
        active_runs: usize,
        pending_questions: usize,
    },
    Doctor {
        path: String,
        checks: Vec<DoctorCheckItem>,
    },
    Run {
        run: Box<RunRecord>,
    },
    Runs {
        runs: Vec<RunRecord>,
    },
    Events {
        events: Vec<RunEvent>,
    },
    Calibration {
        suggestion: Option<CalibrationSuggestion>,
    },
    OneShot {
        schedule: OneShotSchedule,
    },
    OneShots {
        schedules: Vec<OneShotSchedule>,
    },
    Ask {
        outcome: AskOutcome,
    },
    Message {
        message: MessageRecord,
    },
    Messages {
        messages: Vec<MessageRecord>,
    },
    Metric {
        metric: MetricPoint,
    },
    Metrics {
        metrics: Vec<MetricPoint>,
    },
    Artifact {
        artifact: ArtifactRecord,
    },
    Artifacts {
        artifacts: Vec<ArtifactRecord>,
    },
    Workspaces {
        workspaces: Vec<RegisteredWorkspace>,
    },
    MemoryFiles {
        files: Vec<MemoryFileSummary>,
    },
    MemoryContent {
        path: String,
        content: String,
    },
    MemoryHits {
        hits: Vec<MemorySearchHit>,
    },
    Ack {
        message: String,
    },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DoctorCheckItem {
    pub name: String,
    pub ok: bool,
    pub detail: String,
}

/// Bind the Unix socket (`0600`) and serve IPC requests until shutdown.
pub async fn serve_unix_socket(
    socket_path: &Path,
    runner: Arc<Runner>,
    mut shutdown: watch::Receiver<bool>,
) -> Result<()> {
    if socket_path.exists() {
        let _ = std::fs::remove_file(socket_path);
    }
    if let Some(parent) = socket_path.parent() {
        std::fs::create_dir_all(parent)?;
    }

    let listener = UnixListener::bind(socket_path)
        .with_context(|| format!("binding Unix socket at {}", socket_path.display()))?;

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(socket_path, std::fs::Permissions::from_mode(0o600));
    }

    tracing::info!(socket = %socket_path.display(), "IPC Unix socket listening");

    loop {
        tokio::select! {
            _ = shutdown.changed() => break,
            accepted = listener.accept() => {
                match accepted {
                    Ok((stream, _)) => {
                        let r = Arc::clone(&runner);
                        tokio::spawn(async move {
                            if let Err(err) = handle_connection(stream, r).await {
                                tracing::debug!(error = %err, "IPC connection error");
                            }
                        });
                    }
                    Err(err) => {
                        tracing::warn!(error = %err, "UnixListener accept error");
                    }
                }
            }
        }
    }

    let _ = std::fs::remove_file(socket_path);
    Ok(())
}

async fn handle_connection(stream: UnixStream, runner: Arc<Runner>) -> Result<()> {
    // Kernel-verified peer process group check: if the connected process belongs to an active
    // run's process group, scope it to that run even if `FLEET_RUN_TOKEN` was unset.
    let peer_scoped = resolve_peer_run_scope(&stream, &runner).await;

    let (read_half, mut write_half) = stream.into_split();
    let mut reader = BufReader::new(read_half);
    let mut line = String::new();
    let n = reader.read_line(&mut line).await?;
    if n == 0 {
        return Ok(());
    }

    let response = match serde_json::from_str::<IpcEnvelope>(&line) {
        Ok(env) => match dispatch(&runner, env, peer_scoped).await {
            Ok(payload) => IpcResponse::Ok {
                payload: Box::new(payload),
            },
            Err(err) => IpcResponse::Err {
                message: format!("{err:#}"),
            },
        },
        Err(err) => IpcResponse::Err {
            message: format!("invalid IPC request JSON: {err}"),
        },
    };

    let mut encoded = serde_json::to_string(&response)?;
    encoded.push('\n');
    write_half.write_all(encoded.as_bytes()).await?;
    write_half.shutdown().await?;
    Ok(())
}

async fn resolve_peer_run_scope(
    stream: &UnixStream,
    runner: &Runner,
) -> Option<crate::runner::ScopedRunAuth> {
    #[cfg(unix)]
    {
        let pid = stream.peer_cred().ok().and_then(|c| c.pid())?;
        let pgid = nix::unistd::getpgid(Some(nix::unistd::Pid::from_raw(pid)))
            .ok()?
            .as_raw();
        runner.lookup_run_by_pgid(pgid).await
    }
    #[cfg(not(unix))]
    {
        let _ = (stream, runner);
        None
    }
}

/// Client helper used by the `fleet` CLI to send one request to the running daemon.
pub async fn send_request(
    socket_path: &Path,
    run_token: Option<String>,
    request: IpcRequest,
) -> Result<IpcPayload> {
    let mut stream = UnixStream::connect(socket_path).await.with_context(|| {
        format!(
            "could not connect to fleet daemon at {} (is `fleet daemon` running?)",
            socket_path.display()
        )
    })?;
    let envelope = IpcEnvelope { run_token, request };
    let mut encoded = serde_json::to_string(&envelope)?;
    encoded.push('\n');
    stream.write_all(encoded.as_bytes()).await?;
    stream.shutdown().await?;

    let mut reader = BufReader::new(stream);
    let mut line = String::new();
    let n = reader.read_line(&mut line).await?;
    if n == 0 {
        bail!("fleet daemon closed connection without a response");
    }
    match serde_json::from_str::<IpcResponse>(&line).context("parsing daemon response")? {
        IpcResponse::Ok { payload } => Ok(*payload),
        IpcResponse::Err { message } => bail!("{message}"),
    }
}

async fn dispatch(
    runner: &Arc<Runner>,
    env: IpcEnvelope,
    peer_scoped: Option<crate::runner::ScopedRunAuth>,
) -> Result<IpcPayload> {
    // Kernel PGID scope takes precedence over any env-supplied token so `unset FLEET_RUN_TOKEN`
    // cannot escalate a running job process to admin privileges.
    let scoped = if let Some(peer_auth) = peer_scoped {
        Some(peer_auth)
    } else if let Some(tok) = &env.run_token {
        let auth = runner
            .validate_run_token(tok)
            .await
            .context("invalid or expired FLEET_RUN_TOKEN")?;
        Some(auth)
    } else {
        None
    };

    if let Some(auth) = &scoped {
        let is_concierge = auth.job_name == runner.config().telegram.concierge_job;
        let allowed = matches!(
            env.request,
            IpcRequest::Ping
                | IpcRequest::Ask { .. }
                | IpcRequest::Notify { .. }
                | IpcRequest::MetricRecord { .. }
                | IpcRequest::MetricList { .. }
                | IpcRequest::ArtifactAdd { .. }
                | IpcRequest::ArtifactList { .. }
                | IpcRequest::ListRuns { .. }
                | IpcRequest::GetRun { .. }
                | IpcRequest::WorkspaceList
                | IpcRequest::MemoryList
                | IpcRequest::MemoryRead { .. }
                | IpcRequest::MemoryAppend { .. }
                | IpcRequest::MemorySearch { .. }
        ) || (is_concierge
            && matches!(
                env.request,
                IpcRequest::TriggerHandoff { .. }
                    | IpcRequest::TriggerJob { .. }
                    | IpcRequest::ScheduleAdd { .. }
                    | IpcRequest::ScheduleList { .. }
                    | IpcRequest::PauseJob { .. }
                    | IpcRequest::UnpauseJob { .. }
            ));
        if !allowed {
            bail!(
                "operation not permitted with scoped FLEET_RUN_TOKEN for run '{}'",
                auth.run_id
            );
        }
    }

    match env.request {
        IpcRequest::Ping => {
            let cfg = runner.config();
            let port = cfg.web_port.unwrap_or(runner.paths().web_port);
            let active_runs = runner.active_run_ids().await.len();
            let pending_questions = runner
                .db()
                .list_messages(Some(MessageStatus::Pending), 100)?
                .len();
            Ok(IpcPayload::Pong {
                version: env!("CARGO_PKG_VERSION").to_owned(),
                web_url: format!("http://{}:{port}", cfg.bind_host),
                active_runs,
                pending_questions,
            })
        }
        IpcRequest::DaemonDoctor => {
            let cfg = runner.config();
            let path = cfg
                .daemon_path
                .clone()
                .or_else(|| std::env::var("PATH").ok())
                .unwrap_or_default();
            let checks = run_daemon_doctor_checks(&path, runner).await;
            Ok(IpcPayload::Doctor { path, checks })
        }
        IpcRequest::TriggerJob {
            job_name,
            trigger,
            prompt_override,
            wait,
        } => {
            let run = runner
                .trigger_job(&job_name, trigger, prompt_override)
                .await?;
            let final_run = if wait {
                runner.wait_for_run(&run.id).await?
            } else {
                run
            };
            Ok(IpcPayload::Run {
                run: Box::new(final_run),
            })
        }
        IpcRequest::ResumeRun {
            run_id,
            prompt,
            wait,
        } => {
            let run = runner.resume_run(&run_id, &prompt).await?;
            let final_run = if wait {
                runner.wait_for_run(&run.id).await?
            } else {
                run
            };
            Ok(IpcPayload::Run {
                run: Box::new(final_run),
            })
        }
        IpcRequest::CancelRun { run_id } => {
            let run = runner.cancel_run(&run_id).await?;
            Ok(IpcPayload::Run { run: Box::new(run) })
        }
        IpcRequest::ListRuns { job_name, limit } => {
            let runs = runner.db().list_runs(job_name.as_deref(), limit)?;
            Ok(IpcPayload::Runs { runs })
        }
        IpcRequest::GetRun { run_id } => {
            let run = runner.db().resolve_run(&run_id)?;
            Ok(IpcPayload::Run { run: Box::new(run) })
        }
        IpcRequest::ListEvents { run_id, limit } => {
            let run = runner.db().resolve_run(&run_id)?;
            let events = runner.db().list_events(&run.id, limit)?;
            Ok(IpcPayload::Events { events })
        }
        IpcRequest::RateRun {
            run_id,
            rating,
            note,
        } => {
            let run = runner.db().resolve_run(&run_id)?;
            runner.db().rate_run(&run.id, Some(rating), note.as_deref())?;
            let updated = runner.db().resolve_run(&run.id)?;
            Ok(IpcPayload::Run {
                run: Box::new(updated),
            })
        }
        IpcRequest::PauseJob { job_name } => {
            let mut rt = runner.db().get_job_runtime(&job_name)?;
            rt.paused = true;
            runner.db().upsert_job_runtime(&rt)?;
            Ok(IpcPayload::Ack {
                message: format!("paused '{job_name}'"),
            })
        }
        IpcRequest::UnpauseJob { job_name } => {
            let mut rt = runner.db().get_job_runtime(&job_name)?;
            rt.paused = false;
            rt.circuit_tripped = false;
            rt.consecutive_failures = 0;
            runner.db().upsert_job_runtime(&rt)?;
            Ok(IpcPayload::Ack {
                message: format!("unpaused '{job_name}' and reset circuit breaker"),
            })
        }
        IpcRequest::CalibrateJob { job_name } => {
            let runs = runner.db().list_runs(Some(&job_name), 25)?;
            let suggestion = jobs::suggest_guardrails(&job_name, &runs);
            Ok(IpcPayload::Calibration { suggestion })
        }
        IpcRequest::ScheduleAdd {
            job_name,
            run_at,
            prompt_override,
        } => {
            // Verify job exists.
            let _ = jobs::load_job_by_name(&runner.paths().jobs_dir, &job_name)?;
            let id = uuid::Uuid::new_v4().to_string();
            let schedule = runner.db().add_one_shot(
                &id,
                &job_name,
                prompt_override.as_deref(),
                run_at,
            )?;
            Ok(IpcPayload::OneShot { schedule })
        }
        IpcRequest::ScheduleList { only_pending } => {
            let status = if only_pending {
                Some(OneShotStatus::Pending)
            } else {
                None
            };
            let schedules = runner.db().list_one_shots(status)?;
            Ok(IpcPayload::OneShots { schedules })
        }
        IpcRequest::ScheduleCancel { id } => {
            let ok = runner.db().cancel_one_shot(&id)?;
            if !ok {
                bail!("one-shot '{id}' not found or already triggered");
            }
            Ok(IpcPayload::Ack {
                message: format!("cancelled one-shot '{id}'"),
            })
        }
        IpcRequest::Ask {
            body,
            options,
            wait_secs,
        } => {
            let (run_id, job_name) = match &scoped {
                Some(a) => (Some(a.run_id.as_str()), Some(a.job_name.as_str())),
                None => (None, None),
            };
            let outcome = runner
                .ask_from_run(run_id, job_name, &body, &options, wait_secs)
                .await?;
            Ok(IpcPayload::Ask { outcome })
        }
        IpcRequest::Notify { body, job_name } => {
            let (run_id, effective_job) = match &scoped {
                Some(a) => (Some(a.run_id.as_str()), Some(a.job_name.as_str())),
                None => (None, job_name.as_deref()),
            };
            let message = runner
                .channels()
                .notify(run_id, effective_job, &body)
                .await?;
            Ok(IpcPayload::Message { message })
        }
        IpcRequest::AnswerMessage { message_id, answer } => {
            let _ = runner.answer_question(&message_id, &answer).await?;
            let message = runner
                .db()
                .get_message(&message_id)?
                .context("answered message missing")?;
            Ok(IpcPayload::Message { message })
        }
        IpcRequest::ListMessages {
            pending_only,
            limit,
        } => {
            let status = if pending_only {
                Some(MessageStatus::Pending)
            } else {
                None
            };
            let messages = runner.db().list_messages(status, limit)?;
            Ok(IpcPayload::Messages { messages })
        }
        IpcRequest::MetricRecord {
            job_name,
            name,
            value,
            unit,
            tags_json,
        } => {
            let job = resolve_job_scope(&scoped, job_name)?;
            let run_id = scoped.as_ref().map(|a| a.run_id.as_str());
            let metric = runner.db().record_metric(
                &job,
                run_id,
                &name,
                value,
                unit.as_deref(),
                tags_json.as_deref(),
            )?;
            if let Ok((rel_path, content)) = memory::append_metric_sample(
                &runner.paths().memory_dir,
                &job,
                &name,
                value,
                unit.as_deref(),
            ) {
                let scope = memory::scope_for_relative_path(&rel_path);
                let _ = runner.db().upsert_memory_doc(&rel_path, &scope, &content);
            }
            runner
                .channels()
                .emit_dashboard(DashboardEvent::MetricRecorded {
                    metric: metric.clone(),
                });
            Ok(IpcPayload::Metric { metric })
        }
        IpcRequest::MetricList {
            job_name,
            metric_name,
            limit,
        } => {
            let target = match &scoped {
                Some(a) => Some(a.job_name.clone()),
                None => job_name,
            };
            let metrics = runner
                .db()
                .list_metrics(target.as_deref(), metric_name.as_deref(), limit)?;
            Ok(IpcPayload::Metrics { metrics })
        }
        IpcRequest::ArtifactAdd {
            kind,
            label,
            location,
        } => {
            let auth = scoped.context("`fleet artifact add` requires FLEET_RUN_TOKEN inside a run")?;
            let artifact = runner.db().add_artifact(
                &auth.run_id,
                &auth.job_name,
                &kind,
                &label,
                &location,
            )?;
            Ok(IpcPayload::Artifact { artifact })
        }
        IpcRequest::ArtifactList { run_id } => {
            let run = runner.db().resolve_run(&run_id)?;
            let artifacts = runner.db().list_artifacts(&run.id)?;
            Ok(IpcPayload::Artifacts { artifacts })
        }
        IpcRequest::TriggerHandoff { request, wait } => {
            let run = runner.trigger_handoff(request).await?;
            let final_run = if wait {
                runner.wait_for_run(&run.id).await?
            } else {
                run
            };
            Ok(IpcPayload::Run {
                run: Box::new(final_run),
            })
        }
        IpcRequest::WorkspaceList => {
            let reg = WorkspaceRegistry::load(&runner.paths().workspaces_file)?;
            Ok(IpcPayload::Workspaces {
                workspaces: reg.list(),
            })
        }
        IpcRequest::MemoryList => {
            let files = memory::list_memory_files(&runner.paths().memory_dir)?;
            Ok(IpcPayload::MemoryFiles { files })
        }
        IpcRequest::MemoryRead { path } => {
            let resolved_path = if path == "job" {
                let job = resolve_job_scope(&scoped, None)?;
                MemoryTarget::Job(job).relative_path()?
            } else {
                path
            };
            let content = memory::read_memory_file(&runner.paths().memory_dir, &resolved_path)?;
            Ok(IpcPayload::MemoryContent {
                path: resolved_path,
                content,
            })
        }
        IpcRequest::MemoryAppend { target, note } => {
            let parsed = parse_memory_target_spec(&target, &scoped)?;
            let (clean_path, updated) =
                memory::append_memory_note(&runner.paths().memory_dir, &parsed, &note)?;
            let scope = memory::scope_for_relative_path(&clean_path);
            let _ = runner.db().upsert_memory_doc(&clean_path, &scope, &updated);
            // Mark the write in the conversation of the session that made it.
            if let Some(auth) = &scoped {
                let payload = serde_json::json!({ "path": clean_path }).to_string();
                let _ = runner
                    .db()
                    .append_event(&auth.run_id, "memory", Some(&note), Some(&payload));
                runner.channels().emit_dashboard(crate::domain::DashboardEvent::RunOutput {
                    run_id: auth.run_id.clone(),
                    kind: "memory".to_owned(),
                    text: note.clone(),
                });
            }
            Ok(IpcPayload::Ack {
                message: format!("appended to {clean_path}"),
            })
        }
        IpcRequest::MemorySearch { query, limit } => {
            let _ = runner.db().reindex_memory_dir(&runner.paths().memory_dir);
            let hits = runner.db().search_memory(&query, limit)?;
            Ok(IpcPayload::MemoryHits { hits })
        }
    }
}

fn parse_memory_target_spec(
    spec: &str,
    scoped: &Option<crate::runner::ScopedRunAuth>,
) -> Result<MemoryTarget> {
    if spec == "long_term" || spec == "long-term" || spec == "MEMORY.md" {
        return Ok(MemoryTarget::LongTerm);
    }
    if spec == "daily" {
        return Ok(MemoryTarget::Daily(None));
    }
    if let Some(date_str) = spec.strip_prefix("daily:") {
        let d = chrono::NaiveDate::parse_from_str(date_str, "%Y-%m-%d")
            .with_context(|| format!("invalid date '{date_str}' (expected YYYY-MM-DD)"))?;
        return Ok(MemoryTarget::Daily(Some(d)));
    }
    if let Some(ws) = spec.strip_prefix("workspace:") {
        return Ok(MemoryTarget::Workspace(ws.to_owned()));
    }
    if spec == "job" {
        let job = resolve_job_scope(scoped, None)?;
        return Ok(MemoryTarget::Job(job));
    }
    if let Some(job_name) = spec.strip_prefix("job:") {
        let job = resolve_job_scope(scoped, Some(job_name.to_owned()))?;
        return Ok(MemoryTarget::Job(job));
    }
    bail!("unknown memory target '{spec}' (expected daily, long_term, workspace:<name>, or job[:<name>])")
}

fn resolve_job_scope(
    scoped: &Option<crate::runner::ScopedRunAuth>,
    requested: Option<String>,
) -> Result<String> {
    if let Some(auth) = scoped {
        // Running agents are strictly pinned to their own job's namespace.
        return Ok(auth.job_name.clone());
    }
    requested.context("--job <name> is required outside a running fleet job")
}

async fn run_daemon_doctor_checks(path: &str, runner: &Arc<Runner>) -> Vec<DoctorCheckItem> {
    let mut checks = Vec::new();
    for bin in ["claude", "codex", "agy", "git"] {
        let out = tokio::process::Command::new("/bin/sh")
            .args(["-c", &format!("command -v {bin}")])
            .env("PATH", path)
            .output()
            .await;
        match out {
            Ok(o) if o.status.success() => checks.push(DoctorCheckItem {
                name: format!("harness:{bin}"),
                ok: true,
                detail: String::from_utf8_lossy(&o.stdout).trim().to_owned(),
            }),
            _ => checks.push(DoctorCheckItem {
                name: format!("harness:{bin}"),
                ok: false,
                detail: format!("{bin} not found in daemon PATH"),
            }),
        }
    }

    // Check hallpass broker status if installed.
    let hallpass_bin = Path::new("/opt/hallpass/bin/hallpass");
    if hallpass_bin.is_file() {
        let out = tokio::process::Command::new(hallpass_bin)
            .arg("status")
            .output()
            .await;
        match out {
            Ok(o) if o.status.success() => checks.push(DoctorCheckItem {
                name: "hallpass".to_owned(),
                ok: true,
                detail: String::from_utf8_lossy(&o.stdout)
                    .lines()
                    .next()
                    .unwrap_or("ok")
                    .trim()
                    .to_owned(),
            }),
            Ok(o) => checks.push(DoctorCheckItem {
                name: "hallpass".to_owned(),
                ok: false,
                detail: String::from_utf8_lossy(&o.stderr).trim().to_owned(),
            }),
            Err(e) => checks.push(DoctorCheckItem {
                name: "hallpass".to_owned(),
                ok: false,
                detail: e.to_string(),
            }),
        }
    } else {
        checks.push(DoctorCheckItem {
            name: "hallpass".to_owned(),
            ok: true,
            detail: "not installed at /opt/hallpass/bin/hallpass (optional)".to_owned(),
        });
    }

    // Check Telegram bot connectivity if configured.
    if let Some(tg) = runner.channels().telegram_client() {
        match tg.get_me().await {
            Ok(username) => checks.push(DoctorCheckItem {
                name: "telegram".to_owned(),
                ok: true,
                detail: format!("connected as @{username}"),
            }),
            Err(e) => checks.push(DoctorCheckItem {
                name: "telegram".to_owned(),
                ok: false,
                detail: e.to_string(),
            }),
        }
    } else if let Some(err) = runner.channels().telegram_error() {
        checks.push(DoctorCheckItem {
            name: "telegram".to_owned(),
            ok: false,
            detail: err.to_owned(),
        });
    } else {
        checks.push(DoctorCheckItem {
            name: "telegram".to_owned(),
            ok: true,
            detail: "disabled".to_owned(),
        });
    }

    checks
}
