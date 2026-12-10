//! Pure domain model, validated identifiers, explicit state machines, and errors for `fleet`.
//! Contains zero Tokio, SQLite, HTTP, or CLI dependencies.

pub mod agent;
pub mod briefing;
pub mod caller;
pub mod config;
pub mod error;
pub mod events;
pub mod health;
pub mod ids;
pub mod message;
pub mod routine;
pub mod session;
