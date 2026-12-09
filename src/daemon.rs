use std::sync::Arc;

use anyhow::Result;
use tokio::sync::{broadcast, watch};

use crate::channel::ChannelHub;
use crate::channel::telegram;
use crate::config::{FleetConfig, FleetPaths, SecretsStore, expand_tilde};
use crate::db::Database;
use crate::domain::DashboardEvent;
use crate::ipc;
use crate::runner::Runner;
use crate::scheduler;
use crate::web;

/// Handle to an active in-process daemon (used both by `fleet daemon` and integration tests).
pub struct DaemonHandle {
    pub runner: Arc<Runner>,
    pub events_tx: broadcast::Sender<DashboardEvent>,
    shutdown_tx: watch::Sender<bool>,
    tasks: Vec<tokio::task::JoinHandle<()>>,
}

impl std::fmt::Debug for DaemonHandle {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("DaemonHandle").finish_non_exhaustive()
    }
}

impl DaemonHandle {
    pub async fn shutdown(self) {
        let _ = self.shutdown_tx.send(true);
        for task in self.tasks {
            let _ = task.await;
        }
    }
}

/// Start every daemon subsystem (SQLite recovery, Unix socket IPC, Web UI, Scheduler, Telegram).
pub async fn start_daemon(mut paths: FleetPaths, enable_web: WebServerMode) -> Result<DaemonHandle> {
    paths.ensure_dirs()?;
    let config = FleetConfig::load(&paths.config_file)?;
    if let Some(custom_jobs) = &config.jobs_dir
        && std::env::var("FLEET_JOBS_DIR").is_err()
    {
        paths.jobs_dir = expand_tilde(custom_jobs)?;
        std::fs::create_dir_all(&paths.jobs_dir)?;
    }

    let secrets = SecretsStore::load(&paths.secrets_file)?;
    let db = Database::open(&paths.db_path)?;
    if let Ok(migrated) = crate::memory::migrate_legacy_kv_state_to_files(&db, &paths.memory_dir)
        && migrated > 0
    {
        tracing::info!(migrated, "migrated legacy KV state entries into memory/jobs/*.md");
    }
    if let Err(err) = db.reindex_memory_dir(&paths.memory_dir) {
        tracing::warn!(error = %err, "failed indexing Markdown memory files");
    }
    let recovered = db.recover_interrupted_runs()?;
    if recovered > 0 {
        tracing::warn!(recovered, "marked interrupted runs from prior daemon lifecycle");
    }

    let (events_tx, _) = broadcast::channel::<DashboardEvent>(512);
    let channels = ChannelHub::new(db.clone(), &config, &secrets, events_tx.clone());
    let runner = Arc::new(Runner::new(paths.clone(), config.clone(), db.clone(), channels));

    let (shutdown_tx, shutdown_rx) = watch::channel(false);
    let mut tasks = Vec::new();

    // 1. Unix socket IPC server.
    {
        let sock = paths.socket_path.clone();
        let r = Arc::clone(&runner);
        let rx = shutdown_rx.clone();
        tasks.push(tokio::spawn(async move {
            if let Err(err) = ipc::serve_unix_socket(&sock, r, rx).await {
                tracing::error!(error = %err, "IPC server terminated with error");
            }
        }));
    }

    // 2. Background scheduler (cron + one-shots + lane pruning).
    {
        let r = Arc::clone(&runner);
        let rx = shutdown_rx.clone();
        tasks.push(tokio::spawn(async move {
            scheduler::run_scheduler_loop(r, rx).await;
        }));
    }

    // 3. Embedded web dashboard HTTP server.
    if enable_web == WebServerMode::Enabled {
        let host = config.bind_host.clone();
        let port = if std::env::var("FLEET_PORT").is_ok() {
            paths.web_port
        } else {
            config.web_port.unwrap_or(paths.web_port)
        };
        let r = Arc::clone(&runner);
        let etx = events_tx.clone();
        let rx = shutdown_rx.clone();
        tasks.push(tokio::spawn(async move {
            if let Err(err) = web::serve_web(&host, port, r, etx, rx).await {
                tracing::error!(error = %err, "web dashboard server terminated with error");
            }
        }));
    }

    // 4. Optional Telegram long-polling bot.
    if let Some(tg_client) = runner.channels().telegram_client() {
        let tg_cfg = config.telegram.clone();
        let r = Arc::clone(&runner);
        let db_clone = db.clone();
        let rx = shutdown_rx.clone();
        tasks.push(tokio::spawn(async move {
            telegram::run_polling_loop(tg_client, tg_cfg, db_clone, r, rx).await;
        }));
    }

    Ok(DaemonHandle {
        runner,
        events_tx,
        shutdown_tx,
        tasks,
    })
}

/// Whether to bind the HTTP dashboard server.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WebServerMode {
    Enabled,
    Disabled,
}

/// Run the foreground daemon until Ctrl-C or SIGTERM.
pub async fn run_forever(paths: FleetPaths) -> Result<()> {
    let handle = start_daemon(paths, WebServerMode::Enabled).await?;
    wait_for_shutdown_signal().await;
    tracing::info!("received shutdown signal; draining fleet daemon");
    handle.shutdown().await;
    Ok(())
}

async fn wait_for_shutdown_signal() {
    #[cfg(unix)]
    {
        let mut sigterm =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()).ok();
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            _ = async {
                if let Some(s) = &mut sigterm {
                    s.recv().await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {}
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}
