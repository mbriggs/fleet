use std::collections::BTreeMap;
use std::fs;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};

use crate::domain::HarnessKind;

/// Resolved filesystem paths and network addresses for a fleet instance.
/// Every path honors environment overrides so `fleet` works inside worktree lanes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FleetPaths {
    pub home: PathBuf,
    pub config_file: PathBuf,
    pub secrets_file: PathBuf,
    pub workspaces_file: PathBuf,
    pub memory_dir: PathBuf,
    pub jobs_dir: PathBuf,
    pub db_path: PathBuf,
    pub runs_dir: PathBuf,
    pub socket_path: PathBuf,
    pub web_port: u16,
}

impl FleetPaths {
    /// Resolve paths from environment variables with sensible local defaults (`~/.local/share/fleet`).
    pub fn resolve() -> Result<Self> {
        let home = if let Ok(raw) = std::env::var("FLEET_HOME") {
            expand_tilde(&raw)?
        } else {
            let base = dirs::home_dir()
                .context("could not determine user home directory")?
                .join(".local/share");
            base.join("fleet")
        };

        let jobs_dir = if let Ok(raw) = std::env::var("FLEET_JOBS_DIR") {
            expand_tilde(&raw)?
        } else {
            home.join("jobs")
        };

        let socket_path = if let Ok(raw) = std::env::var("FLEET_SOCKET") {
            expand_tilde(&raw)?
        } else {
            home.join("fleet.sock")
        };

        let web_port = if let Ok(raw) = std::env::var("FLEET_PORT") {
            raw.parse::<u16>()
                .with_context(|| format!("invalid FLEET_PORT '{raw}'"))?
        } else {
            7420
        };

        Ok(Self::from_parts(home, jobs_dir, socket_path, web_port))
    }

    #[must_use]
    pub fn from_root(root: PathBuf, web_port: u16) -> Self {
        let jobs_dir = root.join("jobs");
        let socket_path = root.join("fleet.sock");
        Self::from_parts(root, jobs_dir, socket_path, web_port)
    }

    #[must_use]
    pub fn from_parts(
        home: PathBuf,
        jobs_dir: PathBuf,
        socket_path: PathBuf,
        web_port: u16,
    ) -> Self {
        let config_file = home.join("config.toml");
        let secrets_file = home.join("secrets.toml");
        let workspaces_file = home.join("workspaces.toml");
        let memory_dir = home.join("memory");
        let db_path = home.join("fleet.db");
        let runs_dir = home.join("runs");
        Self {
            home,
            config_file,
            secrets_file,
            workspaces_file,
            memory_dir,
            jobs_dir,
            db_path,
            runs_dir,
            socket_path,
            web_port,
        }
    }

    pub fn ensure_dirs(&self) -> Result<()> {
        fs::create_dir_all(&self.home)
            .with_context(|| format!("creating {}", self.home.display()))?;
        fs::create_dir_all(&self.jobs_dir)
            .with_context(|| format!("creating {}", self.jobs_dir.display()))?;
        fs::create_dir_all(&self.runs_dir)
            .with_context(|| format!("creating {}", self.runs_dir.display()))?;
        fs::create_dir_all(self.memory_dir.join("workspaces"))
            .with_context(|| format!("creating {}", self.memory_dir.display()))?;
        fs::create_dir_all(self.memory_dir.join("jobs"))
            .with_context(|| format!("creating {}", self.memory_dir.display()))?;
        fs::create_dir_all(self.memory_dir.join("metrics"))
            .with_context(|| format!("creating {}", self.memory_dir.display()))?;
        if let Some(parent) = self.socket_path.parent() {
            fs::create_dir_all(parent)
                .with_context(|| format!("creating {}", parent.display()))?;
        }
        Ok(())
    }
}

/// Top-level daemon configuration stored in `$FLEET_HOME/config.toml`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct FleetConfig {
    /// Optional override for the jobs directory (e.g. a git-tracked repo path).
    #[serde(default)]
    pub jobs_dir: Option<String>,
    /// Bind address for the dashboard HTTP server.
    #[serde(default = "default_bind_host")]
    pub bind_host: String,
    /// Optional override for dashboard port (env `FLEET_PORT` takes precedence).
    #[serde(default)]
    pub web_port: Option<u16>,
    /// Default harness when creating new jobs or concierge runs.
    #[serde(default = "default_harness")]
    pub default_harness: HarnessKind,
    /// Explicit PATH captured during `fleet install` so `launchd` finds claude/codex/agy/mise/cargo.
    #[serde(default)]
    pub daemon_path: Option<String>,
    /// Seconds to wait synchronously in `fleet ask` before parking the run.
    #[serde(default = "default_ask_wait_secs")]
    pub ask_inline_wait_secs: u64,
    /// Enable macOS Notification Center alerts in addition to Dashboard/Telegram.
    #[serde(default)]
    pub macos_notifications: bool,
    /// Telegram bot & concierge configuration.
    #[serde(default)]
    pub telegram: TelegramConfig,
}

const fn default_harness() -> HarnessKind {
    HarnessKind::Claude
}

fn default_bind_host() -> String {
    "127.0.0.1".to_owned()
}

const fn default_ask_wait_secs() -> u64 {
    45
}

impl Default for FleetConfig {
    fn default() -> Self {
        Self {
            jobs_dir: None,
            bind_host: default_bind_host(),
            web_port: None,
            default_harness: default_harness(),
            daemon_path: None,
            ask_inline_wait_secs: default_ask_wait_secs(),
            macos_notifications: false,
            telegram: TelegramConfig::default(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TelegramConfig {
    #[serde(default)]
    pub enabled: bool,
    /// Strict numeric Telegram user ID allowlist. Messages from any other user are dropped.
    #[serde(default)]
    pub allowed_user_id: Option<i64>,
    /// Optional secret name in `secrets.toml` holding the numeric user ID (supports `op://` refs).
    #[serde(default)]
    pub user_id_secret: Option<String>,
    /// Secret name in `secrets.toml` holding the Bot API token (defaults to `TELEGRAM_BOT_TOKEN`).
    #[serde(default = "default_telegram_token_secret")]
    pub token_secret: String,
    /// Optional custom Telegram Bot API base URL (used for local testing).
    #[serde(default)]
    pub api_base_url: Option<String>,
    /// Name of the job invoked when you send a free-form message to the bot.
    #[serde(default = "default_concierge_job")]
    pub concierge_job: String,
    /// Idle minutes after which a conversation starts a new session (after saving memory).
    /// Within a session, long context is handled by the harness's own compaction.
    #[serde(default = "default_concierge_idle_mins")]
    pub concierge_idle_minutes: u64,
}

fn default_telegram_token_secret() -> String {
    "TELEGRAM_BOT_TOKEN".to_owned()
}

fn default_concierge_job() -> String {
    "concierge".to_owned()
}

const fn default_concierge_idle_mins() -> u64 {
    720
}

impl Default for TelegramConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            allowed_user_id: None,
            user_id_secret: None,
            token_secret: default_telegram_token_secret(),
            api_base_url: None,
            concierge_job: default_concierge_job(),
            concierge_idle_minutes: default_concierge_idle_mins(),
        }
    }
}

/// Local gitignored secrets map loaded from `$FLEET_HOME/secrets.toml`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SecretsStore {
    #[serde(flatten)]
    pub values: BTreeMap<String, String>,
}

impl FleetConfig {
    pub fn load(path: &Path) -> Result<Self> {
        if !path.exists() {
            return Ok(Self::default());
        }
        let raw = fs::read_to_string(path)
            .with_context(|| format!("reading config {}", path.display()))?;
        toml::from_str(&raw).with_context(|| format!("parsing config {}", path.display()))
    }

    pub fn save(&self, path: &Path) -> Result<()> {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent)?;
        }
        let rendered = toml::to_string_pretty(self).context("serializing fleet config")?;
        fs::write(path, rendered).with_context(|| format!("writing config {}", path.display()))
    }
}

impl SecretsStore {
    pub fn load(path: &Path) -> Result<Self> {
        if !path.exists() {
            return Ok(Self::default());
        }
        let raw = fs::read_to_string(path)
            .with_context(|| format!("reading secrets {}", path.display()))?;
        toml::from_str(&raw).with_context(|| format!("parsing secrets {}", path.display()))
    }

    pub fn save(&self, path: &Path) -> Result<()> {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent)?;
        }
        let rendered = toml::to_string_pretty(self).context("serializing secrets")?;
        fs::write(path, rendered).with_context(|| format!("writing secrets {}", path.display()))?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let perms = fs::Permissions::from_mode(0o600);
            fs::set_permissions(path, perms)
                .with_context(|| format!("chmod 0600 {}", path.display()))?;
        }
        Ok(())
    }

    #[must_use]
    pub fn get(&self, key: &str) -> Option<&str> {
        self.values.get(key).map(String::as_str)
    }

    /// Resolve a set of secret keys, expanding any `op://...` 1Password references
    /// in a single batched `op` invocation (falling back to macOS Login Keychain
    /// when running inside headless `launchd` without desktop 1Password app access).
    pub fn resolve_many(
        &self,
        keys: &[&str],
        daemon_path: Option<&str>,
    ) -> Result<BTreeMap<String, String>> {
        let mut resolved = BTreeMap::new();
        let mut op_refs: Vec<(String, String)> = Vec::new();

        for &key in keys {
            if let Some(raw) = self.values.get(key) {
                if raw.starts_with("op://") {
                    validate_op_reference(raw)?;
                    op_refs.push((key.to_owned(), raw.clone()));
                } else {
                    resolved.insert(key.to_owned(), raw.clone());
                }
            }
        }

        if op_refs.is_empty() {
            return Ok(resolved);
        }

        match resolve_op_refs_direct(&op_refs, daemon_path) {
            Ok(pairs) => {
                for (key, value) in pairs {
                    resolved.insert(key, value);
                }
                Ok(resolved)
            }
            Err(op_err) => {
                if cfg!(target_os = "macos")
                    && let Ok(kc_pairs) = read_keychain_secrets(&op_refs)
                {
                    for (key, value) in kc_pairs {
                        resolved.insert(key, value);
                    }
                    return Ok(resolved);
                }
                bail!(
                    "{op_err} (run `fleet secret sync` or `fleet install` from an interactive terminal to mirror `op://` secrets into macOS Keychain)"
                )
            }
        }
    }

    /// Resolve every `op://` secret in `secrets.toml` via 1Password and store them
    /// in the encrypted macOS Login Keychain so `launchd` can read them without plaintext on disk.
    pub fn sync_op_to_keychain(&self, daemon_path: Option<&str>) -> Result<Vec<String>> {
        let op_refs: Vec<(String, String)> = self
            .values
            .iter()
            .filter(|(_, v)| v.starts_with("op://"))
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();
        if op_refs.is_empty() {
            return Ok(Vec::new());
        }
        for (_, reference) in &op_refs {
            validate_op_reference(reference)?;
        }
        let pairs = resolve_op_refs_direct(&op_refs, daemon_path)?;
        let mut synced = Vec::with_capacity(pairs.len());
        for (key, value) in pairs {
            write_keychain_secret(&key, &value)?;
            synced.push(key);
        }
        Ok(synced)
    }

    /// Delete a cached entry from macOS Login Keychain if present.
    pub fn delete_keychain_secret(key: &str) {
        if cfg!(target_os = "macos") {
            let _ = Command::new("/usr/bin/security")
                .args(["delete-generic-password", "-s", KEYCHAIN_SERVICE, "-a", key])
                .output();
        }
    }
}

const KEYCHAIN_SERVICE: &str = "com.fleet.daemon";

fn resolve_op_refs_direct(
    op_refs: &[(String, String)],
    daemon_path: Option<&str>,
) -> Result<Vec<(String, String)>> {
    match op_refs {
        [] => Ok(Vec::new()),
        [(key, reference)] => {
            let value = read_single_op_secret(reference, daemon_path)?;
            Ok(vec![(key.clone(), value)])
        }
        _ => inject_op_secrets(op_refs, daemon_path),
    }
}

fn write_keychain_secret(account: &str, value: &str) -> Result<()> {
    if !cfg!(target_os = "macos") {
        bail!("Keychain sync is only supported on macOS");
    }
    let output = Command::new("/usr/bin/security")
        .args([
            "add-generic-password",
            "-U",
            "-s",
            KEYCHAIN_SERVICE,
            "-a",
            account,
            "-w",
            value,
        ])
        .output()
        .with_context(|| format!("storing '{account}' in macOS Keychain"))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        bail!("macOS Keychain add-generic-password failed for '{account}': {stderr}");
    }
    Ok(())
}

fn read_keychain_secrets(op_refs: &[(String, String)]) -> Result<Vec<(String, String)>> {
    let mut out = Vec::with_capacity(op_refs.len());
    for (key, _) in op_refs {
        let output = Command::new("/usr/bin/security")
            .args([
                "find-generic-password",
                "-s",
                KEYCHAIN_SERVICE,
                "-a",
                key,
                "-w",
            ])
            .output()
            .with_context(|| format!("reading '{key}' from macOS Keychain"))?;
        if !output.status.success() {
            bail!("secret '{key}' not found in macOS Keychain");
        }
        let val = String::from_utf8(output.stdout)
            .with_context(|| format!("non-UTF-8 Keychain value for '{key}'"))?;
        out.push((key.clone(), val.trim_end_matches(['\r', '\n']).to_owned()));
    }
    Ok(out)
}

fn validate_op_reference(reference: &str) -> Result<()> {
    if !reference.starts_with("op://") || reference.len() <= 5 {
        bail!("invalid 1Password reference");
    }
    if reference.contains('\n') || reference.contains('\r') || reference.contains("}}") {
        bail!("invalid characters in 1Password reference '{reference}'");
    }
    Ok(())
}

fn op_command(daemon_path: Option<&str>) -> Command {
    let mut cmd = Command::new("op");
    if let Some(path) = daemon_path {
        cmd.env("PATH", path);
    }
    if std::env::var_os("HOME").is_none()
        && let Some(home) = dirs::home_dir()
    {
        cmd.env("HOME", home);
    }
    cmd
}

fn read_single_op_secret(reference: &str, daemon_path: Option<&str>) -> Result<String> {
    let output = op_command(daemon_path)
        .args(["read", "--no-newline", reference])
        .output()
        .with_context(|| format!("invoking `op read` for '{reference}'"))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        bail!("1Password `op read` failed for '{reference}': {stderr}");
    }
    let val = String::from_utf8(output.stdout)
        .with_context(|| format!("non-UTF-8 secret returned by `op read` for '{reference}'"))?;
    Ok(val.trim_end_matches(['\r', '\n']).to_owned())
}

fn inject_op_secrets(
    refs: &[(String, String)],
    daemon_path: Option<&str>,
) -> Result<Vec<(String, String)>> {
    let sep = format!("__FLEET_OP_SEP_{}__", uuid::Uuid::new_v4().simple());
    let mut template = String::new();
    for (idx, (_, reference)) in refs.iter().enumerate() {
        if idx > 0 {
            template.push('\n');
            template.push_str(&sep);
            template.push('\n');
        }
        template.push_str("{{ ");
        template.push_str(reference);
        template.push_str(" }}");
    }

    let mut child = op_command(daemon_path)
        .arg("inject")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .context("invoking `op inject` to resolve 1Password secrets")?;

    if let Some(mut stdin) = child.stdin.take() {
        stdin
            .write_all(template.as_bytes())
            .context("writing template to `op inject` stdin")?;
    }

    let output = child
        .wait_with_output()
        .context("waiting for `op inject`")?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        bail!("1Password `op inject` failed: {stderr}");
    }

    let stdout = String::from_utf8(output.stdout)
        .context("non-UTF-8 output returned by `op inject`")?;
    let delimiter = format!("\n{sep}\n");
    let parts: Vec<&str> = stdout.split(&delimiter).collect();
    if parts.len() != refs.len() {
        bail!(
            "1Password `op inject` returned {} values for {} references",
            parts.len(),
            refs.len()
        );
    }

    Ok(refs
        .iter()
        .zip(parts)
        .map(|((key, _), raw)| (key.clone(), raw.trim_end_matches(['\r', '\n']).to_owned()))
        .collect())
}

/// Expand leading `~` or `~/` to the user's home directory.
pub fn expand_tilde(input: &str) -> Result<PathBuf> {
    if input == "~" {
        return dirs::home_dir().context("could not resolve home directory");
    }
    if let Some(rest) = input.strip_prefix("~/") {
        let home = dirs::home_dir().context("could not resolve home directory");
        return Ok(home?.join(rest));
    }
    Ok(PathBuf::from(input))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_many_returns_literal_secrets_without_invoking_op() {
        let mut store = SecretsStore::default();
        store.values.insert("API_KEY".to_owned(), "plain-value".to_owned());
        let resolved = store
            .resolve_many(&["API_KEY", "MISSING"], None)
            .expect("literal resolution");
        assert_eq!(resolved.get("API_KEY").map(String::as_str), Some("plain-value"));
        assert!(!resolved.contains_key("MISSING"));
    }

    #[test]
    fn validate_op_reference_rejects_template_injection() {
        assert!(validate_op_reference("op://Private/Fleet bot/credential").is_ok());
        assert!(validate_op_reference("op://Private/Fleet bot/my id").is_ok());
        assert!(validate_op_reference("op://bad}}ref").is_err());
        assert!(validate_op_reference("op://bad\nref").is_err());
        assert!(validate_op_reference("op://").is_err());
    }
}
