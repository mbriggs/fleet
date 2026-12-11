//! Wire request and response DTOs shared by `fleet-web` (server) and `fleet-cli` (UDS client).
//! Keeps persistence and internal domain shapes off the wire.

use chrono::{DateTime, Utc};
use fleet_core::agent::{
    AgentKind, AgentTemplate, CalibrationSuggestion, DeliveryPolicy, Guardrails, HandoffMode,
    HarnessKind, ResolvedWorkspaceMode, WorkspacePolicy,
};
use fleet_core::briefing::LastLine;
use fleet_core::health::{OpsWatchdogState, SchedulerHealth, TelegramHealthState};
use fleet_core::ids::{
    AgentId, NotificationId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId,
};
use fleet_core::message::{
    ArtifactRecord, AskOutcome, DeliveryStatus, MemoryFileSummary, MemorySearchHit, MemoryTarget,
    MetricPoint, NotificationRecord, NotificationSource, OneShotSchedule, QuestionRecord,
    QuestionStatus,
};
use fleet_core::routine::RoutineTemplate;
use fleet_core::session::{
    SessionEvent, SessionEventKind, SessionRecord, SessionStatus, TriggerKind,
};
use serde::{Deserialize, Serialize};

/// Standardized JSON error body returned on non-2xx responses.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ErrorResponse {
    pub error: String,
    pub code: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct HealthResponse {
    pub version: String,
    pub dashboard_url: String,
    pub agents_count: usize,
    pub running_sessions: usize,
    pub parked_sessions: usize,
    pub pending_questions: usize,
    #[serde(default)]
    pub started_at: Option<DateTime<Utc>>,
    #[serde(default)]
    pub uptime_secs: u64,
    #[serde(default)]
    pub interrupted_on_boot: usize,
    #[serde(default)]
    pub tripped_circuits: usize,
    #[serde(default)]
    pub failed_notifications: usize,
    #[serde(default)]
    pub telegram: TelegramHealthState,
    #[serde(default)]
    pub scheduler: SchedulerHealth,
    #[serde(default)]
    pub ops_watchdog: Option<OpsWatchdogState>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AuthNonceResponse {
    pub nonce: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DoctorCheckItem {
    pub name: String,
    pub ok: bool,
    pub detail: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DoctorResponse {
    pub path: String,
    pub checks: Vec<DoctorCheckItem>,
}

/// Summary of one routine owned by an agent.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RoutineSummaryDto {
    pub name: RoutineId,
    pub description: String,
    pub schedule: Option<String>,
    pub model: Option<String>,
    pub delivery: Option<DeliveryPolicy>,
    pub next_run_at: Option<DateTime<Utc>>,
    pub paused: bool,
    pub circuit_tripped: bool,
    pub consecutive_failures: u32,
}

/// Summary card for the agent roster (`GET /api/agents`).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AgentSummaryDto {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub avatar_version: Option<String>,
    pub name: AgentId,
    pub kind: AgentKind,
    pub description: String,
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub next_run_at: Option<DateTime<Utc>>,
    pub paused: bool,
    pub circuit_tripped: bool,
    pub consecutive_failures: u32,
    pub repo_path: Option<String>,
    pub delivery: DeliveryPolicy,
    pub handoff_default: Option<HandoffMode>,
    #[serde(default)]
    pub routines: Vec<RoutineSummaryDto>,
    pub running: usize,
    pub waiting: usize,
    pub last_status: Option<SessionStatus>,
    pub last_activity_at: Option<DateTime<Utc>>,
    pub last_line: Option<LastLine>,
    pub notes_path: RelMemoryPath,
}

/// Full drill-in payload for `GET /api/agents/{name}`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AgentDetailDto {
    pub agent: AgentSummaryDto,
    pub guardrails: Guardrails,
    pub calibration: Option<CalibrationSuggestion>,
    pub one_shots: Vec<OneShotSchedule>,
    pub sessions: Vec<SessionSummaryDto>,
}

/// Safe wire projection of a session (never leaks host secrets or internal snapshots).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SessionSummaryDto {
    pub id: SessionId,
    pub agent_id: AgentId,
    #[serde(default)]
    pub routine_id: Option<RoutineId>,
    pub trigger: TriggerKind,
    pub handoff_mode: Option<HandoffMode>,
    pub status: SessionStatus,
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub native_session_id: Option<String>,
    pub workdir: String,
    pub lane_branch: Option<String>,
    pub workspace_mode: ResolvedWorkspaceMode,
    pub summary: Option<String>,
    pub error: Option<String>,
    pub exit_code: Option<i32>,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cost_usd: Option<f64>,
    pub turns: i64,
    pub duration_ms: Option<i64>,
    pub post_check_passed: Option<bool>,
    pub pr_url: Option<String>,
    pub rating: Option<i32>,
    pub feedback_note: Option<String>,
    pub created_at: DateTime<Utc>,
    pub started_at: Option<DateTime<Utc>>,
    pub finished_at: Option<DateTime<Utc>>,
}

impl From<&SessionRecord> for SessionSummaryDto {
    fn from(s: &SessionRecord) -> Self {
        Self {
            id: s.id.clone(),
            agent_id: s.agent_id.clone(),
            routine_id: s.routine_id.clone(),
            trigger: s.trigger,
            handoff_mode: s.handoff_mode,
            status: s.status,
            harness: s.harness,
            model: s.model.clone(),
            native_session_id: s.native_session_id.clone(),
            workdir: s.workdir.clone(),
            lane_branch: s.lane_branch.clone(),
            workspace_mode: s.workspace_mode,
            summary: s.summary.clone(),
            error: s.error.clone(),
            exit_code: s.exit_code,
            input_tokens: s.input_tokens,
            output_tokens: s.output_tokens,
            cost_usd: s.cost_usd,
            turns: s.turns,
            duration_ms: s.duration_ms,
            post_check_passed: s.post_check_passed,
            pr_url: s.pr_url.clone(),
            rating: s.rating,
            feedback_note: s.feedback_note.clone(),
            created_at: s.created_at,
            started_at: s.started_at,
            finished_at: s.finished_at,
        }
    }
}

/// Wire projection of a session timeline event compatible with the dashboard renderer.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SessionEventDto {
    pub id: i64,
    pub seq: i64,
    pub kind: String,
    pub text: Option<String>,
    pub payload_json: Option<String>,
    pub created_at: DateTime<Utc>,
}

impl From<&SessionEvent> for SessionEventDto {
    fn from(ev: &SessionEvent) -> Self {
        let (kind, text, payload) = project_event_kind(&ev.event);
        Self {
            id: ev.id,
            seq: ev.seq,
            kind: kind.to_owned(),
            text,
            payload_json: payload.map(|v| v.to_string()),
            created_at: ev.created_at,
        }
    }
}

fn project_event_kind(
    kind: &SessionEventKind,
) -> (&'static str, Option<String>, Option<serde_json::Value>) {
    match kind {
        SessionEventKind::User { text } => ("user", Some(text.clone()), None),
        SessionEventKind::Resume { text } => ("resume", Some(text.clone()), None),
        SessionEventKind::Answer {
            question_id,
            question,
            answer,
        } => (
            "answer",
            Some(answer.clone()),
            Some(serde_json::json!({ "question_id": question_id, "question": question })),
        ),
        SessionEventKind::Trigger { trigger, prompt } => (
            "trigger",
            Some(prompt.clone()),
            Some(serde_json::json!({ "trigger": trigger.as_str() })),
        ),
        SessionEventKind::Briefing {
            summary,
            carried_messages,
            running,
            memory_files,
            reset_reason,
        } => (
            "briefing",
            Some(summary.clone()),
            Some(serde_json::json!({
                "carried_messages": carried_messages,
                "running": running,
                "memory_files": memory_files,
                "reset_reason": reset_reason,
            })),
        ),
        SessionEventKind::Assistant { text } => ("assistant", Some(text.clone()), None),
        SessionEventKind::AssistantDelta { text } => ("assistant_delta", Some(text.clone()), None),
        SessionEventKind::Result { text } => ("result", Some(text.clone()), None),
        SessionEventKind::Tool { id, name, input } => (
            "tool",
            Some(name.clone()),
            Some(serde_json::json!({ "id": id, "name": name, "input": input })),
        ),
        SessionEventKind::ToolResult {
            tool_use_id,
            text,
            is_error,
            chars,
        } => (
            "tool_result",
            Some(text.clone()),
            Some(serde_json::json!({
                "tool_use_id": tool_use_id,
                "is_error": is_error,
                "chars": chars,
            })),
        ),
        SessionEventKind::Compaction {
            trigger,
            pre_tokens,
        } => (
            "compaction",
            Some("Context compacted".to_owned()),
            Some(serde_json::json!({ "trigger": trigger, "pre_tokens": pre_tokens })),
        ),
        SessionEventKind::Memory { path, text } => (
            "memory",
            Some(text.clone()),
            Some(serde_json::json!({ "path": path })),
        ),
        SessionEventKind::PreCheck { output } => ("pre_check", Some(output.clone()), None),
        SessionEventKind::PostCheck { output } => ("post_check", Some(output.clone()), None),
        SessionEventKind::Workspace { text } => ("workspace", Some(text.clone()), None),
        SessionEventKind::Warning { text } => ("warning", Some(text.clone()), None),
        SessionEventKind::Error { text } => ("error", Some(text.clone()), None),
        SessionEventKind::Stdout { text } => ("stdout", Some(text.clone()), None),
        SessionEventKind::Stderr { text } => ("stderr", Some(text.clone()), None),
    }
}

/// Wire projection of a question for the dashboard decision queue.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct QuestionDto {
    pub id: QuestionId,
    pub session_id: Option<SessionId>,
    pub agent_id: Option<AgentId>,
    pub status: QuestionStatus,
    pub body: String,
    pub options: Vec<String>,
    pub answer: Option<String>,
    pub created_at: DateTime<Utc>,
    pub answered_at: Option<DateTime<Utc>>,
}

impl From<&QuestionRecord> for QuestionDto {
    fn from(q: &QuestionRecord) -> Self {
        Self {
            id: q.id.clone(),
            session_id: q.session_id.clone(),
            agent_id: q.agent_id.clone(),
            status: q.status,
            body: q.body.clone(),
            options: q.options.clone(),
            answer: q.answer.clone(),
            created_at: q.created_at,
            answered_at: q.answered_at,
        }
    }
}

/// Wire projection of a notification emitted via `fleet notify` or completion/circuit alerts.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct NotificationDto {
    pub id: NotificationId,
    pub session_id: Option<SessionId>,
    pub agent_id: Option<AgentId>,
    #[serde(default)]
    pub source: NotificationSource,
    #[serde(default)]
    pub delivery_status: DeliveryStatus,
    #[serde(default)]
    pub delivery_error: Option<String>,
    pub body: String,
    pub created_at: DateTime<Utc>,
}

impl From<&NotificationRecord> for NotificationDto {
    fn from(n: &NotificationRecord) -> Self {
        Self {
            id: n.id.clone(),
            session_id: n.session_id.clone(),
            agent_id: n.agent_id.clone(),
            source: n.source,
            delivery_status: n.delivery_status,
            delivery_error: n.delivery_error.clone(),
            body: n.body.clone(),
            created_at: n.created_at,
        }
    }
}

/// One session bundled with its events, questions, and notifications for `GET /api/agents/{name}/conversation`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ConversationSessionDto {
    pub session: SessionSummaryDto,
    pub events: Vec<SessionEventDto>,
    pub questions: Vec<QuestionDto>,
    #[serde(default)]
    pub notifications: Vec<NotificationDto>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SessionDetailResponse {
    pub session: SessionSummaryDto,
    pub events: Vec<SessionEventDto>,
    pub artifacts: Vec<ArtifactRecord>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RawLogResponse {
    pub raw: String,
    pub log_path: String,
    pub truncated: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AgentSourceResponse {
    pub path: String,
    pub content: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RoutineSourceResponse {
    pub path: String,
    pub content: String,
}

// --- Request bodies ---

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CreateRoutineRequest {
    pub name: RoutineId,
    #[serde(default)]
    pub template: RoutineTemplate,
    #[serde(default)]
    pub schedule: Option<String>,
    #[serde(default)]
    pub description: Option<String>,
    #[serde(default)]
    pub instructions: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UpdateRoutineSourceRequest {
    pub content: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CreateAgentRequest {
    pub name: AgentId,
    #[serde(default)]
    pub template: AgentTemplate,
    #[serde(default)]
    pub harness: Option<HarnessKind>,
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub description: Option<String>,
    #[serde(default)]
    pub workspace: Option<WorkspacePolicy>,
    #[serde(default)]
    pub delivery: Option<DeliveryPolicy>,
    #[serde(default)]
    pub post_check: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UpdateAgentSourceRequest {
    pub content: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TriggerAgentRequest {
    #[serde(default)]
    pub trigger: Option<TriggerKind>,
    #[serde(default)]
    pub prompt_override: Option<String>,
    #[serde(default)]
    pub wait: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SendMessageRequest {
    pub text: String,
    #[serde(default)]
    pub mode: Option<HandoffMode>,
    #[serde(default)]
    pub wait: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SendMessageResponse {
    pub session_id: SessionId,
    pub session: SessionSummaryDto,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ResumeSessionRequest {
    pub prompt: String,
    #[serde(default)]
    pub wait: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RateSessionRequest {
    pub rating: i32,
    #[serde(default)]
    pub note: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AskRequest {
    pub body: String,
    #[serde(default)]
    pub options: Vec<String>,
    #[serde(default)]
    pub wait_secs: Option<u64>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AskResponse {
    #[serde(flatten)]
    pub outcome: AskOutcome,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct NotifyRequest {
    pub body: String,
    #[serde(default)]
    pub agent_id: Option<AgentId>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AnswerQuestionRequest {
    pub answer: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AnswerQuestionResponse {
    pub question: QuestionDto,
    pub resumed_session_id: Option<SessionId>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RecordMetricRequest {
    #[serde(default)]
    pub agent_id: Option<AgentId>,
    pub name: String,
    pub value: f64,
    #[serde(default)]
    pub unit: Option<String>,
    #[serde(default)]
    pub tags: Option<serde_json::Value>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AddArtifactRequest {
    pub kind: String,
    pub label: String,
    pub location: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AddScheduleRequest {
    pub agent_id: AgentId,
    #[serde(default)]
    pub routine_id: Option<RoutineId>,
    pub run_at: DateTime<Utc>,
    #[serde(default)]
    pub prompt_override: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CancelScheduleResponse {
    pub id: OneShotId,
    pub cancelled: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MemoryFileResponse {
    pub path: RelMemoryPath,
    pub content: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct WriteMemoryRequest {
    pub path: RelMemoryPath,
    pub content: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AppendMemoryRequest {
    pub target: MemoryTarget,
    pub note: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AppendMemoryResponse {
    pub path: RelMemoryPath,
}

/// Re-exports of pure wire-safe value structs so callers don't duplicate definitions.
pub type MemoryListResponse = Vec<MemoryFileSummary>;
pub type MemorySearchResponse = Vec<MemorySearchHit>;
pub type MetricsListResponse = Vec<MetricPoint>;
pub type ArtifactsListResponse = Vec<ArtifactRecord>;
pub type SchedulesListResponse = Vec<OneShotSchedule>;
pub type NotificationsListResponse = Vec<NotificationDto>;

#[cfg(test)]
mod tests {
    use chrono::Utc;
    use fleet_core::ids::{QuestionId, SessionId};
    use fleet_core::session::{SessionEvent, SessionEventKind, TriggerKind};

    use super::SessionEventDto;

    #[test]
    fn projects_all_session_event_kinds_to_expected_wire_shapes() {
        let sid = SessionId::parse("s-1").unwrap();
        let cases: Vec<(SessionEventKind, &str, bool)> = vec![
            (SessionEventKind::User { text: "hi".into() }, "user", false),
            (
                SessionEventKind::Resume { text: "go".into() },
                "resume",
                false,
            ),
            (
                SessionEventKind::Answer {
                    question_id: QuestionId::parse("q1").unwrap(),
                    question: "ship?".into(),
                    answer: "yes".into(),
                },
                "answer",
                true,
            ),
            (
                SessionEventKind::Trigger {
                    trigger: TriggerKind::Manual,
                    prompt: "run".into(),
                },
                "trigger",
                true,
            ),
            (
                SessionEventKind::Briefing {
                    summary: "brief".into(),
                    carried_messages: 2,
                    running: vec![SessionId::parse("s-run").unwrap()],
                    memory_files: vec!["agents/a.md".into()],
                    reset_reason: None,
                },
                "briefing",
                true,
            ),
            (
                SessionEventKind::Assistant { text: "ok".into() },
                "assistant",
                false,
            ),
            (
                SessionEventKind::AssistantDelta { text: "o".into() },
                "assistant_delta",
                false,
            ),
            (
                SessionEventKind::Result {
                    text: "done".into(),
                },
                "result",
                false,
            ),
            (
                SessionEventKind::Tool {
                    id: Some("t1".into()),
                    name: "Bash".into(),
                    input: Some(serde_json::json!({ "cmd": "ls" })),
                },
                "tool",
                true,
            ),
            (
                SessionEventKind::ToolResult {
                    tool_use_id: Some("t1".into()),
                    text: "out".into(),
                    is_error: false,
                    chars: 3,
                },
                "tool_result",
                true,
            ),
            (
                SessionEventKind::Compaction {
                    trigger: "auto".into(),
                    pre_tokens: Some(12000),
                },
                "compaction",
                true,
            ),
            (
                SessionEventKind::Memory {
                    path: "agents/a.md".into(),
                    text: "saved".into(),
                },
                "memory",
                true,
            ),
            (
                SessionEventKind::PreCheck {
                    output: "ok".into(),
                },
                "pre_check",
                false,
            ),
            (
                SessionEventKind::PostCheck {
                    output: "ok".into(),
                },
                "post_check",
                false,
            ),
            (
                SessionEventKind::Workspace {
                    text: "lane 0".into(),
                },
                "workspace",
                false,
            ),
            (
                SessionEventKind::Warning {
                    text: "warn".into(),
                },
                "warning",
                false,
            ),
            (
                SessionEventKind::Error { text: "err".into() },
                "error",
                false,
            ),
            (
                SessionEventKind::Stdout { text: "out".into() },
                "stdout",
                false,
            ),
            (
                SessionEventKind::Stderr { text: "err".into() },
                "stderr",
                false,
            ),
        ];

        for (seq, (event, expected_kind, expects_payload)) in cases.into_iter().enumerate() {
            let seq = i64::try_from(seq).unwrap();
            let dto = SessionEventDto::from(&SessionEvent {
                id: seq + 1,
                session_id: sid.clone(),
                seq,
                event,
                created_at: Utc::now(),
            });
            assert_eq!(dto.kind, expected_kind);
            assert_eq!(dto.payload_json.is_some(), expects_payload);
            assert!(dto.text.is_some());
        }
    }
}
