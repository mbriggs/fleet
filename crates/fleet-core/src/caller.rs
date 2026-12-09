use serde::{Deserialize, Serialize};

use crate::agent::AgentCapability;
use crate::error::{FleetError, Result};
use crate::ids::{AgentId, RelMemoryPath, SessionId};

/// Verified capability grant bound to a single running session.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SessionAuth {
    pub session_id: SessionId,
    pub agent_id: AgentId,
    pub capabilities: Vec<AgentCapability>,
}

impl SessionAuth {
    #[must_use]
    pub fn has(&self, cap: AgentCapability) -> bool {
        self.capabilities.contains(&cap)
    }
}

/// Who is invoking a [`FleetService`] operation.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Caller {
    /// Human operator (CLI via `admin.sock`, authenticated web UI, or Telegram DM).
    Operator,
    /// Running agent process authenticated on `agent.sock` via `FLEET_RUN_TOKEN`.
    Agent(SessionAuth),
}

impl Caller {
    pub fn require_operator(&self) -> Result<()> {
        match self {
            Self::Operator => Ok(()),
            Self::Agent(auth) => Err(FleetError::Forbidden(format!(
                "agent '{}' session {} is not authorized for operator actions",
                auth.agent_id,
                auth.session_id.short()
            ))),
        }
    }

    pub fn require_dispatch(&self) -> Result<()> {
        self.require_capability(AgentCapability::DispatchAgents, "dispatch_agents")
    }

    pub fn require_schedule_management(&self) -> Result<()> {
        self.require_capability(AgentCapability::ManageSchedules, "manage_schedules")
    }

    /// Authorize an action targeting `target_agent`:
    /// - `Operator` can access any agent.
    /// - A running agent can access its own scope (`auth.agent_id == *target_agent`).
    /// - A coordinator agent holding `DispatchAgents` (e.g. `ops`) can access any agent.
    pub fn authorize_agent_scope(&self, target_agent: &AgentId) -> Result<()> {
        match self {
            Self::Operator => Ok(()),
            Self::Agent(auth)
                if auth.agent_id == *target_agent || auth.has(AgentCapability::DispatchAgents) =>
            {
                Ok(())
            }
            Self::Agent(auth) => Err(FleetError::Forbidden(format!(
                "agent '{}' is not authorized to manage agent '{target_agent}'",
                auth.agent_id
            ))),
        }
    }

    fn require_capability(&self, cap: AgentCapability, label: &'static str) -> Result<()> {
        match self {
            Self::Operator => Ok(()),
            Self::Agent(auth) if auth.has(cap) => Ok(()),
            Self::Agent(auth) => Err(FleetError::Forbidden(format!(
                "agent '{}' lacks the '{label}' capability",
                auth.agent_id
            ))),
        }
    }

    /// Enforce memory write scoping: operators can write any path; scoped agents can write
    /// their own `agents/<self>.md`, or shared memory (`MEMORY.md` and today's UTC daily log)
    /// only when granted `AgentCapability::WriteSharedMemory`.
    /// Note: cross-agent memory reads remain intentionally open across all agents.
    pub fn authorize_memory_write(&self, path: &RelMemoryPath) -> Result<()> {
        match self {
            Self::Operator => Ok(()),
            Self::Agent(auth) => {
                let own_notes = RelMemoryPath::for_agent(&auth.agent_id);
                let today_ymd = chrono::Utc::now().format("%Y-%m-%d").to_string();
                let is_today_daily =
                    RelMemoryPath::daily(&today_ymd).is_ok_and(|today| path == &today);
                let is_shared = path == &RelMemoryPath::long_term() || is_today_daily;
                if path == &own_notes || (is_shared && auth.has(AgentCapability::WriteSharedMemory))
                {
                    return Ok(());
                }
                Err(FleetError::Forbidden(format!(
                    "agent '{}' cannot write memory path '{}'",
                    auth.agent_id, path
                )))
            }
        }
    }

    #[must_use]
    pub fn agent_auth(&self) -> Option<&SessionAuth> {
        match self {
            Self::Operator => None,
            Self::Agent(auth) => Some(auth),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn agent_cannot_write_another_agents_notes() {
        let auth = SessionAuth {
            session_id: SessionId::generate(),
            agent_id: AgentId::new("perf").unwrap(),
            capabilities: Vec::new(),
        };
        let caller = Caller::Agent(auth);

        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::for_agent(&AgentId::new("perf").unwrap()))
                .is_ok()
        );
        let today = chrono::Utc::now().format("%Y-%m-%d").to_string();
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::daily(&today).unwrap())
                .is_err()
        );
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::daily("2020-01-01").unwrap())
                .is_err()
        );
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::parse("a/bc-de-fg.md").unwrap())
                .is_err()
        );
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::for_agent(&AgentId::new("other").unwrap()))
                .is_err()
        );
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::long_term())
                .is_err()
        );
        assert!(caller.require_operator().is_err());
        assert!(caller.require_dispatch().is_err());
    }

    #[test]
    fn agent_with_shared_memory_and_dispatch_capabilities_is_allowed() {
        let auth = SessionAuth {
            session_id: SessionId::generate(),
            agent_id: AgentId::new("ops").unwrap(),
            capabilities: vec![
                AgentCapability::DispatchAgents,
                AgentCapability::WriteSharedMemory,
            ],
        };
        let caller = Caller::Agent(auth);

        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::long_term())
                .is_ok()
        );
        let today = chrono::Utc::now().format("%Y-%m-%d").to_string();
        assert!(
            caller
                .authorize_memory_write(&RelMemoryPath::daily(&today).unwrap())
                .is_ok()
        );
        assert!(caller.require_dispatch().is_ok());
        assert!(caller.require_schedule_management().is_err());
        assert!(
            caller
                .authorize_agent_scope(&AgentId::new("gs").unwrap())
                .is_ok()
        );
    }

    #[test]
    fn authorize_agent_scope_allows_self_and_blocks_other_agents() {
        let self_id = AgentId::new("gs").unwrap();
        let other_id = AgentId::new("fleet").unwrap();
        let caller = Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: self_id.clone(),
            capabilities: Vec::new(),
        });

        assert!(caller.authorize_agent_scope(&self_id).is_ok());
        assert!(caller.authorize_agent_scope(&other_id).is_err());
        assert!(Caller::Operator.authorize_agent_scope(&other_id).is_ok());
    }
}
