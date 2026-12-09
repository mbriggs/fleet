//! Harness command builders and stateful stdout parsers for `claude`, `codex`, `agy`, and `script`.
//! Zero Tokio, SQLite, or HTTP dependencies — compiles and tests in milliseconds.

mod agy;
mod claude;
mod codex;
mod script;

use std::collections::BTreeMap;
use std::path::PathBuf;

use fleet_core::agent::{HarnessCapabilities, HarnessKind, PermissionMode};
use fleet_core::ids::clip_chars;
use fleet_core::session::{SessionEventKind, UsageDelta};
use serde_json::Value;

const MAX_TAIL_BYTES: usize = 32 * 1024;
const MAX_TAIL_LINE_CHARS: usize = 4_000;
const MAX_TOOL_INPUT_BYTES: usize = 16 * 1024;

/// Input needed by a harness adapter to construct a headless command.
#[derive(Debug, Clone)]
pub struct RunSpec {
    /// Standing agent instructions (script body for `Script`; context for LLM harnesses).
    pub instructions: String,
    /// Prompt for this turn.
    pub prompt: String,
    pub workdir: PathBuf,
    pub model: Option<String>,
    pub effort: Option<String>,
    pub permissions: PermissionMode,
    pub max_budget_usd: Option<f64>,
    pub extra_args: Vec<String>,
    /// Native harness session ID when resuming an existing session.
    pub resume_session_id: Option<String>,
    /// System context / briefing injected on fresh runs (or resume context).
    pub runtime_context: Option<String>,
    /// Human message that opened or continued this session.
    pub message: Option<String>,
}

/// Concrete OS command specification returned by a harness adapter.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CommandSpec {
    pub program: String,
    pub args: Vec<String>,
    pub stdin_payload: Option<String>,
    pub env: BTreeMap<String, String>,
    /// Keep stdin open after writing `stdin_payload` so Fleet can deliver bidirectional
    /// tool-approval responses (`control_response` / JSON-RPC) while the harness runs.
    pub interactive_stdin: bool,
}

/// Interactive tool-approval prompt emitted by a harness running in auto/on-request mode.
#[derive(Debug, Clone, PartialEq)]
pub struct ApprovalRequest {
    pub request_id: String,
    pub tool_name: String,
    pub tool_input: Value,
    pub summary: String,
}

/// Operator or policy decision returned to a harness for an [`ApprovalRequest`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ApprovalDecision {
    Allow,
    Deny { reason: String },
}

/// Prior cumulative totals carried into a resumed session so cumulative harnesses
/// (like `agy`) emit accurate per-invocation deltas.
#[derive(Debug, Clone, Copy, Default, PartialEq)]
pub struct PriorUsage {
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub cost_usd: f64,
    pub turns: i64,
}

/// Normalized structured output parsed from a single stdout line.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct ParsedOutput {
    pub session_id: Option<String>,
    pub events: Vec<SessionEventKind>,
    pub usage_delta: UsageDelta,
    pub final_summary: Option<String>,
    pub approval_requests: Vec<ApprovalRequest>,
    /// True once the harness emits a final turn-complete frame so interactive stdin can close cleanly.
    pub turn_completed: bool,
}

/// Per-session stateful parser that normalizes provider-specific stdout streams
/// into typed [`SessionEventKind`]s and delta [`UsageDelta`]s.
pub trait OutputParser: Send {
    fn parse_line(&mut self, line: &str) -> ParsedOutput;
    fn fallback_summary(&self) -> Option<String>;
}

/// Contract implemented by every supported coding harness.
pub trait HarnessAdapter: Send + Sync {
    fn kind(&self) -> HarnessKind;
    fn binary_name(&self) -> &'static str;
    fn capabilities(&self) -> HarnessCapabilities {
        self.kind().capabilities()
    }
    fn build_headless(&self, spec: &RunSpec) -> CommandSpec;
    fn build_interactive_attach(&self, session_id: &str) -> CommandSpec;
    fn new_parser(&self, prior: PriorUsage) -> Box<dyn OutputParser>;
    /// Format a single-line (newline-terminated) approval response to write to harness stdin.
    fn format_approval_response(
        &self,
        _req: &ApprovalRequest,
        _decision: &ApprovalDecision,
    ) -> Option<String> {
        None
    }
}

#[must_use]
pub fn adapter_for(kind: HarnessKind) -> &'static dyn HarnessAdapter {
    static CLAUDE: claude::ClaudeAdapter = claude::ClaudeAdapter;
    static CODEX: codex::CodexAdapter = codex::CodexAdapter;
    static AGY: agy::AgyAdapter = agy::AgyAdapter;
    static SCRIPT: script::ScriptAdapter = script::ScriptAdapter;

    match kind {
        HarnessKind::Claude => &CLAUDE,
        HarnessKind::Codex => &CODEX,
        HarnessKind::Agy => &AGY,
        HarnessKind::Script => &SCRIPT,
    }
}

/// Strip permission- and sandbox-escalating flags from user-supplied `extra_args`
/// unless the agent explicitly runs in [`PermissionMode::FullAccess`].
#[must_use]
pub fn filter_extra_args(extra_args: &[String], permissions: PermissionMode) -> Vec<String> {
    if permissions == PermissionMode::FullAccess {
        return extra_args.to_vec();
    }

    let mut out = Vec::with_capacity(extra_args.len());
    let mut skip_next = false;

    for (idx, arg) in extra_args.iter().enumerate() {
        if skip_next {
            skip_next = false;
            continue;
        }
        let lower = arg.to_ascii_lowercase();

        // Standalone boolean escalation flags.
        if matches!(
            lower.as_str(),
            "--dangerously-skip-permissions"
                | "--allow-dangerously-skip-permissions"
                | "--dangerously-bypass-approvals-and-sandbox"
                | "--approve-for-me"
                | "--yolo"
                | "--no-sandbox"
        ) {
            continue;
        }

        // Key=value inline permission/sandbox flags.
        if lower.starts_with("--permission-mode=")
            || lower.starts_with("--mode=")
            || lower.starts_with("--tools=")
            || lower.starts_with("--allowedtools=")
            || lower.starts_with("--allowed-tools=")
            || lower.starts_with("--sandbox=")
            || lower.starts_with("--approval-policy=")
            || lower.starts_with("--permission-prompt-tool=")
            || lower.starts_with("--settings=")
        {
            continue;
        }

        // Two-token permission/sandbox flags (`--flag value`).
        if matches!(
            lower.as_str(),
            "--permission-mode"
                | "--mode"
                | "--tools"
                | "--allowedtools"
                | "--allowed-tools"
                | "--sandbox"
                | "--approval-policy"
                | "--permission-prompt-tool"
                | "--settings"
        ) {
            skip_next = true;
            continue;
        }

        // Codex `-c key=val` / `--config key=val` overrides targeting sandbox or approvals.
        if matches!(lower.as_str(), "-c" | "--config")
            && let Some(next) = extra_args.get(idx + 1)
        {
            let next_lower = next.to_ascii_lowercase();
            if next_lower.contains("sandbox_mode")
                || next_lower.contains("approval_policy")
                || next_lower.contains("approvals_reviewer")
            {
                skip_next = true;
                continue;
            }
        }

        out.push(arg.clone());
    }
    out
}

/// Cap serialized tool input payloads so oversized JSON cannot bloat SQLite or memory.
pub(crate) fn clip_tool_input(val: Option<&Value>) -> Option<Value> {
    let v = val?;
    let serialized = serde_json::to_string(v).ok()?;
    if serialized.len() <= MAX_TOOL_INPUT_BYTES {
        Some(v.clone())
    } else {
        Some(serde_json::json!({
            "_truncated": true,
            "bytes": serialized.len(),
            "preview": clip_chars(&serialized, 512),
        }))
    }
}

/// Build a concise human-readable summary for a forwarded tool-approval Decision Gate.
#[must_use]
pub(crate) fn summarize_approval(tool_name: &str, tool_input: &Value) -> String {
    let detail = tool_input
        .get("command")
        .or_else(|| tool_input.get("cmd"))
        .or_else(|| tool_input.get("file_path"))
        .or_else(|| tool_input.get("path"))
        .or_else(|| tool_input.get("url"))
        .and_then(Value::as_str)
        .map_or_else(
            || serde_json::to_string(tool_input).unwrap_or_else(|_| "{}".to_owned()),
            str::to_owned,
        );
    format!("{tool_name}: {}", clip_chars(detail.trim(), 280))
}

/// Combine runtime context and prompt when a harness lacks a dedicated system-prompt flag.
pub(crate) fn combine_prompt(spec: &RunSpec) -> String {
    match (&spec.resume_session_id, &spec.runtime_context) {
        (None, Some(ctx)) if !ctx.trim().is_empty() => {
            format!("{}\n\n---\n\n{}", ctx.trim(), spec.prompt)
        }
        _ => spec.prompt.clone(),
    }
}

/// Encode a single user prompt as a stream-json NDJSON message line.
pub(crate) fn encode_stream_json_user_prompt(prompt: &str) -> String {
    let line = serde_json::json!({
        "type": "user",
        "message": {
            "role": "user",
            "content": prompt,
        }
    })
    .to_string();
    format!("{line}\n")
}

pub(crate) fn plain_stdout(line: &str) -> ParsedOutput {
    ParsedOutput {
        events: vec![SessionEventKind::Stdout {
            text: clip_chars(line, MAX_TAIL_LINE_CHARS),
        }],
        ..ParsedOutput::default()
    }
}

/// Bounded ring buffer of recent non-empty output lines used as a fallback summary
/// when a harness exits without emitting a structured final result.
pub(crate) struct TailBuffer {
    cap: usize,
    total_bytes: usize,
    lines: std::collections::VecDeque<String>,
}

impl TailBuffer {
    pub(crate) fn new(cap: usize) -> Self {
        Self {
            cap,
            total_bytes: 0,
            lines: std::collections::VecDeque::with_capacity(cap),
        }
    }

    pub(crate) fn push_trimmed(&mut self, text: &str) {
        let trimmed = text.trim();
        if trimmed.is_empty() {
            return;
        }
        self.push_clipped(trimmed);
    }

    pub(crate) fn push_raw(&mut self, line: &str) {
        if line.trim().is_empty() {
            return;
        }
        self.push_clipped(line);
    }

    fn push_clipped(&mut self, text: &str) {
        let clipped = clip_chars(text, MAX_TAIL_LINE_CHARS);
        while self.lines.len() >= self.cap
            || (self.total_bytes.saturating_add(clipped.len()) > MAX_TAIL_BYTES
                && !self.lines.is_empty())
        {
            if let Some(evicted) = self.lines.pop_front() {
                self.total_bytes = self.total_bytes.saturating_sub(evicted.len());
            }
        }
        self.total_bytes = self.total_bytes.saturating_add(clipped.len());
        self.lines.push_back(clipped);
    }

    pub(crate) fn join(&self) -> Option<String> {
        (!self.lines.is_empty()).then(|| {
            self.lines
                .iter()
                .map(String::as_str)
                .collect::<Vec<_>>()
                .join("\n")
        })
    }
}
