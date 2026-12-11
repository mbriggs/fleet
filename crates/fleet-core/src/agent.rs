use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::str::FromStr;

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use strum::{Display, EnumString, IntoStaticStr};

use crate::error::{FleetError, Result};
use crate::ids::{AgentId, RoutineId, SecretKey, is_dangerous_env_key};
use crate::routine::RoutineDef;
use crate::session::SessionRecord;

pub(crate) const MAX_AGENT_FILE_BYTES: usize = 256 * 1024;
pub(crate) const MAX_FRONTMATTER_BYTES: usize = 64 * 1024;
const MAX_TIMEOUT_SECS: u64 = 86_400;
const MAX_ASK_PARK_GRACE_SECS: u64 = 3_600;
const MAX_CRON_EXPR_LEN: usize = 128;

/// Supported agent harnesses.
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
#[serde(rename_all = "lowercase")]
#[strum(serialize_all = "lowercase", ascii_case_insensitive)]
pub enum HarnessKind {
    #[default]
    Claude,
    Codex,
    #[strum(to_string = "agy", serialize = "agy", serialize = "antigravity")]
    Agy,
    #[strum(to_string = "script", serialize = "script", serialize = "sh")]
    Script,
}

impl HarnessKind {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }

    #[must_use]
    pub const fn capabilities(self) -> HarnessCapabilities {
        match self {
            Self::Claude => HarnessCapabilities {
                supports_model: true,
                supports_effort: true,
                supports_budget_usd: true,
                supports_native_resume: true,
                supports_structured_tools: true,
            },
            Self::Codex => HarnessCapabilities {
                supports_model: true,
                supports_effort: false,
                supports_budget_usd: false,
                supports_native_resume: true,
                supports_structured_tools: true,
            },
            Self::Agy => HarnessCapabilities {
                supports_model: true,
                supports_effort: true,
                supports_budget_usd: false,
                supports_native_resume: true,
                supports_structured_tools: true,
            },
            Self::Script => HarnessCapabilities {
                supports_model: false,
                supports_effort: false,
                supports_budget_usd: false,
                supports_native_resume: false,
                supports_structured_tools: true,
            },
        }
    }
}

/// Static capability declaration for a harness implementation.
#[expect(
    clippy::struct_excessive_bools,
    reason = "independent boolean capability flags for a harness"
)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HarnessCapabilities {
    pub supports_model: bool,
    pub supports_effort: bool,
    pub supports_budget_usd: bool,
    pub supports_native_resume: bool,
    pub supports_structured_tools: bool,
}

/// Workspace isolation policy declared on an agent.
#[derive(
    Debug,
    Clone,
    Copy,
    Default,
    PartialEq,
    Eq,
    Serialize,
    Deserialize,
    Display,
    EnumString,
    IntoStaticStr,
)]
#[serde(rename_all = "lowercase")]
#[strum(serialize_all = "lowercase", ascii_case_insensitive)]
pub enum WorkspacePolicy {
    #[default]
    Auto,
    Lane,
    #[strum(to_string = "main", serialize = "main", serialize = "shared")]
    Main,
    #[strum(to_string = "readonly", serialize = "readonly", serialize = "ro")]
    Readonly,
}

impl WorkspacePolicy {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Concrete execution mode after resolving [`WorkspacePolicy::Auto`].
#[derive(
    Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, Display, EnumString, IntoStaticStr,
)]
#[serde(rename_all = "lowercase")]
#[strum(serialize_all = "lowercase")]
pub enum ResolvedWorkspaceMode {
    Lane,
    Main,
    Readonly,
}

impl ResolvedWorkspaceMode {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Whether `bin/worktree` exists inside the agent's target repository.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WorktreeToolPresence {
    Present,
    Absent,
}

/// Single authoritative resolution of [`WorkspacePolicy::Auto`].
#[must_use]
pub const fn resolve_workspace_mode(
    policy: WorkspacePolicy,
    delivery: DeliveryPolicy,
    worktree: WorktreeToolPresence,
) -> ResolvedWorkspaceMode {
    match policy {
        WorkspacePolicy::Lane => ResolvedWorkspaceMode::Lane,
        WorkspacePolicy::Main => ResolvedWorkspaceMode::Main,
        WorkspacePolicy::Readonly => ResolvedWorkspaceMode::Readonly,
        WorkspacePolicy::Auto => match (delivery, worktree) {
            (DeliveryPolicy::Report, _) | (DeliveryPolicy::Pr, WorktreeToolPresence::Absent) => {
                ResolvedWorkspaceMode::Readonly
            }
            (_, WorktreeToolPresence::Present) => ResolvedWorkspaceMode::Lane,
            (DeliveryPolicy::Main, WorktreeToolPresence::Absent) => ResolvedWorkspaceMode::Main,
        },
    }
}

/// How an agent lands changes in a repository.
#[derive(
    Debug,
    Clone,
    Copy,
    Default,
    PartialEq,
    Eq,
    Serialize,
    Deserialize,
    Display,
    EnumString,
    IntoStaticStr,
)]
#[serde(rename_all = "lowercase")]
#[strum(serialize_all = "lowercase", ascii_case_insensitive)]
pub enum DeliveryPolicy {
    Pr,
    Main,
    #[default]
    Report,
}

impl DeliveryPolicy {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Execution style for a repo-agent handoff message.
#[derive(
    Debug,
    Clone,
    Copy,
    Default,
    PartialEq,
    Eq,
    Serialize,
    Deserialize,
    Display,
    EnumString,
    IntoStaticStr,
)]
#[serde(rename_all = "lowercase")]
#[strum(serialize_all = "lowercase", ascii_case_insensitive)]
pub enum HandoffMode {
    #[default]
    #[strum(to_string = "send", serialize = "send", serialize = "run")]
    Send,
    #[strum(
        to_string = "ask",
        serialize = "ask",
        serialize = "question",
        serialize = "q"
    )]
    Ask,
    #[strum(to_string = "design", serialize = "design", serialize = "plan")]
    Design,
}

impl HandoffMode {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        self.into()
    }
}

/// Permission tier passed to the underlying harness adapter.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum PermissionMode {
    ReadOnly,
    #[default]
    WorkspaceWrite,
    FullAccess,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum OverlapPolicy {
    #[default]
    Skip,
    Queue,
    Allow,
    CancelPrevious,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum MissedSchedulePolicy {
    #[default]
    Coalesce,
    Skip,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum NotifyPolicy {
    #[default]
    Quiet,
    Always,
    Never,
}

/// Explicit channel binding (replaces hardcoded `concierge_job` magic string).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ChannelBinding {
    TelegramDefault,
}

/// Explicit capabilities granted to an agent's scoped token.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AgentCapability {
    DispatchAgents,
    ManageSchedules,
    WriteSharedMemory,
}

/// User-facing classification derived directly from [`AgentMeta`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AgentKind {
    Ops,
    Workspace,
}

/// Operational guardrails for an agent.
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
    #[serde(default = "default_ask_park_grace_secs")]
    pub ask_park_grace_secs: u64,
}

pub const DEFAULT_TIMEOUT_SECS: u64 = 1_800;
pub const DEFAULT_MAX_CONSECUTIVE_FAILURES: u32 = 3;
pub const DEFAULT_ASK_PARK_GRACE_SECS: u64 = 120;

const fn default_timeout_secs() -> u64 {
    DEFAULT_TIMEOUT_SECS
}

const fn default_max_consecutive_failures() -> u32 {
    DEFAULT_MAX_CONSECUTIVE_FAILURES
}

const fn default_ask_park_grace_secs() -> u64 {
    DEFAULT_ASK_PARK_GRACE_SECS
}

impl Default for Guardrails {
    fn default() -> Self {
        Self {
            timeout_secs: DEFAULT_TIMEOUT_SECS,
            max_budget_usd: None,
            max_turns: None,
            max_consecutive_failures: DEFAULT_MAX_CONSECUTIVE_FAILURES,
            ask_park_grace_secs: DEFAULT_ASK_PARK_GRACE_SECS,
        }
    }
}

/// YAML frontmatter of `agents/<name>/agent.md`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct AgentMeta {
    pub name: AgentId,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub harness: HarnessKind,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub effort: Option<String>,
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub workspace: WorkspacePolicy,
    #[serde(default)]
    pub delivery: DeliveryPolicy,
    #[serde(default)]
    pub permissions: PermissionMode,
    #[serde(default)]
    pub handoff_default: Option<HandoffMode>,
    #[serde(default)]
    pub channel: Option<ChannelBinding>,
    #[serde(default)]
    pub capabilities: Vec<AgentCapability>,
    #[serde(default)]
    pub overlap: OverlapPolicy,
    #[serde(default)]
    pub notify: NotifyPolicy,
    #[serde(default)]
    pub pre_check: Option<String>,
    #[serde(default)]
    pub post_check: Option<String>,
    #[serde(default)]
    pub secrets: Vec<SecretKey>,
    #[serde(default)]
    pub env: BTreeMap<String, String>,
    #[serde(default)]
    pub guardrails: Guardrails,
    #[serde(default)]
    pub extra_args: Vec<String>,
}

impl AgentMeta {
    /// Derive the user-facing agent kind from its capabilities/config.
    #[must_use]
    pub fn kind(&self) -> AgentKind {
        if self.channel == Some(ChannelBinding::TelegramDefault)
            || self.capabilities.contains(&AgentCapability::DispatchAgents)
        {
            AgentKind::Ops
        } else {
            AgentKind::Workspace
        }
    }

    pub fn validate(&self) -> Result<()> {
        validate_guardrails(&self.guardrails)?;
        validate_opt_token("model", self.model.as_deref())?;
        validate_opt_token("effort", self.effort.as_deref())?;
        if let Some(repo) = &self.repo
            && (repo.contains('\0') || repo.chars().any(char::is_control))
        {
            return Err(FleetError::InvalidInput(
                "repo path cannot contain control characters".to_owned(),
            ));
        }
        for (k, v) in &self.env {
            validate_env_entry(k, v)?;
        }
        Ok(())
    }
}

pub(crate) fn validate_guardrails(guardrails: &Guardrails) -> Result<()> {
    if let Some(budget) = guardrails.max_budget_usd
        && (!budget.is_finite() || budget <= 0.0)
    {
        return Err(FleetError::InvalidInput(
            "guardrails.max_budget_usd must be a positive finite number".to_owned(),
        ));
    }
    if guardrails.timeout_secs == 0 || guardrails.timeout_secs > MAX_TIMEOUT_SECS {
        return Err(FleetError::InvalidInput(format!(
            "guardrails.timeout_secs must be between 1 and {MAX_TIMEOUT_SECS}"
        )));
    }
    if guardrails.ask_park_grace_secs > MAX_ASK_PARK_GRACE_SECS {
        return Err(FleetError::InvalidInput(format!(
            "guardrails.ask_park_grace_secs must be at most {MAX_ASK_PARK_GRACE_SECS}"
        )));
    }
    Ok(())
}

pub(crate) fn validate_opt_token(field: &str, val: Option<&str>) -> Result<()> {
    if let Some(v) = val {
        let t = v.trim();
        if t.is_empty()
            || t.starts_with('-')
            || t.len() > 128
            || t.chars().any(|c| c.is_control() || c.is_whitespace())
        {
            return Err(FleetError::InvalidInput(format!(
                "invalid {field} value '{v}'"
            )));
        }
    }
    Ok(())
}

pub(crate) fn validate_env_entry(key: &str, value: &str) -> Result<()> {
    let mut chars = key.chars();
    let Some(first) = chars.next() else {
        return Err(FleetError::InvalidInput(
            "env variable key cannot be empty".to_owned(),
        ));
    };
    if key.len() > 128
        || !(first.is_ascii_alphabetic() || first == '_')
        || !chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
    {
        return Err(FleetError::InvalidInput(format!(
            "invalid env variable key '{key}'"
        )));
    }
    if is_dangerous_env_key(key) {
        return Err(FleetError::InvalidInput(format!(
            "env variable key '{key}' is reserved and cannot be set in agent definitions"
        )));
    }
    if value.contains('\0') {
        return Err(FleetError::InvalidInput(format!(
            "env variable '{key}' value cannot contain NUL bytes"
        )));
    }
    Ok(())
}

/// Complete parsed agent definition (`agents/<name>/agent.md`)
/// together with any named routines under `agents/<name>/routines/<routine>.md`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct AgentDef {
    pub meta: AgentMeta,
    pub instructions: String,
    pub source_path: PathBuf,
    /// Cache key for the optional image beside agent.md, never part of the prompt.
    #[serde(skip)]
    pub avatar_version: Option<String>,
    #[serde(default)]
    pub routines: Vec<RoutineDef>,
}

impl AgentDef {
    #[must_use]
    pub fn routine(&self, id: &RoutineId) -> Option<&RoutineDef> {
        self.routines.iter().find(|r| &r.meta.name == id)
    }

    #[must_use]
    pub fn has_routines(&self) -> bool {
        !self.routines.is_empty()
    }
}

/// Explicit operator pause/unpause command (avoids boolean parameters).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PauseAction {
    Pause,
    Unpause,
}

/// Explicit schedule / circuit-breaker state machine persisted in `agent_runtime`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum ScheduleState {
    Active {
        consecutive_failures: u32,
    },
    PausedByOperator {
        #[serde(default)]
        consecutive_failures: u32,
    },
    CircuitTripped {
        consecutive_failures: u32,
        last_error: Option<String>,
    },
}

impl Default for ScheduleState {
    fn default() -> Self {
        Self::Active {
            consecutive_failures: 0,
        }
    }
}

impl ScheduleState {
    #[must_use]
    pub const fn is_paused(&self) -> bool {
        matches!(self, Self::PausedByOperator { .. })
    }

    #[must_use]
    pub const fn is_circuit_tripped(&self) -> bool {
        matches!(self, Self::CircuitTripped { .. })
    }

    #[must_use]
    pub const fn allows_scheduled_run(&self) -> bool {
        matches!(self, Self::Active { .. })
    }

    #[must_use]
    pub const fn consecutive_failures(&self) -> u32 {
        match self {
            Self::Active {
                consecutive_failures,
            }
            | Self::PausedByOperator {
                consecutive_failures,
            }
            | Self::CircuitTripped {
                consecutive_failures,
                ..
            } => *consecutive_failures,
        }
    }
}

/// Unified schedule/pause/circuit-breaker runtime row in SQLite (`schedule_runtime`).
/// `routine_id = None` represents the agent-level master pause switch; `Some(rid)` tracks one routine.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuntimeState {
    pub agent_id: AgentId,
    pub routine_id: Option<RoutineId>,
    pub schedule_state: ScheduleState,
    pub last_scheduled_at: Option<DateTime<Utc>>,
    pub updated_at: DateTime<Utc>,
}

/// Suggested guardrails computed from observed completed runs.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct CalibrationSuggestion {
    pub agent_id: AgentId,
    pub sample_sessions: usize,
    pub max_observed_duration_secs: u64,
    pub max_observed_turns: u32,
    pub max_observed_cost_usd: Option<f64>,
    pub suggested: Guardrails,
}

/// Built-in templates for `fleet agent init` / UI "New agent".
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize, EnumString)]
#[serde(rename_all = "kebab-case")]
#[strum(serialize_all = "kebab-case", ascii_case_insensitive)]
pub enum AgentTemplate {
    #[default]
    Workspace,
    Home,
    Ops,
}

/// Parse a YAML-frontmatter Markdown document with shared size, delimiter, and alias guards.
pub(crate) fn parse_frontmatter<T: DeserializeOwned>(
    raw: &str,
    source_path: &Path,
    kind_label: &str,
) -> Result<(T, String)> {
    if raw.len() > MAX_AGENT_FILE_BYTES {
        return Err(FleetError::Config(format!(
            "{}: {kind_label} file exceeds maximum size of {MAX_AGENT_FILE_BYTES} bytes",
            source_path.display()
        )));
    }
    let trimmed = raw.trim_start_matches('\u{feff}');
    let Some(rest) = trimmed
        .strip_prefix("---\n")
        .or_else(|| trimmed.strip_prefix("---\r\n"))
    else {
        return Err(FleetError::Config(format!(
            "{}: missing YAML frontmatter starting with '---'",
            source_path.display()
        )));
    };

    let (frontmatter, body) = split_frontmatter(rest, source_path)?;
    if frontmatter.len() > MAX_FRONTMATTER_BYTES {
        return Err(FleetError::Config(format!(
            "{}: YAML frontmatter exceeds maximum size of {MAX_FRONTMATTER_BYTES} bytes",
            source_path.display()
        )));
    }
    reject_yaml_aliases(frontmatter, source_path)?;

    let meta: T = serde_yaml_ng::from_str(frontmatter).map_err(|err| {
        FleetError::Config(format!(
            "{}: invalid YAML frontmatter: {err}",
            source_path.display()
        ))
    })?;
    Ok((meta, body.trim().to_owned()))
}

/// Render a serializable frontmatter struct and Markdown body deterministically.
pub(crate) fn render_frontmatter<T: Serialize>(
    meta: &T,
    instructions: &str,
    kind_label: &str,
) -> Result<String> {
    let yaml = serde_yaml_ng::to_string(meta).map_err(|err| {
        FleetError::Config(format!("serializing {kind_label} frontmatter: {err}"))
    })?;
    let mut out = String::with_capacity(yaml.len() + instructions.len() + 16);
    out.push_str("---\n");
    out.push_str(&yaml);
    if !yaml.ends_with('\n') {
        out.push('\n');
    }
    out.push_str("---\n\n");
    out.push_str(instructions.trim());
    out.push('\n');
    Ok(out)
}

/// Parse an `agents/<name>/agent.md` document (YAML frontmatter delimited by `---` + Markdown body).
pub fn parse_agent_markdown(raw: &str, source_path: &Path) -> Result<AgentDef> {
    let (meta, instructions): (AgentMeta, String) = parse_frontmatter(raw, source_path, "agent")?;
    meta.validate()?;

    let file_name = source_path.file_name().and_then(|s| s.to_str());
    let parent_name = source_path
        .parent()
        .and_then(Path::file_name)
        .and_then(|s| s.to_str());
    if file_name != Some("agent.md") {
        return Err(FleetError::Config(format!(
            "{}: agent definition must be named 'agent.md'",
            source_path.display()
        )));
    }
    let Some(expected_name) = parent_name else {
        return Err(FleetError::Config(format!(
            "{}: agent directory must be valid UTF-8",
            source_path.display()
        )));
    };
    if expected_name != meta.name.as_str() {
        return Err(FleetError::Config(format!(
            "{}: agent directory '{expected_name}' does not match frontmatter name '{}'",
            source_path.display(),
            meta.name
        )));
    }

    if meta.harness == HarnessKind::Script && instructions.is_empty() {
        return Err(FleetError::Config(format!(
            "{}: script harness requires non-empty instructions",
            source_path.display()
        )));
    }

    Ok(AgentDef {
        meta,
        instructions,
        source_path: source_path.to_path_buf(),
        avatar_version: None,
        routines: Vec::new(),
    })
}

/// Reject YAML anchors (`&name`) and aliases (`*name`) in frontmatter to prevent
/// exponential alias-expansion (Billion Laughs) `DoS` in `serde_yaml_ng`.
pub(crate) fn reject_yaml_aliases(frontmatter: &str, source_path: &Path) -> Result<()> {
    for line in frontmatter.lines() {
        let stripped = line.trim();
        if stripped.is_empty() || stripped.starts_with('#') {
            continue;
        }
        // Check outside quoted strings for YAML anchor/alias tokens (`&word` or `*word` after
        // start-of-line, whitespace, `:`, `[`, `,`, or `-`).
        let mut in_single = false;
        let mut in_double = false;
        let mut escaped = false;
        let mut prev_delim = true;
        let bytes = stripped.as_bytes();
        for (i, &b) in bytes.iter().enumerate() {
            if in_double {
                if escaped {
                    escaped = false;
                } else if b == b'\\' {
                    escaped = true;
                } else if b == b'"' {
                    in_double = false;
                }
                continue;
            }
            if in_single {
                if b == b'\'' {
                    in_single = false;
                }
                continue;
            }
            match b {
                b'"' => {
                    in_double = true;
                    prev_delim = false;
                }
                b'\'' => {
                    in_single = true;
                    prev_delim = false;
                }
                b'#' if prev_delim => break,
                b'&' | b'*' if prev_delim => {
                    if let Some(&next) = bytes.get(i + 1)
                        && (next.is_ascii_alphanumeric() || next == b'_')
                    {
                        return Err(FleetError::Config(format!(
                            "{}: YAML anchors and aliases are not allowed in agent frontmatter",
                            source_path.display()
                        )));
                    }
                    prev_delim = false;
                }
                b' ' | b'\t' | b':' | b'[' | b',' | b'-' => prev_delim = true,
                _ => prev_delim = false,
            }
        }
    }
    Ok(())
}

pub(crate) fn split_frontmatter<'a>(
    rest: &'a str,
    source_path: &Path,
) -> Result<(&'a str, &'a str)> {
    let mut offset = 0usize;
    for line in rest.split_inclusive('\n') {
        let stripped = line.trim_end_matches(['\r', '\n']);
        if stripped == "---" {
            let fm = &rest[..offset];
            let body = &rest[offset + line.len()..];
            return Ok((fm, body));
        }
        offset += line.len();
    }
    Err(FleetError::Config(format!(
        "{}: unterminated YAML frontmatter (missing closing '---')",
        source_path.display()
    )))
}

/// Render an [`AgentDef`] back into deterministic YAML frontmatter + Markdown body.
pub fn render_agent_markdown(agent: &AgentDef) -> Result<String> {
    agent.meta.validate()?;
    render_frontmatter(&agent.meta, &agent.instructions, "agent")
}

/// Build a draft [`AgentDef`] from a built-in template.
#[must_use]
pub fn build_template_agent(
    name: AgentId,
    template: AgentTemplate,
    harness: HarnessKind,
    repo: Option<String>,
    description: Option<String>,
    agents_dir: &Path,
) -> AgentDef {
    let source_path = agents_dir.join(name.as_str()).join("agent.md");
    let mut meta = AgentMeta {
        name,
        description: description.unwrap_or_default(),
        harness,
        model: None,
        effort: None,
        repo,
        workspace: WorkspacePolicy::Auto,
        delivery: DeliveryPolicy::Report,
        permissions: PermissionMode::WorkspaceWrite,
        handoff_default: None,
        channel: None,
        capabilities: Vec::new(),
        overlap: OverlapPolicy::Allow,
        notify: NotifyPolicy::Quiet,
        pre_check: None,
        post_check: None,
        secrets: Vec::new(),
        env: BTreeMap::new(),
        guardrails: Guardrails::default(),
        extra_args: Vec::new(),
    };

    let instructions = apply_template(&mut meta, template);
    AgentDef {
        meta,
        instructions: instructions.to_owned(),
        source_path,
        avatar_version: None,
        routines: Vec::new(),
    }
}

fn apply_template(meta: &mut AgentMeta, template: AgentTemplate) -> &'static str {
    match template {
        AgentTemplate::Workspace => {
            if meta.description.is_empty() {
                "Workspace dispatch agent for interactive work and routines"
                    .clone_into(&mut meta.description);
            }
            meta.delivery = DeliveryPolicy::Pr;
            meta.handoff_default = Some(HandoffMode::Send);
            meta.overlap = OverlapPolicy::Allow;
            meta.notify = NotifyPolicy::Always;
            "You are the dispatch agent for this workspace.\n\n\
             You handle interactive requests (`send`, `ask`, `design`) and share memory with all\n\
             routines running under this workspace.\n\
             - Honor the requested handoff mode (`send`, `ask`, or `design`).\n\
             - Keep durable workspace facts in `fleet memory append --agent`.\n\
             - Manage recurring routines with `fleet routine list|init|show|edit|delete` and `fleet run|pause|unpause`.\n\
             - Report clearly when finished."
        }
        AgentTemplate::Home => {
            if meta.description.is_empty() {
                "Personal catch-all workspace for notes, research, and cross-project tasks"
                    .clone_into(&mut meta.description);
            }
            meta.workspace = WorkspacePolicy::Main;
            meta.delivery = DeliveryPolicy::Main;
            meta.handoff_default = Some(HandoffMode::Send);
            meta.overlap = OverlapPolicy::Allow;
            meta.notify = NotifyPolicy::Always;
            "You are the `home` workspace agent for notes, research, and general tasks that do not\n\
             belong to a single project repository.\n\n\
             - Organize notes and research clearly inside this workspace.\n\
             - Keep durable personal context in `fleet memory append --agent`.\n\
             - Manage recurring home routines with `fleet routine ...`."
        }
        AgentTemplate::Ops => {
            if meta.description.is_empty() {
                "Fleet operations coordinator (dashboard & Telegram)"
                    .clone_into(&mut meta.description);
            }
            meta.workspace = WorkspacePolicy::Readonly;
            meta.delivery = DeliveryPolicy::Report;
            meta.overlap = OverlapPolicy::Queue;
            meta.channel = Some(ChannelBinding::TelegramDefault);
            meta.capabilities = vec![
                AgentCapability::DispatchAgents,
                AgentCapability::ManageSchedules,
                AgentCapability::WriteSharedMemory,
            ];
            "You are `ops`, the top-level coordinator for the operator's fleet.\n\n\
             Every workspace has its own logical agent (with its own routines and memory) plus an\n\
             optional catch-all `home` workspace for notes and research.\n\
             Be concise, helpful, and proactive:\n\
             - Remember durable cross-fleet preferences with `fleet memory append --long-term`.\n\
             - Dispatch work to workspace agents with `fleet send <agent> \"<message>\"`.\n\
             - Inspect or manage routines across any agent with `fleet routine ...`."
        }
    }
}

/// Validate a standard POSIX 5-field (or optional 6/7-field) cron expression.
pub fn validate_cron(expr: &str) -> Result<croner::Cron> {
    if expr.len() > MAX_CRON_EXPR_LEN {
        return Err(FleetError::InvalidInput(format!(
            "cron expression exceeds {MAX_CRON_EXPR_LEN} characters"
        )));
    }
    let parsed = croner::Cron::from_str(expr).map_err(|err| {
        FleetError::InvalidInput(format!("invalid cron expression '{expr}': {err}"))
    })?;
    let now = Utc::now().with_timezone(&chrono::Local);
    parsed.find_next_occurrence(&now, false).map_err(|err| {
        FleetError::InvalidInput(format!(
            "cron expression '{expr}' has no upcoming occurrence: {err}"
        ))
    })?;
    Ok(parsed)
}

/// Compute the next firing timestamp strictly after `after`, evaluated in the host's local timezone.
pub fn next_cron_after(expr: &str, after: DateTime<Utc>) -> Result<Option<DateTime<Utc>>> {
    let schedule = validate_cron(expr)?;
    let local_after = after.with_timezone(&chrono::Local);
    Ok(schedule
        .find_next_occurrence(&local_after, false)
        .ok()
        .map(|dt| dt.with_timezone(&Utc)))
}

/// Compute generous guardrail suggestions from observed completed sessions.
pub fn suggest_guardrails(
    agent_id: &AgentId,
    sessions: &[SessionRecord],
    base_grace_secs: u64,
) -> Result<CalibrationSuggestion> {
    let completed: Vec<&SessionRecord> = sessions
        .iter()
        .filter(|s| s.status == crate::session::SessionStatus::Completed)
        .collect();
    if completed.is_empty() {
        return Err(FleetError::InvalidInput(format!(
            "agent '{agent_id}' has no completed sessions to calibrate from"
        )));
    }

    let max_duration_secs = completed
        .iter()
        .filter_map(|s| s.duration_ms)
        .filter_map(|ms| u64::try_from(ms.max(0)).ok())
        .map(|ms| ms.div_ceil(1_000))
        .max()
        .unwrap_or(60);

    let max_turns = completed
        .iter()
        .filter_map(|s| u32::try_from(s.turns.max(0)).ok())
        .max()
        .unwrap_or(0);

    let max_cost = completed
        .iter()
        .filter_map(|s| s.cost_usd)
        .filter(|c| c.is_finite() && *c > 0.0)
        .reduce(f64::max);

    let suggested = Guardrails {
        timeout_secs: max_duration_secs.saturating_mul(3).clamp(180, 7_200),
        max_budget_usd: max_cost
            .map(|c| ((c * 2.5) * 100.0).ceil() / 100.0)
            .filter(|c| c.is_finite() && *c > 0.0),
        max_turns: (max_turns > 0).then(|| max_turns.saturating_mul(2).max(10)),
        max_consecutive_failures: DEFAULT_MAX_CONSECUTIVE_FAILURES,
        ask_park_grace_secs: base_grace_secs,
    };

    Ok(CalibrationSuggestion {
        agent_id: agent_id.clone(),
        sample_sessions: completed.len(),
        max_observed_duration_secs: max_duration_secs,
        max_observed_turns: max_turns,
        max_observed_cost_usd: max_cost,
        suggested,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn roundtrip_agent_markdown_and_enforce_canonical_path() {
        let dir = Path::new("/tmp/agents");
        let agent = build_template_agent(
            AgentId::new("gs").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            Some("~/src/app".to_owned()),
            None,
            dir,
        );
        let rendered = render_agent_markdown(&agent).unwrap();
        let reparsed = parse_agent_markdown(&rendered, &agent.source_path).unwrap();
        assert_eq!(reparsed.meta, agent.meta);
        assert_eq!(reparsed.instructions, agent.instructions);

        let flat_rejected = parse_agent_markdown(&rendered, Path::new("/tmp/agents/gs.md"));
        assert!(matches!(flat_rejected, Err(FleetError::Config(_))));
        let mismatched_dir =
            parse_agent_markdown(&rendered, Path::new("/tmp/agents/other/agent.md"));
        assert!(matches!(mismatched_dir, Err(FleetError::Config(_))));
    }

    #[test]
    fn agent_kind_separates_ops_and_workspace() {
        let ws = build_template_agent(
            AgentId::new("gs").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            Some("~/src/gs".to_owned()),
            None,
            Path::new("/tmp/agents"),
        );
        assert_eq!(ws.meta.kind(), AgentKind::Workspace);

        let home = build_template_agent(
            AgentId::new("home").unwrap(),
            AgentTemplate::Home,
            HarnessKind::Claude,
            Some("~/home-base".to_owned()),
            None,
            Path::new("/tmp/agents"),
        );
        assert_eq!(home.meta.kind(), AgentKind::Workspace);

        let ops = build_template_agent(
            AgentId::new("ops").unwrap(),
            AgentTemplate::Ops,
            HarnessKind::Claude,
            None,
            None,
            Path::new("/tmp/agents"),
        );
        assert_eq!(ops.meta.kind(), AgentKind::Ops);
    }

    #[test]
    fn workspace_mode_resolution_is_consistent() {
        assert_eq!(
            resolve_workspace_mode(
                WorkspacePolicy::Auto,
                DeliveryPolicy::Pr,
                WorktreeToolPresence::Present
            ),
            ResolvedWorkspaceMode::Lane
        );
        assert_eq!(
            resolve_workspace_mode(
                WorkspacePolicy::Auto,
                DeliveryPolicy::Pr,
                WorktreeToolPresence::Absent
            ),
            ResolvedWorkspaceMode::Readonly
        );
        assert_eq!(
            resolve_workspace_mode(
                WorkspacePolicy::Auto,
                DeliveryPolicy::Main,
                WorktreeToolPresence::Absent
            ),
            ResolvedWorkspaceMode::Main
        );
        assert_eq!(
            resolve_workspace_mode(
                WorkspacePolicy::Auto,
                DeliveryPolicy::Report,
                WorktreeToolPresence::Present
            ),
            ResolvedWorkspaceMode::Readonly
        );
    }

    #[test]
    fn parses_five_field_cron() {
        let now = Utc::now();
        let next = next_cron_after("0 3 * * *", now).unwrap();
        assert!(next.is_some_and(|t| t > now));
        assert!(validate_cron("not a cron").is_err());
    }

    #[test]
    fn posix_five_field_cron_maps_weekdays_accurately() {
        use chrono::{Datelike, Weekday};

        // Start from a known Sunday (2026-12-06 00:00:00 UTC) and inspect upcoming firings in UTC.
        let sunday = DateTime::parse_from_rfc3339("2026-12-06T00:00:00Z")
            .unwrap()
            .with_timezone(&Utc);

        let weekdays_sched = validate_cron("0 9 * * 1-5").unwrap();
        let five: Vec<Weekday> = weekdays_sched
            .iter_after(sunday)
            .take(5)
            .map(|dt| dt.weekday())
            .collect();
        assert_eq!(
            five,
            vec![
                Weekday::Mon,
                Weekday::Tue,
                Weekday::Wed,
                Weekday::Thu,
                Weekday::Fri
            ]
        );

        for sun_expr in ["0 10 * * 0", "0 10 * * 7"] {
            let sched = validate_cron(sun_expr).unwrap();
            let next_two: Vec<Weekday> = sched
                .iter_after(sunday)
                .take(2)
                .map(|dt| dt.weekday())
                .collect();
            assert_eq!(next_two, vec![Weekday::Sun, Weekday::Sun]);
        }

        let weekend = validate_cron("0 10 * * 0,6").unwrap();
        let next_two: Vec<Weekday> = weekend
            .iter_after(sunday)
            .take(2)
            .map(|dt| dt.weekday())
            .collect();
        assert_eq!(next_two, vec![Weekday::Sun, Weekday::Sat]);

        let wrap = validate_cron("0 10 * * 5-7").unwrap();
        let next_three: Vec<Weekday> = wrap
            .iter_after(sunday)
            .take(3)
            .map(|dt| dt.weekday())
            .collect();
        assert_eq!(next_three, vec![Weekday::Sun, Weekday::Fri, Weekday::Sat]);

        assert!(validate_cron("0 10 * * 8").is_err());
    }

    #[test]
    fn all_templates_parse_and_render_valid_agent_markdown() {
        for raw in ["workspace", "home", "ops"] {
            let tpl = AgentTemplate::from_str(raw).unwrap();
            let id = AgentId::new(raw).unwrap();
            let def = build_template_agent(
                id.clone(),
                tpl,
                HarnessKind::Claude,
                None,
                None,
                Path::new("/tmp/agents"),
            );
            let md = render_agent_markdown(&def).unwrap();
            let path = PathBuf::from(format!("/tmp/agents/{raw}/agent.md"));
            let parsed = parse_agent_markdown(&md, &path).unwrap();
            assert_eq!(parsed.meta.name, id);
            if tpl == AgentTemplate::Ops {
                assert!(
                    parsed
                        .meta
                        .capabilities
                        .contains(&AgentCapability::DispatchAgents)
                );
            } else {
                assert!(
                    !parsed
                        .meta
                        .capabilities
                        .contains(&AgentCapability::DispatchAgents)
                );
            }
        }
        assert!(AgentTemplate::from_str("nonexistent").is_err());
        assert!(AgentTemplate::from_str("concierge").is_err());
        for ws in ["auto", "lane", "readonly", "ro", "main", "shared"] {
            let parsed = WorkspacePolicy::from_str(ws).unwrap();
            assert_eq!(parsed.to_string(), parsed.as_str());
        }
        assert!(WorkspacePolicy::from_str("bogus").is_err());
        assert_eq!(
            HarnessKind::from_str("antigravity").unwrap(),
            HarnessKind::Agy
        );
        assert_eq!(HarnessKind::Agy.as_str(), "agy");
        assert_eq!(HarnessKind::from_str("sh").unwrap(), HarnessKind::Script);
        assert_eq!(HarnessKind::Script.as_str(), "script");
        assert_eq!(HandoffMode::from_str("q").unwrap(), HandoffMode::Ask);
        assert_eq!(HandoffMode::Ask.as_str(), "ask");
        assert_eq!(HandoffMode::from_str("plan").unwrap(), HandoffMode::Design);
        assert_eq!(DeliveryPolicy::from_str("PR").unwrap(), DeliveryPolicy::Pr);
        assert_eq!(
            ResolvedWorkspaceMode::from_str("lane").unwrap(),
            ResolvedWorkspaceMode::Lane
        );
    }

    #[test]
    fn validate_meta_env_and_yaml_alias_guards() {
        let mut meta = build_template_agent(
            AgentId::new("guard-test").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            None,
            None,
            Path::new("/tmp/agents"),
        )
        .meta;
        meta.validate().unwrap();

        meta.guardrails.max_budget_usd = Some(0.0);
        assert!(meta.validate().is_err());
        meta.guardrails.max_budget_usd = Some(f64::NAN);
        assert!(meta.validate().is_err());
        meta.guardrails.max_budget_usd = Some(5.0);

        meta.guardrails.timeout_secs = 0;
        assert!(meta.validate().is_err());
        meta.guardrails.timeout_secs = 60;

        meta.guardrails.ask_park_grace_secs = MAX_ASK_PARK_GRACE_SECS + 1;
        assert!(meta.validate().is_err());
        meta.guardrails.ask_park_grace_secs = 30;

        meta.model = Some("-flag".to_owned());
        assert!(meta.validate().is_err());
        meta.model = Some("claude sonnet".to_owned());
        assert!(meta.validate().is_err());
        meta.model = Some("claude-sonnet".to_owned());

        meta.repo = Some("/tmp/bad\nrepo".to_owned());
        assert!(meta.validate().is_err());
        meta.repo = Some("/tmp/ok-repo".to_owned());

        meta.env.insert("GOOD_KEY".to_owned(), "ok".to_owned());
        meta.validate().unwrap();

        assert!(validate_env_entry("", "v").is_err());
        assert!(validate_env_entry("1BAD", "v").is_err());
        assert!(validate_env_entry("LD_PRELOAD", "/tmp/evil.so").is_err());
        assert!(validate_env_entry("OK_KEY", "bad\0val").is_err());

        let path = Path::new("/tmp/agent.md");
        let safe_yaml = "# comment with &anchor\n\
            description: \"quoted \\\"&not_anchor\\\" and *not_alias\"\n\
            note: 'single &quoted *text'\n\
            plain: a & b # trailing &comment\n";
        reject_yaml_aliases(safe_yaml, path).unwrap();
        assert!(reject_yaml_aliases("a: &bomb [1, 2]\n", path).is_err());
        assert!(reject_yaml_aliases("b: *bomb\n", path).is_err());
    }
}
