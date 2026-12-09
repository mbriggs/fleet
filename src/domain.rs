use std::collections::BTreeMap;
use std::fmt;
use std::path::PathBuf;
use std::str::FromStr;

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};

/// Supported agent harnesses.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum HarnessKind {
    Claude,
    Codex,
    Agy,
    Script,
}

impl HarnessKind {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Claude => "claude",
            Self::Codex => "codex",
            Self::Agy => "agy",
            Self::Script => "script",
        }
    }
}

impl fmt::Display for HarnessKind {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for HarnessKind {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s.trim().to_ascii_lowercase().as_str() {
            "claude" => Ok(Self::Claude),
            "codex" => Ok(Self::Codex),
            "agy" | "antigravity" => Ok(Self::Agy),
            "script" | "sh" => Ok(Self::Script),
            other => Err(format!("unknown harness '{other}'")),
        }
    }
}

/// Workspace isolation policy for a job.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum WorkspacePolicy {
    /// Detect `bin/worktree` and use `lane` if present, otherwise `readonly`.
    #[default]
    Auto,
    /// Use the repository's `bin/worktree` lane isolation.
    Lane,
    /// Operate on the primary checkout under a per-repo daemon lock (e.g. `dots` push-to-main).
    Main,
    /// Read-only execution in the primary checkout (no lane allocated, no lock).
    Readonly,
}

impl fmt::Display for WorkspacePolicy {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let s = match self {
            Self::Auto => "auto",
            Self::Lane => "lane",
            Self::Main => "main",
            Self::Readonly => "readonly",
        };
        f.write_str(s)
    }
}

impl FromStr for WorkspacePolicy {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s.trim().to_ascii_lowercase().as_str() {
            "auto" => Ok(Self::Auto),
            "lane" => Ok(Self::Lane),
            "main" | "shared" => Ok(Self::Main),
            "readonly" | "ro" => Ok(Self::Readonly),
            other => Err(format!("unknown workspace policy '{other}'")),
        }
    }
}

/// Concrete workspace execution mode after resolving `WorkspacePolicy::Auto`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ResolvedWorkspaceMode {
    Lane,
    Main,
    Readonly,
}

impl ResolvedWorkspaceMode {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Lane => "lane",
            Self::Main => "main",
            Self::Readonly => "readonly",
        }
    }
}

impl fmt::Display for ResolvedWorkspaceMode {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for ResolvedWorkspaceMode {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "lane" => Ok(Self::Lane),
            "main" => Ok(Self::Main),
            "readonly" | "auto" => Ok(Self::Readonly),
            other => Err(format!("unknown workspace mode '{other}'")),
        }
    }
}

/// Delivery policy describing how a job lands changes.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum DeliveryPolicy {
    /// Open/update a PR (typically via `bin/worktree land`).
    Pr,
    /// Commit and push directly to `main` (enforced by hallpass).
    Main,
    /// Read-only report; emit notifications/metrics/artifacts without git mutations.
    #[default]
    Report,
}

impl fmt::Display for DeliveryPolicy {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let s = match self {
            Self::Pr => "pr",
            Self::Main => "main",
            Self::Report => "report",
        };
        f.write_str(s)
    }
}

impl FromStr for DeliveryPolicy {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s.trim().to_ascii_lowercase().as_str() {
            "pr" => Ok(Self::Pr),
            "main" => Ok(Self::Main),
            "report" => Ok(Self::Report),
            other => Err(format!("unknown delivery policy '{other}'")),
        }
    }
}

/// Execution style for a one-off workspace handoff.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum HandoffMode {
    /// Run autonomously to completion and deliver a plain-English ketchup status report.
    #[default]
    Send,
    /// Research read-only, answer the question concisely, and stay resumable for follow-ups.
    Ask,
    /// Align back-and-forth (decisions skill) via `fleet ask`, then build and finish with ketchup status.
    Design,
}

impl HandoffMode {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Send => "send",
            Self::Ask => "ask",
            Self::Design => "design",
        }
    }
}

impl fmt::Display for HandoffMode {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for HandoffMode {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s.trim().to_ascii_lowercase().as_str() {
            "send" | "run" => Ok(Self::Send),
            "ask" | "question" | "q" => Ok(Self::Ask),
            "design" | "plan" => Ok(Self::Design),
            other => Err(format!("unknown handoff mode '{other}' (expected send, ask, or design)")),
        }
    }
}

/// Permission tier passed to the underlying harness adapter.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum PermissionMode {
    /// Read-only tools / sandbox.
    ReadOnly,
    /// Standard workspace-scoped writes without interactive approval prompts.
    #[default]
    WorkspaceWrite,
    /// Full unsandboxed execution (only when explicitly requested).
    FullAccess,
}

/// What to do when a recurring schedule fires while a previous run of the same job is active.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum OverlapPolicy {
    /// Skip this trigger if a run is already queued, running, or waiting for human input.
    #[default]
    Skip,
    /// Queue the new run behind active runs.
    Queue,
    /// Allow concurrent runs.
    Allow,
    /// Cancel any active run before starting the new one.
    CancelPrevious,
}

/// What to do when scheduled ticks were missed while the Mac was asleep or daemon stopped.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum MissedSchedulePolicy {
    /// Coalesce all missed occurrences into a single immediate run.
    #[default]
    Coalesce,
    /// Ignore missed occurrences and wait for the next future tick.
    Skip,
}

/// Notification policy for normal run completion.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum NotifyPolicy {
    /// Only notify on failures, circuit breaker trips, or explicit `fleet notify` / `fleet ask`.
    #[default]
    Quiet,
    /// Always send a summary notification when a run finishes.
    Always,
    /// Never send outbound channel notifications (dashboard only).
    Never,
}

/// Lifecycle status of a run.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RunStatus {
    Queued,
    Running,
    WaitingForHuman,
    Completed,
    Skipped,
    Failed,
    TimedOut,
    Cancelled,
    Interrupted,
}

impl RunStatus {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Queued => "queued",
            Self::Running => "running",
            Self::WaitingForHuman => "waiting_for_human",
            Self::Completed => "completed",
            Self::Skipped => "skipped",
            Self::Failed => "failed",
            Self::TimedOut => "timed_out",
            Self::Cancelled => "cancelled",
            Self::Interrupted => "interrupted",
        }
    }

    #[must_use]
    pub const fn is_active(self) -> bool {
        matches!(self, Self::Queued | Self::Running | Self::WaitingForHuman)
    }

    #[must_use]
    pub const fn is_resumable(self) -> bool {
        matches!(
            self,
            Self::WaitingForHuman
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
}

impl fmt::Display for RunStatus {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for RunStatus {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "queued" => Ok(Self::Queued),
            "running" => Ok(Self::Running),
            "waiting_for_human" => Ok(Self::WaitingForHuman),
            "completed" => Ok(Self::Completed),
            "skipped" => Ok(Self::Skipped),
            "failed" => Ok(Self::Failed),
            "timed_out" => Ok(Self::TimedOut),
            "cancelled" => Ok(Self::Cancelled),
            "interrupted" => Ok(Self::Interrupted),
            other => Err(format!("unknown run status '{other}'")),
        }
    }
}

/// How a run was triggered.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TriggerKind {
    Manual,
    Calibration,
    Schedule,
    OneShot,
    Telegram,
    Resume,
    Retro,
    Handoff,
    /// A human message that opened a new session (dashboard or Telegram).
    Message,
}

impl TriggerKind {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Manual => "manual",
            Self::Calibration => "calibration",
            Self::Schedule => "schedule",
            Self::OneShot => "one_shot",
            Self::Telegram => "telegram",
            Self::Resume => "resume",
            Self::Retro => "retro",
            Self::Handoff => "handoff",
            Self::Message => "message",
        }
    }
}

impl fmt::Display for TriggerKind {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for TriggerKind {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "manual" => Ok(Self::Manual),
            "calibration" => Ok(Self::Calibration),
            "schedule" => Ok(Self::Schedule),
            "one_shot" => Ok(Self::OneShot),
            "telegram" => Ok(Self::Telegram),
            "resume" => Ok(Self::Resume),
            "retro" => Ok(Self::Retro),
            "handoff" => Ok(Self::Handoff),
            "message" => Ok(Self::Message),
            other => Err(format!("unknown trigger kind '{other}'")),
        }
    }
}

/// Operational guardrails for a job.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Guardrails {
    #[serde(default = "default_timeout_secs")]
    pub timeout_secs: u64,
    #[serde(default)]
    pub max_budget_usd: Option<f64>,
    #[serde(default)]
    pub max_turns: Option<u32>,
    #[serde(default = "default_max_consecutive_failures")]
    pub max_consecutive_failures: u32,
    /// Grace period after `fleet ask` parks a run before the daemon terminates the harness.
    #[serde(default = "default_ask_park_grace_secs")]
    pub ask_park_grace_secs: u64,
}

const fn default_timeout_secs() -> u64 {
    1800
}

const fn default_max_consecutive_failures() -> u32 {
    3
}

const fn default_ask_park_grace_secs() -> u64 {
    120
}

impl Default for Guardrails {
    fn default() -> Self {
        Self {
            timeout_secs: default_timeout_secs(),
            max_budget_usd: None,
            max_turns: None,
            max_consecutive_failures: default_max_consecutive_failures(),
            ask_park_grace_secs: default_ask_park_grace_secs(),
        }
    }
}

/// YAML frontmatter of a `jobs/<name>.md` file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct JobFrontmatter {
    pub name: String,
    #[serde(default)]
    pub description: String,
    #[serde(default = "default_enabled")]
    pub enabled: bool,
    /// Standard 5-field cron expression (e.g. `0 8 * * *`) or `None` for manual/one-shot only.
    #[serde(default)]
    pub schedule: Option<String>,
    pub harness: HarnessKind,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub effort: Option<String>,
    /// Repository or working directory path (supports `~` expansion).
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub workspace: WorkspacePolicy,
    #[serde(default)]
    pub delivery: DeliveryPolicy,
    #[serde(default)]
    pub permissions: PermissionMode,
    #[serde(default)]
    pub overlap: OverlapPolicy,
    #[serde(default)]
    pub missed_schedule: MissedSchedulePolicy,
    #[serde(default)]
    pub notify: NotifyPolicy,
    /// Optional deterministic shell command run before the agent. Non-zero exit skips the run.
    #[serde(default)]
    pub pre_check: Option<String>,
    /// Optional deterministic shell command run after the agent completes.
    #[serde(default)]
    pub post_check: Option<String>,
    /// Secret keys from `secrets.toml` to inject as environment variables for this job only.
    #[serde(default)]
    pub secrets: Vec<String>,
    /// Extra static environment variables for this job.
    #[serde(default)]
    pub env: BTreeMap<String, String>,
    #[serde(default)]
    pub guardrails: Guardrails,
    /// Optional extra flags passed verbatim to the harness CLI.
    #[serde(default)]
    pub extra_args: Vec<String>,
}

const fn default_enabled() -> bool {
    false
}

/// Complete parsed job definition (frontmatter + Markdown prompt body + source path).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct JobDef {
    pub meta: JobFrontmatter,
    pub prompt: String,
    pub source_path: PathBuf,
}

/// Persisted run record in SQLite.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RunRecord {
    pub id: String,
    pub job_name: String,
    pub trigger: TriggerKind,
    pub status: RunStatus,
    pub harness: HarnessKind,
    pub model: Option<String>,
    pub native_session_id: Option<String>,
    pub workdir: String,
    pub lane_branch: Option<String>,
    pub workspace_mode: ResolvedWorkspaceMode,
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

/// Normalized event persisted for each run.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RunEvent {
    pub id: i64,
    pub run_id: String,
    pub seq: i64,
    pub kind: String,
    pub text: Option<String>,
    pub payload_json: Option<String>,
    pub created_at: DateTime<Utc>,
}

/// Time-series metric recorded by a run (perf, infra, etc.).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MetricPoint {
    pub id: i64,
    pub job_name: String,
    pub run_id: Option<String>,
    pub name: String,
    pub value: f64,
    pub unit: Option<String>,
    pub tags_json: Option<String>,
    pub recorded_at: DateTime<Utc>,
}

/// Artifact attached to a run (PR URL, report file, flamegraph, etc.).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ArtifactRecord {
    pub id: i64,
    pub run_id: String,
    pub job_name: String,
    pub kind: String,
    pub label: String,
    pub location: String,
    pub created_at: DateTime<Utc>,
}

/// Outbound message or question sent by a run.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MessageKind {
    Notification,
    Question,
}

impl MessageKind {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Notification => "notification",
            Self::Question => "question",
        }
    }
}

impl FromStr for MessageKind {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "notification" => Ok(Self::Notification),
            "question" => Ok(Self::Question),
            other => Err(format!("unknown message kind '{other}'")),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MessageStatus {
    Sent,
    Pending,
    Answered,
    Expired,
}

impl MessageStatus {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Sent => "sent",
            Self::Pending => "pending",
            Self::Answered => "answered",
            Self::Expired => "expired",
        }
    }
}

impl FromStr for MessageStatus {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "sent" => Ok(Self::Sent),
            "pending" => Ok(Self::Pending),
            "answered" => Ok(Self::Answered),
            "expired" => Ok(Self::Expired),
            other => Err(format!("unknown message status '{other}'")),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MessageRecord {
    pub id: String,
    pub run_id: Option<String>,
    pub job_name: Option<String>,
    pub kind: MessageKind,
    pub status: MessageStatus,
    pub body: String,
    pub options: Vec<String>,
    pub answer: Option<String>,
    pub external_id: Option<String>,
    pub created_at: DateTime<Utc>,
    pub answered_at: Option<DateTime<Utc>>,
}

/// One-shot scheduled execution stored in SQLite.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum OneShotStatus {
    Pending,
    Triggered,
    Cancelled,
}

impl OneShotStatus {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Pending => "pending",
            Self::Triggered => "triggered",
            Self::Cancelled => "cancelled",
        }
    }
}

impl FromStr for OneShotStatus {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s {
            "pending" => Ok(Self::Pending),
            "triggered" => Ok(Self::Triggered),
            "cancelled" => Ok(Self::Cancelled),
            other => Err(format!("unknown one-shot status '{other}'")),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct OneShotSchedule {
    pub id: String,
    pub job_name: String,
    pub prompt_override: Option<String>,
    pub run_at: DateTime<Utc>,
    pub status: OneShotStatus,
    pub run_id: Option<String>,
    pub created_at: DateTime<Utc>,
}

/// Suggested guardrails computed from observed calibration / completed runs.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct CalibrationSuggestion {
    pub job_name: String,
    pub sample_runs: usize,
    pub max_observed_duration_secs: u64,
    pub max_observed_turns: u32,
    pub max_observed_cost_usd: Option<f64>,
    pub suggested: Guardrails,
}

/// Live SSE event pushed to the dashboard.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum DashboardEvent {
    RunUpdated {
        run_id: String,
        job_name: String,
        status: RunStatus,
    },
    RunOutput {
        run_id: String,
        kind: String,
        text: String,
    },
    MessageCreated {
        message: MessageRecord,
    },
    MessageAnswered {
        message_id: String,
        answer: String,
    },
    MetricRecorded {
        metric: MetricPoint,
    },
    /// Agents or memory were changed through the API (created, edited, paused, removed), so
    /// open pages should refetch. `scope` is `agents` or `memory`.
    Changed {
        scope: String,
    },
}

/// A named local repository registered with `fleet` for one-off handoffs and workspace memory.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RegisteredWorkspace {
    pub name: String,
    pub path: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub default_harness: Option<HarnessKind>,
    #[serde(default)]
    pub default_model: Option<String>,
    #[serde(default)]
    pub default_workspace_mode: WorkspacePolicy,
    #[serde(default)]
    pub default_delivery: DeliveryPolicy,
    #[serde(default)]
    pub post_check: Option<String>,
    #[serde(default)]
    pub guardrails: Guardrails,
}

/// Parameters for launching a one-off workspace handoff run.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct HandoffRequest {
    pub workspace: String,
    pub mode: HandoffMode,
    pub prompt: String,
    #[serde(default)]
    pub harness: Option<HarnessKind>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub workspace_mode: Option<WorkspacePolicy>,
    #[serde(default)]
    pub delivery: Option<DeliveryPolicy>,
}

/// Summary metadata for a Markdown memory document under `$FLEET_HOME/memory/`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MemoryFileSummary {
    pub path: String,
    pub scope: String,
    pub bytes: usize,
    pub updated_at: DateTime<Utc>,
}

/// A single FTS5 search hit inside `$FLEET_HOME/memory/`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemorySearchHit {
    pub path: String,
    pub scope: String,
    pub snippet: String,
}
