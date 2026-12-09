use std::collections::BTreeMap;
use std::fs::OpenOptions;
use std::io::Write;
use std::path::Path;
use std::process::Stdio;
use std::time::{Duration, Instant};

use anyhow::{Context, Result};
use nix::sys::signal::{Signal, killpg};
use nix::unistd::Pid;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::Command;
use tokio::sync::{mpsc, oneshot, watch};

/// Reason a supervised process exited.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StopReason {
    Exited(i32),
    TimedOut,
    Cancelled,
    ParkedForHuman,
    GuardrailExceeded(String),
}

/// Control signal sent to a running process from outside (cancel, park, or guardrail breach).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ControlSignal {
    Running,
    Cancel,
    ParkForHuman { grace_secs: u64 },
    GuardrailExceeded(String),
}

/// Streamed line emitted by a child process.
#[derive(Debug, Clone)]
pub enum OutputLine {
    Stdout(String),
    Stderr(String),
}

/// Execution specification for a supervised child process group.
#[derive(Debug, Clone)]
pub struct ProcessSpec {
    pub program: String,
    pub args: Vec<String>,
    pub workdir: std::path::PathBuf,
    pub env: BTreeMap<String, String>,
    pub stdin_payload: Option<String>,
    pub timeout: Duration,
}

/// Outcome of a supervised process run.
#[derive(Debug, Clone)]
pub struct ProcessOutcome {
    pub stop_reason: StopReason,
    pub duration_ms: i64,
}

/// Spawn `spec` in its own process group (`setpgid`), report its PGID via `pgid_tx`,
/// stream stdout/stderr to `log_path` and `line_tx`, and terminate the entire process group
/// on timeout, cancel, guardrail breach, or park safety-ceiling expiry.
pub async fn run_supervised(
    spec: &ProcessSpec,
    log_path: &Path,
    line_tx: mpsc::UnboundedSender<OutputLine>,
    mut control_rx: watch::Receiver<ControlSignal>,
    pgid_tx: Option<oneshot::Sender<i32>>,
) -> Result<ProcessOutcome> {
    if let Some(parent) = log_path.parent() {
        std::fs::create_dir_all(parent)
            .with_context(|| format!("creating log directory {}", parent.display()))?;
    }

    let mut cmd = Command::new(&spec.program);
    cmd.args(&spec.args)
        .current_dir(&spec.workdir)
        .envs(&spec.env)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .stdin(if spec.stdin_payload.is_some() {
            Stdio::piped()
        } else {
            Stdio::null()
        });

    #[cfg(unix)]
    {
        cmd.process_group(0);
    }

    let started = Instant::now();
    let mut child = cmd
        .spawn()
        .with_context(|| format!("spawning '{}' in {}", spec.program, spec.workdir.display()))?;

    let child_pid = child.id();
    if let (Some(tx), Some(pid_u32)) = (pgid_tx, child_pid)
        && let Ok(pgid) = i32::try_from(pid_u32)
    {
        let _ = tx.send(pgid);
    }

    if let Some(payload) = &spec.stdin_payload
        && let Some(mut stdin) = child.stdin.take()
    {
        let bytes = payload.as_bytes().to_vec();
        tokio::spawn(async move {
            let _ = stdin.write_all(&bytes).await;
            let _ = stdin.shutdown().await;
        });
    }

    let stdout = child.stdout.take();
    let stderr = child.stderr.take();

    let (file_tx, mut file_rx) = mpsc::unbounded_channel::<String>();
    let log_file_path = log_path.to_path_buf();
    let log_writer = tokio::task::spawn_blocking(move || -> Result<()> {
        let mut file = OpenOptions::new()
            .create(true)
            .append(true)
            .open(&log_file_path)
            .with_context(|| format!("opening log file {}", log_file_path.display()))?;
        while let Some(chunk) = file_rx.blocking_recv() {
            let _ = writeln!(file, "{chunk}");
        }
        let _ = file.flush();
        Ok(())
    });

    let stdout_task = stdout.map(|out| {
        let tx = line_tx.clone();
        let ftx = file_tx.clone();
        tokio::spawn(async move {
            let mut reader = BufReader::new(out).lines();
            while let Ok(Some(line)) = reader.next_line().await {
                let _ = ftx.send(line.clone());
                let _ = tx.send(OutputLine::Stdout(line));
            }
        })
    });

    let stderr_task = stderr.map(|err| {
        let tx = line_tx;
        let ftx = file_tx.clone();
        tokio::spawn(async move {
            let mut reader = BufReader::new(err).lines();
            while let Ok(Some(line)) = reader.next_line().await {
                let _ = ftx.send(format!("[stderr] {line}"));
                let _ = tx.send(OutputLine::Stderr(line));
            }
        })
    });

    drop(file_tx);

    let timeout_sleep = tokio::time::sleep(spec.timeout);
    tokio::pin!(timeout_sleep);

    let stop_reason = loop {
        tokio::select! {
            status = child.wait() => {
                let code = status
                    .context("waiting for child process")?
                    .code()
                    .unwrap_or(-1);
                let current = control_rx.borrow().clone();
                match current {
                    ControlSignal::ParkForHuman { .. } => break StopReason::ParkedForHuman,
                    ControlSignal::GuardrailExceeded(reason) => {
                        break StopReason::GuardrailExceeded(reason);
                    }
                    ControlSignal::Cancel => break StopReason::Cancelled,
                    ControlSignal::Running => break StopReason::Exited(code),
                }
            }
            () = &mut timeout_sleep => {
                terminate_process_group(child_pid, &mut child).await;
                break StopReason::TimedOut;
            }
            changed = control_rx.changed() => {
                if changed.is_err() {
                    continue;
                }
                let sig = control_rx.borrow().clone();
                match sig {
                    ControlSignal::Running => {}
                    ControlSignal::Cancel => {
                        terminate_process_group(child_pid, &mut child).await;
                        break StopReason::Cancelled;
                    }
                    ControlSignal::GuardrailExceeded(reason) => {
                        terminate_process_group(child_pid, &mut child).await;
                        break StopReason::GuardrailExceeded(reason);
                    }
                    ControlSignal::ParkForHuman { grace_secs } => {
                        // Let the harness finish its turn naturally and flush its native session
                        // to disk cleanly; only terminate if it ignores PARKED past the safety ceiling.
                        let grace = tokio::time::sleep(Duration::from_secs(grace_secs));
                        tokio::select! {
                            _ = child.wait() => {}
                            () = grace => {
                                tracing::warn!(grace_secs, "parked harness did not exit within grace window; terminating process group");
                                terminate_process_group(child_pid, &mut child).await;
                            }
                        }
                        break StopReason::ParkedForHuman;
                    }
                }
            }
        }
    };

    if let Some(t) = stdout_task {
        let _ = t.await;
    }
    if let Some(t) = stderr_task {
        let _ = t.await;
    }
    let _ = log_writer.await;

    let duration_ms = i64::try_from(started.elapsed().as_millis()).unwrap_or(i64::MAX);
    Ok(ProcessOutcome {
        stop_reason,
        duration_ms,
    })
}

async fn terminate_process_group(child_pid: Option<u32>, child: &mut tokio::process::Child) {
    if let Some(pid_u32) = child_pid
        && let Ok(pid_i32) = i32::try_from(pid_u32)
    {
        let pgid = Pid::from_raw(pid_i32);
        let _ = killpg(pgid, Signal::SIGTERM);
        let grace = tokio::time::sleep(Duration::from_secs(3));
        tokio::select! {
            _ = child.wait() => return,
            () = grace => {}
        }
        let _ = killpg(pgid, Signal::SIGKILL);
    }
    let _ = child.kill().await;
    let _ = child.wait().await;
}

/// Run a short shell command (`pre_check` / `post_check`) with timeout and full process-group cleanup.
pub async fn run_shell_check(
    command: &str,
    workdir: &Path,
    env: &BTreeMap<String, String>,
    timeout: Duration,
) -> Result<(i32, String)> {
    let mut cmd = Command::new("/bin/sh");
    cmd.args(["-c", command])
        .current_dir(workdir)
        .envs(env)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .stdin(Stdio::null());

    #[cfg(unix)]
    {
        cmd.process_group(0);
    }

    let mut child = cmd
        .spawn()
        .with_context(|| format!("spawning shell check '{command}'"))?;
    let child_pid = child.id();

    let stdout_handle = child.stdout.take().map(|out| {
        tokio::spawn(async move {
            let mut buf = String::new();
            let mut reader = BufReader::new(out).lines();
            while let Ok(Some(line)) = reader.next_line().await {
                buf.push_str(&line);
                buf.push('\n');
            }
            buf
        })
    });
    let stderr_handle = child.stderr.take().map(|err| {
        tokio::spawn(async move {
            let mut buf = String::new();
            let mut reader = BufReader::new(err).lines();
            while let Ok(Some(line)) = reader.next_line().await {
                buf.push_str(&line);
                buf.push('\n');
            }
            buf
        })
    });

    let sleep = tokio::time::sleep(timeout);
    let code = tokio::select! {
        status = child.wait() => status?.code().unwrap_or(-1),
        () = sleep => {
            terminate_process_group(child_pid, &mut child).await;
            124
        }
    };

    let mut combined = String::new();
    if let Some(h) = stdout_handle
        && let Ok(s) = h.await
    {
        combined.push_str(&s);
    }
    if let Some(h) = stderr_handle
        && let Ok(s) = h.await
    {
        combined.push_str(&s);
    }
    Ok((code, combined.trim().to_owned()))
}
