use std::fs;
use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::{Context, Result, bail};
use chrono::{DateTime, Duration, Utc};
use clap::{Parser, Subcommand};

use crate::config::{FleetConfig, FleetPaths, SecretsStore};
use crate::daemon;
use crate::domain::{HarnessKind, TriggerKind};
use crate::harness::adapter_for;
use crate::install::{
    DoctorVerbosity, PurgeMode, ServiceMode, run_doctor, run_install, run_restart, run_uninstall,
};
use crate::ipc::{IpcPayload, IpcRequest, send_request};
use crate::jobs::{self, JobTemplate};
use crate::runner::AskOutcome;
use crate::skills;

#[derive(Debug, Parser)]
#[command(
    name = "fleet",
    version,
    about = "Harness-agnostic agent automation scheduler, runner, dashboard, and messaging daemon"
)]
pub struct Cli {
    #[command(subcommand)]
    pub command: Commands,
}

#[derive(Debug, Subcommand)]
pub enum Commands {
    /// Run the fleet daemon in the foreground.
    Daemon,
    /// Install the binary, config, skills, and macOS user LaunchAgent.
    Install {
        /// Skip writing/loading the macOS LaunchAgent.
        #[arg(long)]
        no_service: bool,
    },
    /// Remove LaunchAgent, installed skills, and binary (use --purge to also delete data).
    Uninstall {
        #[arg(long)]
        purge: bool,
    },
    /// Install or update embedded agent skills into ~/.claude, ~/.agents, ~/.gemini.
    Skills {
        /// Check whether installed skills match this binary without writing.
        #[arg(long)]
        check: bool,
    },
    /// Inspect an embedded skill document.
    Skill {
        #[command(subcommand)]
        action: SkillCmd,
    },
    /// Report daemon status, dashboard URL, and active runs.
    Status,
    /// Open the web dashboard in your default browser.
    #[command(alias = "ui")]
    Open,
    /// Restart the installed macOS LaunchAgent daemon.
    Restart,
    /// Check local setup and verify harnesses, hallpass, and Telegram from inside the daemon.
    Doctor {
        /// Print full daemon PATH and detailed diagnostics.
        #[arg(short, long)]
        verbose: bool,
    },
    /// List configured jobs (shorthand for `fleet job list`).
    Jobs,
    /// Manage declarative job files in jobs/*.md.
    Job {
        #[command(subcommand)]
        action: JobCmd,
    },
    /// Manage one-shot scheduled runs.
    Schedule {
        #[command(subcommand)]
        action: ScheduleCmd,
    },
    /// Trigger a job immediately.
    Run {
        job: String,
        #[arg(long)]
        prompt: Option<String>,
        /// Tag this run as a calibration baseline run.
        #[arg(long)]
        calibrate: bool,
        /// Block until the run finishes.
        #[arg(long)]
        wait: bool,
    },
    /// Resume an existing run (parked, completed, failed, or interrupted).
    Resume {
        run_id: String,
        prompt: String,
        #[arg(long)]
        wait: bool,
    },
    /// Open an interactive harness session inside a run's worktree.
    Attach {
        run_id: String,
        /// Launch inside a new Rex window instead of replacing the current terminal.
        #[arg(long)]
        rex: bool,
    },
    /// Cancel an active run and kill its process group.
    Cancel { run_id: String },
    /// List recent runs.
    Runs {
        #[arg(long)]
        job: Option<String>,
        #[arg(long, default_value_t = 20)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
    /// Show events or raw harness output for a run.
    Logs {
        run_id: String,
        #[arg(long)]
        raw: bool,
        #[arg(long, default_value_t = 200)]
        limit: usize,
    },
    /// Rate a run (+1 or -1) with an optional note for retrospectives.
    Rate {
        run_id: String,
        #[arg(allow_hyphen_values = true)]
        rating: i32,
        #[arg(long)]
        note: Option<String>,
    },
    /// Trigger a retrospective run over recent fleet runs.
    Retro {
        /// Optional specific job to focus the retrospective on.
        #[arg(long)]
        job: Option<String>,
        #[arg(long)]
        wait: bool,
    },
    /// Ask the human a question (used inside runs; exits 75 with PARKED if not answered inline).
    Ask {
        question: String,
        #[arg(long = "option", short = 'o')]
        options: Vec<String>,
        #[arg(long)]
        wait_secs: Option<u64>,
    },
    /// Send a fire-and-forget notification to configured channels.
    Notify {
        message: String,
        #[arg(long)]
        job: Option<String>,
    },
    /// List messages and pending questions.
    Messages {
        #[arg(long)]
        pending: bool,
        #[arg(long, default_value_t = 30)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
    /// Answer a pending question and resume its parked run.
    Answer { message_id: String, answer: String },
    /// Record and query time-series metrics.
    Metric {
        #[command(subcommand)]
        action: MetricCmd,
    },
    /// Attach or list run artifacts (PRs, reports, profiles).
    Artifact {
        #[command(subcommand)]
        action: ArtifactCmd,
    },
    /// Configure Telegram notifications and concierge bot.
    Telegram {
        #[command(subcommand)]
        action: TelegramCmd,
    },
    /// Manage local per-job secrets stored in secrets.toml (mode 0600).
    Secret {
        #[command(subcommand)]
        action: SecretCmd,
    },
    /// Register and manage named local workspaces for one-off handoffs.
    Workspace {
        #[command(subcommand)]
        action: WorkspaceCmd,
    },
    /// Dispatch a one-off run (`send`, `ask`, or `design`) against a registered workspace.
    Handoff {
        /// Registered workspace name.
        workspace: String,
        /// Handoff brief (or pass `--file` / `-` for stdin).
        prompt: Option<String>,
        /// Execution mode: `send` (autonomous + ketchup report), `ask` (read-only Q&A), or `design` (back-and-forth alignment, then build + report).
        #[arg(long, default_value = "send")]
        mode: String,
        /// Read the handoff brief from a file path (or `-` for stdin).
        #[arg(long)]
        file: Option<String>,
        /// Override harness (`claude`, `codex`, `agy`, `script`).
        #[arg(long)]
        harness: Option<String>,
        /// Override model name.
        #[arg(long)]
        model: Option<String>,
        /// Override workspace mode (`auto`, `lane`, `main`, `readonly`).
        #[arg(long)]
        workspace_mode: Option<String>,
        /// Override delivery mode (`pr`, `main`, `report`).
        #[arg(long)]
        delivery: Option<String>,
        /// Wait until the handoff finishes and print the summary.
        #[arg(long)]
        wait: bool,
    },
    /// Read, append to, or search OpenClaw-style Markdown memory (`MEMORY.md`, daily logs, workspace memory).
    Memory {
        #[command(subcommand)]
        action: MemoryCmd,
    },
}

#[derive(Debug, Subcommand)]
pub enum SkillCmd {
    Show {
        #[arg(default_value = "fleet")]
        name: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum JobCmd {
    List,
    Show {
        name: String,
    },
    /// Open a job file in $VISUAL/$EDITOR and validate it on save.
    Edit {
        name: String,
    },
    Init {
        name: String,
        #[arg(long, default_value = "default")]
        template: String,
        #[arg(long, default_value = "claude")]
        harness: String,
        #[arg(long)]
        repo: Option<String>,
    },
    Enable {
        name: String,
    },
    Disable {
        name: String,
    },
    Pause {
        name: String,
    },
    Unpause {
        name: String,
    },
    Calibrate {
        name: String,
        /// Write the suggested guardrails into the job's .md file.
        #[arg(long)]
        apply: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum ScheduleCmd {
    Add {
        job: String,
        /// RFC3339 timestamp or relative offset like `+30m`, `+2h`, `+1d`.
        #[arg(long)]
        at: String,
        #[arg(long)]
        prompt: Option<String>,
    },
    List {
        #[arg(long)]
        all: bool,
    },
    Cancel {
        id: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum MetricCmd {
    Record {
        name: String,
        #[arg(allow_hyphen_values = true)]
        value: f64,
        #[arg(long)]
        unit: Option<String>,
        #[arg(long)]
        tags: Option<String>,
        #[arg(long)]
        job: Option<String>,
    },
    List {
        #[arg(long)]
        job: Option<String>,
        #[arg(long)]
        name: Option<String>,
        #[arg(long, default_value_t = 50)]
        limit: usize,
        #[arg(long)]
        json: bool,
    },
}

#[derive(Debug, Subcommand)]
pub enum ArtifactCmd {
    Add {
        kind: String,
        label: String,
        location: String,
    },
    List {
        run_id: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum TelegramCmd {
    Setup {
        /// Telegram bot token or 1Password secret reference (`op://Vault/Item/field`).
        #[arg(long)]
        token: String,
        /// Numeric Telegram user ID or 1Password secret reference (`op://Vault/Item/field`).
        #[arg(long)]
        user_id: String,
        #[arg(long, default_value = "concierge")]
        concierge_job: String,
    },
    Disable,
}

#[derive(Debug, Subcommand)]
pub enum SecretCmd {
    Set { key: String, value: String },
    List,
    Delete { key: String },
    /// Resolve `op://` 1Password references into encrypted macOS Login Keychain for LaunchAgent use.
    Sync,
}

#[derive(Debug, Subcommand)]
pub enum WorkspaceCmd {
    Add {
        name: String,
        path: String,
        #[arg(long, default_value = "")]
        description: String,
        #[arg(long)]
        harness: Option<String>,
        #[arg(long)]
        model: Option<String>,
        #[arg(long, default_value = "auto")]
        mode: String,
        #[arg(long, default_value = "pr")]
        delivery: String,
        #[arg(long)]
        post_check: Option<String>,
    },
    List {
        #[arg(long)]
        json: bool,
    },
    Remove {
        name: String,
    },
}

#[derive(Debug, Subcommand)]
pub enum MemoryCmd {
    List,
    Show {
        /// Show a daily log (optional YYYY-MM-DD, defaults to today).
        #[arg(long)]
        daily: Option<Option<String>>,
        /// Show workspace-specific memory (`workspaces/<name>.md`).
        #[arg(long)]
        workspace: Option<String>,
        /// Show per-job memory (`jobs/<name>.md`; omit name inside a run for current job).
        #[arg(long)]
        job: Option<Option<String>>,
        /// Show an explicit relative memory path (e.g. `MEMORY.md`).
        #[arg(long)]
        path: Option<String>,
    },
    Append {
        note: String,
        /// Append to curated long-term `MEMORY.md`.
        #[arg(long)]
        long_term: bool,
        /// Append to workspace-specific memory (`workspaces/<name>.md`).
        #[arg(long)]
        workspace: Option<String>,
        /// Append to per-job memory (`jobs/<name>.md`; omit name inside a run for current job).
        #[arg(long)]
        job: Option<Option<String>>,
        /// Append to a specific daily date (`YYYY-MM-DD`, defaults to today).
        #[arg(long)]
        date: Option<String>,
    },
    Search {
        query: String,
        #[arg(long, default_value_t = 10)]
        limit: usize,
    },
}

async fn daemon_call(paths: &FleetPaths, request: IpcRequest) -> Result<IpcPayload> {
    let run_token = std::env::var("FLEET_RUN_TOKEN").ok();
    send_request(&paths.socket_path, run_token, request).await
}

pub async fn run_cli(cli: Cli) -> Result<ExitCode> {
    let paths = FleetPaths::resolve()?;

    match cli.command {
        Commands::Daemon => {
            daemon::run_forever(paths).await?;
            Ok(ExitCode::SUCCESS)
        }
        Commands::Install { no_service } => {
            let mode = if no_service {
                ServiceMode::SkipLaunchAgent
            } else {
                ServiceMode::LoadLaunchAgent
            };
            run_install(&paths, mode).await?;
            Ok(ExitCode::SUCCESS)
        }
        Commands::Uninstall { purge } => {
            let mode = if purge {
                PurgeMode::PurgeAll
            } else {
                PurgeMode::KeepData
            };
            run_uninstall(&paths, mode).await?;
            Ok(ExitCode::SUCCESS)
        }
        Commands::Skills { check } => {
            let home = dirs::home_dir().context("could not resolve home directory")?;
            let dirs_found = skills::detect_skill_dirs(&home);
            if dirs_found.is_empty() {
                println!("No agent skill directories (~/.claude, ~/.agents, ~/.gemini) found.");
                return Ok(ExitCode::SUCCESS);
            }
            let mut all_ok = true;
            for dir in dirs_found {
                if check {
                    let ok = skills::is_current(&dir);
                    if !ok {
                        all_ok = false;
                    }
                    println!(
                        "{}: {}",
                        dir.display(),
                        if ok { "current" } else { "outdated" }
                    );
                } else {
                    let installed = skills::install_into(&dir)?;
                    println!(
                        "Installed ({}) into {}",
                        installed.join(", "),
                        dir.display()
                    );
                }
            }
            Ok(if all_ok {
                ExitCode::SUCCESS
            } else {
                ExitCode::from(1)
            })
        }
        Commands::Skill { action } => match action {
            SkillCmd::Show { name } => {
                let text = skills::show_embedded_skill(&name)
                    .with_context(|| format!("unknown embedded skill '{name}' (try 'fleet' or 'fleet-run')"))?;
                print!("{text}");
                Ok(ExitCode::SUCCESS)
            }
        },
        Commands::Status => {
            let payload = daemon_call(&paths, IpcRequest::Ping).await?;
            if let IpcPayload::Pong {
                version,
                web_url,
                active_runs,
                pending_questions,
            } = payload
            {
                println!("fleet daemon v{version} (running)");
                println!("Dashboard:         {web_url}");
                println!("Socket:            {}", paths.socket_path.display());
                println!("Jobs dir:          {}", paths.jobs_dir.display());
                println!("Active runs:       {active_runs}");
                println!("Pending questions: {pending_questions}");
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Open => {
            let url = match daemon_call(&paths, IpcRequest::Ping).await {
                Ok(IpcPayload::Pong { web_url, .. }) => web_url,
                _ => {
                    let cfg = FleetConfig::load(&paths.config_file)?;
                    format!(
                        "http://{}:{}",
                        cfg.bind_host,
                        cfg.web_port.unwrap_or(paths.web_port)
                    )
                }
            };
            println!("Opening {url}");
            #[cfg(target_os = "macos")]
            let opener = "open";
            #[cfg(not(target_os = "macos"))]
            let opener = "xdg-open";
            let status = tokio::process::Command::new(opener)
                .arg(&url)
                .status()
                .await
                .with_context(|| format!("launching {opener} {url}"))?;
            Ok(ExitCode::from(
                u8::try_from(status.code().unwrap_or(1)).unwrap_or(1),
            ))
        }
        Commands::Restart => {
            run_restart(&paths).await?;
            Ok(ExitCode::SUCCESS)
        }
        Commands::Doctor { verbose } => {
            let verbosity = if verbose {
                DoctorVerbosity::Verbose
            } else {
                DoctorVerbosity::Compact
            };
            let checks = run_doctor(&paths, verbosity).await?;
            let mut all_ok = true;
            for item in &checks {
                let tag = if item.ok { "OK " } else { "ERR" };
                if !item.ok {
                    all_ok = false;
                }
                println!("[{tag}] {:28} {}", item.name, item.detail);
            }
            Ok(if all_ok {
                ExitCode::SUCCESS
            } else {
                ExitCode::from(1)
            })
        }
        Commands::Jobs => handle_job_cmd(&paths, JobCmd::List).await,
        Commands::Job { action } => handle_job_cmd(&paths, action).await,
        Commands::Schedule { action } => handle_schedule_cmd(&paths, action).await,
        Commands::Run {
            job,
            prompt,
            calibrate,
            wait,
        } => {
            let trigger = if calibrate {
                TriggerKind::Calibration
            } else {
                TriggerKind::Manual
            };
            let payload = daemon_call(
                &paths,
                IpcRequest::TriggerJob {
                    job_name: job,
                    trigger,
                    prompt_override: prompt,
                    wait,
                },
            )
            .await?;
            if let IpcPayload::Run { run } = payload {
                print_run_summary(&run);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Resume {
            run_id,
            prompt,
            wait,
        } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::ResumeRun {
                    run_id,
                    prompt,
                    wait,
                },
            )
            .await?;
            if let IpcPayload::Run { run } = payload {
                print_run_summary(&run);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Attach { run_id, rex } => {
            let target = if rex {
                AttachTarget::RexWindow
            } else {
                AttachTarget::CurrentTerminal
            };
            handle_attach(&paths, &run_id, target).await
        }
        Commands::Cancel { run_id } => {
            let payload = daemon_call(&paths, IpcRequest::CancelRun { run_id }).await?;
            if let IpcPayload::Run { run } = payload {
                println!("Cancelled run {} ({})", run.id, run.status);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Runs { job, limit, json } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::ListRuns {
                    job_name: job,
                    limit,
                },
            )
            .await?;
            if let IpcPayload::Runs { runs } = payload {
                if json {
                    println!("{}", serde_json::to_string_pretty(&runs)?);
                } else if runs.is_empty() {
                    println!("No runs found.");
                } else {
                    for r in runs {
                        let short = &r.id[..r.id.len().min(8)];
                        let dur = r.duration_ms.map_or_else(
                            || "-".to_owned(),
                            |ms| {
                                let clamped = ms.max(0);
                                format!("{}.{}s", clamped / 1000, (clamped % 1000) / 100)
                            },
                        );
                        let cost = r
                            .cost_usd
                            .map_or_else(String::new, |c| format!(" ${c:.3}"));
                        let rating = r
                            .rating
                            .map_or_else(String::new, |rt| format!(" [{rt:+}]"));
                        println!(
                            "{short}  {:16}  {:17}  {:6}  {:>6}{cost}{rating}",
                            r.job_name, r.status, r.harness, dur
                        );
                    }
                }
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Logs { run_id, raw, limit } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::GetRun {
                    run_id: run_id.clone(),
                },
            )
            .await?;
            if let IpcPayload::Run { run } = payload {
                if raw {
                    let content = fs::read_to_string(&run.log_path)
                        .with_context(|| format!("reading raw log {}", run.log_path))?;
                    print!("{content}");
                } else {
                    let ev_payload = daemon_call(
                        &paths,
                        IpcRequest::ListEvents {
                            run_id: run.id,
                            limit,
                        },
                    )
                    .await?;
                    if let IpcPayload::Events { events } = ev_payload {
                        for ev in events {
                            if let Some(t) = ev.text {
                                println!("[{}] {}", ev.kind, t);
                            }
                        }
                    }
                }
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Rate {
            run_id,
            rating,
            note,
        } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::RateRun {
                    run_id,
                    rating,
                    note,
                },
            )
            .await?;
            if let IpcPayload::Run { run } = payload {
                println!(
                    "Rated {} ({}): {}",
                    &run.id[..run.id.len().min(8)],
                    run.job_name,
                    rating
                );
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Retro { job, wait } => {
            let retro_path = paths.jobs_dir.join("retro.md");
            if !retro_path.exists() {
                let cfg = FleetConfig::load(&paths.config_file)?;
                let retro_job = jobs::build_template_job(
                    "retro",
                    JobTemplate::Retro,
                    cfg.default_harness,
                    Some(paths.jobs_dir.display().to_string()),
                    retro_path,
                );
                jobs::save_job_file(&retro_job)?;
            }
            let prompt_override = job.map(|target| {
                format!(
                    "Run a retrospective specifically focused on job '{target}'. Inspect `fleet runs --job {target} --limit 30 --json` and `fleet messages --limit 50 --json`, identify concrete improvements to `{target}.md` or related skills, and propose them cleanly."
                )
            });
            let payload = daemon_call(
                &paths,
                IpcRequest::TriggerJob {
                    job_name: "retro".to_owned(),
                    trigger: TriggerKind::Retro,
                    prompt_override,
                    wait,
                },
            )
            .await?;
            if let IpcPayload::Run { run } = payload {
                print_run_summary(&run);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Ask {
            question,
            options,
            wait_secs,
        } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::Ask {
                    body: question,
                    options,
                    wait_secs,
                },
            )
            .await?;
            if let IpcPayload::Ask { outcome } = payload {
                match outcome {
                    AskOutcome::Answered { answer, .. } => {
                        println!("{answer}");
                        return Ok(ExitCode::SUCCESS);
                    }
                    AskOutcome::Parked { message_id } => {
                        println!(
                            "PARKED {message_id}: Question sent to human. Stop immediately and end your turn; fleet will resume this session when they reply."
                        );
                        return Ok(ExitCode::from(75));
                    }
                }
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Notify { message, job } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::Notify {
                    body: message,
                    job_name: job,
                },
            )
            .await?;
            if let IpcPayload::Message { message } = payload {
                println!("Sent notification {}", message.id);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Messages {
            pending,
            limit,
            json,
        } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::ListMessages {
                    pending_only: pending,
                    limit,
                },
            )
            .await?;
            if let IpcPayload::Messages { messages } = payload {
                if json {
                    println!("{}", serde_json::to_string_pretty(&messages)?);
                } else if messages.is_empty() {
                    println!("No messages.");
                } else {
                    for m in messages {
                        println!(
                            "{}  [{}|{}] ({}) {}",
                            &m.id[..m.id.len().min(8)],
                            m.kind.as_str(),
                            m.status.as_str(),
                            m.job_name.as_deref().unwrap_or("fleet"),
                            m.body.replace('\n', " ")
                        );
                        if let Some(ans) = m.answer {
                            println!("          answer: {ans}");
                        }
                    }
                }
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Answer { message_id, answer } => {
            let payload = daemon_call(
                &paths,
                IpcRequest::AnswerMessage { message_id, answer },
            )
            .await?;
            if let IpcPayload::Message { message } = payload {
                println!("Answered message {}", message.id);
            }
            Ok(ExitCode::SUCCESS)
        }
        Commands::Metric { action } => handle_metric_cmd(&paths, action).await,
        Commands::Artifact { action } => handle_artifact_cmd(&paths, action).await,
        Commands::Telegram { action } => handle_telegram_cmd(&paths, action),
        Commands::Secret { action } => handle_secret_cmd(&paths, action),
        Commands::Workspace { action } => handle_workspace_cmd(&paths, action).await,
        Commands::Handoff {
            workspace,
            prompt,
            mode,
            file,
            harness,
            model,
            workspace_mode,
            delivery,
            wait,
        } => {
            handle_handoff_cmd(
                &paths,
                HandoffCliArgs {
                    workspace,
                    prompt,
                    mode,
                    file,
                    harness,
                    model,
                    workspace_mode,
                    delivery,
                    wait,
                },
            )
            .await
        }
        Commands::Memory { action } => handle_memory_cmd(&paths, action).await,
    }
}

async fn handle_job_cmd(paths: &FleetPaths, action: JobCmd) -> Result<ExitCode> {
    paths.ensure_dirs()?;
    match action {
        JobCmd::List => {
            let list = jobs::load_jobs(&paths.jobs_dir)?;
            if list.is_empty() {
                println!("No jobs in {}.", paths.jobs_dir.display());
            } else {
                for j in list {
                    let sched = j.meta.schedule.as_deref().unwrap_or("manual");
                    let state = if j.meta.enabled { "enabled" } else { "draft" };
                    println!(
                        "{:20} {:8} {:7} {:14} {}",
                        j.meta.name, state, j.meta.harness, sched, j.meta.description
                    );
                }
            }
        }
        JobCmd::Show { name } => {
            let job = jobs::load_job_by_name(&paths.jobs_dir, &name)?;
            print!("{}", jobs::render_job_markdown(&job)?);
        }
        JobCmd::Edit { name } => {
            let job = jobs::load_job_by_name(&paths.jobs_dir, &name)?;
            let editor = std::env::var("VISUAL")
                .or_else(|_| std::env::var("EDITOR"))
                .unwrap_or_else(|_| "vi".to_owned());
            let status = tokio::process::Command::new(&editor)
                .arg(&job.source_path)
                .status()
                .await
                .with_context(|| format!("launching editor '{editor}'"))?;
            if !status.success() {
                bail!("editor '{editor}' exited with non-zero status");
            }
            let validated = jobs::load_job_file(&job.source_path)?;
            println!(
                "Validated '{}' ({}, schedule: {}, enabled: {}).",
                validated.meta.name,
                validated.meta.harness,
                validated.meta.schedule.as_deref().unwrap_or("manual"),
                validated.meta.enabled
            );
        }
        JobCmd::Init {
            name,
            template,
            harness,
            repo,
        } => {
            let tmpl: JobTemplate = template
                .parse()
                .map_err(|e: String| anyhow::anyhow!(e))?;
            let h: HarnessKind = harness
                .parse()
                .map_err(|e: String| anyhow::anyhow!(e))?;
            let dest = paths.jobs_dir.join(format!("{name}.md"));
            if dest.exists() {
                bail!("job file {} already exists", dest.display());
            }
            let job = jobs::build_template_job(&name, tmpl, h, repo, dest.clone());
            jobs::save_job_file(&job)?;
            println!("Created draft job: {}", dest.display());
            println!("Next: edit the file, run `fleet run {name} --calibrate --wait`, then `fleet job calibrate {name} --apply`.");
        }
        JobCmd::Enable { name } => {
            let mut job = jobs::load_job_by_name(&paths.jobs_dir, &name)?;
            job.meta.enabled = true;
            jobs::save_job_file(&job)?;
            println!("Enabled job '{name}'.");
        }
        JobCmd::Disable { name } => {
            let mut job = jobs::load_job_by_name(&paths.jobs_dir, &name)?;
            job.meta.enabled = false;
            jobs::save_job_file(&job)?;
            println!("Disabled job '{name}'.");
        }
        JobCmd::Pause { name } => {
            let payload = daemon_call(paths, IpcRequest::PauseJob { job_name: name }).await?;
            if let IpcPayload::Ack { message } = payload {
                println!("{message}");
            }
        }
        JobCmd::Unpause { name } => {
            let payload = daemon_call(paths, IpcRequest::UnpauseJob { job_name: name }).await?;
            if let IpcPayload::Ack { message } = payload {
                println!("{message}");
            }
        }
        JobCmd::Calibrate { name, apply } => {
            let payload = daemon_call(
                paths,
                IpcRequest::CalibrateJob {
                    job_name: name.clone(),
                },
            )
            .await?;
            if let IpcPayload::Calibration { suggestion } = payload {
                let Some(s) = suggestion else {
                    println!("No completed runs found for '{name}'. Run `fleet run {name} --calibrate --wait` first.");
                    return Ok(ExitCode::SUCCESS);
                };
                println!(
                    "Observed ({} run(s)): max duration={}s, max turns={}, max cost={}",
                    s.sample_runs,
                    s.max_observed_duration_secs,
                    s.max_observed_turns,
                    s.max_observed_cost_usd
                        .map_or_else(|| "n/a".to_owned(), |c| format!("${c:.3}"))
                );
                println!(
                    "Suggested guardrails: timeout={}s, max_turns={:?}, max_budget_usd={:?}",
                    s.suggested.timeout_secs, s.suggested.max_turns, s.suggested.max_budget_usd
                );
                if apply {
                    let mut job = jobs::load_job_by_name(&paths.jobs_dir, &name)?;
                    job.meta.guardrails = s.suggested;
                    jobs::save_job_file(&job)?;
                    println!("Updated guardrails in {}", job.source_path.display());
                }
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

async fn handle_schedule_cmd(paths: &FleetPaths, action: ScheduleCmd) -> Result<ExitCode> {
    match action {
        ScheduleCmd::Add { job, at, prompt } => {
            let run_at = parse_run_at(&at)?;
            let payload = daemon_call(
                paths,
                IpcRequest::ScheduleAdd {
                    job_name: job,
                    run_at,
                    prompt_override: prompt,
                },
            )
            .await?;
            if let IpcPayload::OneShot { schedule } = payload {
                println!(
                    "Scheduled one-shot {} for {} at {}",
                    &schedule.id[..schedule.id.len().min(8)],
                    schedule.job_name,
                    schedule.run_at.to_rfc3339()
                );
            }
        }
        ScheduleCmd::List { all } => {
            let payload = daemon_call(paths, IpcRequest::ScheduleList { only_pending: !all }).await?;
            if let IpcPayload::OneShots { schedules } = payload {
                if schedules.is_empty() {
                    println!("No one-shot schedules.");
                } else {
                    for s in schedules {
                        println!(
                            "{}  {:16}  {:9}  {}",
                            &s.id[..s.id.len().min(8)],
                            s.job_name,
                            s.status.as_str(),
                            s.run_at.to_rfc3339()
                        );
                    }
                }
            }
        }
        ScheduleCmd::Cancel { id } => {
            let payload = daemon_call(paths, IpcRequest::ScheduleCancel { id }).await?;
            if let IpcPayload::Ack { message } = payload {
                println!("{message}");
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum AttachTarget {
    CurrentTerminal,
    RexWindow,
}

async fn handle_attach(paths: &FleetPaths, run_id: &str, target: AttachTarget) -> Result<ExitCode> {
    let payload = daemon_call(
        paths,
        IpcRequest::GetRun {
            run_id: run_id.to_owned(),
        },
    )
    .await?;
    let IpcPayload::Run { run } = payload else {
        bail!("unexpected daemon response");
    };
    let session_id = run.native_session_id.as_deref().with_context(|| {
        format!(
            "run '{}' has no recorded native session ID; use `fleet resume {} \"...\"` instead",
            run.id, run.id
        )
    })?;
    let workdir = PathBuf::from(&run.workdir);
    let adapter = adapter_for(run.harness);
    let spec = adapter.build_interactive_attach(session_id, &workdir);

    if target == AttachTarget::RexWindow {
        let mut rex_args = vec![
            "window".to_owned(),
            "new".to_owned(),
            "-c".to_owned(),
            run.workdir.clone(),
            "--".to_owned(),
            spec.program.clone(),
        ];
        rex_args.extend(spec.args.iter().cloned());
        let status = tokio::process::Command::new("rex")
            .args(&rex_args)
            .status()
            .await
            .context("spawning rex window")?;
        return Ok(ExitCode::from(
            u8::try_from(status.code().unwrap_or(1)).unwrap_or(1),
        ));
    }

    let status = tokio::process::Command::new(&spec.program)
        .args(&spec.args)
        .current_dir(&workdir)
        .status()
        .await
        .with_context(|| format!("launching interactive '{}'", spec.program))?;
    Ok(ExitCode::from(
        u8::try_from(status.code().unwrap_or(1)).unwrap_or(1),
    ))
}

async fn handle_metric_cmd(paths: &FleetPaths, action: MetricCmd) -> Result<ExitCode> {
    match action {
        MetricCmd::Record {
            name,
            value,
            unit,
            tags,
            job,
        } => {
            let payload = daemon_call(
                paths,
                IpcRequest::MetricRecord {
                    job_name: job,
                    name,
                    value,
                    unit,
                    tags_json: tags,
                },
            )
            .await?;
            if let IpcPayload::Metric { metric } = payload {
                println!(
                    "Recorded {}.{} = {} {}",
                    metric.job_name,
                    metric.name,
                    metric.value,
                    metric.unit.as_deref().unwrap_or("")
                );
            }
        }
        MetricCmd::List {
            job,
            name,
            limit,
            json,
        } => {
            let payload = daemon_call(
                paths,
                IpcRequest::MetricList {
                    job_name: job,
                    metric_name: name,
                    limit,
                },
            )
            .await?;
            if let IpcPayload::Metrics { metrics } = payload {
                if json {
                    println!("{}", serde_json::to_string_pretty(&metrics)?);
                } else {
                    for m in metrics {
                        println!(
                            "{}  {}.{} = {} {}",
                            m.recorded_at.to_rfc3339(),
                            m.job_name,
                            m.name,
                            m.value,
                            m.unit.as_deref().unwrap_or("")
                        );
                    }
                }
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

async fn handle_artifact_cmd(paths: &FleetPaths, action: ArtifactCmd) -> Result<ExitCode> {
    match action {
        ArtifactCmd::Add {
            kind,
            label,
            location,
        } => {
            let payload = daemon_call(
                paths,
                IpcRequest::ArtifactAdd {
                    kind,
                    label,
                    location,
                },
            )
            .await?;
            if let IpcPayload::Artifact { artifact } = payload {
                println!("Added artifact {}: {}", artifact.label, artifact.location);
            }
        }
        ArtifactCmd::List { run_id } => {
            let payload = daemon_call(paths, IpcRequest::ArtifactList { run_id }).await?;
            if let IpcPayload::Artifacts { artifacts } = payload {
                for a in artifacts {
                    println!("[{}] {} -> {}", a.kind, a.label, a.location);
                }
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

fn handle_telegram_cmd(paths: &FleetPaths, action: TelegramCmd) -> Result<ExitCode> {
    paths.ensure_dirs()?;
    let mut cfg = FleetConfig::load(&paths.config_file)?;
    match action {
        TelegramCmd::Setup {
            token,
            user_id,
            concierge_job,
        } => {
            const USER_ID_SECRET_KEY: &str = "TELEGRAM_USER_ID";
            let mut secrets = SecretsStore::load(&paths.secrets_file)?;
            secrets
                .values
                .insert(cfg.telegram.token_secret.clone(), token);

            let user_desc = if user_id.starts_with("op://") {
                secrets
                    .values
                    .insert(USER_ID_SECRET_KEY.to_owned(), user_id.clone());
                cfg.telegram.allowed_user_id = None;
                cfg.telegram.user_id_secret = Some(USER_ID_SECRET_KEY.to_owned());
                format!("1Password ref {user_id}")
            } else {
                let parsed: i64 = user_id
                    .trim()
                    .parse()
                    .with_context(|| format!("invalid --user-id '{user_id}': expected numeric Telegram user ID or `op://...` reference"))?;
                secrets.values.remove(USER_ID_SECRET_KEY);
                cfg.telegram.allowed_user_id = Some(parsed);
                cfg.telegram.user_id_secret = None;
                format!("user {parsed}")
            };

            secrets.save(&paths.secrets_file)?;
            cfg.telegram.enabled = true;
            cfg.telegram.concierge_job = concierge_job;
            cfg.save(&paths.config_file)?;
            println!(
                "Configured Telegram ({user_desc}). Restart the daemon (`fleet install` or restart LaunchAgent) to connect."
            );
        }
        TelegramCmd::Disable => {
            cfg.telegram.enabled = false;
            cfg.save(&paths.config_file)?;
            println!("Disabled Telegram in {}.", paths.config_file.display());
        }
    }
    Ok(ExitCode::SUCCESS)
}

fn handle_secret_cmd(paths: &FleetPaths, action: SecretCmd) -> Result<ExitCode> {
    paths.ensure_dirs()?;
    let mut secrets = SecretsStore::load(&paths.secrets_file)?;
    match action {
        SecretCmd::Set { key, value } => {
            secrets.values.insert(key.clone(), value);
            secrets.save(&paths.secrets_file)?;
            println!("Stored secret '{key}' in {} (0600).", paths.secrets_file.display());
        }
        SecretCmd::List => {
            for key in secrets.values.keys() {
                println!("{key}");
            }
        }
        SecretCmd::Delete { key } => {
            secrets.values.remove(&key);
            secrets.save(&paths.secrets_file)?;
            SecretsStore::delete_keychain_secret(&key);
            println!("Deleted secret '{key}'.");
        }
        SecretCmd::Sync => {
            let cfg = FleetConfig::load(&paths.config_file)?;
            let synced = secrets.sync_op_to_keychain(cfg.daemon_path.as_deref())?;
            if synced.is_empty() {
                println!("No `op://` references found in {}.", paths.secrets_file.display());
            } else {
                println!(
                    "Synced {} 1Password secret(s) to macOS Keychain: {}",
                    synced.len(),
                    synced.join(", ")
                );
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

struct HandoffCliArgs {
    workspace: String,
    prompt: Option<String>,
    mode: String,
    file: Option<String>,
    harness: Option<String>,
    model: Option<String>,
    workspace_mode: Option<String>,
    delivery: Option<String>,
    wait: bool,
}

async fn handle_workspace_cmd(paths: &FleetPaths, action: WorkspaceCmd) -> Result<ExitCode> {
    paths.ensure_dirs()?;
    match action {
        WorkspaceCmd::Add {
            name,
            path,
            description,
            harness,
            model,
            mode,
            delivery,
            post_check,
        } => {
            let parsed_harness = harness
                .map(|h| h.parse::<HarnessKind>().map_err(|e| anyhow::anyhow!(e)))
                .transpose()?;
            let parsed_mode = mode
                .parse::<crate::domain::WorkspacePolicy>()
                .map_err(|e| anyhow::anyhow!(e))?;
            let parsed_delivery = delivery
                .parse::<crate::domain::DeliveryPolicy>()
                .map_err(|e| anyhow::anyhow!(e))?;

            let mut reg = crate::workspaces::WorkspaceRegistry::load(&paths.workspaces_file)?;
            let saved = reg.upsert(crate::domain::RegisteredWorkspace {
                name,
                path,
                description,
                default_harness: parsed_harness,
                default_model: model,
                default_workspace_mode: parsed_mode,
                default_delivery: parsed_delivery,
                post_check,
                guardrails: crate::domain::Guardrails::default(),
            })?;
            reg.save(&paths.workspaces_file)?;
            println!(
                "Registered workspace '{}' -> {} (mode: {}, delivery: {})",
                saved.name, saved.path, saved.default_workspace_mode, saved.default_delivery
            );
        }
        WorkspaceCmd::List { json } => {
            let list = if std::env::var("FLEET_RUN_TOKEN").is_ok() {
                match daemon_call(paths, IpcRequest::WorkspaceList).await? {
                    IpcPayload::Workspaces { workspaces } => workspaces,
                    _ => Vec::new(),
                }
            } else {
                crate::workspaces::WorkspaceRegistry::load(&paths.workspaces_file)?.list()
            };
            if json {
                println!("{}", serde_json::to_string_pretty(&list)?);
            } else if list.is_empty() {
                println!("No workspaces registered. Add one with `fleet workspace add <name> <path>`.");
            } else {
                for w in list {
                    let h = w
                        .default_harness
                        .map_or_else(|| "default".to_owned(), |k| k.to_string());
                    println!(
                        "{:<16} {:<8} {:<8} {:<8} {}",
                        w.name,
                        w.default_workspace_mode.to_string(),
                        w.default_delivery.to_string(),
                        h,
                        w.path
                    );
                }
            }
        }
        WorkspaceCmd::Remove { name } => {
            let mut reg = crate::workspaces::WorkspaceRegistry::load(&paths.workspaces_file)?;
            if reg.remove(&name) {
                reg.save(&paths.workspaces_file)?;
                println!("Removed workspace '{name}'.");
            } else {
                println!("Workspace '{name}' was not registered.");
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

async fn handle_handoff_cmd(paths: &FleetPaths, args: HandoffCliArgs) -> Result<ExitCode> {
    let parsed_mode = args
        .mode
        .parse::<crate::domain::HandoffMode>()
        .map_err(|e| anyhow::anyhow!(e))?;
    let parsed_harness = args
        .harness
        .map(|h| h.parse::<HarnessKind>().map_err(|e| anyhow::anyhow!(e)))
        .transpose()?;
    let parsed_ws_mode = args
        .workspace_mode
        .map(|m| {
            m.parse::<crate::domain::WorkspacePolicy>()
                .map_err(|e| anyhow::anyhow!(e))
        })
        .transpose()?;
    let parsed_delivery = args
        .delivery
        .map(|d| {
            d.parse::<crate::domain::DeliveryPolicy>()
                .map_err(|e| anyhow::anyhow!(e))
        })
        .transpose()?;

    let prompt_text = if let Some(file_path) = args.file {
        if file_path == "-" {
            use std::io::Read;
            let mut buf = String::new();
            std::io::stdin().read_to_string(&mut buf)?;
            buf
        } else {
            let expanded = crate::config::expand_tilde(&file_path)?;
            std::fs::read_to_string(&expanded)
                .with_context(|| format!("reading handoff file {}", expanded.display()))?
        }
    } else if let Some(p) = args.prompt {
        if p == "-" {
            use std::io::Read;
            let mut buf = String::new();
            std::io::stdin().read_to_string(&mut buf)?;
            buf
        } else {
            p
        }
    } else {
        anyhow::bail!("provide a handoff prompt, `--file <path>`, or `-` for stdin");
    };

    let payload = daemon_call(
        paths,
        IpcRequest::TriggerHandoff {
            request: crate::domain::HandoffRequest {
                workspace: args.workspace,
                mode: parsed_mode,
                prompt: prompt_text,
                harness: parsed_harness,
                model: args.model,
                workspace_mode: parsed_ws_mode,
                delivery: parsed_delivery,
            },
            wait: args.wait,
        },
    )
    .await?;

    if let IpcPayload::Run { run } = payload {
        print_run_summary(&run);
    }
    Ok(ExitCode::SUCCESS)
}

async fn handle_memory_cmd(paths: &FleetPaths, action: MemoryCmd) -> Result<ExitCode> {
    match action {
        MemoryCmd::List => {
            let payload = daemon_call(paths, IpcRequest::MemoryList).await?;
            if let IpcPayload::MemoryFiles { files } = payload {
                if files.is_empty() {
                    println!("No memory files yet.");
                } else {
                    for f in files {
                        println!("{:<28} {:<18} {} bytes", f.path, f.scope, f.bytes);
                    }
                }
            }
        }
        MemoryCmd::Show {
            daily,
            workspace,
            job,
            path,
        } => {
            let rel = if let Some(explicit) = path {
                explicit
            } else if let Some(ws) = workspace {
                crate::memory::MemoryTarget::Workspace(ws).relative_path()?
            } else if let Some(opt_job) = job {
                match opt_job {
                    Some(name) => crate::memory::MemoryTarget::Job(name).relative_path()?,
                    None => "job".to_owned(),
                }
            } else if let Some(opt_date) = daily {
                let parsed = opt_date
                    .map(|s| chrono::NaiveDate::parse_from_str(&s, "%Y-%m-%d"))
                    .transpose()
                    .context("invalid --daily date (expected YYYY-MM-DD)")?;
                crate::memory::MemoryTarget::Daily(parsed).relative_path()?
            } else {
                "MEMORY.md".to_owned()
            };
            let payload = daemon_call(paths, IpcRequest::MemoryRead { path: rel }).await?;
            if let IpcPayload::MemoryContent { path, content } = payload {
                if content.trim().is_empty() {
                    println!("({path} is empty)");
                } else {
                    print!("{content}");
                }
            }
        }
        MemoryCmd::Append {
            note,
            long_term,
            workspace,
            job,
            date,
        } => {
            let target = if long_term {
                "long_term".to_owned()
            } else if let Some(ws) = workspace {
                format!("workspace:{ws}")
            } else if let Some(opt_job) = job {
                match opt_job {
                    Some(name) => format!("job:{name}"),
                    None => "job".to_owned(),
                }
            } else if let Some(d) = date {
                format!("daily:{d}")
            } else {
                "daily".to_owned()
            };
            let payload = daemon_call(paths, IpcRequest::MemoryAppend { target, note }).await?;
            if let IpcPayload::Ack { message } = payload {
                println!("{message}");
            }
        }
        MemoryCmd::Search { query, limit } => {
            let payload = daemon_call(paths, IpcRequest::MemorySearch { query, limit }).await?;
            if let IpcPayload::MemoryHits { hits } = payload {
                if hits.is_empty() {
                    println!("No matching memory entries.");
                } else {
                    for h in hits {
                        println!("{} [{}]\n  {}", h.path, h.scope, h.snippet);
                    }
                }
            }
        }
    }
    Ok(ExitCode::SUCCESS)
}

fn print_run_summary(run: &crate::domain::RunRecord) {
    println!("Run:     {}", run.id);
    println!("Job:     {} ({})", run.job_name, run.harness);
    println!("Status:  {}", run.status);
    println!("Workdir: {}", run.workdir);
    if let Some(s) = &run.summary {
        println!("Summary: {s}");
    }
    if let Some(e) = &run.error {
        println!("Error:   {e}");
    }
}

/// Parse an RFC3339 timestamp or relative offset (`+30s`, `+15m`, `+2h`, `+1d`).
pub fn parse_run_at(raw: &str) -> Result<DateTime<Utc>> {
    let trimmed = raw.trim();
    if let Some(rest) = trimmed.strip_prefix('+') {
        let (num_s, unit) = rest.split_at(rest.len().saturating_sub(1));
        let amount: i64 = num_s
            .parse()
            .with_context(|| format!("invalid relative duration '{raw}'"))?;
        let delta = match unit {
            "s" => Duration::seconds(amount),
            "m" => Duration::minutes(amount),
            "h" => Duration::hours(amount),
            "d" => Duration::days(amount),
            _ => bail!("unknown duration suffix in '{raw}' (use s, m, h, or d)"),
        };
        return Ok(Utc::now() + delta);
    }
    DateTime::parse_from_rfc3339(trimmed)
        .map(|dt| dt.with_timezone(&Utc))
        .with_context(|| format!("invalid timestamp '{raw}' (use RFC3339 or +15m/+2h/+1d)"))
}
