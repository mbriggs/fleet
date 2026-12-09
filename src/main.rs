use std::process::ExitCode;

use clap::Parser;
use tracing_subscriber::EnvFilter;

#[tokio::main]
async fn main() -> ExitCode {
    let filter = EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info"));
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_target(false)
        .try_init();

    let cli = fleet::cli::Cli::parse();
    match fleet::cli::run_cli(cli).await {
        Ok(code) => code,
        Err(err) => {
            eprintln!("fleet: {err:#}");
            ExitCode::from(1)
        }
    }
}
