pub mod agy;
pub mod claude;
pub mod codex;
pub mod script;

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use crate::domain::{HarnessKind, PermissionMode};

/// Input needed by a harness adapter to construct a headless command.
#[derive(Debug, Clone)]
pub struct RunSpec {
    pub prompt: String,
    pub workdir: PathBuf,
    pub model: Option<String>,
    pub effort: Option<String>,
    pub permissions: PermissionMode,
    pub max_budget_usd: Option<f64>,
    pub extra_args: Vec<String>,
    /// Native harness session ID when resuming an existing session.
    pub resume_session_id: Option<String>,
    /// Extra system context injected when supported or prepended to the prompt.
    pub runtime_context: Option<String>,
    /// What the human said to open this session, when it was opened by a message.
    /// LLM harnesses already carry it in `prompt`; the script harness exposes it as `FLEET_MESSAGE`.
    pub message: Option<String>,
}

/// Concrete OS command specification returned by a harness adapter.
#[derive(Debug, Clone)]
pub struct CommandSpec {
    pub program: String,
    pub args: Vec<String>,
    pub stdin_payload: Option<String>,
    pub env: BTreeMap<String, String>,
}

/// Whether a harness reports token/cost/turn metrics as per-turn deltas or session-cumulative totals.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum UsageAccounting {
    #[default]
    Delta,
    Cumulative,
}

/// One conversation event parsed out of a harness line (a tool call, its result, a compaction).
#[derive(Debug, Clone, Default, PartialEq)]
pub struct ConversationItem {
    pub kind: String,
    pub text: Option<String>,
    pub payload: Option<serde_json::Value>,
}

/// Normalized usage and output parsed from a single stdout line of a harness.
#[derive(Debug, Clone, Default)]
pub struct ParsedLine {
    pub session_id: Option<String>,
    pub event_kind: Option<String>,
    pub text: Option<String>,
    pub final_summary: Option<String>,
    /// True for fine-grained token streaming deltas (forwarded to SSE, not persisted row-by-row to SQLite).
    pub is_stream_delta: bool,
    pub usage_accounting: UsageAccounting,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cost_usd: Option<f64>,
    pub turns: i64,
    /// Structured conversation events. When non-empty these are persisted instead of `text`.
    pub items: Vec<ConversationItem>,
}

/// Thin contract that every coding harness implements.
pub trait HarnessAdapter: Send + Sync {
    fn kind(&self) -> HarnessKind;
    fn binary_name(&self) -> &'static str;
    fn build_headless(&self, spec: &RunSpec) -> CommandSpec;
    fn build_interactive_attach(&self, session_id: &str, workdir: &Path) -> CommandSpec;
    fn parse_stdout_line(&self, line: &str) -> ParsedLine;
}

#[must_use]
pub fn adapter_for(kind: HarnessKind) -> Box<dyn HarnessAdapter> {
    match kind {
        HarnessKind::Claude => Box::new(claude::ClaudeAdapter),
        HarnessKind::Codex => Box::new(codex::CodexAdapter),
        HarnessKind::Agy => Box::new(agy::AgyAdapter),
        HarnessKind::Script => Box::new(script::ScriptAdapter),
    }
}

/// Build the combined prompt when a harness has no dedicated `--append-system-prompt` flag.
#[must_use]
pub fn combine_prompt(spec: &RunSpec) -> String {
    match (&spec.resume_session_id, &spec.runtime_context) {
        (None, Some(ctx)) if !ctx.trim().is_empty() => {
            format!("{}\n\n---\n\n{}", ctx.trim(), spec.prompt)
        }
        _ => spec.prompt.clone(),
    }
}
