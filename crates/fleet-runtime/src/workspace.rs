use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant};

use fleet_core::agent::{
    DeliveryPolicy, ResolvedWorkspaceMode, WorkspacePolicy, WorktreeToolPresence,
    resolve_workspace_mode,
};
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::is_dangerous_env_key;
use fleet_store::atomic_fs::read_file_no_symlink;
use fleet_store::secrets::sanitize_search_path;
use tokio::process::Command;
use tokio::sync::{Mutex, OwnedMutexGuard, watch};

use crate::process::ControlSignal;

const MAX_WORKTREE_ENV_BYTES: usize = 64 * 1024;
const GIT_TIMEOUT: Duration = Duration::from_secs(30);
const WORKTREE_SCRIPT_TIMEOUT: Duration = Duration::from_secs(120);

/// Active workspace lease held by a running session.
#[derive(Debug)]
pub struct WorkspaceLease {
    pub workdir: PathBuf,
    pub primary_repo: Option<PathBuf>,
    pub lane_branch: Option<String>,
    pub effective_mode: ResolvedWorkspaceMode,
    pub env: BTreeMap<String, String>,
    /// True when resuming a torn-down lane had to provision a fresh worktree directory.
    pub workdir_recreated: bool,
    _repo_lock: Option<OwnedMutexGuard<()>>,
}

/// Request parameters for acquiring a workspace lease.
#[derive(Debug, Clone, Copy)]
pub struct AcquireWorkspaceRequest<'a> {
    pub repo: Option<&'a Path>,
    pub fallback_workdir: &'a Path,
    pub policy: WorkspacePolicy,
    pub delivery: DeliveryPolicy,
    pub branch_name: &'a str,
    pub daemon_path: Option<&'a str>,
    pub lane_wait_timeout: Duration,
}

/// Request parameters for re-acquiring a workspace lease when resuming a session.
#[derive(Debug, Clone, Copy)]
pub struct ResumeWorkspaceRequest<'a> {
    pub workdir: &'a Path,
    pub primary_repo: Option<&'a Path>,
    pub lane_branch: Option<&'a str>,
    pub fallback_branch: &'a str,
    pub mode: ResolvedWorkspaceMode,
    pub daemon_path: Option<&'a str>,
    pub lane_wait_timeout: Duration,
}

/// Manages per-repo `Main` locks and `bin/worktree` lane provisioning.
#[derive(Debug, Default, Clone)]
pub struct WorkspaceManager {
    repo_locks: Arc<Mutex<HashMap<PathBuf, Arc<Mutex<()>>>>>,
}

impl WorkspaceManager {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    async fn lock_repo_cancellable(
        &self,
        repo: &Path,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Result<OwnedMutexGuard<()>> {
        let canonical = tokio::fs::canonicalize(repo)
            .await
            .unwrap_or_else(|_| repo.to_path_buf());
        let mutex = {
            let mut map = self.repo_locks.lock().await;
            Arc::clone(
                map.entry(canonical)
                    .or_insert_with(|| Arc::new(Mutex::new(()))),
            )
        };
        let acquire = mutex.lock_owned();
        tokio::pin!(acquire);
        loop {
            if matches!(*control_rx.borrow(), ControlSignal::Cancel) {
                return Err(FleetError::Cancelled(
                    "cancelled while waiting for repository lock".to_owned(),
                ));
            }
            tokio::select! {
                guard = &mut acquire => return Ok(guard),
                changed = control_rx.changed() => {
                    if changed.is_err() {
                        return Ok(acquire.await);
                    }
                }
            }
        }
    }

    /// Resolve effective workspace mode and prepare the working directory for a new session.
    pub async fn acquire(
        &self,
        req: &AcquireWorkspaceRequest<'_>,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Result<WorkspaceLease> {
        let Some(repo_path) = req.repo else {
            return Ok(WorkspaceLease {
                workdir: req.fallback_workdir.to_path_buf(),
                primary_repo: None,
                lane_branch: None,
                effective_mode: ResolvedWorkspaceMode::Readonly,
                env: BTreeMap::new(),
                workdir_recreated: false,
                _repo_lock: None,
            });
        };

        let script_exists = tokio::fs::symlink_metadata(repo_path.join("bin/worktree"))
            .await
            .is_ok_and(|m| m.file_type().is_file());
        let presence = if script_exists {
            WorktreeToolPresence::Present
        } else {
            WorktreeToolPresence::Absent
        };
        let effective = resolve_workspace_mode(req.policy, req.delivery, presence);

        match effective {
            ResolvedWorkspaceMode::Readonly => Ok(WorkspaceLease {
                workdir: repo_path.to_path_buf(),
                primary_repo: Some(repo_path.to_path_buf()),
                lane_branch: None,
                effective_mode: ResolvedWorkspaceMode::Readonly,
                env: BTreeMap::new(),
                workdir_recreated: false,
                _repo_lock: None,
            }),
            ResolvedWorkspaceMode::Main => {
                let lock = self.lock_repo_cancellable(repo_path, control_rx).await?;
                Ok(WorkspaceLease {
                    workdir: repo_path.to_path_buf(),
                    primary_repo: Some(repo_path.to_path_buf()),
                    lane_branch: None,
                    effective_mode: ResolvedWorkspaceMode::Main,
                    env: BTreeMap::new(),
                    workdir_recreated: false,
                    _repo_lock: Some(lock),
                })
            }
            ResolvedWorkspaceMode::Lane => {
                if presence == WorktreeToolPresence::Absent {
                    return Err(FleetError::Workspace(format!(
                        "agent requests workspace=lane but {}/bin/worktree does not exist",
                        repo_path.display()
                    )));
                }
                let (lane_dir, lane_env) = provision_lane_with_wait(
                    repo_path,
                    req.branch_name,
                    req.daemon_path,
                    req.lane_wait_timeout,
                    control_rx,
                )
                .await?;
                Ok(WorkspaceLease {
                    workdir: lane_dir,
                    primary_repo: Some(repo_path.to_path_buf()),
                    lane_branch: Some(req.branch_name.to_owned()),
                    effective_mode: ResolvedWorkspaceMode::Lane,
                    env: lane_env,
                    workdir_recreated: false,
                    _repo_lock: None,
                })
            }
        }
    }

    /// Re-acquire worktree env (and repo lock if `Main`) when resuming an existing session.
    /// If a previously torn-down or pruned `Lane` directory is gone, provisions a fresh lane
    /// worktree from `primary_repo` so explicit `fleet resume` continues cleanly.
    pub async fn resume_lease(
        &self,
        req: &ResumeWorkspaceRequest<'_>,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Result<WorkspaceLease> {
        if tokio::fs::metadata(req.workdir).await.is_err() {
            if req.mode == ResolvedWorkspaceMode::Lane
                && let Some(repo_path) = req.primary_repo
                && tokio::fs::symlink_metadata(repo_path.join("bin/worktree"))
                    .await
                    .is_ok_and(|m| m.file_type().is_file())
            {
                let branch = req.lane_branch.unwrap_or(req.fallback_branch);
                let (lane_dir, lane_env) = provision_lane_with_wait(
                    repo_path,
                    branch,
                    req.daemon_path,
                    req.lane_wait_timeout,
                    control_rx,
                )
                .await?;
                return Ok(WorkspaceLease {
                    workdir: lane_dir,
                    primary_repo: Some(repo_path.to_path_buf()),
                    lane_branch: Some(branch.to_owned()),
                    effective_mode: ResolvedWorkspaceMode::Lane,
                    env: lane_env,
                    workdir_recreated: true,
                    _repo_lock: None,
                });
            }
            return Err(FleetError::Workspace(format!(
                "session workdir '{}' no longer exists; cannot resume",
                req.workdir.display()
            )));
        }
        let env = if req.mode == ResolvedWorkspaceMode::Lane {
            let dir = req.workdir.to_path_buf();
            let primary = req.primary_repo.map(Path::to_path_buf);
            tokio::task::spawn_blocking(move || {
                load_verified_worktree_env(&dir, primary.as_deref())
            })
            .await
            .map_err(|e| FleetError::Internal(format!("blocking worktree env load: {e}")))??
        } else {
            BTreeMap::new()
        };
        let lock = if req.mode == ResolvedWorkspaceMode::Main {
            let target = req.primary_repo.unwrap_or(req.workdir);
            Some(self.lock_repo_cancellable(target, control_rx).await?)
        } else {
            None
        };
        Ok(WorkspaceLease {
            workdir: req.workdir.to_path_buf(),
            primary_repo: req.primary_repo.map(Path::to_path_buf),
            lane_branch: req.lane_branch.map(str::to_owned),
            effective_mode: req.mode,
            env,
            workdir_recreated: false,
            _repo_lock: lock,
        })
    }

    /// Tear down a lane if the worktree has no dirty files and no commits beyond main.
    pub async fn teardown_lane_if_unchanged(
        &self,
        primary_repo: &Path,
        lane_dir: &Path,
        branch_name: &str,
        daemon_path: Option<&str>,
    ) -> Result<bool> {
        if tokio::fs::metadata(lane_dir).await.is_err() {
            return Ok(false);
        }
        if !worktree_is_unchanged(primary_repo, lane_dir, daemon_path).await? {
            return Ok(false);
        }
        teardown_lane(primary_repo, branch_name, daemon_path).await?;
        Ok(true)
    }

    pub async fn prune_merged_lanes(
        &self,
        primary_repo: &Path,
        daemon_path: Option<&str>,
    ) -> Result<()> {
        let script = primary_repo.join("bin/worktree");
        if tokio::fs::symlink_metadata(&script).await.is_err() {
            return Ok(());
        }
        verify_worktree_script(&script)?;
        let mut cmd = build_clean_subprocess(&script, primary_repo, daemon_path);
        cmd.args(["teardown", "--prune-merged"]);
        let output = tokio::time::timeout(WORKTREE_SCRIPT_TIMEOUT, cmd.output())
            .await
            .map_err(|_| {
                FleetError::Workspace("bin/worktree teardown --prune-merged timed out".to_owned())
            })?
            .map_err(|e| FleetError::io("running bin/worktree teardown --prune-merged", e))?;
        if !output.status.success() {
            let stderr = String::from_utf8_lossy(&output.stderr);
            tracing::warn!(
                repo = %primary_repo.display(),
                stderr = %stderr.trim(),
                "bin/worktree teardown --prune-merged returned non-zero"
            );
        }
        Ok(())
    }
}

enum LaneAttempt {
    Ready(PathBuf, BTreeMap<String, String>),
    AllLanesBusy(String),
}

fn verify_worktree_script(script: &Path) -> Result<()> {
    let meta = std::fs::symlink_metadata(script)
        .map_err(|e| FleetError::io(format!("stat {}", script.display()), e))?;
    if meta.file_type().is_symlink() || !meta.file_type().is_file() {
        return Err(FleetError::Forbidden(format!(
            "refusing to execute non-regular or symlinked worktree script {}",
            script.display()
        )));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::{MetadataExt, PermissionsExt};
        if (meta.permissions().mode() & 0o002) != 0 {
            return Err(FleetError::Forbidden(format!(
                "refusing to execute world-writable worktree script {}",
                script.display()
            )));
        }
        let my_uid = nix::unistd::geteuid().as_raw();
        if meta.uid() != my_uid {
            return Err(FleetError::Forbidden(format!(
                "refusing to execute worktree script {} owned by uid {} (expected {})",
                script.display(),
                meta.uid(),
                my_uid
            )));
        }
    }
    Ok(())
}

fn build_clean_subprocess(
    program: impl AsRef<std::ffi::OsStr>,
    workdir: &Path,
    daemon_path: Option<&str>,
) -> Command {
    let mut cmd = Command::new(program);
    cmd.env_clear().kill_on_drop(true).current_dir(workdir);
    for key in ["HOME", "LANG", "TERM", "TMPDIR"] {
        if let Ok(val) = std::env::var(key) {
            cmd.env(key, val);
        }
    }
    if let Some(user) = crate::process::current_os_username() {
        cmd.env("USER", &user);
        cmd.env("LOGNAME", &user);
    }
    let raw_path = daemon_path
        .map(str::to_owned)
        .or_else(|| std::env::var("PATH").ok())
        .unwrap_or_else(|| "/usr/bin:/bin".to_owned());
    let safe_path = sanitize_search_path(&raw_path);
    cmd.env(
        "PATH",
        if safe_path.is_empty() {
            "/usr/bin:/bin"
        } else {
            &safe_path
        },
    );
    cmd
}

async fn provision_lane_with_wait(
    primary_repo: &Path,
    branch_name: &str,
    daemon_path: Option<&str>,
    max_wait: Duration,
    control_rx: &mut watch::Receiver<ControlSignal>,
) -> Result<(PathBuf, BTreeMap<String, String>)> {
    let deadline = Instant::now() + max_wait;
    loop {
        if matches!(*control_rx.borrow(), ControlSignal::Cancel) {
            return Err(FleetError::Cancelled(
                "cancelled while waiting for a free worktree lane".to_owned(),
            ));
        }
        match try_provision_lane(primary_repo, branch_name, daemon_path).await? {
            LaneAttempt::Ready(dir, env) => return Ok((dir, env)),
            LaneAttempt::AllLanesBusy(detail) => {
                if Instant::now() >= deadline {
                    return Err(FleetError::Workspace(format!(
                        "timed out waiting for a free worktree lane in {}: {detail}",
                        primary_repo.display()
                    )));
                }
                let sleep = tokio::time::sleep(Duration::from_secs(5));
                tokio::select! {
                    () = sleep => {}
                    _ = control_rx.changed() => {}
                }
            }
        }
    }
}

async fn try_provision_lane(
    primary_repo: &Path,
    branch_name: &str,
    daemon_path: Option<&str>,
) -> Result<LaneAttempt> {
    let script = primary_repo.join("bin/worktree");
    verify_worktree_script(&script)?;
    let mut cmd = build_clean_subprocess(&script, primary_repo, daemon_path);
    cmd.args(["next", branch_name]);
    let output = tokio::time::timeout(WORKTREE_SCRIPT_TIMEOUT, cmd.output())
        .await
        .map_err(|_| FleetError::Workspace(format!("bin/worktree next {branch_name} timed out")))?
        .map_err(|e| {
            FleetError::io(
                format!("spawning {} next {branch_name}", script.display()),
                e,
            )
        })?;

    if !output.status.success() {
        let code = output.status.code().unwrap_or(-1);
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        return if code == 75 {
            Ok(LaneAttempt::AllLanesBusy(stderr))
        } else {
            Err(FleetError::Workspace(format!(
                "bin/worktree next {branch_name} failed (exit {code}): {stderr}"
            )))
        };
    }

    let lane_dir = parse_lane_dir(&String::from_utf8_lossy(&output.stdout)).await?;
    let dir_clone = lane_dir.clone();
    let repo_clone = primary_repo.to_path_buf();
    let env = tokio::task::spawn_blocking(move || {
        load_verified_worktree_env(&dir_clone, Some(&repo_clone))
    })
    .await
    .map_err(|e| FleetError::Internal(format!("blocking worktree env load: {e}")))??;
    Ok(LaneAttempt::Ready(lane_dir, env))
}

async fn parse_lane_dir(stdout: &str) -> Result<PathBuf> {
    let lane_path_str = stdout
        .lines()
        .rev()
        .find(|line| !line.trim().is_empty())
        .map(str::trim)
        .ok_or_else(|| {
            FleetError::Workspace("bin/worktree next produced empty stdout".to_owned())
        })?;
    let lane_dir = PathBuf::from(lane_path_str);
    if !lane_dir.is_absolute() || lane_dir == Path::new("/") {
        return Err(FleetError::Workspace(format!(
            "bin/worktree next printed invalid lane path '{}'",
            lane_dir.display()
        )));
    }
    let meta = tokio::fs::metadata(&lane_dir).await.map_err(|_| {
        FleetError::Workspace(format!(
            "bin/worktree next printed '{}' which is not an existing directory",
            lane_dir.display()
        ))
    })?;
    if !meta.is_dir() {
        return Err(FleetError::Workspace(format!(
            "bin/worktree next printed '{}' which is not a directory",
            lane_dir.display()
        )));
    }
    Ok(lane_dir)
}

async fn teardown_lane(
    primary_repo: &Path,
    branch_name: &str,
    daemon_path: Option<&str>,
) -> Result<()> {
    let script = primary_repo.join("bin/worktree");
    verify_worktree_script(&script)?;
    let mut cmd = build_clean_subprocess(&script, primary_repo, daemon_path);
    cmd.args(["teardown", branch_name]);
    let output = tokio::time::timeout(WORKTREE_SCRIPT_TIMEOUT, cmd.output())
        .await
        .map_err(|_| {
            FleetError::Workspace(format!("bin/worktree teardown {branch_name} timed out"))
        })?
        .map_err(|e| FleetError::io(format!("running bin/worktree teardown {branch_name}"), e))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr).trim().to_owned();
        return Err(FleetError::Workspace(format!(
            "bin/worktree teardown {branch_name} failed: {stderr}"
        )));
    }
    Ok(())
}

async fn run_git(
    lane_dir: &Path,
    args: &[&str],
    daemon_path: Option<&str>,
) -> Result<std::process::Output> {
    let mut cmd = build_clean_subprocess("git", lane_dir, daemon_path);
    cmd.env("GIT_CONFIG_NOSYSTEM", "1")
        .args([
            "-c",
            "core.fsmonitor=false",
            "-c",
            "core.hooksPath=/dev/null",
            "-c",
            "core.sshCommand=/bin/false",
            "-c",
            "protocol.ext.allow=never",
        ])
        .args(args);
    tokio::time::timeout(GIT_TIMEOUT, cmd.output())
        .await
        .map_err(|_| FleetError::Workspace("git inspection in lane timed out".to_owned()))?
        .map_err(|e| FleetError::io("running git in lane", e))
}

async fn worktree_is_unchanged(
    primary_repo: &Path,
    lane_dir: &Path,
    daemon_path: Option<&str>,
) -> Result<bool> {
    // Refuse to run git inside a worktree whose `.git` file was tampered to point outside
    // the primary repo's `.git/worktrees/` metadata directory.
    let lane_clone = lane_dir.to_path_buf();
    let repo_clone = primary_repo.to_path_buf();
    let gitdir_valid = tokio::task::spawn_blocking(move || {
        resolve_verified_linked_gitdir(&lane_clone, Some(&repo_clone)).is_ok()
    })
    .await
    .unwrap_or(false);
    if !gitdir_valid {
        tracing::warn!(
            lane = %lane_dir.display(),
            repo = %primary_repo.display(),
            "refusing git inspection on lane with unverified .git gitdir pointer"
        );
        return Ok(false);
    }

    if !worktree_status_clean(lane_dir, daemon_path).await? {
        return Ok(false);
    }
    Ok(commits_ahead_of_default_branch(lane_dir, daemon_path).await == Some(0))
}

async fn commits_ahead_of_default_branch(
    lane_dir: &Path,
    daemon_path: Option<&str>,
) -> Option<u64> {
    let mut candidates = Vec::with_capacity(4);
    if let Ok(out) = run_git(
        lane_dir,
        &["symbolic-ref", "--short", "refs/remotes/origin/HEAD"],
        daemon_path,
    )
    .await
        && out.status.success()
    {
        let head = String::from_utf8_lossy(&out.stdout).trim().to_owned();
        if !head.is_empty() && !head.starts_with('-') {
            candidates.push(head);
        }
    }
    candidates.extend(["origin/main", "main", "master"].map(str::to_owned));
    for base in candidates {
        if base.starts_with('-') {
            continue;
        }
        let range = format!("{base}..HEAD");
        if let Ok(out) = run_git(
            lane_dir,
            &["rev-list", "--count", "--end-of-options", &range],
            daemon_path,
        )
        .await
            && out.status.success()
        {
            return String::from_utf8_lossy(&out.stdout).trim().parse().ok();
        }
    }
    None
}

async fn worktree_status_clean(lane_dir: &Path, daemon_path: Option<&str>) -> Result<bool> {
    let status_out = run_git(lane_dir, &["status", "--porcelain"], daemon_path).await?;
    if !status_out.status.success() {
        return Ok(false);
    }
    let has_dirty = String::from_utf8_lossy(&status_out.stdout)
        .lines()
        .map(str::trim)
        .any(|t| !t.is_empty() && t != "?? worktree.env");
    Ok(!has_dirty)
}

pub(crate) fn load_verified_worktree_env(
    worktree_dir: &Path,
    primary_repo: Option<&Path>,
) -> Result<BTreeMap<String, String>> {
    let env_file = worktree_dir.join("worktree.env");
    let Some(content) = read_file_no_symlink(&env_file, MAX_WORKTREE_ENV_BYTES)? else {
        return Ok(BTreeMap::new());
    };

    let gitdir = resolve_verified_linked_gitdir(worktree_dir, primary_repo)?;
    let trusted = gitdir.join("worktree.env");
    let Some(expected) = read_file_no_symlink(&trusted, MAX_WORKTREE_ENV_BYTES)? else {
        return Err(FleetError::Workspace(format!(
            "refusing to load {}: trusted gitdir copy {} is missing",
            env_file.display(),
            trusted.display()
        )));
    };
    if content != expected {
        return Err(FleetError::Workspace(format!(
            "refusing to load {}: contents differ from trusted gitdir copy {}",
            env_file.display(),
            trusted.display()
        )));
    }

    Ok(parse_env_file(&content))
}

fn resolve_verified_linked_gitdir(
    worktree_dir: &Path,
    primary_repo: Option<&Path>,
) -> Result<PathBuf> {
    let dot_git = worktree_dir.join(".git");
    let raw = read_file_no_symlink(&dot_git, 4_096)?.ok_or_else(|| {
        FleetError::Workspace(format!(
            "worktree {} is missing linked .git file",
            worktree_dir.display()
        ))
    })?;
    let target = raw
        .trim()
        .strip_prefix("gitdir:")
        .map(str::trim)
        .ok_or_else(|| {
            FleetError::Workspace(format!(
                "worktree {} has invalid .git gitdir pointer",
                worktree_dir.display()
            ))
        })?;
    let raw_path = PathBuf::from(target);
    let resolved = if raw_path.is_absolute() {
        raw_path
    } else {
        worktree_dir.join(raw_path)
    };
    let canonical_gitdir = std::fs::canonicalize(&resolved).map_err(|e| {
        FleetError::Workspace(format!(
            "failed to resolve linked gitdir '{}': {e}",
            resolved.display()
        ))
    })?;

    if let Some(repo) = primary_repo {
        let expected_root = std::fs::canonicalize(repo.join(".git/worktrees")).map_err(|e| {
            FleetError::Workspace(format!(
                "primary repo {} has no .git/worktrees directory: {e}",
                repo.display()
            ))
        })?;
        if !canonical_gitdir.starts_with(&expected_root) || canonical_gitdir == expected_root {
            return Err(FleetError::Workspace(format!(
                "refusing worktree {}: gitdir {} escapes {}",
                worktree_dir.display(),
                canonical_gitdir.display(),
                expected_root.display()
            )));
        }
    }

    Ok(canonical_gitdir)
}

pub(crate) fn parse_env_file(content: &str) -> BTreeMap<String, String> {
    let mut map = BTreeMap::new();
    for raw_line in content.lines() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let line = line.strip_prefix("export ").map_or(line, str::trim_start);
        let Some((key, raw_val)) = line.split_once('=') else {
            continue;
        };
        let key = key.trim();
        if key.is_empty()
            || !key.chars().all(|c| c.is_ascii_alphanumeric() || c == '_')
            || is_dangerous_env_key(key)
        {
            continue;
        }
        map.insert(key.to_owned(), unquote_env_value(raw_val.trim()));
    }
    map
}

fn unquote_env_value(val: &str) -> String {
    if val.len() >= 2 && val.starts_with('\'') && val.ends_with('\'') {
        val[1..val.len() - 1].replace("'\\''", "'")
    } else if val.len() >= 2 && val.starts_with('"') && val.ends_with('"') {
        val[1..val.len() - 1]
            .replace("\\\"", "\"")
            .replace("\\\\", "\\")
    } else {
        val.to_owned()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_tampered_unanchored_or_symlinked_worktree_env() {
        let tmp = tempfile::tempdir().unwrap();
        let primary = tmp.path().join("repo");
        let gitdir = primary.join(".git/worktrees/lane-0");
        let worktree = tmp.path().join("lane-0");
        std::fs::create_dir_all(&gitdir).unwrap();
        std::fs::create_dir_all(&worktree).unwrap();
        std::fs::write(
            worktree.join(".git"),
            format!("gitdir: {}\n", gitdir.display()),
        )
        .unwrap();

        // Missing trusted gitdir copy fails closed.
        std::fs::write(worktree.join("worktree.env"), "PORT=3101\n").unwrap();
        assert!(load_verified_worktree_env(&worktree, Some(&primary)).is_err());

        // Matching trusted copy succeeds.
        std::fs::write(gitdir.join("worktree.env"), "PORT=3101\n").unwrap();
        let env = load_verified_worktree_env(&worktree, Some(&primary)).unwrap();
        assert_eq!(env.get("PORT").map(String::as_str), Some("3101"));

        // Tampered worktree copy fails closed.
        std::fs::write(worktree.join("worktree.env"), "PORT=9999\n").unwrap();
        assert!(load_verified_worktree_env(&worktree, Some(&primary)).is_err());

        // Tampered `.git` pointing outside primary repo `.git/worktrees` fails closed even if contents match.
        let evil_gitdir = tmp.path().join("evil-gitdir");
        std::fs::create_dir_all(&evil_gitdir).unwrap();
        std::fs::write(evil_gitdir.join("worktree.env"), "PORT=9999\n").unwrap();
        std::fs::write(
            worktree.join(".git"),
            format!("gitdir: {}\n", evil_gitdir.display()),
        )
        .unwrap();
        assert!(load_verified_worktree_env(&worktree, Some(&primary)).is_err());
    }

    #[test]
    fn parses_env_file_with_quotes_exports_and_rejects_dangerous_keys() {
        let env = parse_env_file(
            "# comment\n\
             export PORT='3101'\n\
             SINGLE='it'\\''s ok'\n\
             DOUBLE=\"a \\\"b\\\" \\\\c\"\n\
             PLAIN=value\n\
             BAD-KEY=ignored\n\
             LD_PRELOAD=/tmp/evil.so\n\
             DYLD_INSERT_LIBRARIES=/tmp/evil.dylib\n\
             BASH_ENV=/tmp/evil.sh\n\
             NOEQUALS\n",
        );
        assert_eq!(env.get("PORT").map(String::as_str), Some("3101"));
        assert_eq!(env.get("SINGLE").map(String::as_str), Some("it's ok"));
        assert_eq!(env.get("DOUBLE").map(String::as_str), Some("a \"b\" \\c"));
        assert_eq!(env.get("PLAIN").map(String::as_str), Some("value"));
        assert!(!env.contains_key("BAD-KEY"));
        assert!(!env.contains_key("LD_PRELOAD"));
        assert!(!env.contains_key("DYLD_INSERT_LIBRARIES"));
        assert!(!env.contains_key("BASH_ENV"));
    }

    #[tokio::test]
    async fn provision_lane_wait_exits_promptly_on_cancel_and_acquires_lane() {
        use std::os::unix::fs::PermissionsExt;

        let tmp = tempfile::tempdir().unwrap();
        let bin_dir = tmp.path().join("bin");
        let lane_dir = tmp.path().join("lane-0");
        std::fs::create_dir_all(&bin_dir).unwrap();
        std::fs::create_dir_all(&lane_dir).unwrap();

        let script = bin_dir.join("worktree");
        std::fs::write(&script, "#!/bin/sh\nexit 75\n").unwrap();
        std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755)).unwrap();

        let (tx, mut rx) = watch::channel(ControlSignal::Running);
        let cancel_handle = tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(20)).await;
            let _ = tx.send(ControlSignal::Cancel);
        });
        let err = provision_lane_with_wait(
            tmp.path(),
            "fleet/test",
            None,
            Duration::from_secs(30),
            &mut rx,
        )
        .await
        .unwrap_err();
        cancel_handle.await.unwrap();
        assert!(matches!(err, FleetError::Cancelled(_)));

        // Now make bin/worktree return the lane path cleanly.
        std::fs::write(
            &script,
            format!("#!/bin/sh\necho \"{}\"\n", lane_dir.display()),
        )
        .unwrap();
        let (_tx2, mut rx2) = watch::channel(ControlSignal::Running);
        let mgr = WorkspaceManager::new();
        let lease = mgr
            .acquire(
                &AcquireWorkspaceRequest {
                    repo: Some(tmp.path()),
                    fallback_workdir: tmp.path(),
                    policy: fleet_core::agent::WorkspacePolicy::Auto,
                    delivery: fleet_core::agent::DeliveryPolicy::Pr,
                    branch_name: "fleet/test",
                    daemon_path: None,
                    lane_wait_timeout: Duration::from_secs(5),
                },
                &mut rx2,
            )
            .await
            .unwrap();
        assert_eq!(lease.effective_mode, ResolvedWorkspaceMode::Lane);
        assert_eq!(lease.workdir, lane_dir);
    }

    #[tokio::test]
    async fn prune_merged_lanes_handles_missing_success_and_nonzero_exit() {
        let tmp = tempfile::tempdir().unwrap();
        let mgr = WorkspaceManager::new();
        mgr.prune_merged_lanes(tmp.path(), None).await.unwrap();

        let bin_dir = tmp.path().join("bin");
        std::fs::create_dir_all(&bin_dir).unwrap();
        let script = bin_dir.join("worktree");
        let marker = tmp.path().join("pruned.txt");
        std::fs::write(
            &script,
            format!("#!/bin/sh\necho \"$*\" > \"{}\"\n", marker.display()),
        )
        .unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mut perms = std::fs::metadata(&script).unwrap().permissions();
            perms.set_mode(0o755);
            std::fs::set_permissions(&script, perms).unwrap();
        }
        mgr.prune_merged_lanes(tmp.path(), None).await.unwrap();
        assert_eq!(
            std::fs::read_to_string(&marker).unwrap().trim(),
            "teardown --prune-merged"
        );

        std::fs::write(&script, "#!/bin/sh\necho boom >&2\nexit 1\n").unwrap();
        mgr.prune_merged_lanes(tmp.path(), None).await.unwrap();
    }
}
