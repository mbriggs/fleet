use std::sync::Arc;

use axum::Json;
use axum::extract::ws::{Message, WebSocket};
use axum::extract::{Extension, Path, Query, State, WebSocketUpgrade};
use axum::http::header::{CACHE_CONTROL, CONTENT_TYPE};
use axum::http::{HeaderValue, StatusCode};
use axum::response::{Html, IntoResponse, Response};
use fleet_api::{
    AddArtifactRequest, AddScheduleRequest, AgentDetailDto, AgentSourceResponse, AgentSummaryDto,
    AnswerQuestionRequest, AnswerQuestionResponse, AppendMemoryRequest, AppendMemoryResponse,
    ArtifactsListResponse, AskRequest, AskResponse, AuthNonceResponse, CancelScheduleResponse,
    ConversationSessionDto, CreateAgentRequest, CreateRoutineRequest, DoctorCheckItem,
    DoctorResponse, HealthResponse, MemoryFileResponse, MemoryListResponse, MemorySearchResponse,
    MetricsListResponse, NotificationDto, NotificationsListResponse, NotifyRequest, QuestionDto,
    RateSessionRequest, RawLogResponse, RecordMetricRequest, ResumeSessionRequest,
    RoutineSourceResponse, RoutineSummaryDto, SchedulesListResponse, SendMessageRequest,
    SendMessageResponse, SessionDetailResponse, SessionEventDto, SessionSummaryDto,
    TriggerAgentRequest, UpdateAgentSourceRequest, UpdateRoutineSourceRequest, WriteMemoryRequest,
};
use fleet_core::agent::{CalibrationSuggestion, PauseAction};
use fleet_core::caller::Caller;
use fleet_core::error::FleetError;
use fleet_core::ids::{AgentId, OneShotId, QuestionId, RelMemoryPath, RoutineId};
use fleet_core::message::{OneShotStatus, QuestionStatus};
use fleet_core::session::TriggerKind;
use fleet_runtime::{CalibrationMode, CreateAgentInput, CreateRoutineInput, FleetService};
use serde::Deserialize;

use crate::error::{ApiError, ApiResult};

const APP_VERSION: &str = env!("CARGO_PKG_VERSION");

pub async fn index_html() -> Html<&'static str> {
    Html(fleet_assets::DASHBOARD_HTML)
}

pub async fn dashboard_asset(Path(path): Path<String>) -> Response {
    let Some(file) = fleet_assets::DASHBOARD_DIR.get_file(&path) else {
        return StatusCode::NOT_FOUND.into_response();
    };
    let content_type = match path.rsplit('.').next() {
        Some("js") => "application/javascript; charset=utf-8",
        Some("css") => "text/css; charset=utf-8",
        Some("html") => "text/html; charset=utf-8",
        Some("svg") => "image/svg+xml",
        Some("woff2") => "font/woff2",
        _ => "application/octet-stream",
    };
    let mut resp = (StatusCode::OK, file.contents()).into_response();
    resp.headers_mut()
        .insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-cache"));
    resp
}

pub async fn deprecated_sse_gone() -> impl IntoResponse {
    (
        StatusCode::GONE,
        Json(serde_json::json!({
            "error": "/api/events SSE has been replaced by WebSocket /api/live"
        })),
    )
}

pub async fn api_health(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
) -> ApiResult<Json<HealthResponse>> {
    caller.require_dispatch()?;
    let summary = svc.health_summary().await?;
    let cfg = svc.config();
    let port = svc.paths().effective_port(&cfg);
    let url_host = fleet_core::config::format_url_host(&cfg.bind_host);
    Ok(Json(HealthResponse {
        version: APP_VERSION.to_owned(),
        dashboard_url: format!("http://{url_host}:{port}"),
        agents_count: summary.agents_count,
        running_sessions: summary.running_sessions,
        parked_sessions: summary.parked_sessions,
        pending_questions: summary.pending_questions,
        started_at: Some(summary.started_at),
        uptime_secs: summary.uptime_secs,
        interrupted_on_boot: summary.interrupted_on_boot,
        tripped_circuits: summary.tripped_circuits,
        failed_notifications: summary.failed_notifications,
        telegram: summary.telegram,
        scheduler: summary.scheduler,
        ops_watchdog: summary.ops_watchdog,
    }))
}

pub async fn api_issue_auth_nonce(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
) -> ApiResult<Json<AuthNonceResponse>> {
    let nonce = svc.issue_web_auth_nonce(&caller).await?;
    Ok(Json(AuthNonceResponse { nonce }))
}

pub async fn api_doctor(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
) -> ApiResult<Json<DoctorResponse>> {
    let (path, checks) = svc.run_doctor_checks(&caller).await?;
    Ok(Json(DoctorResponse {
        path,
        checks: checks
            .into_iter()
            .map(|c| DoctorCheckItem {
                name: c.name,
                ok: c.ok,
                detail: c.detail,
            })
            .collect(),
    }))
}

#[derive(Debug, Deserialize)]
pub struct NotificationsQuery {
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub since: Option<String>,
    #[serde(default = "default_notifications_limit")]
    pub limit: usize,
}

const fn default_notifications_limit() -> usize {
    50
}

pub async fn api_list_notifications(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Query(q): Query<NotificationsQuery>,
) -> ApiResult<Json<NotificationsListResponse>> {
    let agent = q.agent.map(AgentId::new).transpose()?;
    let since = fleet_core::health::parse_optional_rfc3339(q.since.as_deref())?;
    let rows = svc
        .list_notifications(&caller, agent, since, q.limit)
        .await?;
    Ok(Json(rows.iter().map(NotificationDto::from).collect()))
}

// --- Agents ---

pub async fn api_list_agents(
    State(svc): State<Arc<FleetService>>,
) -> ApiResult<Json<Vec<AgentSummaryDto>>> {
    let summaries = svc.list_agent_summaries().await?;
    Ok(Json(
        summaries.into_iter().map(to_agent_summary_dto).collect(),
    ))
}

pub async fn api_create_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<CreateAgentRequest>,
) -> ApiResult<(StatusCode, Json<AgentSummaryDto>)> {
    let created = svc
        .create_agent(
            &caller,
            CreateAgentInput {
                name: req.name,
                template: req.template,
                harness: req.harness,
                repo: req.repo,
                description: req.description,
                workspace: req.workspace,
                delivery: req.delivery,
                post_check: req.post_check,
            },
        )
        .await?;
    let detail = svc.get_agent_detail(&created.meta.name).await?;
    Ok((
        StatusCode::CREATED,
        Json(to_agent_summary_dto(detail.summary)),
    ))
}

pub async fn api_get_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<AgentDetailDto>> {
    let id = AgentId::new(name)?;
    caller.authorize_agent_scope(&id)?;
    let detail = svc.get_agent_detail(&id).await?;
    let guardrails = detail.summary.agent.meta.guardrails.clone();
    Ok(Json(AgentDetailDto {
        agent: to_agent_summary_dto(detail.summary),
        guardrails,
        calibration: detail.calibration,
        one_shots: detail.one_shots,
        sessions: detail
            .sessions
            .iter()
            .map(SessionSummaryDto::from)
            .collect(),
    }))
}

pub async fn api_delete_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<serde_json::Value>> {
    let id = AgentId::new(name)?;
    svc.delete_agent(&caller, &id).await?;
    Ok(Json(serde_json::json!({ "deleted": id })))
}

#[derive(Debug, Deserialize)]
pub struct ConversationQuery {
    #[serde(default = "default_sessions_limit")]
    pub sessions: usize,
}

const fn default_sessions_limit() -> usize {
    30
}

pub async fn api_agent_conversation(
    State(svc): State<Arc<FleetService>>,
    Path(name): Path<String>,
    Query(q): Query<ConversationQuery>,
) -> ApiResult<Json<Vec<ConversationSessionDto>>> {
    let id = AgentId::new(name)?;
    let conv = svc.get_conversation(&id, q.sessions.clamp(1, 200)).await?;
    let out = conv
        .into_iter()
        .map(|s| ConversationSessionDto {
            session: SessionSummaryDto::from(&s.session),
            events: s.events.iter().map(SessionEventDto::from).collect(),
            questions: s.questions.iter().map(QuestionDto::from).collect(),
            notifications: s.notifications.iter().map(NotificationDto::from).collect(),
        })
        .collect();
    Ok(Json(out))
}

pub async fn api_send_message(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
    Json(req): Json<SendMessageRequest>,
) -> ApiResult<Json<SendMessageResponse>> {
    let id = AgentId::new(name)?;
    let mut session = svc.send_message(&caller, &id, &req.text, req.mode).await?;
    if req.wait {
        session = svc.wait_for_session(&session.id).await?;
    }
    Ok(Json(SendMessageResponse {
        session_id: session.id.clone(),
        session: SessionSummaryDto::from(&session),
    }))
}

pub async fn api_trigger_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
    body: Option<Json<TriggerAgentRequest>>,
) -> ApiResult<Json<SessionSummaryDto>> {
    let id = AgentId::new(name)?;
    let req = body.map(|Json(v)| v).unwrap_or_default();
    let trigger = req.trigger.unwrap_or(TriggerKind::Manual);
    let mut session = svc
        .trigger_agent(&caller, &id, trigger, req.prompt_override)
        .await?;
    if req.wait {
        session = svc.wait_for_session(&session.id).await?;
    }
    Ok(Json(SessionSummaryDto::from(&session)))
}

pub async fn api_pause_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<serde_json::Value>> {
    set_agent_pause_state(&svc, &caller, name, PauseAction::Pause).await
}

pub async fn api_unpause_agent(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<serde_json::Value>> {
    set_agent_pause_state(&svc, &caller, name, PauseAction::Unpause).await
}

async fn set_agent_pause_state(
    svc: &FleetService,
    caller: &Caller,
    name: String,
    action: PauseAction,
) -> ApiResult<Json<serde_json::Value>> {
    let id = AgentId::new(name)?;
    let rt = svc.set_paused(caller, &id, None, action).await?;
    Ok(Json(serde_json::json!({
        "agent_id": id,
        "paused": rt.schedule_state.is_paused(),
    })))
}

pub async fn api_calibrate_agent_dry(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<CalibrationSuggestion>> {
    calibrate_agent_mode(&svc, &caller, name, CalibrationMode::DryRun).await
}

pub async fn api_calibrate_agent_apply(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<CalibrationSuggestion>> {
    calibrate_agent_mode(&svc, &caller, name, CalibrationMode::Apply).await
}

async fn calibrate_agent_mode(
    svc: &FleetService,
    caller: &Caller,
    name: String,
    mode: CalibrationMode,
) -> ApiResult<Json<CalibrationSuggestion>> {
    let id = AgentId::new(name)?;
    Ok(Json(svc.calibrate_agent(caller, &id, mode).await?))
}

pub async fn api_get_avatar(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Response> {
    let data = svc.agent_avatar(&caller, &AgentId::new(name)?).await?;
    Ok((
        [
            (CONTENT_TYPE, "image/png"),
            (CACHE_CONTROL, "private, max-age=3600"),
        ],
        data,
    )
        .into_response())
}

pub async fn api_put_avatar(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
    pixels: axum::body::Bytes,
) -> ApiResult<Json<()>> {
    svc.set_agent_avatar(&caller, &AgentId::new(name)?, Some(pixels.to_vec()))
        .await?;
    Ok(Json(()))
}

pub async fn api_delete_avatar(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<()>> {
    svc.set_agent_avatar(&caller, &AgentId::new(name)?, None)
        .await?;
    Ok(Json(()))
}

pub async fn api_get_agent_source(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<AgentSourceResponse>> {
    let id = AgentId::new(name)?;
    let (path, content) = svc.get_agent_source(&caller, &id).await?;
    Ok(Json(AgentSourceResponse { path, content }))
}

pub async fn api_put_agent_source(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
    Json(req): Json<UpdateAgentSourceRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    let id = AgentId::new(name)?;
    let updated = svc.update_agent_source(&caller, &id, &req.content).await?;
    Ok(Json(serde_json::json!({ "name": updated.meta.name })))
}

// --- Routines ---

pub async fn api_list_routines(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
) -> ApiResult<Json<Vec<RoutineSummaryDto>>> {
    let id = AgentId::new(name)?;
    caller.authorize_agent_scope(&id)?;
    let detail = svc.get_agent_detail(&id).await?;
    Ok(Json(
        detail
            .summary
            .routines
            .into_iter()
            .map(to_routine_summary_dto)
            .collect(),
    ))
}

pub async fn api_create_routine(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(name): Path<String>,
    Json(req): Json<CreateRoutineRequest>,
) -> ApiResult<(StatusCode, Json<RoutineSummaryDto>)> {
    let agent_id = AgentId::new(name)?;
    let created = svc
        .create_routine(
            &caller,
            &agent_id,
            CreateRoutineInput {
                name: req.name,
                template: req.template,
                schedule: req.schedule,
                description: req.description,
                instructions: req.instructions,
            },
        )
        .await?;
    let detail = svc.get_agent_detail(&agent_id).await?;
    let summary = detail
        .summary
        .routines
        .into_iter()
        .find(|r| r.routine.meta.name == created.meta.name)
        .map(to_routine_summary_dto)
        .ok_or_else(|| {
            ApiError(FleetError::Internal(
                "newly created routine missing from summary".to_owned(),
            ))
        })?;
    Ok((StatusCode::CREATED, Json(summary)))
}

pub async fn api_delete_routine(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
) -> ApiResult<Json<serde_json::Value>> {
    let agent_id = AgentId::new(name)?;
    let routine_id = RoutineId::new(routine)?;
    svc.delete_routine(&caller, &agent_id, &routine_id).await?;
    Ok(Json(serde_json::json!({
        "agent_id": agent_id,
        "deleted": routine_id,
    })))
}

pub async fn api_get_routine_source(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
) -> ApiResult<Json<RoutineSourceResponse>> {
    let agent_id = AgentId::new(name)?;
    let routine_id = RoutineId::new(routine)?;
    let (path, content) = svc
        .get_routine_source(&caller, &agent_id, &routine_id)
        .await?;
    Ok(Json(RoutineSourceResponse { path, content }))
}

pub async fn api_put_routine_source(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
    Json(req): Json<UpdateRoutineSourceRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    let agent_id = AgentId::new(name)?;
    let routine_id = RoutineId::new(routine)?;
    let updated = svc
        .update_routine_source(&caller, &agent_id, &routine_id, &req.content)
        .await?;
    Ok(Json(serde_json::json!({
        "agent_id": agent_id,
        "name": updated.meta.name,
    })))
}

pub async fn api_trigger_routine(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
    body: Option<Json<TriggerAgentRequest>>,
) -> ApiResult<Json<SessionSummaryDto>> {
    let agent_id = AgentId::new(name)?;
    let routine_id = RoutineId::new(routine)?;
    let req = body.map(|Json(v)| v).unwrap_or_default();
    let trigger = req.trigger.unwrap_or(TriggerKind::Manual);
    let mut session = svc
        .trigger_routine(
            &caller,
            &agent_id,
            &routine_id,
            trigger,
            req.prompt_override,
        )
        .await?;
    if req.wait {
        session = svc.wait_for_session(&session.id).await?;
    }
    Ok(Json(SessionSummaryDto::from(&session)))
}

pub async fn api_pause_routine(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
) -> ApiResult<Json<serde_json::Value>> {
    set_routine_pause_state(&svc, &caller, name, routine, PauseAction::Pause).await
}

pub async fn api_unpause_routine(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path((name, routine)): Path<(String, String)>,
) -> ApiResult<Json<serde_json::Value>> {
    set_routine_pause_state(&svc, &caller, name, routine, PauseAction::Unpause).await
}

async fn set_routine_pause_state(
    svc: &FleetService,
    caller: &Caller,
    name: String,
    routine: String,
    action: PauseAction,
) -> ApiResult<Json<serde_json::Value>> {
    let agent_id = AgentId::new(name)?;
    let routine_id = RoutineId::new(routine)?;
    let rt = svc
        .set_paused(caller, &agent_id, Some(&routine_id), action)
        .await?;
    Ok(Json(serde_json::json!({
        "agent_id": agent_id,
        "routine_id": routine_id,
        "paused": rt.schedule_state.is_paused(),
    })))
}

// --- Sessions ---

#[derive(Debug, Deserialize)]
pub struct ListSessionsQuery {
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default = "default_list_limit")]
    pub limit: usize,
}

const fn default_list_limit() -> usize {
    50
}

pub async fn api_list_sessions(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Query(q): Query<ListSessionsQuery>,
) -> ApiResult<Json<Vec<SessionSummaryDto>>> {
    let requested = q.agent.map(AgentId::new).transpose()?;
    let agent = match &caller {
        Caller::Operator => requested,
        Caller::Agent(auth) if auth.has(fleet_core::agent::AgentCapability::DispatchAgents) => {
            requested
        }
        Caller::Agent(auth) => {
            if let Some(ref target) = requested {
                caller.authorize_agent_scope(target)?;
            }
            Some(auth.agent_id.clone())
        }
    };
    let sessions = svc.list_sessions(agent, q.limit.clamp(1, 500)).await?;
    Ok(Json(sessions.iter().map(SessionSummaryDto::from).collect()))
}

pub async fn api_get_session(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
) -> ApiResult<Json<SessionDetailResponse>> {
    let (session, events, artifacts) = svc.get_session_detail(&id).await?;
    caller.authorize_agent_scope(&session.agent_id)?;
    Ok(Json(SessionDetailResponse {
        session: SessionSummaryDto::from(&session),
        events: events.iter().map(SessionEventDto::from).collect(),
        artifacts,
    }))
}

pub async fn api_session_raw_log(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
) -> ApiResult<Json<RawLogResponse>> {
    let (session, _, _) = svc.get_session_detail(&id).await?;
    caller.authorize_agent_scope(&session.agent_id)?;
    let slice = svc.read_raw_log_tail(&id).await?;
    Ok(Json(RawLogResponse {
        raw: slice.raw,
        log_path: slice.log_path,
        truncated: slice.truncated,
    }))
}

pub async fn api_cancel_session(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
) -> ApiResult<Json<SessionSummaryDto>> {
    let session = svc.cancel_session(&caller, &id).await?;
    Ok(Json(SessionSummaryDto::from(&session)))
}

pub async fn api_resume_session(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
    Json(req): Json<ResumeSessionRequest>,
) -> ApiResult<Json<SessionSummaryDto>> {
    let mut session = svc.resume_session(&caller, &id, &req.prompt).await?;
    if req.wait {
        session = svc.wait_for_session(&session.id).await?;
    }
    Ok(Json(SessionSummaryDto::from(&session)))
}

pub async fn api_rate_session(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
    Json(req): Json<RateSessionRequest>,
) -> ApiResult<Json<SessionSummaryDto>> {
    let session = svc.rate_session(&caller, &id, req.rating, req.note).await?;
    Ok(Json(SessionSummaryDto::from(&session)))
}

// --- Questions & notifications ---

#[derive(Debug, Deserialize)]
pub struct ListQuestionsQuery {
    #[serde(default)]
    pub pending: bool,
    #[serde(default = "default_questions_limit")]
    pub limit: usize,
}

const fn default_questions_limit() -> usize {
    100
}

pub async fn api_list_questions(
    State(svc): State<Arc<FleetService>>,
    Query(q): Query<ListQuestionsQuery>,
) -> ApiResult<Json<Vec<QuestionDto>>> {
    let status = q.pending.then_some(QuestionStatus::Pending);
    let list = svc.list_questions(status, q.limit.clamp(1, 500)).await?;
    Ok(Json(list.iter().map(QuestionDto::from).collect()))
}

pub async fn api_ask(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<AskRequest>,
) -> ApiResult<Json<AskResponse>> {
    let outcome = svc
        .ask(&caller, &req.body, req.options, req.wait_secs)
        .await?;
    Ok(Json(AskResponse { outcome }))
}

pub async fn api_answer_question(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
    Json(req): Json<AnswerQuestionRequest>,
) -> ApiResult<Json<AnswerQuestionResponse>> {
    let qid = QuestionId::parse(id)?;
    let (question, resumed) = svc.answer_question(&caller, &qid, &req.answer).await?;
    Ok(Json(AnswerQuestionResponse {
        question: QuestionDto::from(&question),
        resumed_session_id: resumed.map(|s| s.id),
    }))
}

pub async fn api_notify(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<NotifyRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    let id = svc.notify(&caller, req.agent_id, &req.body).await?;
    Ok(Json(serde_json::json!({ "id": id })))
}

// --- Memory ---

pub async fn api_list_memory(
    State(svc): State<Arc<FleetService>>,
) -> ApiResult<Json<MemoryListResponse>> {
    Ok(Json(svc.list_memory().await?))
}

pub async fn api_memory_charts(
    State(svc): State<Arc<FleetService>>,
) -> ApiResult<Json<Vec<fleet_core::message::MemoryMetricChart>>> {
    Ok(Json(svc.list_memory_charts().await?))
}

#[derive(Debug, Deserialize)]
pub struct MemoryPathQuery {
    pub path: String,
}

pub async fn api_read_memory(
    State(svc): State<Arc<FleetService>>,
    Query(q): Query<MemoryPathQuery>,
) -> ApiResult<Json<MemoryFileResponse>> {
    let rel = RelMemoryPath::parse(q.path)?;
    let content = svc.read_memory(&rel).await?;
    Ok(Json(MemoryFileResponse { path: rel, content }))
}

pub async fn api_write_memory(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<WriteMemoryRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    svc.write_memory(&caller, &req.path, &req.content).await?;
    Ok(Json(serde_json::json!({ "path": req.path })))
}

pub async fn api_append_memory(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<AppendMemoryRequest>,
) -> ApiResult<Json<AppendMemoryResponse>> {
    let path = svc.append_memory(&caller, &req.target, &req.note).await?;
    Ok(Json(AppendMemoryResponse { path }))
}

#[derive(Debug, Deserialize)]
pub struct MemorySearchQuery {
    pub q: String,
    #[serde(default = "default_search_limit")]
    pub limit: usize,
}

const fn default_search_limit() -> usize {
    20
}

pub async fn api_search_memory(
    State(svc): State<Arc<FleetService>>,
    Query(q): Query<MemorySearchQuery>,
) -> ApiResult<Json<MemorySearchResponse>> {
    Ok(Json(svc.search_memory(&q.q, q.limit.clamp(1, 100)).await?))
}

// --- Metrics, artifacts, schedules ---

#[derive(Debug, Deserialize)]
pub struct MetricsQuery {
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub name: Option<String>,
    #[serde(default = "default_metrics_limit")]
    pub limit: usize,
}

const fn default_metrics_limit() -> usize {
    200
}

pub async fn api_list_metrics(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Query(q): Query<MetricsQuery>,
) -> ApiResult<Json<MetricsListResponse>> {
    let agent = q.agent.map(AgentId::new).transpose()?;
    let points = svc
        .list_metrics(&caller, agent, q.name, q.limit.clamp(1, 2_000))
        .await?;
    Ok(Json(points))
}

pub async fn api_record_metric(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<RecordMetricRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    let point = svc
        .record_metric(
            &caller,
            req.agent_id,
            &req.name,
            req.value,
            req.unit,
            req.tags,
        )
        .await?;
    Ok(Json(serde_json::json!({ "id": point.id })))
}

pub async fn api_add_artifact(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<AddArtifactRequest>,
) -> ApiResult<Json<serde_json::Value>> {
    let art = svc
        .add_artifact(&caller, &req.kind, &req.label, &req.location)
        .await?;
    Ok(Json(serde_json::json!({ "id": art.id })))
}

pub async fn api_list_artifacts(
    State(svc): State<Arc<FleetService>>,
    Path(session_id): Path<String>,
) -> ApiResult<Json<ArtifactsListResponse>> {
    Ok(Json(svc.list_artifacts(&session_id).await?))
}

#[derive(Debug, Deserialize)]
pub struct SchedulesQuery {
    #[serde(default)]
    pub pending: bool,
}

pub async fn api_list_schedules(
    State(svc): State<Arc<FleetService>>,
    Query(q): Query<SchedulesQuery>,
) -> ApiResult<Json<SchedulesListResponse>> {
    let filter = q.pending.then_some(OneShotStatus::Pending);
    Ok(Json(svc.list_one_shots(filter).await?))
}

pub async fn api_add_schedule(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Json(req): Json<AddScheduleRequest>,
) -> ApiResult<Json<fleet_core::message::OneShotSchedule>> {
    let sched = svc
        .add_one_shot(
            &caller,
            req.agent_id,
            req.routine_id,
            req.run_at,
            req.prompt_override,
        )
        .await?;
    Ok(Json(sched))
}

pub async fn api_cancel_schedule(
    State(svc): State<Arc<FleetService>>,
    Extension(caller): Extension<Caller>,
    Path(id): Path<String>,
) -> ApiResult<Json<CancelScheduleResponse>> {
    let oid = OneShotId::parse(id)?;
    let cancelled = svc.cancel_one_shot(&caller, &oid).await?;
    Ok(Json(CancelScheduleResponse { id: oid, cancelled }))
}

// --- WebSocket /api/live ---

pub async fn api_live_ws(State(svc): State<Arc<FleetService>>, ws: WebSocketUpgrade) -> Response {
    ws.on_upgrade(move |socket| drive_live_socket(socket, svc))
}

async fn drive_live_socket(mut socket: WebSocket, svc: Arc<FleetService>) {
    let mut rx = svc.subscribe_events();
    let shutdown = svc.shutdown_token();
    loop {
        tokio::select! {
            () = shutdown.cancelled() => {
                let _ = socket.send(Message::Close(None)).await;
                return;
            }
            ev = rx.recv() => {
                match ev {
                    Ok(domain_ev) => {
                        if let Ok(json) = serde_json::to_string(&domain_ev)
                            && socket.send(Message::Text(json.into())).await.is_err()
                        {
                            return;
                        }
                    }
                    Err(tokio::sync::broadcast::error::RecvError::Lagged(_)) => {
                        let resync = serde_json::json!({"type": "changed", "scope": "agents"});
                        if socket.send(Message::Text(resync.to_string().into())).await.is_err() {
                            return;
                        }
                    }
                    Err(tokio::sync::broadcast::error::RecvError::Closed) => return,
                }
            }
            incoming = socket.recv() => {
                match incoming {
                    Some(Ok(Message::Close(_)) | Err(_)) | None => return,
                    Some(Ok(Message::Ping(payload))) => {
                        if socket.send(Message::Pong(payload)).await.is_err() {
                            return;
                        }
                    }
                    Some(Ok(_)) => {}
                }
            }
        }
    }
}

fn to_routine_summary_dto(r: fleet_runtime::RoutineSummary) -> RoutineSummaryDto {
    RoutineSummaryDto {
        name: r.routine.meta.name,
        description: r.routine.meta.description,
        schedule: r.routine.meta.schedule,
        model: r.routine.meta.model,
        delivery: r.routine.meta.delivery,
        next_run_at: r.next_run_at,
        paused: r.runtime.schedule_state.is_paused(),
        circuit_tripped: r.runtime.schedule_state.is_circuit_tripped(),
        consecutive_failures: r.runtime.schedule_state.consecutive_failures(),
    }
}

fn to_agent_summary_dto(s: fleet_runtime::AgentSummary) -> AgentSummaryDto {
    AgentSummaryDto {
        avatar_version: s.agent.avatar_version,
        name: s.agent.meta.name,
        kind: s.kind,
        description: s.agent.meta.description,
        harness: s.agent.meta.harness,
        model: s.agent.meta.model,
        next_run_at: s.next_run_at,
        paused: s.runtime.schedule_state.is_paused(),
        circuit_tripped: s.runtime.schedule_state.is_circuit_tripped(),
        consecutive_failures: s.runtime.schedule_state.consecutive_failures(),
        repo_path: s.agent.meta.repo,
        delivery: s.agent.meta.delivery,
        handoff_default: s.agent.meta.handoff_default,
        routines: s.routines.into_iter().map(to_routine_summary_dto).collect(),
        running: s.running,
        waiting: s.waiting,
        last_status: s.last_status,
        last_activity_at: s.last_activity_at,
        last_line: s.last_line,
        notes_path: s.notes_path,
    }
}
