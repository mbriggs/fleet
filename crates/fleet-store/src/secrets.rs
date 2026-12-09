use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::time::Duration;

use fleet_core::config::FleetConfig;
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::SecretKey;
use serde::{Deserialize, Serialize};
use tokio::io::AsyncWriteExt;
use tokio::process::Command;
use uuid::Uuid;
use zeroize::Zeroizing;

use crate::atomic_fs::{
    FileVisibility, atomic_write, atomic_write_noclobber_sync, atomic_write_sync,
    read_file_no_symlink,
};

const KEYCHAIN_SERVICE: &str = "com.fleet.daemon";
const MAX_CONFIG_BYTES: usize = 512 * 1024;
const MAX_TOKEN_BYTES: usize = 4 * 1024;
const OP_TIMEOUT: Duration = Duration::from_secs(15);
type KeyPartition = (BTreeMap<String, String>, Vec<(String, String)>);

fn tighten_owner_only_permissions(path: &Path) {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if let Ok(meta) = std::fs::symlink_metadata(path)
            && meta.file_type().is_file()
            && (meta.permissions().mode() & 0o077) != 0
        {
            tracing::warn!(
                path = %path.display(),
                mode = format_args!("{:04o}", meta.permissions().mode() & 0o7777),
                "tightening overly permissive file mode to 0600"
            );
            let _ = std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600));
        }
    }
    #[cfg(not(unix))]
    {
        let _ = path;
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ParseErrorMode {
    Verbatim,
    Redacted,
}

fn load_toml_or_default<T: Default + serde::de::DeserializeOwned>(
    path: &Path,
    label: &str,
    error_mode: ParseErrorMode,
) -> Result<T> {
    let Some(raw) = read_file_no_symlink(path, MAX_CONFIG_BYTES)? else {
        return Ok(T::default());
    };
    let raw = Zeroizing::new(raw);
    toml::from_str(&raw).map_err(|e| {
        if error_mode == ParseErrorMode::Redacted {
            let span = e
                .span()
                .map(|r| format!(" at bytes {}..{}", r.start, r.end))
                .unwrap_or_default();
            FleetError::Config(format!(
                "parsing {label} {}{span}: {}",
                path.display(),
                e.message()
            ))
        } else {
            FleetError::Config(format!("parsing {label} {}: {e}", path.display()))
        }
    })
}

fn save_toml_sync<T: Serialize>(
    path: &Path,
    value: &T,
    label: &str,
    visibility: FileVisibility,
) -> Result<()> {
    let rendered = Zeroizing::new(
        toml::to_string_pretty(value)
            .map_err(|e| FleetError::Config(format!("serializing {label}: {e}")))?,
    );
    atomic_write_sync(path, rendered.as_bytes(), visibility)
}

/// Load `config.toml` (defaults if absent).
pub fn load_config_sync(path: &Path) -> Result<FleetConfig> {
    load_toml_or_default(path, "config", ParseErrorMode::Verbatim)
}

/// Atomically persist `config.toml`.
pub fn save_config_sync(path: &Path, cfg: &FleetConfig) -> Result<()> {
    save_toml_sync(path, cfg, "config", FileVisibility::Default)
}

/// Load or create the operator web bearer/cookie token (`$FLEET_HOME/web.token`, mode `0600`).
/// Refuses symlinks, tightens loose permissions, and creates atomically without clobbering.
pub fn load_or_create_web_token_sync(path: &Path) -> Result<String> {
    if let Some(existing) = read_file_no_symlink(path, MAX_TOKEN_BYTES)? {
        tighten_owner_only_permissions(path);
        let trimmed = existing.trim();
        if trimmed.len() >= 32 {
            return Ok(trimmed.to_owned());
        }
        // Existing token file is malformed/too short; replace atomically.
        let token = format!("{}{}", Uuid::new_v4().simple(), Uuid::new_v4().simple());
        atomic_write_sync(
            path,
            format!("{token}\n").as_bytes(),
            FileVisibility::OwnerOnly,
        )?;
        return Ok(token);
    }

    let token = format!("{}{}", Uuid::new_v4().simple(), Uuid::new_v4().simple());
    let created = atomic_write_noclobber_sync(
        path,
        format!("{token}\n").as_bytes(),
        FileVisibility::OwnerOnly,
    )?;
    if created {
        return Ok(token);
    }

    // Another process created the file concurrently; read it back.
    if let Some(existing) = read_file_no_symlink(path, MAX_TOKEN_BYTES)? {
        tighten_owner_only_permissions(path);
        let trimmed = existing.trim();
        if trimmed.len() >= 32 {
            return Ok(trimmed.to_owned());
        }
    }
    Err(FleetError::Store(format!(
        "failed to load or initialize token at {}",
        path.display()
    )))
}

/// Local gitignored secrets map stored in `$FLEET_HOME/secrets.toml` (mode `0600`).
#[derive(Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SecretsStore {
    #[serde(flatten)]
    pub values: BTreeMap<String, String>,
    /// Canonicalized namespace tag derived from the backing `secrets.toml` path (not persisted).
    #[serde(skip)]
    namespace: Option<String>,
}

impl std::fmt::Debug for SecretsStore {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let keys: Vec<&String> = self.values.keys().collect();
        f.debug_struct("SecretsStore")
            .field("keys", &keys)
            .field("redacted", &true)
            .finish_non_exhaustive()
    }
}

impl SecretsStore {
    pub fn load_sync(path: &Path) -> Result<Self> {
        tighten_owner_only_permissions(path);
        let mut store: Self = load_toml_or_default(path, "secrets", ParseErrorMode::Redacted)?;
        store.namespace = Some(namespace_for_path(path));
        Ok(store)
    }

    pub async fn load(path: &Path) -> Result<Self> {
        let p = path.to_path_buf();
        tokio::task::spawn_blocking(move || Self::load_sync(&p))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking secrets load failed: {e}")))?
    }

    pub async fn save(&self, path: &Path) -> Result<()> {
        let rendered = Zeroizing::new(
            toml::to_string_pretty(self)
                .map_err(|e| FleetError::Config(format!("serializing secrets: {e}")))?,
        );
        atomic_write(
            path,
            rendered.as_bytes().to_vec(),
            FileVisibility::OwnerOnly,
        )
        .await
    }

    pub fn save_sync(&self, path: &Path) -> Result<()> {
        save_toml_sync(path, self, "secrets", FileVisibility::OwnerOnly)
    }

    #[must_use]
    pub fn get(&self, key: &str) -> Option<&str> {
        self.values.get(key).map(String::as_str)
    }

    /// Resolve a set of secret keys asynchronously, expanding `op://...` via `op`
    /// with macOS Keychain fallback (never blocking Tokio threads).
    pub async fn resolve_many(
        &self,
        keys: &[SecretKey],
        daemon_path: Option<&str>,
    ) -> Result<BTreeMap<String, String>> {
        let names: Vec<&str> = keys.iter().map(SecretKey::as_str).collect();
        self.resolve_names(&names, daemon_path).await
    }

    pub async fn resolve_names(
        &self,
        keys: &[&str],
        daemon_path: Option<&str>,
    ) -> Result<BTreeMap<String, String>> {
        let (mut resolved, op_refs) = self.partition_keys(keys)?;
        if op_refs.is_empty() {
            return Ok(resolved);
        }
        let pairs =
            resolve_op_with_keychain_fallback(&op_refs, daemon_path, self.namespace.as_deref())
                .await?;
        resolved.extend(pairs);
        Ok(resolved)
    }

    fn partition_keys(&self, keys: &[&str]) -> Result<KeyPartition> {
        let mut resolved = BTreeMap::new();
        let mut op_refs = Vec::new();
        for &key in keys {
            SecretKey::parse(key)?;
            let Some(raw) = self.values.get(key) else {
                continue;
            };
            if raw.starts_with("op://") {
                validate_op_reference(raw)?;
                op_refs.push((key.to_owned(), raw.clone()));
            } else {
                resolved.insert(key.to_owned(), raw.clone());
            }
        }
        Ok((resolved, op_refs))
    }

    /// Mirror all `op://` references into macOS Login Keychain via `Security.framework`.
    pub async fn sync_op_to_keychain(&self, daemon_path: Option<&str>) -> Result<Vec<String>> {
        let op_refs = self.validated_op_refs()?;
        if op_refs.is_empty() {
            return Ok(Vec::new());
        }
        let pairs = resolve_op_refs_async(&op_refs, daemon_path).await?;
        let ref_map: BTreeMap<&str, &str> = op_refs
            .iter()
            .map(|(k, r)| (k.as_str(), r.as_str()))
            .collect();
        let mut synced = Vec::with_capacity(pairs.len());
        for (key, value) in pairs {
            let op_ref = ref_map.get(key.as_str()).copied().unwrap_or_default();
            let account = keychain_account(self.namespace.as_deref(), &key, op_ref);
            write_keychain_secret_async(&account, &value).await?;
            synced.push(key);
        }
        Ok(synced)
    }

    fn validated_op_refs(&self) -> Result<Vec<(String, String)>> {
        let mut out = Vec::new();
        for (k, v) in &self.values {
            if v.starts_with("op://") {
                SecretKey::parse(k)?;
                validate_op_reference(v)?;
                out.push((k.clone(), v.clone()));
            }
        }
        Ok(out)
    }

    pub async fn delete_keychain_entry(&self, key: &str, op_ref: Option<&str>) {
        if let Some(reference) = op_ref {
            let account = keychain_account(self.namespace.as_deref(), key, reference);
            Self::delete_keychain_secret(&account).await;
        }
        Self::delete_keychain_secret(key).await;
    }

    pub async fn delete_keychain_secret(key: &str) {
        #[cfg(target_os = "macos")]
        {
            let acct = key.to_owned();
            let _ = tokio::task::spawn_blocking(move || {
                let _ =
                    security_framework::passwords::delete_generic_password(KEYCHAIN_SERVICE, &acct);
            })
            .await;
        }
        #[cfg(not(target_os = "macos"))]
        {
            let _ = key;
        }
    }
}

fn fnv1a_64(input: &str) -> u64 {
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for byte in input.as_bytes() {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x0100_0000_01b3);
    }
    hash
}

fn namespace_for_path(path: &Path) -> String {
    let canonical = path
        .parent()
        .and_then(|p| std::fs::canonicalize(p).ok())
        .map_or_else(
            || path.to_path_buf(),
            |p| p.join(path.file_name().unwrap_or_default()),
        );
    format!("{:016x}", fnv1a_64(&canonical.to_string_lossy()))
}

fn keychain_account(namespace: Option<&str>, key: &str, op_ref: &str) -> String {
    let ns = namespace.unwrap_or("default");
    let ref_hash = fnv1a_64(op_ref);
    format!("v2:{ns}:{key}:{ref_hash:016x}")
}

/// Filter a `PATH` string to absolute, existing, non-world-writable directories.
#[must_use]
pub fn sanitize_search_path(raw: &str) -> String {
    let mut safe = Vec::new();
    for entry in std::env::split_paths(raw) {
        if !entry.is_absolute() {
            tracing::warn!(entry = %entry.display(), "dropping relative directory from PATH");
            continue;
        }
        if is_safe_path_dir(&entry) {
            safe.push(entry);
        } else {
            tracing::warn!(entry = %entry.display(), "dropping unsafe directory from PATH");
        }
    }
    std::env::join_paths(safe)
        .map(|os| os.to_string_lossy().into_owned())
        .unwrap_or_default()
}

fn is_safe_path_dir(dir: &PathBuf) -> bool {
    let Ok(meta) = std::fs::metadata(dir) else {
        return false;
    };
    if !meta.is_dir() {
        return false;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        // Reject world-writable directories (e.g. /tmp) to prevent PATH hijacking.
        if (meta.permissions().mode() & 0o002) != 0 {
            return false;
        }
    }
    true
}

async fn resolve_op_with_keychain_fallback(
    op_refs: &[(String, String)],
    daemon_path: Option<&str>,
    namespace: Option<&str>,
) -> Result<Vec<(String, String)>> {
    match resolve_op_refs_async(op_refs, daemon_path).await {
        Ok(pairs) => Ok(pairs),
        Err(op_err) => {
            if cfg!(target_os = "macos")
                && let Ok(kc_pairs) = read_keychain_secrets_async(op_refs, namespace).await
            {
                tracing::warn!(
                    error = %op_err,
                    count = kc_pairs.len(),
                    "1Password CLI unavailable; resolved secret(s) from macOS Keychain fallback"
                );
                return Ok(kc_pairs);
            }
            Err(FleetError::Config(format!(
                "{op_err} (run `fleet secret sync` or `fleet install` from an interactive terminal to mirror `op://` secrets into macOS Keychain)"
            )))
        }
    }
}

fn validate_op_reference(reference: &str) -> Result<()> {
    if !reference.starts_with("op://") || reference.len() <= 5 {
        return Err(FleetError::InvalidInput(
            "invalid 1Password reference".to_owned(),
        ));
    }
    if reference.contains('\n')
        || reference.contains('\r')
        || reference.contains('\0')
        || reference.contains("}}")
    {
        return Err(FleetError::InvalidInput(format!(
            "invalid characters in 1Password reference '{reference}'"
        )));
    }
    Ok(())
}

fn op_command(daemon_path: Option<&str>) -> Command {
    let mut cmd = Command::new("op");
    cmd.kill_on_drop(true);
    if let Some(path) = daemon_path {
        let safe = sanitize_search_path(path);
        if !safe.is_empty() {
            cmd.env("PATH", safe);
        }
    }
    cmd
}

async fn resolve_op_refs_async(
    op_refs: &[(String, String)],
    daemon_path: Option<&str>,
) -> Result<Vec<(String, String)>> {
    match op_refs {
        [] => Ok(Vec::new()),
        [(key, reference)] => read_single_op_ref_async(key, reference, daemon_path).await,
        _ => inject_op_secrets_async(op_refs, daemon_path).await,
    }
}

async fn read_single_op_ref_async(
    key: &str,
    reference: &str,
    daemon_path: Option<&str>,
) -> Result<Vec<(String, String)>> {
    let mut cmd = op_command(daemon_path);
    cmd.args(["read", "--no-newline", reference]);
    let output = tokio::time::timeout(OP_TIMEOUT, cmd.output())
        .await
        .map_err(|_| {
            FleetError::Config(format!("1Password `op read` timed out for '{reference}'"))
        })?
        .map_err(|e| FleetError::io("invoking `op read`", e))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        return Err(FleetError::Config(format!(
            "1Password `op read` failed for '{reference}': {stderr}"
        )));
    }
    let val =
        Zeroizing::new(String::from_utf8(output.stdout).map_err(|_| {
            FleetError::Config(format!("non-UTF-8 secret returned for '{reference}'"))
        })?);
    Ok(vec![(
        key.to_owned(),
        val.trim_end_matches(['\r', '\n']).to_owned(),
    )])
}

fn build_op_inject_template(refs: &[(String, String)], sep: &str) -> String {
    refs.iter()
        .map(|(_, r)| format!("{{{{ {r} }}}}"))
        .collect::<Vec<_>>()
        .join(&format!("\n{sep}\n"))
}

fn parse_op_inject_output(
    refs: &[(String, String)],
    sep: &str,
    stdout: &str,
) -> Result<Vec<(String, String)>> {
    let delimiter = format!("\n{sep}\n");
    let parts: Vec<&str> = stdout.split(&delimiter).collect();
    if parts.len() != refs.len() {
        return Err(FleetError::Config(format!(
            "1Password `op inject` returned {} values for {} references",
            parts.len(),
            refs.len()
        )));
    }
    Ok(refs
        .iter()
        .zip(parts)
        .map(|((key, _), raw)| (key.clone(), raw.trim_end_matches(['\r', '\n']).to_owned()))
        .collect())
}

async fn run_cmd_with_stdin(
    mut cmd: Command,
    label: &str,
    stdin_bytes: &[u8],
) -> Result<std::process::Output> {
    let mut child = cmd
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| FleetError::io(format!("spawning {label}"), e))?;
    if let Some(mut stdin) = child.stdin.take() {
        stdin
            .write_all(stdin_bytes)
            .await
            .map_err(|e| FleetError::io(format!("writing to {label} stdin"), e))?;
        let _ = stdin.shutdown().await;
    }
    tokio::time::timeout(OP_TIMEOUT, child.wait_with_output())
        .await
        .map_err(|_| {
            FleetError::Config(format!("{label} timed out after {}s", OP_TIMEOUT.as_secs()))
        })?
        .map_err(|e| FleetError::io(format!("waiting for {label}"), e))
}

async fn inject_op_secrets_async(
    refs: &[(String, String)],
    daemon_path: Option<&str>,
) -> Result<Vec<(String, String)>> {
    let sep = format!("__FLEET_OP_SEP_{}__", Uuid::new_v4().simple());
    let template = Zeroizing::new(build_op_inject_template(refs, &sep));
    let mut cmd = op_command(daemon_path);
    cmd.arg("inject");
    let output = run_cmd_with_stdin(cmd, "`op inject`", template.as_bytes()).await?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        return Err(FleetError::Config(format!(
            "1Password `op inject` failed: {stderr}"
        )));
    }
    let stdout = Zeroizing::new(
        String::from_utf8(output.stdout)
            .map_err(|_| FleetError::Config("non-UTF-8 output from `op inject`".to_owned()))?,
    );
    parse_op_inject_output(refs, &sep, &stdout)
}

/// Store a secret in macOS Login Keychain directly via `Security.framework` (in-process, no argv).
#[cfg(target_os = "macos")]
async fn write_keychain_secret_async(account: &str, value: &str) -> Result<()> {
    let acct = account.to_owned();
    let val = Zeroizing::new(value.as_bytes().to_vec());
    tokio::task::spawn_blocking(move || {
        security_framework::passwords::set_generic_password(KEYCHAIN_SERVICE, &acct, &val).map_err(
            |err| FleetError::Config(format!("macOS Keychain store failed for '{acct}': {err}")),
        )
    })
    .await
    .map_err(|e| FleetError::Internal(format!("blocking Keychain write failed: {e}")))?
}

#[cfg(not(target_os = "macos"))]
async fn write_keychain_secret_async(_account: &str, _value: &str) -> Result<()> {
    Err(FleetError::Config(
        "Keychain sync is only supported on macOS".to_owned(),
    ))
}

#[cfg(target_os = "macos")]
async fn read_keychain_secrets_async(
    op_refs: &[(String, String)],
    namespace: Option<&str>,
) -> Result<Vec<(String, String)>> {
    let entries: Vec<(String, String)> = op_refs.to_vec();
    let ns = namespace.map(str::to_owned);
    tokio::task::spawn_blocking(move || {
        let mut out = Vec::with_capacity(entries.len());
        for (key, op_ref) in entries {
            let scoped_acct = keychain_account(ns.as_deref(), &key, &op_ref);
            let bytes = Zeroizing::new(
                security_framework::passwords::get_generic_password(KEYCHAIN_SERVICE, &scoped_acct)
                    .map_err(|_| FleetError::NotFound {
                        entity: "keychain secret",
                        id: key.clone(),
                    })?,
            );
            let val = String::from_utf8(bytes.to_vec())
                .map_err(|_| FleetError::Config(format!("non-UTF-8 Keychain value for '{key}'")))?;
            out.push((key, val));
        }
        Ok(out)
    })
    .await
    .map_err(|e| FleetError::Internal(format!("blocking Keychain read failed: {e}")))?
}

#[cfg(not(target_os = "macos"))]
async fn read_keychain_secrets_async(
    _op_refs: &[(String, String)],
    _namespace: Option<&str>,
) -> Result<Vec<(String, String)>> {
    Err(FleetError::Config(
        "Keychain fallback is only supported on macOS".to_owned(),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn debug_redacts_secret_values() {
        let mut store = SecretsStore::default();
        store
            .values
            .insert("MY_TOKEN".to_owned(), "super-secret-value-123".to_owned());
        let dbg = format!("{store:?}");
        assert!(dbg.contains("MY_TOKEN"));
        assert!(!dbg.contains("super-secret-value-123"));
    }

    #[test]
    fn malformed_secrets_toml_error_does_not_leak_secret_line() {
        let tmp = tempfile::tempdir().unwrap();
        let path = tmp.path().join("secrets.toml");
        std::fs::write(
            &path,
            "API_KEY = \"top-secret-999\"\nBROKEN = [unterminated\n",
        )
        .unwrap();
        let err = SecretsStore::load_sync(&path).unwrap_err().to_string();
        assert!(!err.contains("top-secret-999"));
    }

    #[tokio::test]
    async fn resolve_names_handles_literals_without_invoking_op() {
        let store = SecretsStore::default();
        assert!(store.sync_op_to_keychain(None).await.unwrap().is_empty());

        let mut store = SecretsStore::default();
        store
            .values
            .insert("API_KEY".to_owned(), "plain".to_owned());
        let res = store
            .resolve_names(&["API_KEY", "MISSING"], None)
            .await
            .unwrap();
        assert_eq!(res.get("API_KEY").map(String::as_str), Some("plain"));
        assert!(!res.contains_key("MISSING"));
    }

    #[test]
    fn web_token_is_created_and_reused() {
        let tmp = tempfile::tempdir().unwrap();
        let path = tmp.path().join("web.token");
        let t1 = load_or_create_web_token_sync(&path).unwrap();
        let t2 = load_or_create_web_token_sync(&path).unwrap();
        assert_eq!(t1, t2);
        assert!(t1.len() >= 64);
    }

    #[test]
    fn validates_op_references_and_parses_batch_inject_output() {
        assert!(validate_op_reference("op://Vault/Item/field").is_ok());
        assert!(validate_op_reference("op://").is_err());
        assert!(validate_op_reference("op://Vault/bad}}inject").is_err());
        assert!(validate_op_reference("op://Vault/line\nbreak").is_err());

        let refs = vec![
            ("A".to_owned(), "op://v/a/f".to_owned()),
            ("B".to_owned(), "op://v/b/f".to_owned()),
        ];
        let tpl = build_op_inject_template(&refs, "SEP");
        assert_eq!(tpl, "{{ op://v/a/f }}\nSEP\n{{ op://v/b/f }}");
        let parsed = parse_op_inject_output(&refs, "SEP", "val-a\nSEP\nval-b\n").unwrap();
        assert_eq!(
            parsed,
            vec![
                ("A".to_owned(), "val-a".to_owned()),
                ("B".to_owned(), "val-b".to_owned())
            ]
        );
        assert!(parse_op_inject_output(&refs, "SEP", "only-one").is_err());
    }

    #[tokio::test]
    async fn resolve_op_refs_runs_single_and_batch_via_path_binary() {
        use std::os::unix::fs::PermissionsExt;

        let tmp = tempfile::tempdir().unwrap();
        let fake_op = tmp.path().join("op");
        std::fs::write(
            &fake_op,
            "#!/bin/sh\nif [ \"$1\" = \"read\" ]; then\n  printf 'single-val'\nelse\n  sed 's/{{ op:\\/\\/v\\/a }}/valA/; s/{{ op:\\/\\/v\\/b }}/valB/'\nfi\n",
        )
        .unwrap();
        std::fs::set_permissions(&fake_op, std::fs::Permissions::from_mode(0o755)).unwrap();

        let path_env = format!("{}:/usr/bin:/bin", tmp.path().display());
        let mut store = SecretsStore::default();
        store.values.insert("ONE".to_owned(), "op://v/a".to_owned());
        store.values.insert("TWO".to_owned(), "op://v/b".to_owned());

        let one = store
            .resolve_names(&["ONE"], Some(&path_env))
            .await
            .unwrap();
        assert_eq!(one.get("ONE").map(String::as_str), Some("single-val"));

        let both = store
            .resolve_names(&["ONE", "TWO"], Some(&path_env))
            .await
            .unwrap();
        assert_eq!(both.get("ONE").map(String::as_str), Some("valA"));
        assert_eq!(both.get("TWO").map(String::as_str), Some("valB"));
    }
}
