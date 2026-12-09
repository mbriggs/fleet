mod daemon;
mod telegram_bridge;

use std::process::ExitCode;

use anyhow::Result;
use fleet_cli::CliOutcome;
use fleet_core::config::FleetPaths;
use tracing_subscriber::EnvFilter;

#[tokio::main]
async fn main() -> ExitCode {
    init_tracing();
    match run_entrypoint().await {
        Ok(code) => ExitCode::from(u8::try_from(code.clamp(0, 255)).unwrap_or(1)),
        Err(err) => {
            #[expect(
                clippy::print_stderr,
                reason = "top-level binary prints fatal errors to stderr"
            )]
            {
                eprintln!("fleet error: {err:#}");
            }
            ExitCode::FAILURE
        }
    }
}

fn init_tracing() {
    let mut filter = EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info"));
    // Clamp HTTP client crates to warn so `RUST_LOG=debug` never logs Telegram bot tokens in URLs.
    for directive in ["reqwest=warn", "hyper=warn", "hyper_util=warn"] {
        if let Ok(parsed) = directive.parse() {
            filter = filter.add_directive(parsed);
        }
    }
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_writer(std::io::stderr)
        .try_init();
}

async fn run_entrypoint() -> Result<i32> {
    match fleet_cli::run_from_env().await? {
        CliOutcome::RunDaemon => run_daemon_from_env().await,
        CliOutcome::Exit(code) => Ok(code),
    }
}

async fn run_daemon_from_env() -> Result<i32> {
    let paths = FleetPaths::resolve()?;
    daemon::run_forever(paths).await?;
    Ok(0)
}
