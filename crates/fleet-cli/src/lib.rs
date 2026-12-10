//! Thin `fleet` CLI crate: clap definitions, zero-TLS HTTP-over-UDS client, and local ops.

#![expect(
    clippy::print_stdout,
    clippy::print_stderr,
    reason = "CLI command output writes directly to stdout/stderr"
)]

pub mod args;
pub mod client;
mod handlers;
pub mod install;
pub mod skills;

use anyhow::{Context, Result, bail};
use clap::Parser;
use fleet_core::config::FleetPaths;
use fleet_core::session::TriggerKind;

use crate::args::{Cli, Commands};
use crate::client::UdsClient;
use crate::handlers::{AttachTarget, LogView, OutputFormat, QuestionFilter, WaitMode};
use crate::install::{DoctorVerbosity, PurgeMode, ServiceMode};

/// Outcome of CLI execution.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CliOutcome {
    /// Hand off to the daemon entrypoint in the root binary.
    RunDaemon,
    /// Exit the process with this status code.
    Exit(i32),
}

pub async fn run_from_env() -> Result<CliOutcome> {
    let cli = Cli::parse();
    let paths = FleetPaths::resolve()?;
    execute(cli.command, &paths).await
}

pub async fn execute(cmd: Commands, paths: &FleetPaths) -> Result<CliOutcome> {
    if client::is_agent_env() && is_operator_only_local_command(&cmd) {
        bail!(
            "this command is operator-only and cannot be executed from inside an active agent session"
        );
    }
    if matches!(cmd, Commands::Daemon) {
        return Ok(CliOutcome::RunDaemon);
    }
    let client = UdsClient::from_env(paths);
    let code = dispatch_command(cmd, &client, paths).await?;
    Ok(CliOutcome::Exit(code))
}

const fn is_operator_only_local_command(cmd: &Commands) -> bool {
    matches!(
        cmd,
        Commands::Daemon
            | Commands::Open
            | Commands::Install { .. }
            | Commands::Restart
            | Commands::Uninstall { .. }
            | Commands::Skills
            | Commands::Secret { .. }
            | Commands::Telegram { .. }
            | Commands::Attach { .. }
    )
}

async fn dispatch_command(cmd: Commands, client: &UdsClient, paths: &FleetPaths) -> Result<i32> {
    match cmd {
        Commands::Daemon => Ok(0),
        Commands::Status { json } => {
            handlers::handle_status(client, OutputFormat::from_json_flag(json)).await?;
            Ok(0)
        }
        Commands::Notifications {
            agent,
            since,
            limit,
            json,
        } => handlers::handle_notifications(
            client,
            agent,
            since,
            limit,
            OutputFormat::from_json_flag(json),
        )
        .await
        .map(|()| 0),
        Commands::Open => {
            handlers::handle_open(client, paths).await?;
            Ok(0)
        }
        Commands::Install { no_service } => {
            let mode = if no_service {
                ServiceMode::SkipLaunchAgent
            } else {
                ServiceMode::LoadLaunchAgent
            };
            install::run_install(paths, mode).await.map(|()| 0)
        }
        Commands::Restart => install::run_restart(paths).await.map(|()| 0),
        Commands::Uninstall { purge } => {
            let mode = if purge {
                PurgeMode::PurgeAll
            } else {
                PurgeMode::KeepData
            };
            install::run_uninstall(paths, mode).await.map(|()| 0)
        }
        Commands::Skills => execute_skills_sync(),
        Commands::Doctor { verbose, json } => {
            let verbosity = if verbose {
                DoctorVerbosity::Verbose
            } else {
                DoctorVerbosity::Compact
            };
            execute_doctor(paths, verbosity, OutputFormat::from_json_flag(json)).await
        }
        Commands::Run {
            target,
            prompt,
            calibrate,
            wait,
            json,
        } => {
            let trigger = if calibrate {
                TriggerKind::Calibration
            } else {
                TriggerKind::Manual
            };
            handlers::handle_run(
                client,
                target,
                prompt,
                trigger,
                WaitMode::from_wait_flag(wait),
                OutputFormat::from_json_flag(json),
            )
            .await
            .map(|()| 0)
        }
        Commands::Pause { target } => handlers::handle_pause(client, &target).await.map(|()| 0),
        Commands::Unpause { target } => handlers::handle_unpause(client, &target).await.map(|()| 0),
        Commands::Message {
            agent,
            text,
            mode,
            wait,
            json,
        } => handlers::handle_message(
            client,
            agent,
            text,
            mode,
            WaitMode::from_wait_flag(wait),
            OutputFormat::from_json_flag(json),
        )
        .await
        .map(|()| 0),
        Commands::Sessions { agent, limit, json } => {
            handlers::handle_sessions(client, agent, limit, OutputFormat::from_json_flag(json))
                .await
                .map(|()| 0)
        }
        Commands::Logs {
            session_id,
            raw,
            json,
        } => {
            let view = if raw { LogView::Raw } else { LogView::Events };
            handlers::handle_logs(client, session_id, view, OutputFormat::from_json_flag(json))
                .await
                .map(|()| 0)
        }
        Commands::Resume {
            session_id,
            prompt,
            wait,
            json,
        } => handlers::handle_resume(
            client,
            session_id,
            prompt,
            WaitMode::from_wait_flag(wait),
            OutputFormat::from_json_flag(json),
        )
        .await
        .map(|()| 0),
        Commands::Attach { session_id, rex } => {
            let target = if rex {
                AttachTarget::Rex
            } else {
                AttachTarget::Terminal
            };
            handlers::handle_attach(client, session_id, target)
                .await
                .map(|()| 0)
        }
        Commands::Cancel { session_id } => handlers::handle_cancel(client, session_id)
            .await
            .map(|()| 0),
        Commands::Rate {
            session_id,
            rating,
            note,
        } => handlers::handle_rate(client, session_id, rating, note)
            .await
            .map(|()| 0),
        Commands::Ask {
            question,
            options,
            wait_secs,
            json,
        } => {
            handlers::handle_ask(
                client,
                question,
                options,
                wait_secs,
                OutputFormat::from_json_flag(json),
            )
            .await
        }
        Commands::Notify { body, agent } => handlers::handle_notify(client, body, agent)
            .await
            .map(|()| 0),
        Commands::Answer {
            question_id,
            answer,
        } => handlers::handle_answer(client, question_id, answer)
            .await
            .map(|()| 0),
        Commands::Questions {
            pending,
            limit,
            json,
        } => {
            let filter = if pending {
                QuestionFilter::PendingOnly
            } else {
                QuestionFilter::All
            };
            handlers::handle_questions(client, filter, limit, OutputFormat::from_json_flag(json))
                .await
                .map(|()| 0)
        }
        Commands::Agent { cmd } => handlers::handle_agent(client, cmd).await.map(|()| 0),
        Commands::Routine { cmd } => handlers::handle_routine(client, cmd).await.map(|()| 0),
        Commands::Memory { cmd } => handlers::handle_memory(client, cmd).await.map(|()| 0),
        Commands::Metric { cmd } => handlers::handle_metric(client, cmd).await.map(|()| 0),
        Commands::Artifact { cmd } => handlers::handle_artifact(client, cmd).await.map(|()| 0),
        Commands::Schedule { cmd } => handlers::handle_schedule(client, cmd).await.map(|()| 0),
        Commands::Secret { cmd } => handlers::handle_secret(paths, cmd).await.map(|()| 0),
        Commands::Telegram { cmd } => handlers::handle_telegram(paths, cmd).await.map(|()| 0),
    }
}

fn execute_skills_sync() -> Result<i32> {
    let home = dirs::home_dir().context("could not resolve home directory")?;
    for dir in skills::detect_skill_dirs(&home) {
        let added = skills::install_into(&dir)?;
        println!(
            "Synced skills ({}) into {}",
            added.join(", "),
            dir.display()
        );
    }
    Ok(0)
}

async fn execute_doctor(
    paths: &FleetPaths,
    verbosity: DoctorVerbosity,
    fmt: OutputFormat,
) -> Result<i32> {
    let items = install::run_doctor(paths, verbosity).await?;
    let all_ok = items.iter().all(|i| i.ok);
    if fmt == OutputFormat::Json {
        println!("{}", serde_json::to_string_pretty(&items)?);
    } else {
        for item in &items {
            let mark = if item.ok { "ok" } else { "FAIL" };
            println!("[{mark:<4}] {:<24} {}", item.name, item.detail);
        }
    }
    Ok(i32::from(!all_ok))
}
