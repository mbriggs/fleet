//! Local installation, `LaunchAgent` lifecycle, and `fleet doctor` health checks.

use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result, bail};
use fleet_api::{DoctorCheckItem, DoctorResponse, HealthResponse};
use fleet_core::agent::{AgentTemplate, HarnessKind, build_template_agent};
use fleet_core::config::{FleetPaths, format_url_host};
use fleet_core::ids::{AgentId, RoutineId};
use fleet_core::routine::{RoutineTemplate, build_template_routine};
use fleet_store::atomic_fs::{FileVisibility, atomic_write_sync};
use fleet_store::secrets::sanitize_search_path;
use fleet_store::{AgentStore, SecretsStore, load_config_sync, save_config_sync};
use serde::Serialize;
use tokio::process::Command;
use uuid::Uuid;

use crate::client::UdsClient;
use crate::skills;

const LAUNCHD_LABEL: &str = "com.fleet.daemon";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DoctorVerbosity {
    Compact,
    Verbose,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PurgeMode {
    KeepData,
    PurgeAll,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ServiceMode {
    LoadLaunchAgent,
    SkipLaunchAgent,
}

#[must_use]
pub fn launch_agent_plist_path(home: &Path) -> PathBuf {
    home.join("Library/LaunchAgents")
        .join(format!("{LAUNCHD_LABEL}.plist"))
}

#[must_use]
pub fn default_bin_install_path(home: &Path) -> PathBuf {
    home.join(".local/bin/fleet")
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct LaunchAgentPlist<'a> {
    label: &'a str,
    limit_load_to_session_type: &'a str,
    program_arguments: Vec<String>,
    environment_variables: BTreeMap<&'a str, String>,
    run_at_load: bool,
    keep_alive: bool,
    standard_out_path: String,
    standard_error_path: String,
}

pub fn render_launch_agent_plist(
    bin_path: &Path,
    paths: &FleetPaths,
    captured_path: &str,
    home: &Path,
    xdg_config_home: Option<&str>,
) -> Result<String> {
    let mut env = BTreeMap::new();
    env.insert("HOME", home.display().to_string());
    if let Some(user) = current_os_username() {
        env.insert("USER", user.clone());
        env.insert("LOGNAME", user);
    }
    if let Some(xdg) = xdg_config_home {
        env.insert("XDG_CONFIG_HOME", xdg.to_owned());
    }
    env.insert("PATH", captured_path.to_owned());
    env.insert("FLEET_HOME", paths.home.display().to_string());
    if paths.web_port_from_env {
        env.insert("FLEET_PORT", paths.web_port.to_string());
    }

    let doc = LaunchAgentPlist {
        label: LAUNCHD_LABEL,
        limit_load_to_session_type: "Aqua",
        program_arguments: vec![bin_path.display().to_string(), "daemon".to_owned()],
        environment_variables: env,
        run_at_load: true,
        keep_alive: true,
        standard_out_path: paths.home.join("daemon.stdout.log").display().to_string(),
        standard_error_path: paths.home.join("daemon.stderr.log").display().to_string(),
    };

    let mut buf = Vec::new();
    plist::to_writer_xml(&mut buf, &doc).context("serializing LaunchAgent plist")?;
    String::from_utf8(buf).context("LaunchAgent plist XML was not valid UTF-8")
}

fn current_os_username() -> Option<String> {
    if let Ok(user) = std::env::var("USER")
        && !user.trim().is_empty()
    {
        return Some(user);
    }
    #[cfg(unix)]
    if let Ok(Some(user)) = nix::unistd::User::from_uid(nix::unistd::geteuid())
        && !user.name.is_empty()
    {
        return Some(user.name);
    }
    None
}

pub async fn run_install(paths: &FleetPaths, service_mode: ServiceMode) -> Result<()> {
    let home = dirs::home_dir().context("could not resolve home directory")?;
    paths.ensure_dirs()?;
    let bin_dest = install_binary(&home)?;
    let (cfg, captured_path) = update_installed_config(paths)?;
    let effective_paths = paths.clone().with_config(&cfg)?;
    effective_paths.ensure_dirs()?;
    if seed_default_ops_if_empty(&effective_paths.agents_dir, cfg.default_harness).await? {
        println!(
            "Seeded agent:     ops (with patrol routine) in {}",
            effective_paths.agents_dir.display()
        );
    }
    sync_keychain_best_effort(&effective_paths, &captured_path).await?;
    install_skills_into_home(&home)?;

    if service_mode == ServiceMode::LoadLaunchAgent && cfg!(target_os = "macos") {
        bootstrap_launch_agent(&home, &bin_dest, &effective_paths, &captured_path).await?;
    }

    println!(
        "Dashboard URL:    http://{}:{}",
        format_url_host(&cfg.bind_host),
        effective_paths.effective_port(&cfg)
    );
    Ok(())
}

/// Seed the built-in `ops` coordinator and its scheduled `patrol` routine when `agents_dir`
/// has no existing agents (ignoring dotfiles such as `.DS_Store`).
///
/// Never overwrites or resurrects `ops` once any other agent exists in `agents_dir`.
async fn seed_default_ops_if_empty(
    agents_dir: &Path,
    default_harness: HarnessKind,
) -> Result<bool> {
    if has_visible_entries(agents_dir)? {
        return Ok(false);
    }
    let store = AgentStore::new(agents_dir.to_path_buf());
    let ops_id = AgentId::new("ops")?;
    let patrol_id = RoutineId::new("patrol")?;
    let ops = build_template_agent(
        ops_id.clone(),
        AgentTemplate::Ops,
        default_harness,
        None,
        None,
        agents_dir,
    );
    store.create(&ops).await?;
    let patrol = build_template_routine(
        patrol_id,
        RoutineTemplate::Patrol,
        None,
        None,
        &store.routines_dir_for(&ops_id),
    );
    store.create_routine(&ops_id, &patrol).await?;
    Ok(true)
}

fn has_visible_entries(dir: &Path) -> Result<bool> {
    if !dir.exists() {
        return Ok(false);
    }
    for entry in fs::read_dir(dir).with_context(|| format!("reading {}", dir.display()))? {
        let entry = entry?;
        if !entry.file_name().to_string_lossy().starts_with('.') {
            return Ok(true);
        }
    }
    Ok(false)
}

fn install_binary(home: &Path) -> Result<PathBuf> {
    let current_exe = std::env::current_exe().context("resolving current fleet executable")?;
    let bin_dest = default_bin_install_path(home);
    if let (Ok(cur_canon), Ok(dst_canon)) =
        (fs::canonicalize(&current_exe), fs::canonicalize(&bin_dest))
        && cur_canon == dst_canon
    {
        println!("Binary already installed at {}", bin_dest.display());
        return Ok(bin_dest);
    }
    copy_executable_atomically(&current_exe, &bin_dest)?;
    println!("Installed binary: {}", bin_dest.display());
    Ok(bin_dest)
}

fn copy_executable_atomically(src: &Path, dst: &Path) -> Result<()> {
    let parent = dst
        .parent()
        .with_context(|| format!("destination '{}' has no parent directory", dst.display()))?;
    fs::create_dir_all(parent)?;
    let name = dst.file_name().and_then(|n| n.to_str()).unwrap_or("fleet");
    let tmp_dest = parent.join(format!(".{name}.tmp.{}", Uuid::new_v4().simple()));
    if let Err(err) = fs::copy(src, &tmp_dest) {
        let _ = fs::remove_file(&tmp_dest);
        return Err(err).with_context(|| format!("copying binary to {}", tmp_dest.display()));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if let Err(err) = fs::set_permissions(&tmp_dest, fs::Permissions::from_mode(0o755)) {
            let _ = fs::remove_file(&tmp_dest);
            return Err(err.into());
        }
    }
    if let Err(err) = fs::rename(&tmp_dest, dst) {
        let _ = fs::remove_file(&tmp_dest);
        return Err(err).with_context(|| format!("installing binary to {}", dst.display()));
    }
    Ok(())
}

fn update_installed_config(
    paths: &FleetPaths,
) -> Result<(fleet_core::config::FleetConfig, String)> {
    let raw_path = std::env::var("PATH")
        .unwrap_or_else(|_| "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin".to_owned());
    let sanitized = sanitize_search_path(&raw_path);
    let captured_path = if sanitized.is_empty() {
        "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin".to_owned()
    } else {
        sanitized
    };
    let mut cfg = load_config_sync(&paths.config_file)?;
    cfg.daemon_path = Some(captured_path.clone());
    save_config_sync(&paths.config_file, &cfg)?;
    println!("Updated config:   {}", paths.config_file.display());
    Ok((cfg, captured_path))
}

async fn sync_keychain_best_effort(paths: &FleetPaths, captured_path: &str) -> Result<()> {
    if !cfg!(target_os = "macos") {
        return Ok(());
    }
    let secrets = SecretsStore::load(&paths.secrets_file).await?;
    match secrets.sync_op_to_keychain(Some(captured_path)).await {
        Ok(synced) => report_synced_secrets(&synced),
        Err(err) => {
            eprintln!("Warning: could not sync 1Password secrets to Keychain: {err}");
        }
    }
    Ok(())
}

fn report_synced_secrets(synced: &[String]) {
    if !synced.is_empty() {
        println!(
            "Synced 1Password secrets to Keychain: {}",
            synced.join(", ")
        );
    }
}

fn install_skills_into_home(home: &Path) -> Result<()> {
    for dir in skills::detect_skill_dirs(home) {
        let added = skills::install_into(&dir)?;
        if !added.is_empty() {
            println!(
                "Installed skills ({}) into {}",
                added.join(", "),
                dir.display()
            );
        }
    }
    Ok(())
}

async fn bootstrap_launch_agent(
    home: &Path,
    bin_dest: &Path,
    paths: &FleetPaths,
    captured_path: &str,
) -> Result<()> {
    let plist_path = write_launch_agent_plist(home, bin_dest, paths, captured_path)?;
    let domain = format!("gui/{}", nix::unistd::Uid::current().as_raw());
    let plist_str = plist_path.display().to_string();
    let _ = Command::new("/bin/launchctl")
        .args(["bootout", &domain, &plist_str])
        .output()
        .await;
    run_launchctl(&["bootstrap", &domain, &plist_str], "bootstrap").await?;
    println!("Started LaunchAgent: {LAUNCHD_LABEL}");
    wait_for_daemon_ready(paths).await
}

fn write_launch_agent_plist(
    home: &Path,
    bin_dest: &Path,
    paths: &FleetPaths,
    captured_path: &str,
) -> Result<PathBuf> {
    let plist_path = launch_agent_plist_path(home);
    let xdg = std::env::var("XDG_CONFIG_HOME").ok();
    let plist = render_launch_agent_plist(bin_dest, paths, captured_path, home, xdg.as_deref())?;
    atomic_write_sync(&plist_path, plist.as_bytes(), FileVisibility::OwnerOnly)
        .with_context(|| format!("writing {}", plist_path.display()))?;
    println!("Wrote LaunchAgent: {}", plist_path.display());
    Ok(plist_path)
}

async fn run_launchctl(args: &[&str], label: &str) -> Result<()> {
    let out = Command::new("/bin/launchctl")
        .args(args)
        .output()
        .await
        .with_context(|| format!("running /bin/launchctl {label}"))?;
    if !out.status.success() {
        bail!(
            "launchctl {label} failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        );
    }
    Ok(())
}

pub async fn run_restart(paths: &FleetPaths) -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        let home = dirs::home_dir().context("could not resolve home directory")?;
        let plist_path = launch_agent_plist_path(&home);
        if !plist_path.exists() {
            bail!(
                "LaunchAgent not installed at {} (run `fleet install` first)",
                plist_path.display()
            );
        }
        let target = format!(
            "gui/{}/{LAUNCHD_LABEL}",
            nix::unistd::Uid::current().as_raw()
        );
        run_launchctl(&["kickstart", "-k", &target], "kickstart").await?;
        wait_for_daemon_ready(paths).await?;
        println!("Restarted {LAUNCHD_LABEL} (ready).");
        Ok(())
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = paths;
        bail!(
            "`fleet restart` manages the macOS LaunchAgent; restart your service manager directly"
        )
    }
}

async fn wait_for_daemon_ready(paths: &FleetPaths) -> Result<()> {
    let client = UdsClient::for_admin(paths);
    for _ in 0..40 {
        if client.get::<HealthResponse>("/api/health").await.is_ok() {
            return Ok(());
        }
        tokio::time::sleep(Duration::from_millis(125)).await;
    }
    bail!(
        "daemon did not respond at {} within 5s; inspect {}/daemon.stderr.log",
        paths.admin_socket.display(),
        paths.home.display()
    )
}

pub async fn run_uninstall(paths: &FleetPaths, purge: PurgeMode) -> Result<()> {
    let home = dirs::home_dir().context("could not resolve home directory")?;
    remove_launch_agent(&home).await?;
    uninstall_skills_from_home(&home)?;
    remove_binary_and_data(&home, paths, purge)
}

async fn remove_launch_agent(home: &Path) -> Result<()> {
    if !cfg!(target_os = "macos") {
        return Ok(());
    }
    let plist_path = launch_agent_plist_path(home);
    if !plist_path.exists() {
        return Ok(());
    }
    let domain = format!("gui/{}", nix::unistd::Uid::current().as_raw());
    let _ = Command::new("/bin/launchctl")
        .args(["bootout", &domain, &plist_path.display().to_string()])
        .output()
        .await;
    fs::remove_file(&plist_path)?;
    println!("Removed LaunchAgent: {}", plist_path.display());
    Ok(())
}

fn uninstall_skills_from_home(home: &Path) -> Result<()> {
    for dir in skills::detect_skill_dirs(home) {
        let removed = skills::uninstall_from(&dir)?;
        if !removed.is_empty() {
            println!(
                "Removed skills ({}) from {}",
                removed.join(", "),
                dir.display()
            );
        }
    }
    Ok(())
}

fn remove_binary_and_data(home: &Path, paths: &FleetPaths, purge: PurgeMode) -> Result<()> {
    remove_installed_binary(home)?;
    if purge == PurgeMode::PurgeAll && paths.home.exists() {
        validate_purge_target(&paths.home, home)?;
        fs::remove_dir_all(&paths.home)?;
        println!("Purged data dir:  {}", paths.home.display());
    } else {
        println!(
            "Preserved data dir: {} (pass --purge to delete DB, config, and logs)",
            paths.home.display()
        );
    }
    Ok(())
}

fn validate_purge_target(target: &Path, user_home: &Path) -> Result<()> {
    let trimmed_str = target.to_string_lossy();
    let normalized = PathBuf::from(trimmed_str.trim_end_matches('/'));
    if normalized.as_os_str().is_empty() || normalized == Path::new("/") {
        bail!("refusing to purge root directory");
    }
    let meta = fs::symlink_metadata(&normalized)
        .with_context(|| format!("inspecting purge target {}", normalized.display()))?;
    if meta.file_type().is_symlink() || !meta.file_type().is_dir() {
        bail!(
            "refusing to purge symlink or non-directory {}",
            normalized.display()
        );
    }
    let canon_target = fs::canonicalize(&normalized)
        .with_context(|| format!("canonicalizing {}", normalized.display()))?;
    let canon_home = fs::canonicalize(user_home).unwrap_or_else(|_| user_home.to_path_buf());
    if canon_target == Path::new("/") || canon_home.starts_with(&canon_target) {
        bail!(
            "refusing to purge protected directory {} (home is {})",
            canon_target.display(),
            canon_home.display()
        );
    }
    let has_fleet_marker = [
        "fleet.db",
        "config.toml",
        "daemon.lock",
        "web.token",
        "agents",
        "memory",
    ]
    .iter()
    .any(|m| canon_target.join(m).exists());
    if !has_fleet_marker {
        bail!(
            "refusing to purge {}: directory does not look like a FLEET_HOME (no fleet state markers found)",
            canon_target.display()
        );
    }
    Ok(())
}

fn remove_installed_binary(home: &Path) -> Result<()> {
    let bin_dest = default_bin_install_path(home);
    if bin_dest.exists() {
        fs::remove_file(&bin_dest)?;
        println!("Removed binary:   {}", bin_dest.display());
    }
    Ok(())
}

pub async fn run_doctor(
    paths: &FleetPaths,
    verbosity: DoctorVerbosity,
) -> Result<Vec<DoctorCheckItem>> {
    let mut items = if crate::client::is_agent_env() {
        Vec::new()
    } else {
        let home = dirs::home_dir().context("could not resolve home directory")?;
        collect_skill_checks(&home)
    };
    collect_daemon_checks(paths, verbosity, &mut items).await;
    Ok(items)
}

fn collect_skill_checks(home: &Path) -> Vec<DoctorCheckItem> {
    let skill_dirs = skills::detect_skill_dirs(home);
    if skill_dirs.is_empty() {
        return vec![DoctorCheckItem {
            name: "skills".to_owned(),
            ok: true,
            detail: "no agent skill directories detected under ~".to_owned(),
        }];
    }
    skill_dirs
        .into_iter()
        .map(|dir| {
            let current = skills::is_current(&dir);
            DoctorCheckItem {
                name: format!("skills:{}", dir.display()),
                ok: current,
                detail: if current {
                    "up to date".to_owned()
                } else {
                    "outdated or missing (run `fleet skills`)".to_owned()
                },
            }
        })
        .collect()
}

async fn collect_daemon_checks(
    paths: &FleetPaths,
    verbosity: DoctorVerbosity,
    items: &mut Vec<DoctorCheckItem>,
) {
    let client = UdsClient::from_env(paths);
    match client.get::<DoctorResponse>("/api/doctor").await {
        Ok(resp) => {
            items.push(DoctorCheckItem {
                name: "daemon".to_owned(),
                ok: true,
                detail: format!("connected at {}", paths.admin_socket.display()),
            });
            let path_detail = match verbosity {
                DoctorVerbosity::Verbose => resp.path.clone(),
                DoctorVerbosity::Compact => {
                    let count = resp.path.split(':').filter(|p| !p.is_empty()).count();
                    format!("{count} entries captured (pass --verbose to print)")
                }
            };
            items.push(DoctorCheckItem {
                name: "daemon:PATH".to_owned(),
                ok: !resp.path.is_empty(),
                detail: path_detail,
            });
            items.extend(resp.checks);
        }
        Err(err) => items.push(DoctorCheckItem {
            name: "daemon".to_owned(),
            ok: false,
            detail: err.to_string(),
        }),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn renders_escaped_launch_agent_plist() {
        let mut paths = FleetPaths::from_root(PathBuf::from("/tmp/a&b'c"), 7420);
        paths.web_port_from_env = false;
        // Without explicit FLEET_PORT env override, plist must not hardcode FLEET_PORT
        // so config.toml's `web_port` remains effective.
        let default_plist = render_launch_agent_plist(
            Path::new("/usr/local/bin/fleet"),
            &paths,
            "/opt/bin:/usr/bin",
            Path::new("/Users/test"),
            Some("/Users/test/.config"),
        )
        .unwrap();
        assert!(default_plist.contains("&amp;"));
        let parsed = plist::Value::from_reader_xml(default_plist.as_bytes()).unwrap();
        let dict = parsed.as_dictionary().unwrap();
        assert_eq!(
            dict.get("Label").and_then(plist::Value::as_string),
            Some(LAUNCHD_LABEL)
        );
        let env = dict
            .get("EnvironmentVariables")
            .and_then(plist::Value::as_dictionary)
            .unwrap();
        assert_eq!(
            env.get("FLEET_HOME").and_then(plist::Value::as_string),
            Some("/tmp/a&b'c")
        );
        assert!(env.get("FLEET_PORT").is_none());
        assert_eq!(
            env.get("XDG_CONFIG_HOME").and_then(plist::Value::as_string),
            Some("/Users/test/.config")
        );
        assert!(
            env.get("USER")
                .and_then(plist::Value::as_string)
                .is_some_and(|u| !u.is_empty())
        );
        assert_eq!(
            env.get("LOGNAME").and_then(plist::Value::as_string),
            env.get("USER").and_then(plist::Value::as_string)
        );

        paths.web_port_from_env = true;
        let pinned_plist = render_launch_agent_plist(
            Path::new("/usr/local/bin/fleet"),
            &paths,
            "/opt/bin:/usr/bin",
            Path::new("/Users/test"),
            None,
        )
        .unwrap();
        let parsed_pinned = plist::Value::from_reader_xml(pinned_plist.as_bytes()).unwrap();
        let pinned_env = parsed_pinned
            .as_dictionary()
            .unwrap()
            .get("EnvironmentVariables")
            .and_then(plist::Value::as_dictionary)
            .unwrap();
        assert_eq!(
            pinned_env
                .get("FLEET_PORT")
                .and_then(plist::Value::as_string),
            Some("7420")
        );
    }

    #[test]
    fn copy_executable_atomically_creates_parent_and_sets_executable_mode() {
        let tmp = tempfile::tempdir().unwrap();
        let src = tmp.path().join("src-bin");
        let dst = tmp.path().join("nested/bin/fleet");
        fs::write(&src, b"#!/bin/sh\necho ok\n").unwrap();
        copy_executable_atomically(&src, &dst).unwrap();
        assert_eq!(fs::read(&dst).unwrap(), b"#!/bin/sh\necho ok\n");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&dst).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o755);
        }
    }

    #[test]
    fn validate_purge_target_and_remove_binary_and_data() {
        let tmp = tempfile::tempdir().unwrap();
        let fake_home = tmp.path().join("home");
        fs::create_dir_all(&fake_home).unwrap();

        assert!(validate_purge_target(Path::new("/"), &fake_home).is_err());
        assert!(validate_purge_target(&fake_home, &fake_home).is_err());
        assert!(validate_purge_target(tmp.path(), &fake_home).is_err());

        let plain_file = tmp.path().join("not-a-dir");
        fs::write(&plain_file, "x").unwrap();
        assert!(validate_purge_target(&plain_file, &fake_home).is_err());

        let unmarked = fake_home.join("unmarked-dir");
        fs::create_dir_all(&unmarked).unwrap();
        assert!(validate_purge_target(&unmarked, &fake_home).is_err());

        #[cfg(unix)]
        {
            let link = fake_home.join("fleet-link");
            std::os::unix::fs::symlink(&unmarked, &link).unwrap();
            assert!(validate_purge_target(&link, &fake_home).is_err());
        }

        let fleet_home = fake_home.join("fleet-data");
        fs::create_dir_all(&fleet_home).unwrap();
        fs::write(fleet_home.join("fleet.db"), "").unwrap();
        validate_purge_target(&fleet_home, &fake_home).unwrap();

        let bin_path = default_bin_install_path(&fake_home);
        fs::create_dir_all(bin_path.parent().unwrap()).unwrap();
        fs::write(&bin_path, b"bin").unwrap();

        let paths = FleetPaths::from_root(fleet_home.clone(), 7420);
        remove_binary_and_data(&fake_home, &paths, PurgeMode::KeepData).unwrap();
        assert!(!bin_path.exists());
        assert!(fleet_home.exists());

        remove_binary_and_data(&fake_home, &paths, PurgeMode::PurgeAll).unwrap();
        assert!(!fleet_home.exists());
    }

    #[tokio::test]
    async fn seed_default_ops_if_empty_seeds_once_and_never_resurrects_deleted_ops() {
        let tmp = tempfile::tempdir().unwrap();
        let agents_dir = tmp.path().join("agents");
        fs::create_dir_all(&agents_dir).unwrap();
        // macOS Finder dotfiles must not prevent fresh-install seeding.
        fs::write(agents_dir.join(".DS_Store"), b"").unwrap();

        assert!(
            seed_default_ops_if_empty(&agents_dir, HarnessKind::Claude)
                .await
                .unwrap()
        );
        let store = AgentStore::new(agents_dir.clone());
        let ops = store.get(&AgentId::new("ops").unwrap()).await.unwrap();
        assert_eq!(ops.meta.kind(), fleet_core::agent::AgentKind::Ops);
        assert_eq!(ops.meta.harness, HarnessKind::Claude);
        assert_eq!(ops.routines.len(), 1);
        assert_eq!(ops.routines[0].meta.name.as_str(), "patrol");
        assert_eq!(
            ops.routines[0].meta.schedule.as_deref(),
            Some("0 */4 * * *")
        );

        // Re-running is a no-op.
        assert!(
            !seed_default_ops_if_empty(&agents_dir, HarnessKind::Codex)
                .await
                .unwrap()
        );

        // Deleting ops when another agent exists does NOT resurrect ops on upgrade.
        store.delete(&AgentId::new("ops").unwrap()).await.unwrap();
        let ws = build_template_agent(
            AgentId::new("gs").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            None,
            None,
            &agents_dir,
        );
        store.create(&ws).await.unwrap();
        assert!(
            !seed_default_ops_if_empty(&agents_dir, HarnessKind::Claude)
                .await
                .unwrap()
        );
        assert!(store.get(&AgentId::new("ops").unwrap()).await.is_err());
    }
}
