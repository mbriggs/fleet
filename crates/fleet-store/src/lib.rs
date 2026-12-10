//! Persistence layer for `fleet`: dedicated single-writer WAL SQLite actor, atomic Markdown
//! agent/memory stores with FTS5 synchronization, and async 1Password/Keychain secrets resolution.

pub mod agents;
pub mod atomic_fs;
pub mod memory;
pub mod secrets;
pub mod sqlite;

pub use agents::AgentStore;
pub use memory::MemoryStore;
pub use secrets::{
    SecretsStore, load_config_sync, load_or_create_web_token_sync, save_config_sync,
};
pub use sqlite::{
    AgentRosterStats, Database, FinishSessionUpdate, HealthDbCounts, NewNotification, NewQuestion,
    NewSession, OutcomeCircuitResult,
};
