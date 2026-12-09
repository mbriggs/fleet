use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant};

use anyhow::{Context, Result, bail};
use tokio::process::Command;
use tokio::sync::{Mutex, OwnedMutexGuard, watch};

use crate::domain::{DeliveryPolicy, ResolvedWorkspaceMode, WorkspacePolicy};
use crate::process::ControlSignal;

/// Active workspace lease held by a running job.
#[derive(Debug)]
pub struct WorkspaceLease {
    pub workdir: PathBuf,
    pub primary_repo: Option<PathBuf>,
    pub lane_branch: Option<String>,
    pub effective_mode: ResolvedWorkspaceMode,
    pub env: BTreeMap<String, String>,
    /// Held for `ResolvedWorkspaceMode::Main` to serialize direct-to-main jobs per repo.
    _repo_lock: Option<OwnedMutexGuard<()>>,
}

/// Parameters for acquiring a run workspace.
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

/// Manages repo locks and `bin/worktree` lane provisioning.
#[derive(Debug, Default, Clone)]
pub struct WorkspaceManager {
    repo_locks: Arc<Mutex<HashMap<PathBuf, Arc<Mutex<()>>>>>,
}

impl WorkspaceManager {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    async fn lock_repo(&self, repo: &Path) -> OwnedMutexGuard<()> {
        let canonical = fs::canonicalize(repo).unwrap_or_else(|_| repo.to_path_buf());
        let mutex = {
            let mut map = self.repo_locks.lock().await;
            Arc::clone(
                map.entry(canonical)
                    .or_insert_with(|| Arc::new(Mutex::new(()))),
            )
        };
        mutex.lock_owned().await
    }

    /// Resolve effective workspace mode and prepare the working directory for a new run.
    /// If all `bin/worktree` lanes are busy (exit 75), waits up to `lane_wait_timeout` while
    /// honoring cancellation instead of failing immediately.
    pub async fn acquire(
        &self,
        req: &AcquireWorkspaceRequest<'_>,
        control_rx: &mut watch::Receiver<ControlSignal>,
    ) -> Result<WorkspaceLease> {
        let AcquireWorkspaceRequest {
            repo,
            fallback_workdir,
            policy,
            delivery,
            branch_name,
            daemon_path,
            lane_wait_timeout,
        } = *req;
        let Some(repo_path) = repo else {
            return Ok(WorkspaceLease {
                workdir: fallback_workdir.to_path_buf(),
                primary_repo: None,
                lane_branch: None,
                effective_mode: ResolvedWorkspaceMode::Readonly,
                env: BTreeMap::new(),
                _repo_lock: None,
            });
        };

        let presence = if repo_path.join("bin/worktree").is_file() {
            WorktreeScriptPresence::Present
        } else {
            WorktreeScriptPresence::Absent
        };
        let effective = resolve_workspace_mode(policy, delivery, presence);

        match effective {
            ResolvedWorkspaceMode::Readonly => Ok(WorkspaceLease {
                workdir: repo_path.to_path_buf(),
                primary_repo: Some(repo_path.to_path_buf()),
                lane_branch: None,
                effective_mode: ResolvedWorkspaceMode::Readonly,
                env: BTreeMap::new(),
                _repo_lock: None,
            }),
            ResolvedWorkspaceMode::Main => {
                let lock = self.lock_repo(repo_path).await;
                Ok(WorkspaceLease {
                    workdir: repo_path.to_path_buf(),
                    primary_repo: Some(repo_path.to_path_buf()),
                    lane_branch: None,
                    effective_mode: ResolvedWorkspaceMode::Main,
                    env: BTreeMap::new(),
                    _repo_lock: Some(lock),
                })
            }
            ResolvedWorkspaceMode::Lane => {
                if presence == WorktreeScriptPresence::Absent {
                    bail!(
                        "job requests workspace=lane but {}/bin/worktree does not exist",
                        repo_path.display()
                    );
                }
                let (lane_dir, lane_env) = provision_lane_with_wait(
                    repo_path,
                    branch_name,
                    daemon_path,
                    lane_wait_timeout,
                    control_rx,
                )
                .await?;
                Ok(WorkspaceLease {
                    workdir: lane_dir,
                    primary_repo: Some(repo_path.to_path_buf()),
                    lane_branch: Some(branch_name.to_owned()),
                    effective_mode: ResolvedWorkspaceMode::Lane,
                    env: lane_env,
                    _repo_lock: None,
                })
            }
        }
    }

    /// Re-acquire env (and repo lock if `Main`) when resuming an existing run in its directory.
    pub async fn resume_lease(
        &self,
        workdir: &Path,
        primary_repo: Option<&Path>,
        lane_branch: Option<&str>,
        mode: ResolvedWorkspaceMode,
    ) -> Result<WorkspaceLease> {
        if !workdir.exists() {
            bail!(
                "run workdir '{}' no longer exists; cannot resume",
                workdir.display()
            );
        }
        let env = if mode == ResolvedWorkspaceMode::Lane {
            load_verified_worktree_env(workdir)?
        } else {
            BTreeMap::new()
        };
        let lock = if mode == ResolvedWorkspaceMode::Main {
            let target = primary_repo.unwrap_or(workdir);
            Some(self.lock_repo(target).await)
        } else {
            None
        };
        Ok(WorkspaceLease {
            workdir: workdir.to_path_buf(),
            primary_repo: primary_repo.map(Path::to_path_buf),
            lane_branch: lane_branch.map(str::to_owned),
            effective_mode: mode,
            env,
            _repo_lock: lock,
        })
    }

    /// Tear down a provisioned lane if the worktree has no uncommitted changes and no commits
    /// beyond `origin/main` (or `main`), so no-op runs don't occupy scarce lane slots.
    pub async fn teardown_lane_if_unchanged(
        &self,
        primary_repo: &Path,
        lane_dir: &Path,
        branch_name: &str,
        daemon_path: Option<&str>,
    ) -> Result<bool> {
        if !lane_dir.exists() {
            return Ok(false);
        }
        if !worktree_is_unchanged(lane_dir, daemon_path).await? {
            return Ok(false);
        }
        teardown_lane(primary_repo, branch_name, daemon_path).await?;
        Ok(true)
    }

    /// Run `bin/worktree teardown --prune-merged` on a repo that uses lanes.
    pub async fn prune_merged_lanes(
        &self,
        primary_repo: &Path,
        daemon_path: Option<&str>,
    ) -> Result<()> {
        let script = primary_repo.join("bin/worktree");
        if !script.is_file() {
            return Ok(());
        }
        let mut cmd = Command::new(&script);
        cmd.arg("teardown")
            .arg("--prune-merged")
            .current_dir(primary_repo);
        if let Some(p) = daemon_path {
            cmd.env("PATH", p);
        }
        let output = cmd.output().await.context("running bin/worktree prune-merged")?;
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum WorktreeScriptPresence {
    Present,
    Absent,
}

const fn resolve_workspace_mode(
    policy: WorkspacePolicy,
    delivery: DeliveryPolicy,
    presence: WorktreeScriptPresence,
) -> ResolvedWorkspaceMode {
    match policy {
        WorkspacePolicy::Lane => ResolvedWorkspaceMode::Lane,
        WorkspacePolicy::Main => ResolvedWorkspaceMode::Main,
        WorkspacePolicy::Readonly => ResolvedWorkspaceMode::Readonly,
        WorkspacePolicy::Auto => match (delivery, presence) {
            (DeliveryPolicy::Report, _) => ResolvedWorkspaceMode::Readonly,
            (_, WorktreeScriptPresence::Present) => ResolvedWorkspaceMode::Lane,
            (DeliveryPolicy::Main, WorktreeScriptPresence::Absent) => ResolvedWorkspaceMode::Main,
            (DeliveryPolicy::Pr, WorktreeScriptPresence::Absent) => ResolvedWorkspaceMode::Readonly,
        },
    }
}

/// Distinction between hard provisioning failure and temporary lane saturation (`exit 75`).
enum LaneProvisionAttempt {
    Ready(PathBuf, BTreeMap<String, String>),
    AllLanesBusy(String),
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
            bail!("cancelled while waiting for a free worktree lane");
        }
        match try_provision_lane(primary_repo, branch_name, daemon_path).await? {
            LaneProvisionAttempt::Ready(dir, env) => return Ok((dir, env)),
            LaneProvisionAttempt::AllLanesBusy(detail) => {
                if Instant::now() >= deadline {
                    bail!(
                        "timed out waiting for a free worktree lane in {}: {}",
                        primary_repo.display(),
                        detail
                    );
                }
                tracing::info!(
                    repo = %primary_repo.display(),
                    branch = branch_name,
                    "all worktree lanes busy (exit 75); waiting for a free lane"
                );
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
) -> Result<LaneProvisionAttempt> {
    let script = primary_repo.join("bin/worktree");
    let mut cmd = Command::new(&script);
    cmd.arg("next")
        .arg(branch_name)
        .current_dir(primary_repo);
    if let Some(p) = daemon_path {
        cmd.env("PATH", p);
    }

    let output = cmd
        .output()
        .await
        .with_context(|| format!("spawning {} next {}", script.display(), branch_name))?;

    if !output.status.success() {
        let code = output.status.code().unwrap_or(-1);
        let stderr = String::from_utf8_lossy(&output.stderr);
        if code == 75 {
            return Ok(LaneProvisionAttempt::AllLanesBusy(stderr.trim().to_owned()));
        }
        bail!(
            "bin/worktree next {} failed (exit {code}): {}",
            branch_name,
            stderr.trim()
        );
    }

    let stdout = String::from_utf8_lossy(&output.stdout);
    let lane_path_str = stdout
        .lines()
        .rev()
        .find(|line| !line.trim().is_empty())
        .map(str::trim)
        .context("bin/worktree next produced empty stdout")?;
    let lane_dir = PathBuf::from(lane_path_str);
    if !lane_dir.is_dir() {
        bail!(
            "bin/worktree next printed '{}' which is not an existing directory",
            lane_dir.display()
        );
    }

    let lane_env = load_verified_worktree_env(&lane_dir)?;
    Ok(LaneProvisionAttempt::Ready(lane_dir, lane_env))
}

async fn teardown_lane(
    primary_repo: &Path,
    branch_name: &str,
    daemon_path: Option<&str>,
) -> Result<()> {
    let script = primary_repo.join("bin/worktree");
    let mut cmd = Command::new(&script);
    cmd.arg("teardown")
        .arg(branch_name)
        .current_dir(primary_repo);
    if let Some(p) = daemon_path {
        cmd.env("PATH", p);
    }
    let output = cmd
        .output()
        .await
        .with_context(|| format!("running bin/worktree teardown {branch_name}"))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        bail!("bin/worktree teardown {branch_name} failed: {}", stderr.trim());
    }
    Ok(())
}

async fn worktree_is_unchanged(lane_dir: &Path, daemon_path: Option<&str>) -> Result<bool> {
    let mut status_cmd = Command::new("git");
    status_cmd
        .args(["status", "--porcelain"])
        .current_dir(lane_dir);
    if let Some(p) = daemon_path {
        status_cmd.env("PATH", p);
    }
    let status_out = status_cmd.output().await.context("git status in lane")?;
    if !status_out.status.success() {
        return Ok(false);
    }
    let dirty_lines = String::from_utf8_lossy(&status_out.stdout)
        .lines()
        .filter(|line| {
            let trimmed = line.trim();
            !trimmed.is_empty() && trimmed != "?? worktree.env"
        })
        .count();
    if dirty_lines > 0 {
        return Ok(false);
    }

    // Check commits ahead of origin/main (falling back to main).
    for base in ["origin/main", "main"] {
        let mut rev_cmd = Command::new("git");
        rev_cmd
            .args(["rev-list", "--count", &format!("{base}..HEAD")])
            .current_dir(lane_dir);
        if let Some(p) = daemon_path {
            rev_cmd.env("PATH", p);
        }
        if let Ok(out) = rev_cmd.output().await
            && out.status.success()
        {
            let count: u64 = String::from_utf8_lossy(&out.stdout)
                .trim()
                .parse()
                .unwrap_or(1);
            return Ok(count == 0);
        }
    }

    Ok(false)
}

/// Parse `worktree.env` without executing it as shell code.
/// If a trusted copy exists inside the worktree's gitdir (`<gitdir>/worktree.env`), verify
/// byte-for-byte equality just like `create-worktree-lanes` loaders do, preventing a committed
/// `worktree.env` from poisoning the environment.
pub fn load_verified_worktree_env(worktree_dir: &Path) -> Result<BTreeMap<String, String>> {
    let env_file = worktree_dir.join("worktree.env");
    if !env_file.is_file() {
        return Ok(BTreeMap::new());
    }
    let content = fs::read_to_string(&env_file)
        .with_context(|| format!("reading {}", env_file.display()))?;

    if let Some(gitdir) = resolve_linked_gitdir(worktree_dir) {
        let trusted_copy = gitdir.join("worktree.env");
        if trusted_copy.is_file() {
            let expected = fs::read_to_string(&trusted_copy)
                .with_context(|| format!("reading {}", trusted_copy.display()))?;
            if content != expected {
                bail!(
                    "refusing to load {}: contents differ from trusted gitdir copy {}",
                    env_file.display(),
                    trusted_copy.display()
                );
            }
        }
    }

    Ok(parse_env_file(&content))
}

fn resolve_linked_gitdir(worktree_dir: &Path) -> Option<PathBuf> {
    let dot_git = worktree_dir.join(".git");
    if !dot_git.is_file() {
        return None;
    }
    let raw = fs::read_to_string(&dot_git).ok()?;
    let target = raw.trim().strip_prefix("gitdir:")?.trim();
    let path = PathBuf::from(target);
    if path.is_absolute() {
        Some(path)
    } else {
        Some(worktree_dir.join(path))
    }
}

/// Safe parser for `KEY=VALUE` / `export KEY='VALUE'` lines in `worktree.env`.
#[must_use]
pub fn parse_env_file(content: &str) -> BTreeMap<String, String> {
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
            || !key
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || c == '_')
        {
            continue;
        }
        let val = unquote_env_value(raw_val.trim());
        map.insert(key.to_owned(), val);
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
    fn parses_worktree_env_safely() {
        let raw = r#"
# Lane 3
export PORT=3103
DATABASE_URL='postgres://localhost/app_dev_3'
APP_NAME="fleet lane"
"#;
        let parsed = parse_env_file(raw);
        assert_eq!(parsed.get("PORT").map(String::as_str), Some("3103"));
        assert_eq!(
            parsed.get("DATABASE_URL").map(String::as_str),
            Some("postgres://localhost/app_dev_3")
        );
        assert_eq!(parsed.get("APP_NAME").map(String::as_str), Some("fleet lane"));
    }

    #[test]
    fn refuses_tampered_worktree_env() {
        let dir = tempfile::tempdir().unwrap();
        let gitdir = dir.path().join("fake-gitdir");
        fs::create_dir_all(&gitdir).unwrap();
        fs::write(dir.path().join(".git"), format!("gitdir: {}\n", gitdir.display())).unwrap();
        fs::write(gitdir.join("worktree.env"), "PORT=3101\n").unwrap();
        fs::write(dir.path().join("worktree.env"), "PORT=9999\n").unwrap();

        let err = load_verified_worktree_env(dir.path()).unwrap_err();
        assert!(err.to_string().contains("refusing to load"));
    }
}
