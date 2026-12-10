use std::sync::Arc;
use std::time::Duration;

use anyhow::Result;
use fleet_core::config::{FleetConfig, FleetPaths, format_url_host};
use fleet_runtime::{FleetService, OutboundChannel, run_scheduler_loop};
use fleet_store::atomic_fs::ensure_owner_dir;
use fleet_store::{load_config_sync, load_or_create_web_token_sync};
use fleet_telegram::TelegramClient;
use fleet_web::{
    WebAuthConfig, bind_unix_socket, bind_web_tcp, build_admin_socket_router,
    build_agent_socket_router, serve_bound_unix_socket, serve_bound_web_tcp,
};
use tokio::net::{TcpListener, UnixListener};
use tokio::task::JoinHandle;

use crate::telegram_bridge::{TelegramOutbound, build_telegram_client, run_polling_loop};

const SHUTDOWN_DRAIN_TIMEOUT: Duration = Duration::from_secs(10);

struct BoundListeners {
    admin: UnixListener,
    agent: UnixListener,
    web: TcpListener,
}

/// Boot every daemon subsystem (exclusive lock, SQLite recovery, pre-bound `admin.sock`,
/// `agent.sock`, and authenticated TCP dashboard, cron/one-shot scheduler, optional Telegram polling)
/// and drain cleanly on signal. Fails startup immediately if any listener fails to bind.
pub async fn run_forever(paths: FleetPaths) -> Result<()> {
    let (paths, config) = load_daemon_config(paths)?;
    let tg_client = build_telegram_client(&config, &paths.secrets_file).await;
    let outbound: Option<Arc<dyn OutboundChannel>> = tg_client
        .as_ref()
        .map(|c| Arc::new(TelegramOutbound::new(c.clone())) as Arc<dyn OutboundChannel>);

    // Boot FleetService FIRST so `daemon.lock` is held exclusively before initializing
    // `web.token`/`web.cookie` or touching listener sockets.
    let service = FleetService::boot(paths.clone(), config.clone(), outbound).await?;
    if config.telegram.enabled && tg_client.is_none() {
        service.report_telegram_init_error(
            "Telegram enabled in config.toml but client failed to initialize (check secrets.toml)",
        );
    }
    let (web_token, cookie_secret) = load_daemon_tokens(&paths)?;
    let port = paths.effective_port(&config);
    let listeners = bind_all_listeners(&paths, &config.bind_host, port).await?;
    let tasks = spawn_subsystems(
        &paths,
        &config,
        web_token,
        cookie_secret,
        &service,
        listeners,
        tg_client,
    );

    let url_host = format_url_host(&config.bind_host);
    tracing::info!(
        admin_socket = %paths.admin_socket.display(),
        agent_socket = %paths.agent_socket.display(),
        dashboard = %format!("http://{url_host}:{port}"),
        "fleet daemon started"
    );

    wait_for_shutdown_signal().await;
    tracing::info!("received shutdown signal; draining fleet daemon");
    let _ = tokio::time::timeout(SHUTDOWN_DRAIN_TIMEOUT, service.shutdown()).await;
    let _ = tokio::time::timeout(SHUTDOWN_DRAIN_TIMEOUT, async move {
        for task in tasks {
            let _ = task.await;
        }
    })
    .await;
    Ok(())
}

fn load_daemon_config(paths: FleetPaths) -> Result<(FleetPaths, FleetConfig)> {
    ensure_owner_dir(&paths.home)?;
    paths.ensure_dirs()?;
    let config = load_config_sync(&paths.config_file)?;
    config.validate_bind_host()?;
    let paths = paths.with_config(&config)?;
    ensure_owner_dir(&paths.home)?;
    paths.ensure_dirs()?;
    Ok((paths, config))
}

fn load_daemon_tokens(paths: &FleetPaths) -> Result<(String, String)> {
    let web_token = load_or_create_web_token_sync(&paths.web_token_path)?;
    let cookie_secret = load_or_create_web_token_sync(&paths.home.join("web.cookie"))?;
    Ok((web_token, cookie_secret))
}

async fn bind_all_listeners(paths: &FleetPaths, host: &str, port: u16) -> Result<BoundListeners> {
    let web = bind_web_tcp(host, port).await?;
    let admin = bind_unix_socket(&paths.admin_socket)?;
    let agent = bind_unix_socket(&paths.agent_socket)?;
    Ok(BoundListeners { admin, agent, web })
}

fn spawn_subsystems(
    paths: &FleetPaths,
    config: &FleetConfig,
    web_token: String,
    cookie_secret: String,
    service: &Arc<FleetService>,
    listeners: BoundListeners,
    tg_client: Option<TelegramClient>,
) -> Vec<JoinHandle<()>> {
    let shutdown = service.shutdown_token();
    let admin_sock = paths.admin_socket.clone();
    let agent_sock = paths.agent_socket.clone();
    let admin_router = build_admin_socket_router(Arc::clone(service));
    let agent_router = build_agent_socket_router(Arc::clone(service));
    let auth_cfg = WebAuthConfig {
        token: Arc::new(web_token),
        cookie_secret: Arc::new(cookie_secret),
        bind_host: Arc::new(config.bind_host.clone()),
    };

    let admin_shutdown = shutdown.clone();
    let agent_shutdown = shutdown.clone();
    let web_shutdown = shutdown;
    let web_svc = Arc::clone(service);

    let mut tasks = vec![
        tokio::spawn(async move {
            if let Err(err) =
                serve_bound_unix_socket(listeners.admin, &admin_sock, admin_router, admin_shutdown)
                    .await
            {
                tracing::error!(socket = "admin.sock", error = %err, "unix socket server terminated");
            }
        }),
        tokio::spawn(async move {
            if let Err(err) =
                serve_bound_unix_socket(listeners.agent, &agent_sock, agent_router, agent_shutdown)
                    .await
            {
                tracing::error!(socket = "agent.sock", error = %err, "unix socket server terminated");
            }
        }),
        tokio::spawn(async move {
            if let Err(err) =
                serve_bound_web_tcp(listeners.web, web_svc, auth_cfg, web_shutdown).await
            {
                tracing::error!(error = %err, "web dashboard server terminated");
            }
        }),
        tokio::spawn(run_scheduler_loop(Arc::clone(service))),
    ];
    if let Some(client) = tg_client {
        tasks.push(tokio::spawn(run_polling_loop(client, Arc::clone(service))));
    }
    tasks
}

async fn wait_for_shutdown_signal() {
    #[cfg(unix)]
    {
        let mut sigterm =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()).ok();
        let mut sighup =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::hangup()).ok();
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            () = async {
                if let Some(s) = &mut sigterm {
                    s.recv().await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {}
            () = async {
                if let Some(s) = &mut sighup {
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn load_daemon_env_initializes_dirs_and_distinct_web_and_cookie_tokens() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let (resolved, _cfg) = load_daemon_config(paths).unwrap();
        let (token, cookie) = load_daemon_tokens(&resolved).unwrap();
        assert!(resolved.agents_dir.is_dir());
        assert!(token.len() >= 64);
        assert!(cookie.len() >= 64);
        assert_ne!(token, cookie);
    }
}
