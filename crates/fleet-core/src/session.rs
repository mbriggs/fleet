use std::collections::BTreeMap;

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use strum::{Display, EnumString, IntoStaticStr};

use crate::agent::{
    AgentCapability, AgentDef, DeliveryPolicy, Guardrails, HandoffMode, HarnessKind, NotifyPolicy,
    PermissionMode, ResolvedWorkspaceMode, WorkspacePolicy,
};
use crate::ids::{AgentId, QuestionId, RoutineId, SecretKey, SessionId};
use crate::routine::RoutineDef;

/// Explicit session lifecycle status with validated transitions.
#[derive(
    Debug,
    Clone,
    Copy,
    PartialEq,
    Eq,
    Hash,
    Serialize,
    Deserialize,
    Display,
    EnumString,
    IntoStaticStr,
)]
#[serde(rename_all = "snake_case")]
#[strum(serialize_all = "snake_case")]
pub enum SessionStatus {
    Queued,
    Preparing,
    Running,
    Parking,
    Parked,
    Finalizing,
    Completed,
    Skipped,
    Failed,
    TimedOut,
    Cancelled,
    Interrupted,
}

impl SessionStatus {
    /// All active runtime states that own a session/process (excludes `Parked`).
    pub const EXECUTING: &'static [Self] = &[
        Self::Queued,
        Self::Preparing,
        Self::Running,
        Self::Parking,
        Self::Finalizing,
    ];

    /// SQL `IN (...)` literal derived from [`Self::EXECUTING`] for consistent store queries.
    pub const EXECUTING_SQL_LIST: &'static str =
        "'queued', 'preparing', 'running', 'parking', 'finalizing'";

    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }

    /// True while a runtime actor/process owns this session (excludes `Parked`).
    #[must_use]
    pub const fn is_executing(self) -> bool {
        matches!(
            self,
            Self::Queued | Self::Preparing | Self::Running | Self::Parking | Self::Finalizing
        )
    }

    /// True when waiting on a human answer (distinct from executing).
    #[must_use]
    pub const fn is_parked(self) -> bool {
        matches!(self, Self::Parked)
    }

    #[must_use]
    pub const fn is_terminal(self) -> bool {
        matches!(
            self,
            Self::Completed
                | Self::Skipped
                | Self::Failed
                | Self::TimedOut
                | Self::Cancelled
                | Self::Interrupted
        )
    }

    #[must_use]
    pub const fn is_resumable(self) -> bool {
        matches!(
            self,
            Self::Parked
                | Self::Completed
                | Self::Failed
                | Self::TimedOut
                | Self::Cancelled
                | Self::Interrupted
        )
    }

    #[must_use]
    pub const fn is_failure(self) -> bool {
        matches!(self, Self::Failed | Self::TimedOut)
    }

    /// Explicit transition table enforced by both runtime actors and SQLite CAS updates.
    #[must_use]
    pub const fn can_transition_to(self, next: Self) -> bool {
        match self {
            Self::Queued => matches!(
                next,
                Self::Preparing | Self::Cancelled | Self::Failed | Self::Interrupted
            ),
            Self::Preparing => matches!(
                next,
                Self::Running | Self::Skipped | Self::Cancelled | Self::Failed | Self::Interrupted
            ),
            Self::Running => matches!(
                next,
                Self::Parking
                    | Self::Finalizing
                    | Self::Completed
                    | Self::Failed
                    | Self::TimedOut
                    | Self::Cancelled
                    | Self::Interrupted
            ),
            Self::Parking => matches!(
                next,
                Self::Parked | Self::Cancelled | Self::TimedOut | Self::Failed | Self::Interrupted
            ),
            Self::Parked => matches!(next, Self::Running | Self::Cancelled | Self::Failed),
            Self::Finalizing => matches!(
                next,
                Self::Completed | Self::Failed | Self::Cancelled | Self::Interrupted
            ),
            Self::Completed
            | Self::Failed
            | Self::TimedOut
            | Self::Cancelled
            | Self::Interrupted => {
                matches!(next, Self::Running)
            }
            Self::Skipped => false,
        }
    }
}

/// How a session was triggered.
#[derive(
    Debug,
    Clone,
    Copy,
    PartialEq,
    Eq,
    Hash,
    Serialize,
    Deserialize,
    Display,
    EnumString,
    IntoStaticStr,
)]
#[serde(rename_all = "snake_case")]
#[strum(serialize_all = "snake_case")]
pub enum TriggerKind {
    Manual,
    Calibration,
    Schedule,
    OneShot,
    Telegram,
    Resume,
    Retro,
    Handoff,
    Message,
}

impl TriggerKind {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }

    #[must_use]
    pub const fn human_label(self) -> &'static str {
        match self {
            Self::Manual => "a manual run",
            Self::Calibration => "a calibration run",
            Self::Schedule => "its schedule",
            Self::OneShot => "a one-off schedule",
            Self::Telegram => "a Telegram message",
            Self::Resume => "a resumed session",
            Self::Retro => "the retrospective",
            Self::Handoff => "a handoff",
            Self::Message => "a message",
        }
    }
}

/// Immutable snapshot of execution policy captured when a session is created.
/// Guarantees resume always preserves permissions, env, secrets, post-check, and guardrails.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ExecutionSnapshot {
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub effort: Option<String>,
    pub repo: Option<String>,
    pub workspace_policy: WorkspacePolicy,
    pub delivery: DeliveryPolicy,
    pub permissions: PermissionMode,
    pub notify: NotifyPolicy,
    pub pre_check: Option<String>,
    pub post_check: Option<String>,
    pub secrets: Vec<SecretKey>,
    pub env: BTreeMap<String, String>,
    pub guardrails: Guardrails,
    pub extra_args: Vec<String>,
    pub handoff_mode: Option<HandoffMode>,
    #[serde(default)]
    pub routine_id: Option<RoutineId>,
    pub capabilities: Vec<AgentCapability>,
    pub instructions: String,
}

impl ExecutionSnapshot {
    #[must_use]
    pub fn from_agent(agent: &AgentDef, handoff_mode: Option<HandoffMode>) -> Self {
        let mut permissions = agent.meta.permissions;
        let mut delivery = agent.meta.delivery;
        let mut workspace_policy = agent.meta.workspace;
        let mut capabilities = agent.meta.capabilities.clone();
        let mut pre_check = agent.meta.pre_check.clone();
        let mut post_check = agent.meta.post_check.clone();

        if handoff_mode == Some(HandoffMode::Ask) {
            permissions = PermissionMode::ReadOnly;
            delivery = DeliveryPolicy::Report;
            workspace_policy = WorkspacePolicy::Readonly;
            capabilities.clear();
            pre_check = None;
            post_check = None;
        }

        Self {
            harness: agent.meta.harness,
            model: agent.meta.model.clone(),
            effort: agent.meta.effort.clone(),
            repo: agent.meta.repo.clone(),
            workspace_policy,
            delivery,
            permissions,
            notify: agent.meta.notify,
            pre_check,
            post_check,
            secrets: agent.meta.secrets.clone(),
            env: agent.meta.env.clone(),
            guardrails: agent.meta.guardrails.clone(),
            extra_args: agent.meta.extra_args.clone(),
            handoff_mode,
            routine_id: None,
            capabilities,
            instructions: agent.instructions.clone(),
        }
    }

    /// Build a snapshot for a routine owned by `agent`.
    /// Routines inherit operational settings (`harness`, `repo`, `workspace`, `secrets`, `env`,
    /// `guardrails`, `post_check`, `extra_args`, `capabilities`) from `agent` and clamp
    /// permissions so a routine can never exceed its parent agent.
    #[must_use]
    pub fn from_routine(agent: &AgentDef, routine: &RoutineDef) -> Self {
        let harness = agent.meta.harness;
        let permissions = match routine.meta.permissions {
            Some(rp) => restrict_permission_mode(agent.meta.permissions, rp),
            None => agent.meta.permissions,
        };
        let instructions = if harness == HarnessKind::Script || agent.instructions.trim().is_empty()
        {
            routine.instructions.clone()
        } else if routine.instructions.trim().is_empty() {
            agent.instructions.clone()
        } else {
            format!(
                "{}\n\n## Routine: {}\n{}",
                agent.instructions.trim(),
                routine.meta.name,
                routine.instructions.trim()
            )
        };

        Self {
            harness,
            model: routine
                .meta
                .model
                .clone()
                .or_else(|| agent.meta.model.clone()),
            effort: routine
                .meta
                .effort
                .clone()
                .or_else(|| agent.meta.effort.clone()),
            repo: agent.meta.repo.clone(),
            workspace_policy: agent.meta.workspace,
            delivery: routine.meta.delivery.unwrap_or(agent.meta.delivery),
            permissions,
            notify: routine.meta.notify.unwrap_or(agent.meta.notify),
            pre_check: routine
                .meta
                .pre_check
                .clone()
                .or_else(|| agent.meta.pre_check.clone()),
            post_check: agent.meta.post_check.clone(),
            secrets: agent.meta.secrets.clone(),
            env: agent.meta.env.clone(),
            guardrails: agent.meta.guardrails.clone(),
            extra_args: agent.meta.extra_args.clone(),
            handoff_mode: None,
            routine_id: Some(routine.meta.name.clone()),
            capabilities: agent.meta.capabilities.clone(),
            instructions,
        }
    }

    /// Intersect this snapshotted execution policy with the agent's current definition so
    /// resuming an older session can never restore revoked permissions, capabilities, or secrets.
    #[must_use]
    pub fn intersected_with(&self, current: &AgentDef) -> Self {
        let mut effective = self.clone();
        effective.permissions =
            restrict_permission_mode(effective.permissions, current.meta.permissions);
        effective
            .capabilities
            .retain(|cap| current.meta.capabilities.contains(cap));
        effective
            .secrets
            .retain(|key| current.meta.secrets.contains(key));
        effective
    }
}

pub(crate) const fn permission_rank(mode: PermissionMode) -> u8 {
    match mode {
        PermissionMode::ReadOnly => 0,
        PermissionMode::WorkspaceWrite => 1,
        PermissionMode::FullAccess => 2,
    }
}

const fn restrict_permission_mode(a: PermissionMode, b: PermissionMode) -> PermissionMode {
    if permission_rank(a) <= permission_rank(b) {
        a
    } else {
        b
    }
}

/// Complete persisted session row in SQLite.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SessionRecord {
    pub id: SessionId,
    pub agent_id: AgentId,
    #[serde(default)]
    pub routine_id: Option<RoutineId>,
    pub trigger: TriggerKind,
    pub handoff_mode: Option<HandoffMode>,
    pub status: SessionStatus,
    pub snapshot: ExecutionSnapshot,
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub native_session_id: Option<String>,
    pub workdir: String,
    pub lane_branch: Option<String>,
    pub workspace_mode: ResolvedWorkspaceMode,
    pub pgid: Option<i32>,
    pub prompt: String,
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
    pub log_path: String,
    pub created_at: DateTime<Utc>,
    pub started_at: Option<DateTime<Utc>>,
    pub finished_at: Option<DateTime<Utc>>,
}

/// Normalized usage delta emitted by a stateful harness output parser.
#[derive(Debug, Clone, Copy, Default, PartialEq, Serialize, Deserialize)]
pub struct UsageDelta {
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cost_usd: Option<f64>,
    pub turns: i64,
}

/// Typed structured event persisted on a session's timeline (zero stringly-typed kinds).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SessionEventKind {
    User {
        text: String,
    },
    Resume {
        text: String,
    },
    Answer {
        question_id: QuestionId,
        question: String,
        answer: String,
    },
    Trigger {
        trigger: TriggerKind,
        prompt: String,
    },
    Briefing {
        summary: String,
        carried_messages: usize,
        running: Vec<SessionId>,
        memory_files: Vec<String>,
        reset_reason: Option<String>,
    },
    Assistant {
        text: String,
    },
    AssistantDelta {
        text: String,
    },
    Result {
        text: String,
    },
    Tool {
        id: Option<String>,
        name: String,
        input: Option<serde_json::Value>,
    },
    ToolResult {
        tool_use_id: Option<String>,
        text: String,
        is_error: bool,
        chars: usize,
    },
    Compaction {
        trigger: String,
        pre_tokens: Option<i64>,
    },
    Memory {
        path: String,
        text: String,
    },
    PreCheck {
        output: String,
    },
    PostCheck {
        output: String,
    },
    Workspace {
        text: String,
    },
    Warning {
        text: String,
    },
    Error {
        text: String,
    },
    Stdout {
        text: String,
    },
    Stderr {
        text: String,
    },
}

impl SessionEventKind {
    /// Fine-grained token streaming deltas are forwarded live but not persisted row-by-row.
    #[must_use]
    pub const fn is_ephemeral_delta(&self) -> bool {
        matches!(self, Self::AssistantDelta { .. })
    }
}

/// Persisted timeline event on a session.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SessionEvent {
    pub id: i64,
    pub session_id: SessionId,
    pub seq: i64,
    pub event: SessionEventKind,
    pub created_at: DateTime<Utc>,
}

#[cfg(test)]
mod tests {
    use std::str::FromStr;

    use super::*;

    #[test]
    fn session_status_enforces_valid_transitions() {
        assert!(SessionStatus::Queued.can_transition_to(SessionStatus::Preparing));
        assert!(SessionStatus::Running.can_transition_to(SessionStatus::Parking));
        assert!(SessionStatus::Parking.can_transition_to(SessionStatus::Parked));
        assert!(SessionStatus::Parked.can_transition_to(SessionStatus::Running));

        // Completed cannot be overwritten to Cancelled or Parked.
        assert!(!SessionStatus::Completed.can_transition_to(SessionStatus::Cancelled));
        assert!(!SessionStatus::Completed.can_transition_to(SessionStatus::Parked));
        // Skipped is strictly terminal.
        assert!(!SessionStatus::Skipped.can_transition_to(SessionStatus::Running));
        // Parked is neither executing nor terminal.
        assert!(!SessionStatus::Parked.is_executing());
        assert!(SessionStatus::Parked.is_parked());
        assert!(SessionStatus::Parked.is_resumable());
    }

    #[test]
    fn session_status_and_trigger_kind_round_trip() {
        for status in [
            SessionStatus::Queued,
            SessionStatus::Preparing,
            SessionStatus::Running,
            SessionStatus::Parking,
            SessionStatus::Parked,
            SessionStatus::Completed,
            SessionStatus::Failed,
            SessionStatus::TimedOut,
            SessionStatus::Cancelled,
            SessionStatus::Skipped,
        ] {
            assert_eq!(SessionStatus::from_str(status.as_str()).unwrap(), status);
        }
        assert!(SessionStatus::from_str("bogus").is_err());

        for trigger in [
            TriggerKind::Manual,
            TriggerKind::Calibration,
            TriggerKind::Schedule,
            TriggerKind::OneShot,
            TriggerKind::Telegram,
            TriggerKind::Resume,
            TriggerKind::Retro,
            TriggerKind::Handoff,
            TriggerKind::Message,
        ] {
            assert_eq!(TriggerKind::from_str(trigger.as_str()).unwrap(), trigger);
            assert!(!trigger.human_label().is_empty());
        }
        assert!(TriggerKind::from_str("unknown").is_err());
    }

    #[test]
    fn execution_snapshot_from_routine_clamps_permissions_and_combines_instructions() {
        use std::path::Path;

        use crate::agent::{AgentTemplate, build_template_agent};
        use crate::routine::{RoutineTemplate, build_template_routine};

        let mut agent = build_template_agent(
            AgentId::new("gs").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            Some("~/src/gs".to_owned()),
            None,
            Path::new("/tmp/agents"),
        );
        agent.meta.permissions = PermissionMode::ReadOnly;
        agent.meta.env.insert("SHARED".to_owned(), "1".to_owned());

        let mut routine = build_template_routine(
            RoutineId::new("perf").unwrap(),
            RoutineTemplate::PerfMonitor,
            None,
            None,
            Path::new("/tmp/agents/gs/routines"),
        );
        routine.meta.permissions = Some(PermissionMode::FullAccess);

        let snap = ExecutionSnapshot::from_routine(&agent, &routine);
        assert_eq!(snap.routine_id.as_ref().unwrap().as_str(), "perf");
        assert_eq!(snap.permissions, PermissionMode::ReadOnly);
        assert_eq!(snap.repo.as_deref(), Some("~/src/gs"));
        assert_eq!(snap.env.get("SHARED").map(String::as_str), Some("1"));
        assert!(snap.instructions.contains("## Routine: perf"));
        assert!(
            snap.instructions
                .contains("dispatch agent for this workspace")
        );

        // Script parent agents use raw routine instructions without Markdown wrapper.
        agent.meta.harness = HarnessKind::Script;
        routine.instructions = "echo hi".to_owned();
        let script_snap = ExecutionSnapshot::from_routine(&agent, &routine);
        assert_eq!(script_snap.instructions, "echo hi");
    }
}
