use std::collections::BTreeMap;
use std::fs::OpenOptions;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::time::{Duration, Instant};

use fleet_core::error::{FleetError, Result};
use nix::sys::signal::{Signal, killpg};
use nix::unistd::Pid;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::Command;
use tokio::sync::{mpsc, watch};

const OUTPUT_CHANNEL_CAP: usize = 512;
const LOG_CHANNEL_CAP: usize = 512;
const MAX_LINE_BYTES: usize = 256 * 1024;
const MAX_LOG_FILE_BYTES: usize = 32 * 1024 * 1024;

/// Why a supervised child process exited.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StopReason {
    Exited(i32),
    TimedOut,
    Cancelled,
    ParkedForHuman,
    GuardrailExceeded(String),
}

/// External control signal delivered to a running supervised process.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ControlSignal {
    Running,
    Cancel,
    ParkForHuman { grace_secs: u64 },
    GuardrailExceeded(String),
}

/// Line emitted on a child process's stdout or stderr.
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
    pub workdir: PathBuf,
    pub env: BTreeMap<String, String>,
    pub stdin_payload: Option<String>,
    /// Keep stdin open after writing `stdin_payload` so Fleet can deliver bidirectional responses.
    pub interactive_stdin: bool,
    pub timeout: Duration,
}

/// Final outcome of a supervised process run.
#[derive(Debug, Clone)]
pub struct ProcessOutcome {
    pub stop_reason: StopReason,
    pub duration_ms: i64,
}

/// Final outcome of a deterministic shell check (`pre_check` / `post_check`).
#[derive(Debug, Clone)]
pub struct ShellCheckOutcome {
    pub exit_code: i32,
    pub output: String,
    pub timed_out: bool,
}

/// Callback invoked synchronously right after `cmd.spawn()` with `(pgid, start_epoch)`.
pub type PgidCallback = Box<dyn FnOnce(i32, Option<i64>) + Send>;

/// Resolve the current OS username for child environments (`USER` / `LOGNAME`).
/// Falls back to `getpwuid(geteuid())` when `USER` is absent (e.g. under `launchd`).
pub(crate) fn current_os_username() -> Option<String> {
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

/// Spawn `spec` in its own process group (`setpgid`) with a clean allowlisted environment,
/// stream bounded stdout/stderr to `log_path` and `line_tx`, optionally forward interactive
/// stdin lines from `stdin_rx`, and cleanly reap the entire process group (including
/// grandchildren) on every exit path.
pub async fn run_supervised(
    spec: &ProcessSpec,
    log_path: &Path,
    line_tx: mpsc::Sender<OutputLine>,
    mut control_rx: watch::Receiver<ControlSignal>,
    stdin_rx: Option<mpsc::Receiver<String>>,
    on_pgid: Option<PgidCallback>,
) -> Result<ProcessOutcome> {
    if let Some(parent) = log_path.parent() {
        fleet_store::atomic_fs::ensure_owner_dir(parent)?;
    }
    if let Ok(meta) = std::fs::symlink_metadata(log_path)
        && meta.file_type().is_symlink()
    {
        return Err(FleetError::Forbidden(format!(
            "refusing to write log to symlink {}",
            log_path.display()
        )));
    }

    let need_stdin = spec.stdin_payload.is_some() || spec.interactive_stdin;
    let mut cmd = Command::new(&spec.program);
    cmd.env_clear()
        .args(&spec.args)
        .current_dir(&spec.workdir)
        .envs(&spec.env)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .stdin(if need_stdin {
            Stdio::piped()
        } else {
            Stdio::null()
        });

    #[cfg(unix)]
    cmd.process_group(0);

    let started = Instant::now();
    let mut child = cmd.spawn().map_err(|e| {
        FleetError::io(
            format!("spawning '{}' in {}", spec.program, spec.workdir.display()),
            e,
        )
    })?;

    // Synchronously register the PGID before yielding so `admin.sock` peer checks see it immediately.
    let child_pid = child.id();
    if let (Some(cb), Some(pid_u32)) = (on_pgid, child_pid)
        && let Ok(pgid) = i32::try_from(pid_u32)
        && pgid > 1
    {
        let started_epoch = process_start_epoch_secs(pgid);
        cb(pgid, started_epoch);
    }

    let stdin_task = if let Some(mut stdin) = child.stdin.take() {
        let initial_bytes = spec.stdin_payload.as_ref().map(|p| p.as_bytes().to_vec());
        let interactive = spec.interactive_stdin;
        Some(tokio::spawn(async move {
            if let Some(bytes) = initial_bytes {
                if stdin.write_all(&bytes).await.is_err() {
                    return;
                }
                let _ = stdin.flush().await;
            }
            if interactive && let Some(mut rx) = stdin_rx {
                while let Some(msg) = rx.recv().await {
                    if stdin.write_all(msg.as_bytes()).await.is_err() {
                        break;
                    }
                    let _ = stdin.flush().await;
                }
            }
            let _ = stdin.shutdown().await;
        }))
    } else {
        None
    };

    let (file_tx, mut file_rx) = mpsc::channel::<String>(LOG_CHANNEL_CAP);
    let log_file_path = log_path.to_path_buf();
    let log_writer = tokio::task::spawn_blocking(move || -> Result<()> {
        let mut opts = OpenOptions::new();
        opts.create(true).append(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        let mut file = opts
            .open(&log_file_path)
            .map_err(|e| FleetError::io(format!("opening {}", log_file_path.display()), e))?;
        let mut written = file
            .metadata()
            .ok()
            .and_then(|m| usize::try_from(m.len()).ok())
            .unwrap_or(0);
        let mut capped = false;
        while let Some(chunk) = file_rx.blocking_recv() {
            if capped {
                continue;
            }
            let next_len = written.saturating_add(chunk.len()).saturating_add(1);
            if next_len > MAX_LOG_FILE_BYTES {
                let _ = writeln!(file, "[fleet: raw.log truncated at 32 MiB]");
                capped = true;
                continue;
            }
            if writeln!(file, "{chunk}").is_ok() {
                written = next_len;
            }
        }
        let _ = file.flush();
        Ok(())
    });

    let stdout_task = child.stdout.take().map(|out| {
        let tx = line_tx.clone();
        let ftx = file_tx.clone();
        tokio::spawn(async move {
            let mut reader = BufReader::new(out);
            while let Ok(Some(line)) = read_bounded_line(&mut reader, MAX_LINE_BYTES).await {
                let _ = ftx.send(line.clone()).await;
                let _ = tx.send(OutputLine::Stdout(line)).await;
            }
        })
    });

    let stderr_task = child.stderr.take().map(|err| {
        let tx = line_tx;
        let ftx = file_tx.clone();
        tokio::spawn(async move {
            let mut reader = BufReader::new(err);
            while let Ok(Some(line)) = read_bounded_line(&mut reader, MAX_LINE_BYTES).await {
                let _ = ftx.send(format!("[stderr] {line}")).await;
                let _ = tx.send(OutputLine::Stderr(line)).await;
            }
        })
    });

    drop(file_tx);

    let timeout_sleep = tokio::time::sleep(spec.timeout);
    tokio::pin!(timeout_sleep);

    let stop_reason =
        supervise_loop(&mut child, child_pid, &mut control_rx, &mut timeout_sleep).await?;

    if let Some(t) = stdin_task {
        t.abort();
    }

    // Drain pipes with a hard cap; abort stuck readers so `file_tx`/`line_tx` always close.
    let drain_deadline = Duration::from_secs(2);
    if let Some(t) = stdout_task {
        let _ = drain_or_abort(t, drain_deadline).await;
    }
    if let Some(t) = stderr_task {
        let _ = drain_or_abort(t, drain_deadline).await;
    }
    // Always reap any lingering grandchildren in the process group before returning
    // (so background descendants cannot outlive active PGID tracking).
    terminate_process_group(child_pid, &mut child).await;
    let _ = log_writer.await;

    let duration_ms = i64::try_from(started.elapsed().as_millis()).unwrap_or(i64::MAX);
    Ok(ProcessOutcome {
        stop_reason,
        duration_ms,
    })
}

/// Read a single `\n`-terminated line up to `max_bytes`, discarding any trailing bytes
/// past `max_bytes` until the next newline so unbounded lines cannot OOM the daemon.
async fn read_bounded_line<R>(
    reader: &mut BufReader<R>,
    max_bytes: usize,
) -> std::io::Result<Option<String>>
where
    R: tokio::io::AsyncRead + Unpin,
{
    let mut buf = Vec::new();
    let mut truncated = false;
    loop {
        let available = reader.fill_buf().await?;
        if available.is_empty() {
            if buf.is_empty() && !truncated {
                return Ok(None);
            }
            break;
        }
        if let Some(nl) = available.iter().position(|&b| b == b'\n') {
            if !truncated {
                let remaining = max_bytes.saturating_sub(buf.len());
                let take = nl.min(remaining);
                buf.extend_from_slice(&available[..take]);
                if nl > remaining {
                    truncated = true;
                }
            }
            reader.consume(nl + 1);
            break;
        }
        let len = available.len();
        if !truncated {
            let remaining = max_bytes.saturating_sub(buf.len());
            let take = len.min(remaining);
            buf.extend_from_slice(&available[..take]);
            if len > remaining {
                truncated = true;
            }
        }
        reader.consume(len);
    }
    if buf.last() == Some(&b'\r') {
        buf.pop();
    }
    let mut s = String::from_utf8_lossy(&buf).into_owned();
    if truncated {
        s.push_str("...[truncated]");
    }
    Ok(Some(s))
}

async fn supervise_loop(
    child: &mut tokio::process::Child,
    child_pid: Option<u32>,
    control_rx: &mut watch::Receiver<ControlSignal>,
    timeout_sleep: &mut std::pin::Pin<&mut tokio::time::Sleep>,
) -> Result<StopReason> {
    let mut park_deadline: Option<tokio::time::Instant> = None;
    let mut control_closed = false;

    loop {
        let current = control_rx.borrow().clone();
        match current {
            ControlSignal::Cancel => {
                terminate_process_group(child_pid, child).await;
                return Ok(StopReason::Cancelled);
            }
            ControlSignal::GuardrailExceeded(reason) => {
                terminate_process_group(child_pid, child).await;
                return Ok(StopReason::GuardrailExceeded(reason));
            }
            ControlSignal::ParkForHuman { grace_secs } if park_deadline.is_none() => {
                park_deadline = Some(tokio::time::Instant::now() + Duration::from_secs(grace_secs));
            }
            ControlSignal::Running | ControlSignal::ParkForHuman { .. } => {}
        }

        let park_sleep = async {
            if let Some(deadline) = park_deadline {
                tokio::time::sleep_until(deadline).await;
            } else {
                std::future::pending::<()>().await;
            }
        };

        tokio::select! {
            status = child.wait() => {
                let code = status
                    .map_err(|e| FleetError::io("waiting for child process", e))?
                    .code()
                    .unwrap_or(-1);
                return Ok(match control_rx.borrow().clone() {
                    ControlSignal::ParkForHuman { .. } => StopReason::ParkedForHuman,
                    ControlSignal::GuardrailExceeded(reason) => StopReason::GuardrailExceeded(reason),
                    ControlSignal::Cancel => StopReason::Cancelled,
                    ControlSignal::Running => StopReason::Exited(code),
                });
            }
            () = &mut *timeout_sleep => {
                terminate_process_group(child_pid, child).await;
                return Ok(StopReason::TimedOut);
            }
            () = park_sleep => {
                tracing::warn!("parked harness exceeded grace ceiling; terminating process group");
                terminate_process_group(child_pid, child).await;
                return Ok(StopReason::ParkedForHuman);
            }
            changed = control_rx.changed(), if !control_closed => {
                if changed.is_err() {
                    // Sender dropped; disable this select arm and keep supervising until exit or timeout.
                    control_closed = true;
                }
            }
        }
    }
}

/// Terminate the entire process group (leader AND any surviving grandchildren).
pub async fn terminate_process_group(child_pid: Option<u32>, child: &mut tokio::process::Child) {
    if let Some(pid_u32) = child_pid
        && let Ok(pid_i32) = i32::try_from(pid_u32)
        && pid_i32 > 1
    {
        let pgid = Pid::from_raw(pid_i32);
        if killpg(pgid, None).is_ok() {
            let _ = killpg(pgid, Signal::SIGTERM);
            let leader_alive = child.try_wait().ok().flatten().is_none();
            if leader_alive {
                let grace = tokio::time::sleep(Duration::from_secs(3));
                tokio::select! {
                    _ = child.wait() => {}
                    () = grace => {}
                }
            } else {
                // Leader already exited; give grandchildren a brief window to handle SIGTERM.
                tokio::time::sleep(Duration::from_millis(50)).await;
            }

            // Always verify no grandchildren remain alive in the process group; SIGKILL if any do.
            if killpg(pgid, None).is_ok() {
                let _ = killpg(pgid, Signal::SIGKILL);
            }
        }
    }
    let _ = child.kill().await;
    let _ = child.wait().await;
}

async fn drain_or_abort<T>(handle: tokio::task::JoinHandle<T>, deadline: Duration) -> Option<T> {
    let abort = handle.abort_handle();
    if let Ok(Ok(val)) = tokio::time::timeout(deadline, handle).await {
        Some(val)
    } else {
        abort.abort();
        None
    }
}

/// Return the process start time (Unix epoch seconds) and PGID for `pid`, used to verify PGID
/// identity before signalling on crash recovery so reused PIDs or copied databases are never killed.
#[cfg(target_os = "macos")]
#[must_use]
fn process_bsd_identity(pid: i32) -> Option<(i64, i32)> {
    if pid <= 1 {
        return None;
    }
    #[expect(
        unsafe_code,
        reason = "macOS proc_pidinfo(PROC_PIDTBSDINFO) has no safe wrapper in nix or std"
    )]
    // SAFETY: `proc_bsdinfo` is a plain C struct populated by macOS `proc_pidinfo(PROC_PIDTBSDINFO)`
    // when given its exact byte size.
    unsafe {
        let mut info: libc::proc_bsdinfo = std::mem::zeroed();
        let size = i32::try_from(std::mem::size_of::<libc::proc_bsdinfo>()).ok()?;
        let rc = libc::proc_pidinfo(
            pid,
            libc::PROC_PIDTBSDINFO,
            0,
            std::ptr::from_mut(&mut info).cast(),
            size,
        );
        if rc == size && i32::try_from(info.pbi_pid).ok() == Some(pid) {
            let start = i64::try_from(info.pbi_start_tvsec).ok()?;
            let pgid = i32::try_from(info.pbi_pgid).ok()?;
            Some((start, pgid))
        } else {
            None
        }
    }
}

#[cfg(target_os = "macos")]
#[must_use]
pub fn process_start_epoch_secs(pid: i32) -> Option<i64> {
    process_bsd_identity(pid).map(|(start, _)| start)
}

#[cfg(not(target_os = "macos"))]
#[must_use]
pub fn process_start_epoch_secs(_pid: i32) -> Option<i64> {
    None
}

/// Reap an orphaned PGID left behind by a prior daemon crash, only after verifying process start
/// time and group leadership match the recorded spawn metadata.
pub fn reap_orphaned_pgid(pgid: i32, expected_started_at: Option<i64>) {
    if pgid <= 1 {
        return;
    }
    let Some(expected) = expected_started_at else {
        tracing::debug!(
            pgid,
            "skipping orphan PGID reap because no spawn timestamp was recorded"
        );
        return;
    };
    #[cfg(target_os = "macos")]
    let actual = {
        let Some((start, actual_pgid)) = process_bsd_identity(pgid) else {
            return;
        };
        if actual_pgid != pgid {
            tracing::warn!(
                pgid,
                actual_pgid,
                "refusing to signal PID that is no longer its own process group leader"
            );
            return;
        }
        start
    };
    #[cfg(not(target_os = "macos"))]
    let Some(actual) = process_start_epoch_secs(pgid) else {
        return;
    };

    if (actual - expected).abs() > 2 {
        tracing::warn!(
            pgid,
            expected,
            actual,
            "refusing to signal PGID whose start time does not match interrupted session"
        );
        return;
    }
    let pid = Pid::from_raw(pgid);
    if killpg(pid, None).is_ok() {
        tracing::warn!(
            pgid,
            "terminating verified orphaned session process group from prior daemon"
        );
        let _ = killpg(pid, Signal::SIGTERM);
        std::thread::sleep(Duration::from_millis(200));
        if killpg(pid, None).is_ok() {
            let _ = killpg(pid, Signal::SIGKILL);
        }
    }
}

/// Run a cancellable deterministic shell check (`pre_check` / `post_check`).
pub async fn run_shell_check(
    command: &str,
    workdir: &Path,
    env: &BTreeMap<String, String>,
    timeout: Duration,
    control_rx: &mut watch::Receiver<ControlSignal>,
    on_pgid: Option<PgidCallback>,
) -> Result<ShellCheckOutcome> {
    let mut cmd = Command::new("/bin/sh");
    cmd.env_clear()
        .args(["-c", command])
        .current_dir(workdir)
        .envs(env)
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .stdin(Stdio::null());

    #[cfg(unix)]
    cmd.process_group(0);

    let mut child = cmd
        .spawn()
        .map_err(|e| FleetError::io(format!("spawning shell check '{command}'"), e))?;
    let child_pid = child.id();
    if let (Some(cb), Some(pid_u32)) = (on_pgid, child_pid)
        && let Ok(pgid) = i32::try_from(pid_u32)
        && pgid > 1
    {
        let started_epoch = process_start_epoch_secs(pgid);
        cb(pgid, started_epoch);
    }

    let stdout_handle = child.stdout.take().map(collect_stream_bounded);
    let stderr_handle = child.stderr.take().map(collect_stream_bounded);

    let sleep = tokio::time::sleep(timeout);
    tokio::pin!(sleep);
    let mut control_closed = false;

    let (code, timed_out) = loop {
        if matches!(*control_rx.borrow(), ControlSignal::Cancel) {
            terminate_process_group(child_pid, &mut child).await;
            if let Some(h) = stdout_handle {
                h.abort();
            }
            if let Some(h) = stderr_handle {
                h.abort();
            }
            return Err(FleetError::Cancelled(
                "cancelled during shell check".to_owned(),
            ));
        }
        tokio::select! {
            status = child.wait() => {
                let exit_code = status
                    .map_err(|e| FleetError::io("waiting for shell check", e))?
                    .code()
                    .unwrap_or(-1);
                break (exit_code, false);
            }
            () = &mut sleep => {
                terminate_process_group(child_pid, &mut child).await;
                break (124, true);
            }
            changed = control_rx.changed(), if !control_closed => {
                if changed.is_err() {
                    control_closed = true;
                }
            }
        }
    };

    let drain_deadline = Duration::from_secs(2);
    let mut combined = String::new();
    if let Some(h) = stdout_handle
        && let Some(s) = drain_or_abort(h, drain_deadline).await
    {
        combined.push_str(&s);
    }
    if let Some(h) = stderr_handle
        && let Some(s) = drain_or_abort(h, drain_deadline).await
    {
        combined.push_str(&s);
    }
    terminate_process_group(child_pid, &mut child).await;

    Ok(ShellCheckOutcome {
        exit_code: code,
        output: combined.trim().to_owned(),
        timed_out,
    })
}

fn collect_stream_bounded<R>(stream: R) -> tokio::task::JoinHandle<String>
where
    R: tokio::io::AsyncRead + Unpin + Send + 'static,
{
    const MAX_CAPTURE_BYTES: usize = 64 * 1024;
    tokio::spawn(async move {
        let mut buf = String::new();
        let mut reader = BufReader::new(stream);
        while let Ok(Some(line)) = read_bounded_line(&mut reader, MAX_CAPTURE_BYTES).await {
            if buf.len() < MAX_CAPTURE_BYTES {
                let remaining = MAX_CAPTURE_BYTES - buf.len();
                let mut take = line.len().min(remaining);
                while take > 0 && !line.is_char_boundary(take) {
                    take -= 1;
                }
                buf.push_str(&line[..take]);
                buf.push('\n');
            }
        }
        buf
    })
}

/// Default bounded output channel capacity for supervised runs.
#[must_use]
pub const fn output_channel_capacity() -> usize {
    OUTPUT_CHANNEL_CAP
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn cancel_overrides_park_grace_window_immediately() {
        let tmp = tempfile::tempdir().unwrap();
        let log_path = tmp.path().join("raw.log");
        let (line_tx, _line_rx) = mpsc::channel(16);
        let (ctrl_tx, ctrl_rx) = watch::channel(ControlSignal::Running);

        let mut env = BTreeMap::new();
        env.insert("PATH".to_owned(), "/usr/bin:/bin".to_owned());

        let spec = ProcessSpec {
            program: "/bin/sh".to_owned(),
            args: vec!["-c".to_owned(), "sleep 60".to_owned()],
            workdir: tmp.path().to_path_buf(),
            env,
            stdin_payload: None,
            interactive_stdin: false,
            timeout: Duration::from_secs(60),
        };

        let task = tokio::spawn(async move {
            run_supervised(&spec, &log_path, line_tx, ctrl_rx, None, None).await
        });

        tokio::time::sleep(Duration::from_millis(80)).await;
        let _ = ctrl_tx.send(ControlSignal::ParkForHuman { grace_secs: 120 });
        tokio::time::sleep(Duration::from_millis(40)).await;
        let _ = ctrl_tx.send(ControlSignal::Cancel);

        let outcome = tokio::time::timeout(Duration::from_secs(5), task)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert_eq!(outcome.stop_reason, StopReason::Cancelled);
    }

    #[tokio::test]
    async fn run_shell_check_handles_output_timeout_and_cancel() {
        let tmp = tempfile::tempdir().unwrap();
        let mut env = BTreeMap::new();
        env.insert("PATH".to_owned(), "/usr/bin:/bin".to_owned());

        let (_tx1, mut rx1) = watch::channel(ControlSignal::Running);
        let res1 = run_shell_check(
            "echo hello; echo warn >&2",
            tmp.path(),
            &env,
            Duration::from_secs(5),
            &mut rx1,
            None,
        )
        .await
        .unwrap();
        assert_eq!(res1.exit_code, 0);
        assert!(!res1.timed_out);
        assert!(res1.output.contains("hello") && res1.output.contains("warn"));

        let (_tx2, mut rx2) = watch::channel(ControlSignal::Running);
        let res2 = run_shell_check(
            "sleep 5",
            tmp.path(),
            &env,
            Duration::from_millis(60),
            &mut rx2,
            None,
        )
        .await
        .unwrap();
        assert_eq!(res2.exit_code, 124);
        assert!(res2.timed_out);

        let (tx3, mut rx3) = watch::channel(ControlSignal::Running);
        let cancel = tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(40)).await;
            let _ = tx3.send(ControlSignal::Cancel);
        });
        let err = run_shell_check(
            "sleep 10",
            tmp.path(),
            &env,
            Duration::from_secs(10),
            &mut rx3,
            None,
        )
        .await
        .unwrap_err();
        cancel.await.unwrap();
        assert!(matches!(err, FleetError::Cancelled(_)));
    }

    #[tokio::test]
    async fn inherited_pipe_descendant_does_not_hang_supervised_or_shell_check() {
        let tmp = tempfile::tempdir().unwrap();
        let log_path = tmp.path().join("inherited.log");
        let (line_tx, mut line_rx) = mpsc::channel(16);
        let (_ctrl_tx, mut ctrl_rx) = watch::channel(ControlSignal::Running);

        let mut env = BTreeMap::new();
        env.insert("PATH".to_owned(), "/usr/bin:/bin".to_owned());

        let spec = ProcessSpec {
            program: "/bin/sh".to_owned(),
            args: vec!["-c".to_owned(), "sleep 30 & echo done".to_owned()],
            workdir: tmp.path().to_path_buf(),
            env: env.clone(),
            stdin_payload: None,
            interactive_stdin: false,
            timeout: Duration::from_secs(15),
        };

        let consumer = tokio::spawn(async move {
            let mut lines = Vec::new();
            while let Some(line) = line_rx.recv().await {
                lines.push(line);
            }
            lines
        });

        let outcome = tokio::time::timeout(
            Duration::from_secs(6),
            run_supervised(&spec, &log_path, line_tx, ctrl_rx.clone(), None, None),
        )
        .await
        .expect("run_supervised must not hang on inherited pipe")
        .unwrap();
        assert_eq!(outcome.stop_reason, StopReason::Exited(0));
        let lines = tokio::time::timeout(Duration::from_secs(2), consumer)
            .await
            .expect("line_rx must close when readers abort")
            .unwrap();
        assert!(
            lines
                .iter()
                .any(|l| matches!(l, OutputLine::Stdout(s) if s == "done"))
        );

        let res = tokio::time::timeout(
            Duration::from_secs(6),
            run_shell_check(
                "sleep 30 & echo check-done",
                tmp.path(),
                &env,
                Duration::from_secs(15),
                &mut ctrl_rx,
                None,
            ),
        )
        .await
        .expect("run_shell_check must not hang on inherited pipe")
        .unwrap();
        assert_eq!(res.exit_code, 0);
    }

    #[tokio::test]
    async fn dropped_control_sender_does_not_hang_supervise_or_shell_check() {
        let tmp = tempfile::tempdir().unwrap();
        let log_path = tmp.path().join("dropped-ctrl.log");
        let (line_tx, _line_rx) = mpsc::channel(16);
        let (ctrl_tx, mut ctrl_rx) = watch::channel(ControlSignal::Running);
        drop(ctrl_tx);

        let mut env = BTreeMap::new();
        env.insert("PATH".to_owned(), "/usr/bin:/bin".to_owned());

        let spec = ProcessSpec {
            program: "/bin/sh".to_owned(),
            args: vec!["-c".to_owned(), "sleep 0.1; echo ok".to_owned()],
            workdir: tmp.path().to_path_buf(),
            env: env.clone(),
            stdin_payload: None,
            interactive_stdin: false,
            timeout: Duration::from_secs(5),
        };

        let outcome = tokio::time::timeout(
            Duration::from_secs(3),
            run_supervised(&spec, &log_path, line_tx, ctrl_rx.clone(), None, None),
        )
        .await
        .expect("run_supervised must not hang when control_tx is dropped")
        .unwrap();
        assert_eq!(outcome.stop_reason, StopReason::Exited(0));

        let res = tokio::time::timeout(
            Duration::from_secs(3),
            run_shell_check(
                "sleep 0.1; echo shell-ok",
                tmp.path(),
                &env,
                Duration::from_secs(5),
                &mut ctrl_rx,
                None,
            ),
        )
        .await
        .expect("run_shell_check must not hang when control_tx is dropped")
        .unwrap();
        assert_eq!(res.exit_code, 0);
        assert_eq!(res.output, "shell-ok");
    }

    #[tokio::test]
    async fn interactive_stdin_delivers_bidirectional_messages() {
        let tmp = tempfile::tempdir().unwrap();
        let log_path = tmp.path().join("interactive.log");
        let (line_tx, mut line_rx) = mpsc::channel(16);
        let (_ctrl_tx, ctrl_rx) = watch::channel(ControlSignal::Running);
        let (stdin_tx, stdin_rx) = mpsc::channel::<String>(4);

        let mut env = BTreeMap::new();
        env.insert("PATH".to_owned(), "/usr/bin:/bin".to_owned());

        let spec = ProcessSpec {
            program: "/bin/sh".to_owned(),
            args: vec![
                "-c".to_owned(),
                "echo READY; read reply; echo GOT:$reply".to_owned(),
            ],
            workdir: tmp.path().to_path_buf(),
            env,
            stdin_payload: None,
            interactive_stdin: true,
            timeout: Duration::from_secs(5),
        };

        let responder = tokio::spawn(async move {
            let mut got = Vec::new();
            while let Some(line) = line_rx.recv().await {
                if let OutputLine::Stdout(s) = line {
                    if s == "READY" {
                        let _ = stdin_tx.send("ALLOW\n".to_owned()).await;
                    }
                    got.push(s);
                }
            }
            got
        });

        let outcome = run_supervised(&spec, &log_path, line_tx, ctrl_rx, Some(stdin_rx), None)
            .await
            .unwrap();
        assert_eq!(outcome.stop_reason, StopReason::Exited(0));
        let lines = responder.await.unwrap();
        assert!(lines.contains(&"GOT:ALLOW".to_owned()));
    }

    #[test]
    fn reap_orphaned_pgid_skips_invalid_missing_and_mismatched_processes() {
        reap_orphaned_pgid(0, Some(100));
        reap_orphaned_pgid(1, Some(100));
        reap_orphaned_pgid(42, None);
        reap_orphaned_pgid(999_999, Some(100));

        // Current process with intentionally wrong start timestamp must never be signaled.
        let self_pid = i32::try_from(std::process::id()).unwrap();
        reap_orphaned_pgid(self_pid, Some(1));
    }
}
