use serde::{Deserialize, Serialize};

use crate::ids::{AgentId, QuestionId, SessionId};
use crate::message::{MetricPoint, NotificationRecord, QuestionRecord};
use crate::session::{SessionEventKind, SessionStatus};

/// Scope of a broadcast structural change (roster, memory files, or subsystem health).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChangeScope {
    Agents,
    Memory,
    Health,
}

/// Domain events emitted by `FleetService` and forwarded to WebSocket clients / channels.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum DomainEvent {
    SessionUpdated {
        session_id: SessionId,
        agent_id: AgentId,
        status: SessionStatus,
    },
    SessionOutput {
        session_id: SessionId,
        agent_id: AgentId,
        event: SessionEventKind,
    },
    QuestionCreated {
        question: QuestionRecord,
    },
    QuestionAnswered {
        question_id: QuestionId,
        answer: String,
    },
    NotificationCreated {
        notification: NotificationRecord,
    },
    MetricRecorded {
        metric: MetricPoint,
    },
    Changed {
        scope: ChangeScope,
    },
}
