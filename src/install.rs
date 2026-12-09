use std::fs;
use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result};
use tokio::process::Command;

use crate::config::{FleetConfig, FleetPaths};
use crate::ipc::{DoctorCheckItem, IpcPayload, IpcRequest, send_request};
use crate::skills;

const LAUNCHD_LABEL: &str = "com.fleet.daemon";

/// Whether `doctor` should print full daemon PATH or a compact summary.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DoctorVerbosity {
    Compact,
    Verbose,
}

/// Whether `uninstall` should also delete `$FLEET_HOME` (DB, config, secrets, logs).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PurgeMode {
    KeepData,
    PurgeAll,
}

/// Whether `install` should skip loading the macOS LaunchAgent (useful for dry tests).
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

/// Render the macOS user LaunchAgent plist for `fleet daemon`.
#[must_use]
pub fn render_launch_agent_plist(
    bin_path: &Path,
    paths: &FleetPaths,
    captured_path: &str,
    home: &Path,
    xdg_config_home: Option<&str>,
) -> String {
    let stdout_log = paths.home.join("daemon.stdout.log");
    let stderr_log = paths.home.join("daemon.stderr.log");
    let xdg_entry = xdg_config_home
        .map(|v| {
            format!(
                "\n        <key>XDG_CONFIG_HOME</key>\n        <string>{}</string>",
                xml_escape(v)
            )
        })
        .unwrap_or_default();
    format!(
        r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>{LAUNCHD_LABEL}</string>
    <key>LimitLoadToSessionType</key>
    <string>Aqua</string>
    <key>ProgramArguments</key>
    <array>
        <string>{}</string>
        <string>daemon</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>HOME</key>
        <string>{}</string>{}
        <key>PATH</key>
        <string>{}</string>
        <key>FLEET_HOME</key>
        <string>{}</string>
        <key>FLEET_SOCKET</key>
        <string>{}</string>
        <key>FLEET_PORT</key>
        <string>{}</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>{}</string>
    <key>StandardErrorPath</key>
    <string>{}</string>
</dict>
</plist>
"#,
        xml_escape(&bin_path.display().to_string()),
        xml_escape(&home.display().to_string()),
        xdg_entry,
        xml_escape(captured_path),
        xml_escape(&paths.home.display().to_string()),
        xml_escape(&paths.socket_path.display().to_string()),
        paths.web_port,
        xml_escape(&stdout_log.display().to_string()),
        xml_escape(&stderr_log.display().to_string()),
    )
}

/// Install the `fleet` binary, initialize `config.toml` with the user's current PATH,
/// register the macOS user LaunchAgent, and install embedded agent skills.
pub async fn run_install(paths: &FleetPaths, service_mode: ServiceMode) -> Result<()> {
    let home = dirs::home_dir().context("could not resolve home directory")?;
    paths.ensure_dirs()?;

    // 1. Install binary into ~/.local/bin/fleet.
    let current_exe = std::env::current_exe().context("resolving current fleet executable")?;
    let bin_dest = default_bin_install_path(&home);
    if let Some(parent) = bin_dest.parent() {
        fs::create_dir_all(parent)?;
    }
    let same_file = fs::canonicalize(&current_exe).ok() == fs::canonicalize(&bin_dest).ok();
    if !same_file {
        // Atomic replace via temp copy so running binaries aren't corrupted on macOS.
        let tmp_dest = bin_dest.with_extension("tmp");
        fs::copy(&current_exe, &tmp_dest)
            .with_context(|| format!("copying binary to {}", tmp_dest.display()))?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(&tmp_dest, fs::Permissions::from_mode(0o755))?;
        }
        fs::rename(&tmp_dest, &bin_dest)
            .with_context(|| format!("installing binary to {}", bin_dest.display()))?;
        println!("Installed binary: {}", bin_dest.display());
    } else {
        println!("Binary already installed at {}", bin_dest.display());
    }

    // 2. Capture user's current PATH into config.toml so LaunchAgent sees claude/codex/agy/mise/cargo.
    let captured_path = std::env::var("PATH").unwrap_or_else(|_| {
        "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin".to_owned()
    });
    let mut cfg = FleetConfig::load(&paths.config_file)?;
    cfg.daemon_path = Some(captured_path.clone());
    cfg.save(&paths.config_file)?;
    println!("Updated config:   {}", paths.config_file.display());

    // 2b. Mirror any `op://` 1Password references in secrets.toml into macOS Login Keychain
    //     so the headless LaunchAgent can read them without storing plaintext on disk.
    if cfg!(target_os = "macos") {
        let secrets = crate::config::SecretsStore::load(&paths.secrets_file)?;
        match secrets.sync_op_to_keychain(Some(&captured_path)) {
            Ok(synced) if !synced.is_empty() => {
                println!(
                    "Synced 1Password secrets to Keychain: {}",
                    synced.join(", ")
                );
            }
            Ok(_) => {}
            Err(err) => {
                eprintln!("Warning: could not sync 1Password secrets to Keychain: {err}");
            }
        }
    }

    // 3. Install/update embedded agent skills.
    let skill_dirs = skills::detect_skill_dirs(&home);
    for dir in &skill_dirs {
        let added = skills::install_into(dir)?;
        if !added.is_empty() {
            println!("Installed skills ({}) into {}", added.join(", "), dir.display());
        }
    }

    // 4. Write and load user LaunchAgent on macOS.
    if service_mode == ServiceMode::LoadLaunchAgent && cfg!(target_os = "macos") {
        let plist_path = launch_agent_plist_path(&home);
        if let Some(parent) = plist_path.parent() {
            fs::create_dir_all(parent)?;
        }
        let xdg_config_home = std::env::var("XDG_CONFIG_HOME").ok();
        let plist = render_launch_agent_plist(
            &bin_dest,
            paths,
            &captured_path,
            &home,
            xdg_config_home.as_deref(),
        );
        fs::write(&plist_path, plist)
            .with_context(|| format!("writing {}", plist_path.display()))?;
        println!("Wrote LaunchAgent: {}", plist_path.display());

        let uid = nix::unistd::Uid::current().as_raw();
        let domain = format!("gui/{uid}");
        // Unload any prior instance first (ignore failure if not loaded).
        let _ = Command::new("launchctl")
            .args(["bootout", &domain, &plist_path.display().to_string()])
            .output()
            .await;

        let out = Command::new("launchctl")
            .args(["bootstrap", &domain, &plist_path.display().to_string()])
            .output()
            .await
            .context("running launchctl bootstrap")?;
        if !out.status.success() {
            let stderr = String::from_utf8_lossy(&out.stderr);
            anyhow::bail!("launchctl bootstrap failed: {}", stderr.trim());
        }
        println!("Started LaunchAgent: {LAUNCHD_LABEL}");
        wait_for_daemon_ready(paths).await?;
    }

    println!(
        "Dashboard URL:    http://{}:{}",
        cfg.bind_host,
        cfg.web_port.unwrap_or(paths.web_port)
    );
    Ok(())
}

/// Restart the installed macOS LaunchAgent and wait until the daemon responds to Ping.
pub async fn run_restart(paths: &FleetPaths) -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        let home = dirs::home_dir().context("could not resolve home directory")?;
        let plist_path = launch_agent_plist_path(&home);
        if !plist_path.exists() {
            anyhow::bail!(
                "LaunchAgent not installed at {} (run `fleet install` first)",
                plist_path.display()
            );
        }
        let uid = nix::unistd::Uid::current().as_raw();
        let target = format!("gui/{uid}/{LAUNCHD_LABEL}");
        let out = Command::new("launchctl")
            .args(["kickstart", "-k", &target])
            .output()
            .await
            .context("running launchctl kickstart")?;
        if !out.status.success() {
            let stderr = String::from_utf8_lossy(&out.stderr);
            anyhow::bail!("launchctl kickstart failed: {}", stderr.trim());
        }
        wait_for_daemon_ready(paths).await?;
        println!("Restarted {LAUNCHD_LABEL} (ready).");
        Ok(())
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = paths;
        anyhow::bail!("`fleet restart` manages the macOS LaunchAgent; restart your service manager directly")
    }
}

async fn wait_for_daemon_ready(paths: &FleetPaths) -> Result<()> {
    for _ in 0..40 {
        if send_request(&paths.socket_path, None, IpcRequest::Ping)
            .await
            .is_ok()
        {
            return Ok(());
        }
        tokio::time::sleep(Duration::from_millis(125)).await;
    }
    anyhow::bail!(
        "daemon did not respond at {} within 5s; inspect {}/daemon.stderr.log",
        paths.socket_path.display(),
        paths.home.display()
    )
}

/// Uninstall LaunchAgent, skills, installed binary, and optionally `$FLEET_HOME`.
pub async fn run_uninstall(paths: &FleetPaths, purge: PurgeMode) -> Result<()> {
    let home = dirs::home_dir().context("could not resolve home directory")?;

    if cfg!(target_os = "macos") {
        let plist_path = launch_agent_plist_path(&home);
        if plist_path.exists() {
            let uid = nix::unistd::Uid::current().as_raw();
            let domain = format!("gui/{uid}");
            let _ = Command::new("launchctl")
                .args(["bootout", &domain, &plist_path.display().to_string()])
                .output()
                .await;
            fs::remove_file(&plist_path)
                .with_context(|| format!("removing {}", plist_path.display()))?;
            println!("Removed LaunchAgent: {}", plist_path.display());
        }
    }

    for dir in skills::detect_skill_dirs(&home) {
        let removed = skills::uninstall_from(&dir)?;
        if !removed.is_empty() {
            println!("Removed skills ({}) from {}", removed.join(", "), dir.display());
        }
    }

    let bin_dest = default_bin_install_path(&home);
    if bin_dest.exists() {
        fs::remove_file(&bin_dest)
            .with_context(|| format!("removing {}", bin_dest.display()))?;
        println!("Removed binary:   {}", bin_dest.display());
    }

    if purge == PurgeMode::PurgeAll && paths.home.exists() {
        fs::remove_dir_all(&paths.home)
            .with_context(|| format!("purging {}", paths.home.display()))?;
        println!("Purged data dir:  {}", paths.home.display());
    } else {
        println!(
            "Preserved data dir: {} (pass --purge to delete DB, config, and logs)",
            paths.home.display()
        );
    }

    Ok(())
}

/// Run end-to-end health checks across local install, skills, and the running daemon's environment.
pub async fn run_doctor(
    paths: &FleetPaths,
    verbosity: DoctorVerbosity,
) -> Result<Vec<DoctorCheckItem>> {
    let home = dirs::home_dir().context("could not resolve home directory")?;
    let mut items = Vec::new();

    // Check skills freshness.
    let skill_dirs = skills::detect_skill_dirs(&home);
    if skill_dirs.is_empty() {
        items.push(DoctorCheckItem {
            name: "skills".to_owned(),
            ok: true,
            detail: "no agent skill directories detected under ~".to_owned(),
        });
    } else {
        for dir in skill_dirs {
            let current = skills::is_current(&dir);
            items.push(DoctorCheckItem {
                name: format!("skills:{}", dir.display()),
                ok: current,
                detail: if current {
                    "up to date".to_owned()
                } else {
                    "outdated or missing (run `fleet skills`)".to_owned()
                },
            });
        }
    }

    // Check daemon connectivity + daemon-side PATH/harnesses/hallpass/telegram.
    match send_request(&paths.socket_path, None, IpcRequest::DaemonDoctor).await {
        Ok(IpcPayload::Doctor { path, checks }) => {
            items.push(DoctorCheckItem {
                name: "daemon".to_owned(),
                ok: true,
                detail: format!("connected at {}", paths.socket_path.display()),
            });
            let path_detail = match verbosity {
                DoctorVerbosity::Verbose => path.clone(),
                DoctorVerbosity::Compact => {
                    let count = path.split(':').filter(|p| !p.is_empty()).count();
                    format!("{count} entries captured (pass --verbose to print)")
                }
            };
            items.push(DoctorCheckItem {
                name: "daemon:PATH".to_owned(),
                ok: !path.is_empty(),
                detail: path_detail,
            });
            items.extend(checks);
        }
        Ok(_) => items.push(DoctorCheckItem {
            name: "daemon".to_owned(),
            ok: false,
            detail: "unexpected response from daemon".to_owned(),
        }),
        Err(err) => items.push(DoctorCheckItem {
            name: "daemon".to_owned(),
            ok: false,
            detail: err.to_string(),
        }),
    }

    Ok(items)
}

fn xml_escape(input: &str) -> String {
    input
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
}
