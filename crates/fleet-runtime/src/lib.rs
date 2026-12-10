//! Runtime orchestration layer: `FleetService`, supervised process groups, worktree leases,
//! explicit session state transitions, and background cron/one-shot scheduler.

pub mod macos;
pub mod process;
pub mod scheduler;
pub mod service;
pub mod workspace;

pub use scheduler::run_scheduler_loop;
pub use service::{
    AgentDetail, AgentSummary, CalibrationMode, ConversationSession, CreateAgentInput,
    CreateRoutineInput, DoctorCheck, FleetService, HealthSummary, OutboundChannel, RawLogSlice,
    RoutineSummary,
};
