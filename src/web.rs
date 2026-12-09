use std::net::SocketAddr;
use std::sync::Arc;

use anyhow::{Context, Result};
use axum::extract::{Path as AxumPath, Query, State};
use axum::extract::Request;
use axum::http::{Method, StatusCode};
use axum::middleware::{self, Next};
use axum::response::Response;
use axum::extract::ws::{Message, WebSocket, WebSocketUpgrade};
use axum::response::{Html, IntoResponse, Json};
use axum::routing::{delete, get, post};
use axum::Router;
use serde::{Deserialize, Serialize};
use tokio::sync::{broadcast, watch};
use tokio::sync::broadcast::error::RecvError;

use crate::domain::{
    CalibrationSuggestion, DashboardEvent, HandoffRequest, JobDef, MemoryFileSummary,
    MemorySearchHit, MessageStatus, OneShotStatus, RegisteredWorkspace, TriggerKind,
};
use crate::agents;
use crate::jobs;
use crate::memory;
use crate::runner::Runner;
use crate::workspaces::WorkspaceRegistry;

const DASHBOARD_HTML: &str = include_str!("../assets/dashboard/index.html");

#[derive(Clone)]
struct WebState {
    runner: Arc<Runner>,
    events_tx: broadcast::Sender<DashboardEvent>,
}

/// Build the Axum router (exposed publicly so integration tests can drive it directly).
pub fn build_router(runner: Arc<Runner>, events_tx: broadcast::Sender<DashboardEvent>) -> Router {
    let state = WebState { runner, events_tx };
    Router::new()
        .route("/", get(index_html))
        .route("/api/overview", get(api_overview))
        .route("/api/agents", get(api_agents))
        .route("/api/agents/{name}", get(api_agent_detail))
        .route("/api/agents/{name}/conversation", get(api_agent_conversation))
        .route("/api/agents/{name}/messages", post(api_agent_message))
        .route("/api/jobs", get(api_jobs).post(api_create_job))
        .route("/api/jobs/{name}/run", post(api_trigger_job))
        .route("/api/jobs/{name}/pause", post(api_pause_job))
        .route("/api/jobs/{name}/unpause", post(api_unpause_job))
        .route("/api/jobs/{name}/calibrate", get(api_calibrate_job))
        .route("/api/jobs/{name}/calibrate/apply", post(api_apply_calibration))
        .route(
            "/api/jobs/{name}/source",
            get(api_get_job_source).put(api_put_job_source),
        )
        .route("/api/runs", get(api_runs))
        .route("/api/runs/{id}", get(api_run_detail))
        .route("/api/runs/{id}/raw", get(api_run_raw_log))
        .route("/api/runs/{id}/diff", get(api_run_diff))
        .route("/api/runs/{id}/resume", post(api_resume_run))
        .route("/api/runs/{id}/cancel", post(api_cancel_run))
        .route("/api/runs/{id}/rate", post(api_rate_run))
        .route("/api/messages", get(api_messages))
        .route("/api/messages/{id}/answer", post(api_answer_message))
        .route("/api/metrics", get(api_metrics))
        .route("/api/schedules", get(api_schedules))
        .route("/api/workspaces", get(api_workspaces).post(api_upsert_workspace))
        .route("/api/workspaces/{name}", delete(api_delete_workspace))
        .route("/api/handoffs", post(api_create_handoff))
        .route("/api/memory", get(api_memory_list))
        .route("/api/memory/file", get(api_memory_read).put(api_memory_write))
        .route("/api/memory/search", get(api_memory_search))
        .route("/api/memory/charts", get(api_memory_charts))
        .route("/api/live", get(api_live))
        .route("/api/events", get(api_events_gone))
        .layer(middleware::from_fn_with_state(state.clone(), announce_changes))
        .with_state(state)
}

pub async fn serve_web(
    bind_host: &str,
    port: u16,
    runner: Arc<Runner>,
    events_tx: broadcast::Sender<DashboardEvent>,
    mut shutdown: watch::Receiver<bool>,
) -> Result<()> {
    let addr: SocketAddr = format!("{bind_host}:{port}")
        .parse()
        .with_context(|| format!("invalid bind address {bind_host}:{port}"))?;
    let listener = tokio::net::TcpListener::bind(addr)
        .await
        .with_context(|| format!("binding dashboard HTTP server on {addr}"))?;
    tracing::info!(url = %format!("http://{addr}"), "dashboard HTTP server listening");

    let app = build_router(runner, events_tx);
    axum::serve(listener, app)
        .with_graceful_shutdown(async move {
            let _ = shutdown.changed().await;
        })
        .await
        .context("dashboard HTTP server error")
}

/// After any successful change to agents or memory through the API, tell open pages to refetch.
/// Doing this in one layer means no handler can forget it, and a page never shows a roster
/// that is missing an agent someone just created.
async fn announce_changes(State(st): State<WebState>, req: Request, next: Next) -> Response {
    let mutating = req.method() != Method::GET && req.method() != Method::HEAD;
    let path = req.uri().path().to_owned();
    let response = next.run(req).await;
    if mutating && response.status().is_success() {
        let scope = if path.starts_with("/api/memory") {
            Some("memory")
        } else if path.starts_with("/api/jobs") || path.starts_with("/api/workspaces") {
            Some("agents")
        } else {
            None
        };
        if let Some(scope) = scope {
            let _ = st.events_tx.send(DashboardEvent::Changed {
                scope: scope.to_owned(),
            });
        }
    }
    response
}

async fn index_html() -> Html<&'static str> {
    Html(DASHBOARD_HTML)
}

#[derive(Serialize)]
struct JobWithRuntime {
    job: JobDef,
    runtime: crate::db::JobRuntimeState,
    calibration: Option<CalibrationSuggestion>,
}

async fn api_overview(State(st): State<WebState>) -> impl IntoResponse {
    let jobs_list = jobs::load_jobs(&st.runner.paths().jobs_dir).unwrap_or_default();
    let runs = st.runner.db().list_runs(None, 40).unwrap_or_default();
    let pending_messages = st
        .runner
        .db()
        .list_messages(Some(MessageStatus::Pending), 50)
        .unwrap_or_default();
    let schedules = st
        .runner
        .db()
        .list_one_shots(Some(OneShotStatus::Pending))
        .unwrap_or_default();
    let active_count = runs.iter().filter(|r| r.status.is_active()).count();
    let completed = runs
        .iter()
        .filter(|r| r.status == crate::domain::RunStatus::Completed)
        .count();
    let failed = runs.iter().filter(|r| r.status.is_failure()).count();
    let total_cost: f64 = runs
        .iter()
        .filter_map(|r| r.cost_usd)
        .fold(0.0, |acc, c| acc + c);

    Json(serde_json::json!({
        "version": env!("CARGO_PKG_VERSION"),
        "jobs_count": jobs_list.len(),
        "active_runs": active_count,
        "completed_runs": completed,
        "failed_runs": failed,
        "pending_questions": pending_messages.len(),
        "pending_one_shots": schedules.len(),
        "recent_cost_usd": total_cost,
    }))
}

fn agent_inputs(
    runner: &Runner,
) -> Result<(Vec<JobDef>, Vec<RegisteredWorkspace>, String), ApiError> {
    let jobs_list = jobs::load_jobs(&runner.paths().jobs_dir)?;
    let workspaces = WorkspaceRegistry::load(&runner.paths().workspaces_file)?.list();
    Ok((jobs_list, workspaces, runner.config().telegram.concierge_job))
}

async fn api_agents(
    State(st): State<WebState>,
) -> Result<Json<Vec<agents::AgentSummary>>, ApiError> {
    let (jobs_list, workspaces, concierge) = agent_inputs(&st.runner)?;
    let sources = agents::AgentSources {
        jobs: &jobs_list,
        workspaces: &workspaces,
        concierge_job: &concierge,
    };
    let pending = agents::pending_questions(st.runner.db())?;
    let mut out = Vec::new();
    for name in sources.names() {
        if let Some(summary) = agents::summarize(st.runner.db(), &sources, &name, &pending)? {
            out.push(summary);
        }
    }
    Ok(Json(out))
}

async fn api_agent_detail(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let (jobs_list, workspaces, concierge) = agent_inputs(&st.runner)?;
    let sources = agents::AgentSources {
        jobs: &jobs_list,
        workspaces: &workspaces,
        concierge_job: &concierge,
    };
    let pending = agents::pending_questions(st.runner.db())?;
    let summary = agents::summarize(st.runner.db(), &sources, &name, &pending)?
        .with_context(|| format!("no agent named '{name}'"))?;
    let sessions = st.runner.db().list_runs_for_agent(&name, 100)?;
    let calibration = jobs::suggest_guardrails(&name, &sessions);
    let one_shots: Vec<_> = st
        .runner
        .db()
        .list_one_shots(Some(OneShotStatus::Pending))?
        .into_iter()
        .filter(|o| o.job_name == name)
        .collect();
    Ok(Json(serde_json::json!({
        "agent": summary,
        "job": sources.job(&name),
        "workspace": sources.workspace(&name),
        "runtime": st.runner.db().get_job_runtime(&name)?,
        "calibration": calibration,
        "sessions": sessions,
        "one_shots": one_shots,
    })))
}

#[derive(Deserialize)]
struct ConversationQuery {
    sessions: Option<usize>,
}

async fn api_agent_conversation(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
    Query(q): Query<ConversationQuery>,
) -> Result<Json<Vec<agents::Session>>, ApiError> {
    let sessions = agents::conversation(st.runner.db(), &name, q.sessions.unwrap_or(30).min(200))?;
    Ok(Json(sessions))
}

#[derive(Deserialize)]
struct AgentMessageBody {
    text: String,
    mode: Option<crate::domain::HandoffMode>,
}

async fn api_agent_message(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
    Json(body): Json<AgentMessageBody>,
) -> Result<Json<serde_json::Value>, ApiError> {
    if body.text.trim().is_empty() {
        return Err(anyhow::anyhow!("message cannot be empty").into());
    }
    // The concierge may first wait for its previous turn to finish; don't hold the request open.
    if name == st.runner.config().telegram.concierge_job {
        let runner = Arc::clone(&st.runner);
        let text = body.text.clone();
        tokio::spawn(async move {
            match runner.message_agent(&name, &text, None).await {
                Ok(run) => {
                    let _ = runner.wait_for_run(&run.id).await;
                    crate::concierge::touch(&runner);
                }
                Err(err) => tracing::warn!(error = %format!("{err:#}"), "concierge message failed"),
            }
        });
        return Ok(Json(serde_json::json!({ "queued": true })));
    }
    let run = st.runner.message_agent(&name, &body.text, body.mode).await?;
    Ok(Json(serde_json::json!({ "queued": false, "run_id": run.id })))
}

async fn api_jobs(State(st): State<WebState>) -> Result<Json<Vec<JobWithRuntime>>, ApiError> {
    let list = jobs::load_jobs(&st.runner.paths().jobs_dir)?;
    let mut out = Vec::with_capacity(list.len());
    for job in list {
        let runtime = st.runner.db().get_job_runtime(&job.meta.name)?;
        let runs = st.runner.db().list_runs(Some(&job.meta.name), 20)?;
        let calibration = jobs::suggest_guardrails(&job.meta.name, &runs);
        out.push(JobWithRuntime {
            job,
            runtime,
            calibration,
        });
    }
    Ok(Json(out))
}

#[derive(Deserialize)]
struct CreateJobBody {
    name: String,
    #[serde(default = "default_template_name")]
    template: String,
    #[serde(default = "default_harness_name")]
    harness: String,
    repo: Option<String>,
}

fn default_template_name() -> String {
    "default".to_owned()
}

fn default_harness_name() -> String {
    "claude".to_owned()
}

async fn api_create_job(
    State(st): State<WebState>,
    Json(body): Json<CreateJobBody>,
) -> Result<Json<JobDef>, ApiError> {
    let tmpl: jobs::JobTemplate = body
        .template
        .parse()
        .map_err(|e: String| ApiError(anyhow::anyhow!(e)))?;
    let harness: crate::domain::HarnessKind = body
        .harness
        .parse()
        .map_err(|e: String| ApiError(anyhow::anyhow!(e)))?;
    let dest = st.runner.paths().jobs_dir.join(format!("{}.md", body.name));
    if dest.exists() {
        return Err(ApiError(anyhow::anyhow!(
            "job '{}' already exists at {}",
            body.name,
            dest.display()
        )));
    }
    let repo = body.repo.filter(|s| !s.trim().is_empty());
    let job = jobs::build_template_job(&body.name, tmpl, harness, repo, dest);
    jobs::save_job_file(&job)?;
    Ok(Json(job))
}

#[derive(Deserialize)]
struct TriggerBody {
    prompt_override: Option<String>,
    #[serde(default)]
    calibration: bool,
}

async fn api_trigger_job(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
    body: Option<Json<TriggerBody>>,
) -> Result<Json<crate::domain::RunRecord>, ApiError> {
    let (trigger, prompt) = match body {
        Some(Json(b)) => (
            if b.calibration {
                TriggerKind::Calibration
            } else {
                TriggerKind::Manual
            },
            b.prompt_override,
        ),
        None => (TriggerKind::Manual, None),
    };
    let run = st.runner.trigger_job(&name, trigger, prompt).await?;
    Ok(Json(run))
}

async fn api_pause_job(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let mut rt = st.runner.db().get_job_runtime(&name)?;
    rt.paused = true;
    st.runner.db().upsert_job_runtime(&rt)?;
    Ok(Json(serde_json::json!({ "ok": true, "paused": true })))
}

async fn api_unpause_job(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let mut rt = st.runner.db().get_job_runtime(&name)?;
    rt.paused = false;
    rt.circuit_tripped = false;
    rt.consecutive_failures = 0;
    st.runner.db().upsert_job_runtime(&rt)?;
    Ok(Json(serde_json::json!({ "ok": true, "paused": false })))
}

async fn api_calibrate_job(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<Option<CalibrationSuggestion>>, ApiError> {
    let runs = st.runner.db().list_runs(Some(&name), 25)?;
    Ok(Json(jobs::suggest_guardrails(&name, &runs)))
}

async fn api_apply_calibration(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let mut job = jobs::load_job_by_name(&st.runner.paths().jobs_dir, &name)?;
    let runs = st.runner.db().list_runs(Some(&name), 25)?;
    let suggestion = jobs::suggest_guardrails(&name, &runs)
        .context("no completed runs available to compute calibration guardrails")?;
    job.meta.guardrails = suggestion.suggested.clone();
    jobs::save_job_file(&job)?;
    Ok(Json(serde_json::json!({
        "applied": true,
        "job": job,
        "suggestion": suggestion,
    })))
}

async fn api_get_job_source(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let job = jobs::load_job_by_name(&st.runner.paths().jobs_dir, &name)?;
    let content = std::fs::read_to_string(&job.source_path)
        .with_context(|| format!("reading {}", job.source_path.display()))?;
    Ok(Json(serde_json::json!({
        "name": job.meta.name,
        "path": job.source_path.display().to_string(),
        "content": content,
    })))
}

#[derive(Deserialize)]
struct PutJobSourceBody {
    content: String,
}

async fn api_put_job_source(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
    Json(body): Json<PutJobSourceBody>,
) -> Result<Json<JobDef>, ApiError> {
    let existing = jobs::load_job_by_name(&st.runner.paths().jobs_dir, &name)?;
    let parsed = jobs::parse_job_markdown(&body.content, &existing.source_path)?;
    if parsed.meta.name != name {
        return Err(anyhow::anyhow!(
            "frontmatter `name` ('{}') must match job file name ('{name}')",
            parsed.meta.name
        )
        .into());
    }
    std::fs::write(&existing.source_path, &body.content)
        .with_context(|| format!("writing {}", existing.source_path.display()))?;
    Ok(Json(parsed))
}

#[derive(Deserialize)]
struct RunsQuery {
    job: Option<String>,
    limit: Option<usize>,
}

async fn api_runs(
    State(st): State<WebState>,
    Query(q): Query<RunsQuery>,
) -> Result<Json<Vec<crate::domain::RunRecord>>, ApiError> {
    let runs = st
        .runner
        .db()
        .list_runs(q.job.as_deref(), q.limit.unwrap_or(50))?;
    Ok(Json(runs))
}

async fn api_run_detail(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let run = st.runner.db().resolve_run(&id)?;
    let events = st.runner.db().list_events(&run.id, 500)?;
    let artifacts = st.runner.db().list_artifacts(&run.id)?;
    let messages: Vec<_> = st
        .runner
        .db()
        .list_messages(None, 200)?
        .into_iter()
        .filter(|m| m.run_id.as_deref() == Some(run.id.as_str()))
        .collect();
    Ok(Json(serde_json::json!({
        "run": run,
        "events": events,
        "artifacts": artifacts,
        "messages": messages,
    })))
}

async fn api_run_raw_log(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    const MAX_RAW_BYTES: usize = 262_144;
    let run = st.runner.db().resolve_run(&id)?;
    let path = std::path::Path::new(&run.log_path);
    if !path.is_file() {
        return Ok(Json(serde_json::json!({
            "run_id": run.id,
            "log_path": run.log_path,
            "raw": "",
            "truncated": false,
        })));
    }
    let bytes = std::fs::read(path).with_context(|| format!("reading {}", path.display()))?;
    let (slice, truncated) = if bytes.len() > MAX_RAW_BYTES {
        let start = bytes.len().saturating_sub(MAX_RAW_BYTES);
        (&bytes[start..], true)
    } else {
        (bytes.as_slice(), false)
    };
    let raw = String::from_utf8_lossy(slice).into_owned();
    Ok(Json(serde_json::json!({
        "run_id": run.id,
        "log_path": run.log_path,
        "raw": raw,
        "truncated": truncated,
    })))
}

async fn api_run_diff(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    const MAX_DIFF_BYTES: usize = 131_072;
    let run = st.runner.db().resolve_run(&id)?;
    let workdir = std::path::Path::new(&run.workdir);
    if !workdir.is_dir() {
        return Ok(Json(serde_json::json!({
            "available": false,
            "reason": "Worktree directory is no longer present on disk — inspect the PR or raw log.",
            "stat": "",
            "diff": "",
            "truncated": false,
        })));
    }
    let is_git = tokio::process::Command::new("git")
        .args(["-C", &run.workdir, "rev-parse", "--is-inside-work-tree"])
        .output()
        .await
        .is_ok_and(|o| o.status.success());
    if !is_git {
        return Ok(Json(serde_json::json!({
            "available": false,
            "reason": "Run workdir is not a git repository.",
            "stat": "",
            "diff": "",
            "truncated": false,
        })));
    }

    let status = run_git_capture(&run.workdir, &["status", "--short"]).await;
    let mut stat = run_git_capture(&run.workdir, &["diff", "--stat", "HEAD"]).await;
    let mut diff = run_git_capture(&run.workdir, &["diff", "HEAD"]).await;
    let mut source = "working-tree";

    if diff.trim().is_empty() && run.lane_branch.is_some() {
        let branch_stat = run_git_capture(&run.workdir, &["diff", "--stat", "main...HEAD"]).await;
        let branch_diff = run_git_capture(&run.workdir, &["diff", "main...HEAD"]).await;
        if !branch_diff.trim().is_empty() {
            stat = branch_stat;
            diff = branch_diff;
            source = "branch-vs-main";
        }
    }

    let truncated = diff.len() > MAX_DIFF_BYTES;
    if truncated {
        let clipped: String = diff.chars().take(MAX_DIFF_BYTES).collect();
        diff = clipped;
    }

    Ok(Json(serde_json::json!({
        "available": true,
        "source": source,
        "status": status,
        "stat": stat,
        "diff": diff,
        "truncated": truncated,
    })))
}

async fn run_git_capture(workdir: &str, args: &[&str]) -> String {
    match tokio::process::Command::new("git")
        .arg("-C")
        .arg(workdir)
        .args(args)
        .output()
        .await
    {
        Ok(o) if o.status.success() => String::from_utf8_lossy(&o.stdout).into_owned(),
        _ => String::new(),
    }
}

#[derive(Deserialize)]
struct ResumeBody {
    prompt: String,
}

async fn api_resume_run(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
    Json(body): Json<ResumeBody>,
) -> Result<Json<crate::domain::RunRecord>, ApiError> {
    let run = st.runner.resume_run(&id, &body.prompt).await?;
    Ok(Json(run))
}

async fn api_cancel_run(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
) -> Result<Json<crate::domain::RunRecord>, ApiError> {
    let run = st.runner.cancel_run(&id).await?;
    Ok(Json(run))
}

#[derive(Deserialize)]
struct RateBody {
    rating: Option<i32>,
    note: Option<String>,
}

async fn api_rate_run(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
    Json(body): Json<RateBody>,
) -> Result<Json<crate::domain::RunRecord>, ApiError> {
    let run = st.runner.db().resolve_run(&id)?;
    st.runner
        .db()
        .rate_run(&run.id, body.rating, body.note.as_deref())?;
    Ok(Json(st.runner.db().resolve_run(&run.id)?))
}

#[derive(Deserialize)]
struct MessagesQuery {
    pending: Option<bool>,
}

async fn api_messages(
    State(st): State<WebState>,
    Query(q): Query<MessagesQuery>,
) -> Result<Json<Vec<crate::domain::MessageRecord>>, ApiError> {
    let status = if q.pending.unwrap_or(false) {
        Some(MessageStatus::Pending)
    } else {
        None
    };
    let msgs = st.runner.db().list_messages(status, 100)?;
    Ok(Json(msgs))
}

#[derive(Deserialize)]
struct AnswerBody {
    answer: String,
}

async fn api_answer_message(
    State(st): State<WebState>,
    AxumPath(id): AxumPath<String>,
    Json(body): Json<AnswerBody>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let resumed = st.runner.answer_question(&id, &body.answer).await?;
    Ok(Json(serde_json::json!({
        "ok": true,
        "resumed_run_id": resumed.map(|r| r.id),
    })))
}

#[derive(Deserialize)]
struct MetricsQuery {
    job: Option<String>,
    name: Option<String>,
    limit: Option<usize>,
}

async fn api_metrics(
    State(st): State<WebState>,
    Query(q): Query<MetricsQuery>,
) -> Result<Json<Vec<crate::domain::MetricPoint>>, ApiError> {
    let metrics = st.runner.db().list_metrics(
        q.job.as_deref(),
        q.name.as_deref(),
        q.limit.unwrap_or(200),
    )?;
    Ok(Json(metrics))
}

async fn api_schedules(
    State(st): State<WebState>,
) -> Result<Json<Vec<crate::domain::OneShotSchedule>>, ApiError> {
    let schedules = st.runner.db().list_one_shots(None)?;
    Ok(Json(schedules))
}

async fn api_workspaces(
    State(st): State<WebState>,
) -> Result<Json<Vec<RegisteredWorkspace>>, ApiError> {
    let reg = WorkspaceRegistry::load(&st.runner.paths().workspaces_file)?;
    Ok(Json(reg.list()))
}

async fn api_upsert_workspace(
    State(st): State<WebState>,
    Json(body): Json<RegisteredWorkspace>,
) -> Result<Json<RegisteredWorkspace>, ApiError> {
    let mut reg = WorkspaceRegistry::load(&st.runner.paths().workspaces_file)?;
    let saved = reg.upsert(body)?;
    reg.save(&st.runner.paths().workspaces_file)?;
    Ok(Json(saved))
}

async fn api_delete_workspace(
    State(st): State<WebState>,
    AxumPath(name): AxumPath<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let mut reg = WorkspaceRegistry::load(&st.runner.paths().workspaces_file)?;
    let deleted = reg.remove(&name);
    reg.save(&st.runner.paths().workspaces_file)?;
    Ok(Json(serde_json::json!({ "deleted": deleted })))
}

async fn api_create_handoff(
    State(st): State<WebState>,
    Json(body): Json<HandoffRequest>,
) -> Result<Json<crate::domain::RunRecord>, ApiError> {
    let run = st.runner.trigger_handoff(body).await?;
    Ok(Json(run))
}

async fn api_memory_list(
    State(st): State<WebState>,
) -> Result<Json<Vec<MemoryFileSummary>>, ApiError> {
    let files = memory::list_memory_files(&st.runner.paths().memory_dir)?;
    Ok(Json(files))
}

#[derive(Deserialize)]
struct MemoryReadQuery {
    path: String,
}

async fn api_memory_read(
    State(st): State<WebState>,
    Query(q): Query<MemoryReadQuery>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let content = memory::read_memory_file(&st.runner.paths().memory_dir, &q.path)?;
    Ok(Json(serde_json::json!({ "path": q.path, "content": content })))
}

#[derive(Deserialize)]
struct MemoryWriteBody {
    path: String,
    content: String,
}

async fn api_memory_write(
    State(st): State<WebState>,
    Json(body): Json<MemoryWriteBody>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let clean = memory::write_memory_file(&st.runner.paths().memory_dir, &body.path, &body.content)?;
    let scope = memory::scope_for_relative_path(&clean);
    let _ = st.runner.db().upsert_memory_doc(&clean, &scope, &body.content);
    Ok(Json(serde_json::json!({ "path": clean, "saved": true })))
}

#[derive(Deserialize)]
struct MemorySearchQuery {
    q: String,
    limit: Option<usize>,
}

async fn api_memory_search(
    State(st): State<WebState>,
    Query(q): Query<MemorySearchQuery>,
) -> Result<Json<Vec<MemorySearchHit>>, ApiError> {
    let _ = st.runner.db().reindex_memory_dir(&st.runner.paths().memory_dir);
    let hits = st.runner.db().search_memory(&q.q, q.limit.unwrap_or(20))?;
    Ok(Json(hits))
}

async fn api_memory_charts(
    State(st): State<WebState>,
) -> Result<Json<Vec<memory::MemoryMetricChart>>, ApiError> {
    let charts = memory::collect_memory_charts(&st.runner.paths().memory_dir)?;
    Ok(Json(charts))
}

/// Live dashboard events over a WebSocket. Browsers cap plain HTTP/1.1 at six connections
/// per host, and a long-lived event stream holds one of them for as long as the tab is open,
/// so a handful of tabs used to starve every other request. WebSockets sit outside that pool.
async fn api_live(State(st): State<WebState>, ws: WebSocketUpgrade) -> impl IntoResponse {
    let rx = st.events_tx.subscribe();
    ws.on_upgrade(move |socket| forward_live_events(socket, rx))
}

async fn forward_live_events(mut socket: WebSocket, mut rx: broadcast::Receiver<DashboardEvent>) {
    let mut ping = tokio::time::interval(std::time::Duration::from_secs(25));
    ping.tick().await;
    loop {
        let outgoing = tokio::select! {
            ev = rx.recv() => match ev {
                Ok(ev) => serde_json::to_string(&ev).unwrap_or_else(|_| "{}".to_owned()),
                // Fell behind: tell the page to refetch everything rather than miss updates.
                Err(RecvError::Lagged(_)) => r#"{"type":"resync"}"#.to_owned(),
                Err(RecvError::Closed) => break,
            },
            incoming = socket.recv() => match incoming {
                Some(Ok(Message::Close(_))) | None | Some(Err(_)) => break,
                Some(Ok(_)) => continue,
            },
            _ = ping.tick() => {
                if socket.send(Message::Ping(Vec::new().into())).await.is_err() {
                    break;
                }
                continue;
            }
        };
        if socket.send(Message::Text(outgoing.into())).await.is_err() {
            break;
        }
    }
}

/// The old server-sent event stream. Dashboard tabs opened before the WebSocket switch keep
/// reconnecting to it after every daemon restart; answering 410 makes `EventSource` give up
/// for good, so stale tabs stop holding the browser's few HTTP connections.
async fn api_events_gone() -> impl IntoResponse {
    (
        StatusCode::GONE,
        "Live events moved to /api/live. Reload this dashboard tab.",
    )
}

struct ApiError(anyhow::Error);

impl From<anyhow::Error> for ApiError {
    fn from(value: anyhow::Error) -> Self {
        Self(value)
    }
}

impl IntoResponse for ApiError {
    fn into_response(self) -> axum::response::Response {
        (
            StatusCode::BAD_REQUEST,
            Json(serde_json::json!({ "error": format!("{:#}", self.0) })),
        )
            .into_response()
    }
}
