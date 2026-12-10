use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::agent::HarnessKind;
use crate::error::{FleetError, Result};

/// Resolved filesystem paths and addresses for a fleet instance.
/// Honors environment overrides so fleet runs cleanly inside isolated worktree lanes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FleetPaths {
    pub home: PathBuf,
    pub config_file: PathBuf,
    pub secrets_file: PathBuf,
    pub agents_dir: PathBuf,
    pub memory_dir: PathBuf,
    pub db_path: PathBuf,
    pub runs_dir: PathBuf,
    pub admin_socket: PathBuf,
    pub agent_socket: PathBuf,
    pub web_token_path: PathBuf,
    pub web_port: u16,
    pub web_port_from_env: bool,
    pub agents_dir_from_env: bool,
}

impl FleetPaths {
    /// Resolve paths from environment variables with local defaults (`~/.local/share/fleet`).
    pub fn resolve() -> Result<Self> {
        Self::resolve_from_lookup(|k| std::env::var(k).ok())
    }

    /// Pure env-lookup resolution (used by `resolve` and deterministic tests).
    pub fn resolve_from_lookup(get: impl Fn(&str) -> Option<String>) -> Result<Self> {
        let non_empty = |k: &str| {
            get(k).and_then(|v| {
                let t = v.trim();
                (!t.is_empty()).then(|| t.to_owned())
            })
        };
        let home = match non_empty("FLEET_HOME") {
            Some(raw) => expand_tilde(&raw)?,
            None => default_fleet_home()?,
        };
        let (agents_dir, agents_dir_from_env) = resolve_agents_dir(&non_empty, &home)?;
        let admin_socket = resolve_admin_socket(&non_empty, &home)?;
        let agent_socket = resolve_agent_socket(&non_empty, &home, &admin_socket)?;
        let (web_port, web_port_from_env) = resolve_web_port(&non_empty)?;

        Ok(Self {
            config_file: home.join("config.toml"),
            secrets_file: home.join("secrets.toml"),
            memory_dir: home.join("memory"),
            db_path: home.join("fleet.db"),
            runs_dir: home.join("runs"),
            web_token_path: home.join("web.token"),
            home,
            agents_dir,
            admin_socket,
            agent_socket,
            web_port,
            web_port_from_env,
            agents_dir_from_env,
        })
    }

    /// Construct isolated paths rooted under `root` (for tests and ephemeral instances).
    #[must_use]
    pub fn from_root(root: PathBuf, web_port: u16) -> Self {
        Self {
            config_file: root.join("config.toml"),
            secrets_file: root.join("secrets.toml"),
            agents_dir: root.join("agents"),
            memory_dir: root.join("memory"),
            db_path: root.join("fleet.db"),
            runs_dir: root.join("runs"),
            admin_socket: root.join("admin.sock"),
            agent_socket: root.join("agent.sock"),
            web_token_path: root.join("web.token"),
            home: root,
            web_port,
            web_port_from_env: true,
            agents_dir_from_env: true,
        }
    }

    /// Apply config overrides only when the corresponding env var was not explicitly set.
    pub fn with_config(mut self, cfg: &FleetConfig) -> Result<Self> {
        if !self.agents_dir_from_env
            && let Some(custom) = &cfg.agents_dir
        {
            self.agents_dir = expand_tilde(custom)?;
        }
        if !self.web_port_from_env
            && let Some(port) = cfg.web_port
        {
            self.web_port = port;
        }
        Ok(self)
    }

    /// Authoritative effective port (env always wins over config.toml).
    #[must_use]
    pub const fn effective_port(&self, cfg: &FleetConfig) -> u16 {
        if self.web_port_from_env {
            self.web_port
        } else if let Some(port) = cfg.web_port {
            port
        } else {
            self.web_port
        }
    }

    pub fn ensure_dirs(&self) -> Result<()> {
        for dir in [
            &self.home,
            &self.agents_dir,
            &self.runs_dir,
            &self.memory_dir,
        ] {
            create_owner_dir(dir)?;
        }
        let agent_mem = self.memory_dir.join("agents");
        create_owner_dir(&agent_mem)?;
        for sock in [&self.admin_socket, &self.agent_socket] {
            if let Some(parent) = sock.parent() {
                create_owner_dir(parent)?;
            }
        }
        Ok(())
    }
}

fn create_owner_dir(dir: &Path) -> Result<()> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        std::fs::DirBuilder::new()
            .recursive(true)
            .mode(0o700)
            .create(dir)
            .map_err(|e| FleetError::io(format!("creating {}", dir.display()), e))?;
    }
    #[cfg(not(unix))]
    {
        std::fs::create_dir_all(dir)
            .map_err(|e| FleetError::io(format!("creating {}", dir.display()), e))?;
    }
    Ok(())
}

/// Top-level daemon configuration stored in `$FLEET_HOME/config.toml`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct FleetConfig {
    /// Optional override for the agents directory (e.g. a git-tracked repo path).
    #[serde(default)]
    pub agents_dir: Option<String>,
    /// Bind address for the dashboard HTTP server.
    #[serde(default = "default_bind_host")]
    pub bind_host: String,
    /// Explicit opt-in required before binding the plaintext HTTP dashboard to a non-loopback address.
    #[serde(default)]
    pub allow_insecure_remote_bind: bool,
    /// Optional override for dashboard port (env `FLEET_PORT` takes precedence).
    #[serde(default)]
    pub web_port: Option<u16>,
    /// Default harness when creating new agents.
    #[serde(default)]
    pub default_harness: HarnessKind,
    /// Explicit PATH captured during `fleet install` so `launchd` finds harnesses and tools.
    #[serde(default)]
    pub daemon_path: Option<String>,
    /// Seconds to wait synchronously in `fleet ask` before parking the session.
    #[serde(default = "default_ask_wait_secs")]
    pub ask_inline_wait_secs: u64,
    /// Idle minutes after which a conversational agent opens a fresh session with a briefing.
    #[serde(default = "default_conversation_idle_mins")]
    pub conversation_idle_minutes: u64,
    /// Enable macOS Notification Center alerts in addition to Dashboard/Telegram.
    #[serde(default)]
    pub macos_notifications: bool,
    /// Telegram bot configuration.
    #[serde(default)]
    pub telegram: TelegramConfig,
    /// Deterministic `ops` check-in watchdog configuration.
    #[serde(default)]
    pub watchdog: WatchdogConfig,
}

fn default_bind_host() -> String {
    "127.0.0.1".to_owned()
}

const fn default_ask_wait_secs() -> u64 {
    45
}

const fn default_conversation_idle_mins() -> u64 {
    720
}

impl Default for FleetConfig {
    fn default() -> Self {
        Self {
            agents_dir: None,
            bind_host: default_bind_host(),
            allow_insecure_remote_bind: false,
            web_port: None,
            default_harness: HarnessKind::Claude,
            daemon_path: None,
            ask_inline_wait_secs: default_ask_wait_secs(),
            conversation_idle_minutes: default_conversation_idle_mins(),
            macos_notifications: false,
            telegram: TelegramConfig::default(),
            watchdog: WatchdogConfig::default(),
        }
    }
}

impl FleetConfig {
    /// Validate `bind_host` and ensure non-loopback binds require `allow_insecure_remote_bind`.
    pub fn validate_bind_host(&self) -> Result<()> {
        let host = self.bind_host.trim();
        if host.is_empty() || host.chars().any(|c| c.is_control() || c.is_whitespace()) {
            return Err(FleetError::Config("bind_host cannot be empty".to_owned()));
        }
        if is_loopback_host(host) {
            return Ok(());
        }
        if host.parse::<std::net::IpAddr>().is_err() {
            return Err(FleetError::Config(format!(
                "bind_host '{host}' must be 'localhost' or a valid IP address"
            )));
        }
        if !self.allow_insecure_remote_bind {
            return Err(FleetError::Config(format!(
                "refusing to bind plaintext HTTP dashboard to non-loopback address '{host}' \
                 without allow_insecure_remote_bind = true in config.toml"
            )));
        }
        Ok(())
    }
}

/// Returns true if `host` refers strictly to a local loopback address (`127.0.0.1`, `::1`, `localhost`).
#[must_use]
pub fn is_loopback_host(host: &str) -> bool {
    let trimmed = host.trim().trim_start_matches('[').trim_end_matches(']');
    if trimmed.eq_ignore_ascii_case("localhost") {
        return true;
    }
    trimmed
        .parse::<std::net::IpAddr>()
        .is_ok_and(|ip| ip.is_loopback())
}

/// Format `host` safely for HTTP URL authority (bracketing raw IPv6 literals).
#[must_use]
pub fn format_url_host(host: &str) -> String {
    let trimmed = host.trim();
    if trimmed.contains(':') && !trimmed.starts_with('[') {
        format!("[{trimmed}]")
    } else {
        trimmed.to_owned()
    }
}

/// Telegram bot configuration (strict user-ID allowlist).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct TelegramConfig {
    #[serde(default)]
    pub enabled: bool,
    /// Strict numeric Telegram user ID allowlist (messages from any other user/chat are dropped).
    #[serde(default)]
    pub allowed_user_id: Option<i64>,
    /// Optional secret name in `secrets.toml` holding the numeric user ID.
    #[serde(default)]
    pub user_id_secret: Option<String>,
    /// Secret name in `secrets.toml` holding the Bot API token.
    #[serde(default = "default_telegram_token_secret")]
    pub token_secret: String,
    /// Optional custom Bot API base URL (for local tests).
    #[serde(default)]
    pub api_base_url: Option<String>,
}

fn default_telegram_token_secret() -> String {
    "TELEGRAM_BOT_TOKEN".to_owned()
}

impl Default for TelegramConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            allowed_user_id: None,
            user_id_secret: None,
            token_secret: default_telegram_token_secret(),
            api_base_url: None,
        }
    }
}

/// Deterministic exponential-backoff watchdog for the `ops` agent's check-in schedule.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WatchdogConfig {
    #[serde(default = "default_true")]
    pub enabled: bool,
    /// Maximum silence (seconds) before `ops` is considered overdue for a check-in.
    #[serde(default = "default_watchdog_max_silence_secs")]
    pub max_silence_secs: u64,
    /// Initial backoff delay (seconds) between repeated watchdog alerts.
    #[serde(default = "default_watchdog_base_backoff_secs")]
    pub base_backoff_secs: u64,
    /// Maximum backoff delay (seconds) between repeated watchdog alerts.
    #[serde(default = "default_watchdog_max_backoff_secs")]
    pub max_backoff_secs: u64,
}

const fn default_true() -> bool {
    true
}

const fn default_watchdog_max_silence_secs() -> u64 {
    crate::health::DEFAULT_WATCHDOG_MAX_SILENCE_SECS
}

const fn default_watchdog_base_backoff_secs() -> u64 {
    crate::health::DEFAULT_WATCHDOG_BASE_BACKOFF_SECS
}

const fn default_watchdog_max_backoff_secs() -> u64 {
    crate::health::DEFAULT_WATCHDOG_MAX_BACKOFF_SECS
}

impl Default for WatchdogConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            max_silence_secs: default_watchdog_max_silence_secs(),
            base_backoff_secs: default_watchdog_base_backoff_secs(),
            max_backoff_secs: default_watchdog_max_backoff_secs(),
        }
    }
}

/// Expand leading `~` or `~/` to the user's home directory.
pub fn expand_tilde(input: &str) -> Result<PathBuf> {
    if input.contains('\0') {
        return Err(FleetError::Config(
            "path cannot contain NUL bytes".to_owned(),
        ));
    }
    if input == "~" {
        return dirs::home_dir()
            .ok_or_else(|| FleetError::Config("could not resolve home directory".to_owned()));
    }
    if let Some(rest) = input.strip_prefix("~/") {
        let home = dirs::home_dir()
            .ok_or_else(|| FleetError::Config("could not resolve home directory".to_owned()))?;
        return Ok(home.join(rest));
    }
    Ok(PathBuf::from(input))
}

/// Check whether `path` has a `bin/worktree` script.
#[must_use]
pub fn has_worktree_script(repo: &Path) -> bool {
    repo.join("bin/worktree").is_file()
}

fn default_fleet_home() -> Result<PathBuf> {
    dirs::home_dir()
        .map(|h| h.join(".local/share/fleet"))
        .ok_or_else(|| FleetError::Config("could not determine user home directory".to_owned()))
}

fn resolve_agents_dir(
    get: &impl Fn(&str) -> Option<String>,
    home: &Path,
) -> Result<(PathBuf, bool)> {
    match get("FLEET_AGENTS_DIR") {
        Some(raw) => Ok((expand_tilde(&raw)?, true)),
        None => Ok((home.join("agents"), false)),
    }
}

fn resolve_admin_socket(get: &impl Fn(&str) -> Option<String>, home: &Path) -> Result<PathBuf> {
    match get("FLEET_ADMIN_SOCKET") {
        Some(raw) => expand_tilde(&raw),
        None => Ok(home.join("admin.sock")),
    }
}

fn resolve_agent_socket(
    get: &impl Fn(&str) -> Option<String>,
    home: &Path,
    admin_socket: &Path,
) -> Result<PathBuf> {
    match get("FLEET_AGENT_SOCKET") {
        Some(raw) => expand_tilde(&raw),
        None => Ok(admin_socket
            .parent()
            .map_or_else(|| home.join("agent.sock"), |p| p.join("agent.sock"))),
    }
}

fn resolve_web_port(get: &impl Fn(&str) -> Option<String>) -> Result<(u16, bool)> {
    match get("FLEET_PORT") {
        Some(raw) => {
            let port = raw
                .parse::<u16>()
                .map_err(|err| FleetError::Config(format!("invalid FLEET_PORT '{raw}': {err}")))?;
            Ok((port, true))
        }
        None => Ok((7420, false)),
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use super::*;

    #[test]
    fn env_overrides_win_over_config_file() {
        let env: HashMap<&str, &str> = [
            ("FLEET_HOME", "/tmp/fleet-test"),
            ("FLEET_PORT", "8123"),
            ("FLEET_AGENTS_DIR", "/tmp/custom-agents"),
        ]
        .into_iter()
        .collect();
        let paths = FleetPaths::resolve_from_lookup(|k| env.get(k).map(|v| (*v).to_owned()))
            .unwrap()
            .with_config(&FleetConfig {
                agents_dir: Some("/tmp/ignored".to_owned()),
                web_port: Some(9999),
                ..FleetConfig::default()
            })
            .unwrap();
        assert_eq!(paths.web_port, 8123);
        assert_eq!(paths.agents_dir, PathBuf::from("/tmp/custom-agents"));
        assert_eq!(
            paths.admin_socket,
            PathBuf::from("/tmp/fleet-test/admin.sock")
        );
        assert_eq!(
            paths.agent_socket,
            PathBuf::from("/tmp/fleet-test/agent.sock")
        );

        let fallback = FleetPaths::resolve_from_lookup(|k| {
            (k == "FLEET_HOME").then(|| "/tmp/fleet-default".to_owned())
        })
        .unwrap()
        .with_config(&FleetConfig {
            agents_dir: Some("/tmp/cfg-agents".to_owned()),
            web_port: Some(7500),
            ..FleetConfig::default()
        })
        .unwrap();
        assert_eq!(fallback.web_port, 7500);
        assert_eq!(fallback.agents_dir, PathBuf::from("/tmp/cfg-agents"));
    }
}
