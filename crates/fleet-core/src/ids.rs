use std::fmt;
use std::path::{Component, Path};
use std::str::FromStr;

use serde::{Deserialize, Deserializer, Serialize};
use uuid::Uuid;

use crate::error::{FleetError, Result};

const MAX_SLUG_LEN: usize = 64;
const MAX_MEMORY_PATH_LEN: usize = 256;
const MAX_MEMORY_PATH_DEPTH: usize = 8;
const MAX_SECRET_KEY_LEN: usize = 128;
const MAX_NATIVE_SESSION_ID_LEN: usize = 128;
const MAX_ARTIFACT_LOCATION_LEN: usize = 2_048;

/// Validate a canonical lowercase fleet slug (`[a-z0-9][a-z0-9_-]{0,63}`).
/// Lowercase-only prevents case-insensitive filesystem collisions on macOS APFS.
pub fn validate_slug(raw: &str, label: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(FleetError::InvalidInput(format!("{label} cannot be empty")));
    }
    if trimmed.len() > MAX_SLUG_LEN {
        return Err(FleetError::InvalidInput(format!(
            "{label} '{trimmed}' exceeds {MAX_SLUG_LEN} characters"
        )));
    }
    let mut chars = trimmed.chars();
    if let Some(first) = chars.next()
        && !(first.is_ascii_lowercase() || first.is_ascii_digit())
    {
        return Err(FleetError::InvalidInput(format!(
            "{label} '{trimmed}' must start with a lowercase ASCII letter or digit"
        )));
    }
    if !trimmed
        .chars()
        .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-' || c == '_')
    {
        return Err(FleetError::InvalidInput(format!(
            "{label} '{trimmed}' may only contain lowercase ASCII letters, digits, '-' and '_'"
        )));
    }
    Ok(trimmed.to_owned())
}

/// Returns true if an environment variable name is security-sensitive and must never
/// be injected by untrusted `worktree.env`, agent definitions, or secrets.
#[must_use]
pub fn is_dangerous_env_key(key: &str) -> bool {
    let upper = key.to_ascii_uppercase();
    if matches!(
        upper.as_str(),
        "PATH"
            | "HOME"
            | "USER"
            | "LOGNAME"
            | "SHELL"
            | "IFS"
            | "ENV"
            | "BASH_ENV"
            | "ZDOTDIR"
            | "CDPATH"
            | "SHELLOPTS"
            | "BASHOPTS"
            | "PS4"
            | "NODE_OPTIONS"
            | "NODE_PATH"
            | "PYTHONSTARTUP"
            | "PYTHONPATH"
            | "PYTHONHOME"
            | "RUBYOPT"
            | "RUBYLIB"
            | "PERL5OPT"
            | "PERL5LIB"
            | "PERLLIB"
            | "RUSTC_WRAPPER"
            | "RUSTC_WORKSPACE_WRAPPER"
            | "RUSTFLAGS"
            | "HTTP_PROXY"
            | "HTTPS_PROXY"
            | "ALL_PROXY"
            | "NO_PROXY"
            | "ANTHROPIC_BASE_URL"
            | "OPENAI_BASE_URL"
            | "CLAUDE_CONFIG_DIR"
            | "CODEX_HOME"
    ) {
        return true;
    }
    upper.starts_with("FLEET_")
        || upper.starts_with("DYLD_")
        || upper.starts_with("LD_")
        || upper.starts_with("GIT_")
        || upper.starts_with("SSH_")
        || upper.starts_with("XDG_")
        || upper.starts_with("CARGO_")
        || upper.starts_with("WORKTREE_")
        || upper.ends_with("_BASE_URL")
}

/// Validate a harness-emitted native session/thread/conversation ID before persisting
/// or passing it to CLI resume/attach commands (prevents flag injection).
pub fn validate_native_session_id(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > MAX_NATIVE_SESSION_ID_LEN {
        return Err(FleetError::InvalidInput(
            "invalid native session id length".to_owned(),
        ));
    }
    let mut chars = trimmed.chars();
    let Some(first) = chars.next() else {
        return Err(FleetError::InvalidInput(
            "native session id cannot be empty".to_owned(),
        ));
    };
    if !first.is_ascii_alphanumeric() {
        return Err(FleetError::InvalidInput(format!(
            "native session id '{trimmed}' must start with an ASCII letter or digit"
        )));
    }
    if !trimmed
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.' | ':'))
    {
        return Err(FleetError::InvalidInput(format!(
            "native session id '{trimmed}' contains disallowed characters"
        )));
    }
    Ok(trimmed.to_owned())
}

/// Validate an artifact location (URL or relative/filesystem path) against script-injection schemes.
pub fn validate_artifact_location(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > MAX_ARTIFACT_LOCATION_LEN {
        return Err(FleetError::InvalidInput(
            "artifact location must be non-empty and at most 2048 characters".to_owned(),
        ));
    }
    if trimmed.chars().any(char::is_control) {
        return Err(FleetError::InvalidInput(
            "artifact location cannot contain control characters".to_owned(),
        ));
    }
    let lower = trimmed.to_ascii_lowercase();
    if lower.starts_with("javascript:")
        || lower.starts_with("data:")
        || lower.starts_with("vbscript:")
        || lower.starts_with("file:")
    {
        return Err(FleetError::InvalidInput(
            "disallowed URI scheme in artifact location".to_owned(),
        ));
    }
    // Reject any other URI scheme except http:// and https:// (allow plain paths without ':').
    if let Some((scheme, _)) = trimmed.split_once(':')
        && !scheme.contains('/')
        && !scheme.eq_ignore_ascii_case("http")
        && !scheme.eq_ignore_ascii_case("https")
    {
        return Err(FleetError::InvalidInput(format!(
            "disallowed URI scheme '{scheme}' in artifact location"
        )));
    }
    Ok(trimmed.to_owned())
}

/// Validated agent identifier (matches `agents/<id>/agent.md` or legacy `agents/<id>.md`).
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
#[serde(transparent)]
pub struct AgentId(String);

impl AgentId {
    pub fn new(raw: impl AsRef<str>) -> Result<Self> {
        Ok(Self(validate_slug(raw.as_ref(), "agent name")?))
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl AsRef<str> for AgentId {
    fn as_ref(&self) -> &str {
        self.as_str()
    }
}

impl fmt::Display for AgentId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl FromStr for AgentId {
    type Err = FleetError;

    fn from_str(s: &str) -> Result<Self> {
        Self::new(s)
    }
}

impl<'de> Deserialize<'de> for AgentId {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Self::new(s).map_err(serde::de::Error::custom)
    }
}

/// Validated routine identifier owned by an agent (`agents/<agent>/routines/<routine>.md`).
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
#[serde(transparent)]
pub struct RoutineId(String);

impl RoutineId {
    pub fn new(raw: impl AsRef<str>) -> Result<Self> {
        Ok(Self(validate_slug(raw.as_ref(), "routine name")?))
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl AsRef<str> for RoutineId {
    fn as_ref(&self) -> &str {
        self.as_str()
    }
}

impl fmt::Display for RoutineId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl FromStr for RoutineId {
    type Err = FleetError;

    fn from_str(s: &str) -> Result<Self> {
        Self::new(s)
    }
}

impl<'de> Deserialize<'de> for RoutineId {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Self::new(s).map_err(serde::de::Error::custom)
    }
}

/// Parse a target string of the form `<agent>` or `<agent>:<routine>`.
pub fn parse_agent_or_routine_target(raw: &str) -> Result<(AgentId, Option<RoutineId>)> {
    let trimmed = raw.trim();
    if let Some((agent_raw, routine_raw)) = trimmed.split_once(':') {
        Ok((AgentId::new(agent_raw)?, Some(RoutineId::new(routine_raw)?)))
    } else {
        Ok((AgentId::new(trimmed)?, None))
    }
}

macro_rules! opaque_id {
    ($name:ident, $label:expr) => {
        #[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
        #[serde(transparent)]
        pub struct $name(String);

        impl $name {
            #[must_use]
            pub fn generate() -> Self {
                Self(Uuid::new_v4().to_string())
            }

            pub fn parse(raw: impl AsRef<str>) -> Result<Self> {
                let s = raw.as_ref().trim();
                if s.is_empty()
                    || s.len() > 128
                    || !s
                        .chars()
                        .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
                {
                    return Err(FleetError::InvalidInput(format!("invalid {}", $label)));
                }
                Ok(Self(s.to_owned()))
            }

            #[must_use]
            pub fn as_str(&self) -> &str {
                &self.0
            }

            /// UTF-8 safe 8-char display prefix.
            #[must_use]
            pub fn short(&self) -> String {
                self.0.chars().take(8).collect()
            }
        }

        impl AsRef<str> for $name {
            fn as_ref(&self) -> &str {
                self.as_str()
            }
        }

        impl fmt::Display for $name {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str(&self.0)
            }
        }

        impl FromStr for $name {
            type Err = FleetError;

            fn from_str(s: &str) -> Result<Self> {
                Self::parse(s)
            }
        }

        impl<'de> Deserialize<'de> for $name {
            fn deserialize<D: Deserializer<'de>>(
                deserializer: D,
            ) -> std::result::Result<Self, D::Error> {
                let s = String::deserialize(deserializer)?;
                Self::parse(s).map_err(serde::de::Error::custom)
            }
        }
    };
}

opaque_id!(SessionId, "session id");
opaque_id!(QuestionId, "question id");
opaque_id!(NotificationId, "notification id");
opaque_id!(OneShotId, "one-shot id");

/// Validated relative Markdown path under `$FLEET_HOME/memory/`.
/// Prevents directory traversal, absolute paths, and non-Markdown writes.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
#[serde(transparent)]
pub struct RelMemoryPath(String);

impl RelMemoryPath {
    pub fn parse(raw: impl AsRef<str>) -> Result<Self> {
        let trimmed = raw.as_ref().trim().trim_start_matches("./");
        if trimmed.is_empty()
            || trimmed.len() > MAX_MEMORY_PATH_LEN
            || trimmed.contains('\0')
            || trimmed.contains('\\')
            || trimmed.contains('`')
            || trimmed.chars().any(char::is_control)
        {
            return Err(FleetError::InvalidInput("invalid memory path".to_owned()));
        }
        let path = Path::new(trimmed);
        let mut parts = Vec::new();
        for comp in path.components() {
            match comp {
                Component::Normal(os) => {
                    let seg = os.to_str().ok_or_else(|| {
                        FleetError::InvalidInput("memory path must be valid UTF-8".to_owned())
                    })?;
                    if seg.is_empty() || seg.starts_with('.') {
                        return Err(FleetError::InvalidInput(format!(
                            "invalid memory path segment '{seg}'"
                        )));
                    }
                    parts.push(seg);
                }
                Component::CurDir => {}
                Component::ParentDir | Component::RootDir | Component::Prefix(_) => {
                    return Err(FleetError::InvalidInput(format!(
                        "memory path '{trimmed}' escapes memory root"
                    )));
                }
            }
        }
        if parts.is_empty() || parts.len() > MAX_MEMORY_PATH_DEPTH {
            return Err(FleetError::InvalidInput(
                "memory path is empty or too deeply nested".to_owned(),
            ));
        }
        let joined = parts.join("/");
        if std::path::Path::new(&joined)
            .extension()
            .and_then(std::ffi::OsStr::to_str)
            != Some("md")
        {
            return Err(FleetError::InvalidInput(format!(
                "memory path '{joined}' must end with '.md'"
            )));
        }
        Ok(Self(joined))
    }

    #[must_use]
    pub fn for_agent(agent: &AgentId) -> Self {
        Self(format!("agents/{}.md", agent.as_str()))
    }

    #[must_use]
    pub fn long_term() -> Self {
        Self("MEMORY.md".to_owned())
    }

    pub fn daily(date_ymd: &str) -> Result<Self> {
        if date_ymd.len() != 10 || chrono::NaiveDate::parse_from_str(date_ymd, "%Y-%m-%d").is_err()
        {
            return Err(FleetError::InvalidInput(format!(
                "invalid daily memory date '{date_ymd}' (expected valid YYYY-MM-DD)"
            )));
        }
        Ok(Self(format!("{date_ymd}.md")))
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }

    /// Derive a display scope (`long_term`, `daily`, `agent:<id>`, or `custom`).
    #[must_use]
    pub fn scope(&self) -> String {
        if self.0 == "MEMORY.md" {
            return "long_term".to_owned();
        }
        if let Some(rest) = self.0.strip_prefix("agents/")
            && !rest.contains('/')
            && let Some(stem) = rest.strip_suffix(".md")
        {
            return format!("agent:{stem}");
        }
        if !self.0.contains('/')
            && let Some(stem) = self.0.strip_suffix(".md")
            && stem.len() == 10
            && chrono::NaiveDate::parse_from_str(stem, "%Y-%m-%d").is_ok()
        {
            return "daily".to_owned();
        }
        "custom".to_owned()
    }
}

impl AsRef<str> for RelMemoryPath {
    fn as_ref(&self) -> &str {
        self.as_str()
    }
}

impl fmt::Display for RelMemoryPath {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl FromStr for RelMemoryPath {
    type Err = FleetError;

    fn from_str(s: &str) -> Result<Self> {
        Self::parse(s)
    }
}

impl<'de> Deserialize<'de> for RelMemoryPath {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Self::parse(s).map_err(serde::de::Error::custom)
    }
}

/// Validated environment variable name for secrets (`[A-Za-z_][A-Za-z0-9_]*`).
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize)]
#[serde(transparent)]
pub struct SecretKey(String);

impl SecretKey {
    pub fn parse(raw: impl AsRef<str>) -> Result<Self> {
        let s = raw.as_ref().trim();
        let mut chars = s.chars();
        let Some(first) = chars.next() else {
            return Err(FleetError::InvalidInput(
                "secret key cannot be empty".to_owned(),
            ));
        };
        if s.len() > MAX_SECRET_KEY_LEN
            || !(first.is_ascii_alphabetic() || first == '_')
            || !chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
        {
            return Err(FleetError::InvalidInput(format!(
                "invalid secret key '{s}'"
            )));
        }
        if is_dangerous_env_key(s) {
            return Err(FleetError::InvalidInput(format!(
                "secret key '{s}' is reserved and cannot be used"
            )));
        }
        Ok(Self(s.to_owned()))
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl fmt::Display for SecretKey {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl FromStr for SecretKey {
    type Err = FleetError;

    fn from_str(s: &str) -> Result<Self> {
        Self::parse(s)
    }
}

impl<'de> Deserialize<'de> for SecretKey {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Self::parse(s).map_err(serde::de::Error::custom)
    }
}

/// Single-pass UTF-8-safe character truncation appending `…` when clipped.
#[must_use]
pub fn clip_chars(s: &str, max_chars: usize) -> String {
    let mut iter = s.chars();
    let mut out = String::new();
    for _ in 0..max_chars {
        match iter.next() {
            Some(ch) => out.push(ch),
            None => return out,
        }
    }
    if iter.next().is_some() {
        out.push('…');
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn agent_id_rejects_colons_and_traversal() {
        assert!(AgentId::new("perf-check_1").is_ok());
        assert!(AgentId::new("handoff:fleet:send").is_err());
        assert!(AgentId::new("../etc").is_err());
        assert!(AgentId::new("").is_err());
        assert!(AgentId::new("-leading-dash").is_err());
        assert!(AgentId::new("a".repeat(65)).is_err());
    }

    #[test]
    fn rel_memory_path_blocks_escapes_and_derives_scope() {
        assert!(RelMemoryPath::parse("../secrets.toml").is_err());
        assert!(RelMemoryPath::parse("/etc/passwd.md").is_err());
        assert!(RelMemoryPath::parse("notes.txt").is_err());
        assert!(RelMemoryPath::parse(".hidden.md").is_err());

        let lt = RelMemoryPath::long_term();
        assert_eq!(lt.scope(), "long_term");

        let daily = RelMemoryPath::daily("2026-12-08").unwrap();
        assert_eq!(daily.scope(), "daily");
        assert_eq!(
            RelMemoryPath::parse("a/bc-de-fg.md").unwrap().scope(),
            "custom"
        );
        assert_eq!(
            RelMemoryPath::parse("9999-99-99.md").unwrap().scope(),
            "custom"
        );

        let agent = RelMemoryPath::for_agent(&AgentId::new("perf").unwrap());
        assert_eq!(agent.as_str(), "agents/perf.md");
        assert_eq!(agent.scope(), "agent:perf");
    }

    #[test]
    fn routine_id_and_target_parsing() {
        assert!(RoutineId::new("perf-monitor").is_ok());
        assert!(RoutineId::new("issue_triage_1").is_ok());
        assert!(RoutineId::new("").is_err());
        assert!(RoutineId::new("bad:name").is_err());
        assert!(RoutineId::new("../escape").is_err());

        let (agent, routine) = parse_agent_or_routine_target("gs").unwrap();
        assert_eq!(agent.as_str(), "gs");
        assert!(routine.is_none());

        let (agent, routine) = parse_agent_or_routine_target("gs:perf-monitor").unwrap();
        assert_eq!(agent.as_str(), "gs");
        assert_eq!(routine.unwrap().as_str(), "perf-monitor");

        assert!(parse_agent_or_routine_target("gs:").is_err());
        assert!(parse_agent_or_routine_target(":perf").is_err());
        assert!(parse_agent_or_routine_target("gs:a:b").is_err());
    }

    #[test]
    fn clip_chars_is_utf8_safe() {
        assert_eq!(clip_chars("héllo 🌍 world", 7), "héllo 🌍…");
        assert_eq!(clip_chars("short", 10), "short");
    }
}
