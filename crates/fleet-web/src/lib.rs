//! Capability-isolated HTTP/WS server (`admin.sock`, `agent.sock`, and token-gated TCP).

mod auth;
mod error;
mod handlers;

use std::path::Path;
use std::sync::Arc;

use axum::routing::{delete, get, post};
use axum::{Router, middleware};
use fleet_core::error::{FleetError, Result};
use fleet_runtime::FleetService;
use tokio::net::{TcpListener, UnixListener};
use tokio_util::sync::CancellationToken;

pub use auth::{SESSION_COOKIE_NAME, UdsPeerInfo, WebAuthConfig};

/// Shared routine management routes mounted on both operator and agent routers
/// (authorization is enforced per caller inside `FleetService`).
fn routine_api_routes() -> Router<Arc<FleetService>> {
    Router::new()
        .route(
            "/api/agents/{name}/routines",
            get(handlers::api_list_routines).post(handlers::api_create_routine),
        )
        .route(
            "/api/agents/{name}/routines/{routine}",
            delete(handlers::api_delete_routine),
        )
        .route(
            "/api/agents/{name}/routines/{routine}/source",
            get(handlers::api_get_routine_source).put(handlers::api_put_routine_source),
        )
        .route(
            "/api/agents/{name}/routines/{routine}/run",
            post(handlers::api_trigger_routine),
        )
        .route(
            "/api/agents/{name}/routines/{routine}/pause",
            post(handlers::api_pause_routine),
        )
        .route(
            "/api/agents/{name}/routines/{routine}/unpause",
            post(handlers::api_unpause_routine),
        )
}

/// Full operator API routes (mounted on `admin.sock` and behind web token auth on TCP).
fn operator_api_routes(service: Arc<FleetService>) -> Router {
    Router::new()
        .route("/api/health", get(handlers::api_health))
        .route("/api/auth/nonce", post(handlers::api_issue_auth_nonce))
        .route("/api/doctor", get(handlers::api_doctor))
        .route("/api/live", get(handlers::api_live_ws))
        .route(
            "/api/agents",
            get(handlers::api_list_agents).post(handlers::api_create_agent),
        )
        .route(
            "/api/agents/{name}",
            get(handlers::api_get_agent).delete(handlers::api_delete_agent),
        )
        .route(
            "/api/agents/{name}/conversation",
            get(handlers::api_agent_conversation),
        )
        .route(
            "/api/agents/{name}/messages",
            post(handlers::api_send_message),
        )
        .route("/api/agents/{name}/run", post(handlers::api_trigger_agent))
        .route("/api/agents/{name}/pause", post(handlers::api_pause_agent))
        .route(
            "/api/agents/{name}/unpause",
            post(handlers::api_unpause_agent),
        )
        .route(
            "/api/agents/{name}/calibrate",
            post(handlers::api_calibrate_agent_dry),
        )
        .route(
            "/api/agents/{name}/calibrate/apply",
            post(handlers::api_calibrate_agent_apply),
        )
        .route(
            "/api/agents/{name}/avatar",
            get(handlers::api_get_avatar)
                .put(handlers::api_put_avatar)
                .delete(handlers::api_delete_avatar)
                .layer(axum::extract::DefaultBodyLimit::max(
                    fleet_store::agents::AVATAR_BYTES,
                )),
        )
        .route(
            "/api/agents/{name}/source",
            get(handlers::api_get_agent_source).put(handlers::api_put_agent_source),
        )
        .merge(routine_api_routes())
        .route("/api/sessions", get(handlers::api_list_sessions))
        .route("/api/sessions/{id}", get(handlers::api_get_session))
        .route("/api/sessions/{id}/raw", get(handlers::api_session_raw_log))
        .route(
            "/api/sessions/{id}/cancel",
            post(handlers::api_cancel_session),
        )
        .route(
            "/api/sessions/{id}/resume",
            post(handlers::api_resume_session),
        )
        .route("/api/sessions/{id}/rate", post(handlers::api_rate_session))
        .route(
            "/api/sessions/{id}/artifacts",
            get(handlers::api_list_artifacts),
        )
        .route("/api/questions", get(handlers::api_list_questions))
        .route("/api/questions/ask", post(handlers::api_ask))
        .route(
            "/api/questions/{id}/answer",
            post(handlers::api_answer_question),
        )
        .route("/api/notify", post(handlers::api_notify))
        .route("/api/notifications", get(handlers::api_list_notifications))
        .route("/api/memory", get(handlers::api_list_memory))
        .route("/api/memory/charts", get(handlers::api_memory_charts))
        .route(
            "/api/memory/file",
            get(handlers::api_read_memory).put(handlers::api_write_memory),
        )
        .route("/api/memory/append", post(handlers::api_append_memory))
        .route("/api/memory/search", get(handlers::api_search_memory))
        .route(
            "/api/metrics",
            get(handlers::api_list_metrics).post(handlers::api_record_metric),
        )
        .route(
            "/api/schedules",
            get(handlers::api_list_schedules).post(handlers::api_add_schedule),
        )
        .route("/api/schedules/{id}", delete(handlers::api_cancel_schedule))
        .with_state(service)
}

/// Strictly agent-scoped router mounted ONLY on `agent.sock`.
/// Unsetting `FLEET_RUN_TOKEN` or `setsid()` always returns 401 — never operator access.
fn agent_api_routes(service: Arc<FleetService>) -> Router {
    let auth_state = Arc::clone(&service);
    Router::new()
        .route("/api/health", get(handlers::api_health))
        .route("/api/doctor", get(handlers::api_doctor))
        .route("/api/agents", get(handlers::api_list_agents))
        .route("/api/agents/{name}", get(handlers::api_get_agent))
        .route("/api/agents/{name}/run", post(handlers::api_trigger_agent))
        .route(
            "/api/agents/{name}/messages",
            post(handlers::api_send_message),
        )
        .route("/api/agents/{name}/pause", post(handlers::api_pause_agent))
        .route(
            "/api/agents/{name}/unpause",
            post(handlers::api_unpause_agent),
        )
        .merge(routine_api_routes())
        .route("/api/sessions", get(handlers::api_list_sessions))
        .route("/api/sessions/{id}", get(handlers::api_get_session))
        .route("/api/sessions/{id}/raw", get(handlers::api_session_raw_log))
        .route("/api/questions", get(handlers::api_list_questions))
        .route("/api/questions/ask", post(handlers::api_ask))
        .route("/api/notify", post(handlers::api_notify))
        .route("/api/notifications", get(handlers::api_list_notifications))
        .route("/api/memory", get(handlers::api_list_memory))
        .route("/api/memory/charts", get(handlers::api_memory_charts))
        .route("/api/memory/file", get(handlers::api_read_memory))
        .route("/api/memory/append", post(handlers::api_append_memory))
        .route("/api/memory/search", get(handlers::api_search_memory))
        .route(
            "/api/metrics",
            get(handlers::api_list_metrics).post(handlers::api_record_metric),
        )
        .route("/api/artifacts", post(handlers::api_add_artifact))
        .route(
            "/api/sessions/{id}/artifacts",
            get(handlers::api_list_artifacts),
        )
        .route(
            "/api/schedules",
            get(handlers::api_list_schedules).post(handlers::api_add_schedule),
        )
        .route("/api/schedules/{id}", delete(handlers::api_cancel_schedule))
        .with_state(service)
        .layer(middleware::from_fn_with_state(
            auth_state,
            auth::require_agent_token,
        ))
}

/// Build the full TCP web router (static UI + `/auth` cookie exchange + token-protected API).
pub fn build_web_router(service: Arc<FleetService>, auth_cfg: WebAuthConfig) -> Router {
    let protected_api = operator_api_routes(Arc::clone(&service)).layer(
        middleware::from_fn_with_state(auth_cfg.clone(), auth::require_web_operator),
    );

    let exchange_state = auth::AuthExchangeState {
        auth: auth_cfg,
        service,
    };
    let public_routes = Router::new()
        .route("/", get(handlers::index_html))
        .route("/assets/{*path}", get(handlers::dashboard_asset))
        .route("/auth", get(auth::auth_exchange))
        .route("/api/events", get(handlers::deprecated_sse_gone))
        .with_state(exchange_state);

    public_routes
        .merge(protected_api)
        .layer(middleware::from_fn(auth::security_headers))
}

/// Build the `admin.sock` router (Unix `0600` socket for operator CLI with peer-PGID check).
pub fn build_admin_socket_router(service: Arc<FleetService>) -> Router {
    let peer_state = Arc::clone(&service);
    operator_api_routes(service).layer(middleware::from_fn_with_state(
        peer_state,
        auth::inject_uds_operator,
    ))
}

/// Build the `agent.sock` router (Unix `0600` socket for running agents only).
pub fn build_agent_socket_router(service: Arc<FleetService>) -> Router {
    agent_api_routes(service)
}

/// Bind the TCP listener for the authenticated web dashboard before spawning background loops.
pub async fn bind_web_tcp(host: &str, port: u16) -> Result<TcpListener> {
    TcpListener::bind((host, port))
        .await
        .map_err(|e| FleetError::io(format!("binding HTTP dashboard at {host}:{port}"), e))
}

/// Serve the authenticated web dashboard on an already-bound TCP listener.
pub async fn serve_bound_web_tcp(
    listener: TcpListener,
    service: Arc<FleetService>,
    auth_cfg: WebAuthConfig,
    shutdown: CancellationToken,
) -> Result<()> {
    let router = build_web_router(service, auth_cfg);
    axum::serve(listener, router)
        .with_graceful_shutdown(async move { shutdown.cancelled().await })
        .await
        .map_err(|e| FleetError::io("web dashboard server error", e))
}

/// Serve the authenticated web dashboard on TCP `host:port`.
pub async fn serve_web_tcp(
    host: &str,
    port: u16,
    service: Arc<FleetService>,
    auth_cfg: WebAuthConfig,
    shutdown: CancellationToken,
) -> Result<()> {
    let listener = bind_web_tcp(host, port).await?;
    serve_bound_web_tcp(listener, service, auth_cfg, shutdown).await
}

/// Bind a `0600` Unix domain socket inside an `0700` parent directory before spawning loops.
/// Binds to a temporary sibling socket, tightens permissions to `0600`, and atomically renames
/// into place so there is no window where a newly bound socket has default permissions.
pub fn bind_unix_socket(socket_path: &Path) -> Result<UnixListener> {
    let parent = socket_path.parent().ok_or_else(|| {
        FleetError::InvalidInput(format!(
            "socket path '{}' has no parent directory",
            socket_path.display()
        ))
    })?;
    fleet_store::atomic_fs::ensure_owner_dir(parent)?;

    if let Ok(meta) = std::fs::symlink_metadata(socket_path) {
        if meta.file_type().is_symlink() {
            return Err(FleetError::Forbidden(format!(
                "refusing to replace symlink at socket path {}",
                socket_path.display()
            )));
        }
        #[cfg(unix)]
        {
            use std::os::unix::fs::FileTypeExt;
            if !meta.file_type().is_socket() {
                return Err(FleetError::Forbidden(format!(
                    "refusing to remove non-socket file at {}",
                    socket_path.display()
                )));
            }
        }
        let _ = std::fs::remove_file(socket_path);
    }

    let file_name = socket_path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("fleet.sock");
    let tmp_path = parent.join(format!(".{file_name}.bind.{}", std::process::id()));
    let _ = std::fs::remove_file(&tmp_path);

    let listener = UnixListener::bind(&tmp_path)
        .map_err(|e| FleetError::io(format!("binding Unix socket {}", socket_path.display()), e))?;

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if let Err(e) = std::fs::set_permissions(&tmp_path, std::fs::Permissions::from_mode(0o600))
        {
            let _ = std::fs::remove_file(&tmp_path);
            return Err(FleetError::io(
                format!("chmod 0600 {}", socket_path.display()),
                e,
            ));
        }
    }

    if let Err(e) = std::fs::rename(&tmp_path, socket_path) {
        let _ = std::fs::remove_file(&tmp_path);
        return Err(FleetError::io(
            format!("renaming Unix socket into {}", socket_path.display()),
            e,
        ));
    }
    Ok(listener)
}

/// Serve an already-bound Unix domain socket with kernel peer-credential (`UdsPeerInfo`) info.
pub async fn serve_bound_unix_socket(
    listener: UnixListener,
    socket_path: &Path,
    router: Router,
    shutdown: CancellationToken,
) -> Result<()> {
    let path_cleanup = socket_path.to_path_buf();
    let res = axum::serve(
        listener,
        router.into_make_service_with_connect_info::<UdsPeerInfo>(),
    )
    .with_graceful_shutdown(async move { shutdown.cancelled().await })
    .await
    .map_err(|e| FleetError::io(format!("Unix socket server {}", path_cleanup.display()), e));
    let _ = tokio::fs::remove_file(&path_cleanup).await;
    res
}

/// Bind and serve an Axum router over a `0600` Unix domain socket.
pub async fn serve_unix_socket(
    socket_path: &Path,
    router: Router,
    shutdown: CancellationToken,
) -> Result<()> {
    let listener = bind_unix_socket(socket_path)?;
    serve_bound_unix_socket(listener, socket_path, router, shutdown).await
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::body::Body;
    use axum::http::{Request, StatusCode};
    use fleet_core::config::{FleetConfig, FleetPaths};
    use tower::ServiceExt;

    #[tokio::test]
    async fn tcp_api_rejects_unauthenticated_and_allows_valid_bearer_or_cookie() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();
        let auth = WebAuthConfig {
            token: Arc::new("super-secret-web-token-0123456789abcdef".to_owned()),
            cookie_secret: Arc::new("distinct-session-cookie-secret-9876543210".to_owned()),
            bind_host: Arc::new("127.0.0.1".to_owned()),
        };
        let app = build_web_router(svc, auth.clone());

        let unauth = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .header("host", "127.0.0.1:7420")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(unauth.status(), StatusCode::UNAUTHORIZED);

        // Cookie secret cannot be replayed as Authorization: Bearer.
        let cookie_as_bearer = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .header("host", "127.0.0.1:7420")
                    .header("authorization", format!("Bearer {}", auth.cookie_secret))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(cookie_as_bearer.status(), StatusCode::UNAUTHORIZED);

        // Raw bearer token cannot be used as Cookie.
        let bearer_as_cookie = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .header("host", "127.0.0.1:7420")
                    .header("cookie", format!("{SESSION_COOKIE_NAME}={}", auth.token))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(bearer_as_cookie.status(), StatusCode::UNAUTHORIZED);

        let authed = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .header("host", "127.0.0.1:7420")
                    .header("authorization", format!("Bearer {}", auth.token))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(authed.status(), StatusCode::OK);

        // Auth exchange rejects disallowed Host headers (DNS rebinding protection).
        let bad_host_exchange = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri(format!("/auth?token={}", auth.token))
                    .header("host", "evil.example")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(bad_host_exchange.status(), StatusCode::FORBIDDEN);

        // Static ES module and CSS assets are served with correct Content-Type.
        let app_js = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/assets/app.js")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(app_js.status(), StatusCode::OK);
        assert_eq!(
            app_js
                .headers()
                .get("content-type")
                .and_then(|v| v.to_str().ok()),
            Some("application/javascript; charset=utf-8")
        );

        let missing_asset = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/assets/does-not-exist.js")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(missing_asset.status(), StatusCode::NOT_FOUND);

        // Auth exchange sets distinct HttpOnly cookie plus Cache-Control: no-store and Referrer-Policy: no-referrer.
        let exchange = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri(format!("/auth?token={}", auth.token))
                    .header("host", "127.0.0.1:7420")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(exchange.status(), StatusCode::SEE_OTHER);
        let set_cookie = exchange
            .headers()
            .get("set-cookie")
            .and_then(|v| v.to_str().ok())
            .unwrap();
        assert!(set_cookie.contains(auth.cookie_secret.as_str()));
        assert!(!set_cookie.contains(auth.token.as_str()));
        assert_eq!(
            exchange
                .headers()
                .get("cache-control")
                .and_then(|v| v.to_str().ok()),
            Some("no-store")
        );
        assert_eq!(
            exchange
                .headers()
                .get("referrer-policy")
                .and_then(|v| v.to_str().ok()),
            Some("no-referrer")
        );

        // Valid cookie authenticates same-origin requests.
        let authed_cookie = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .header("host", "127.0.0.1:7420")
                    .header(
                        "cookie",
                        format!("{SESSION_COOKIE_NAME}={}", auth.cookie_secret),
                    )
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(authed_cookie.status(), StatusCode::OK);

        // Cross-port GET (e.g. WebSocket upgrade from another local app) must be blocked by Origin check.
        let cross_port_ws = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/live")
                    .header("host", "127.0.0.1:7420")
                    .header("origin", "http://127.0.0.1:3000")
                    .header(
                        "cookie",
                        format!("{SESSION_COOKIE_NAME}={}", auth.cookie_secret),
                    )
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(cross_port_ws.status(), StatusCode::FORBIDDEN);

        // Cross-origin POST with valid cookie must be blocked by Origin check.
        let csrf = app
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/notify")
                    .header("host", "127.0.0.1:7420")
                    .header("origin", "https://evil.example")
                    .header(
                        "cookie",
                        format!("{SESSION_COOKIE_NAME}={}", auth.cookie_secret),
                    )
                    .header("content-type", "application/json")
                    .body(Body::from(r#"{"body":"pwned"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(csrf.status(), StatusCode::FORBIDDEN);
    }

    #[tokio::test]
    async fn agent_socket_never_falls_back_to_operator() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();
        let app = build_agent_socket_router(svc);

        let resp = app
            .oneshot(
                Request::builder()
                    .uri("/api/agents")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);
    }
}
