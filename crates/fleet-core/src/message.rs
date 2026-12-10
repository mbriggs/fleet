use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use strum::{Display, EnumString, IntoStaticStr};

use crate::ids::{
    AgentId, NotificationId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId,
};

/// Explicit lifecycle state for an agent question (`fleet ask`).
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
pub enum QuestionStatus {
    Pending,
    Answered,
    Expired,
}

impl QuestionStatus {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Human-in-the-loop question issued via `fleet ask`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct QuestionRecord {
    pub id: QuestionId,
    pub session_id: Option<SessionId>,
    pub agent_id: Option<AgentId>,
    pub status: QuestionStatus,
    pub body: String,
    pub options: Vec<String>,
    pub answer: Option<String>,
    pub external_id: Option<String>,
    pub created_at: DateTime<Utc>,
    pub answered_at: Option<DateTime<Utc>>,
}

/// Who originated a notification (distinguishes deterministic daemon alerts from agent prose).
#[derive(
    Debug,
    Clone,
    Copy,
    Default,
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
#[strum(serialize_all = "snake_case", ascii_case_insensitive)]
pub enum NotificationSource {
    #[default]
    Agent,
    Daemon,
    Watchdog,
}

impl NotificationSource {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Outbound delivery outcome for a notification.
#[derive(
    Debug,
    Clone,
    Copy,
    Default,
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
#[strum(serialize_all = "snake_case", ascii_case_insensitive)]
pub enum DeliveryStatus {
    Delivered,
    Failed,
    #[default]
    LocalOnly,
}

impl DeliveryStatus {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Immutable fire-and-forget notification emitted via `fleet notify` or failure alerts.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct NotificationRecord {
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
    pub external_id: Option<String>,
    pub created_at: DateTime<Utc>,
}

/// Outcome returned to `fleet ask` callers.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum AskOutcome {
    Answered {
        question_id: QuestionId,
        answer: String,
    },
    Parked {
        question_id: QuestionId,
    },
}

/// Quantitative time-series metric persisted in SQLite.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MetricPoint {
    pub id: i64,
    pub agent_id: AgentId,
    pub session_id: Option<SessionId>,
    pub name: String,
    pub value: f64,
    pub unit: Option<String>,
    pub tags: Option<serde_json::Value>,
    pub recorded_at: DateTime<Utc>,
}

/// Artifact attached to a session (PR URL, report path, etc.).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ArtifactRecord {
    pub id: i64,
    pub session_id: SessionId,
    pub agent_id: AgentId,
    pub kind: String,
    pub label: String,
    pub location: String,
    pub created_at: DateTime<Utc>,
}

/// Lifecycle of a one-off scheduled run.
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
pub enum OneShotStatus {
    Pending,
    Triggered,
    Cancelled,
}

impl OneShotStatus {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OneShotSchedule {
    pub id: OneShotId,
    pub agent_id: AgentId,
    #[serde(default)]
    pub routine_id: Option<RoutineId>,
    pub prompt_override: Option<String>,
    pub run_at: DateTime<Utc>,
    pub status: OneShotStatus,
    pub session_id: Option<SessionId>,
    pub created_at: DateTime<Utc>,
}

/// Typed target for appending a memory note (replaces string mini-DSL).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "target", rename_all = "snake_case")]
pub enum MemoryTarget {
    LongTerm,
    Daily { date: Option<String> },
    Agent { agent_id: AgentId },
    AgentSelf,
}

/// Summary metadata for a Markdown memory document.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MemoryFileSummary {
    pub path: RelMemoryPath,
    pub scope: String,
    pub bytes: usize,
    pub updated_at: DateTime<Utc>,
}

/// A single FTS5 search hit inside `$FLEET_HOME/memory/`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MemorySearchHit {
    pub path: RelMemoryPath,
    pub scope: String,
    pub snippet: String,
}

/// One labeled numeric point inside a fenced ```` ```metric ```` Markdown block.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryMetricPoint {
    pub label: String,
    pub value: f64,
    pub note: Option<String>,
}

/// File-backed chart extracted from a fenced ```` ```metric ```` block under `$FLEET_HOME/memory/`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryMetricChart {
    pub path: String,
    pub scope: String,
    pub title: String,
    pub unit: Option<String>,
    pub target: Option<f64>,
    pub points: Vec<MemoryMetricPoint>,
}
