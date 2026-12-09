use std::sync::Arc;

use axum::extract::connect_info::Connected;
use axum::extract::{ConnectInfo, Query, Request, State};
use axum::http::header::{
    AUTHORIZATION, CACHE_CONTROL, CONTENT_SECURITY_POLICY, COOKIE, HOST, LOCATION, ORIGIN,
    REFERRER_POLICY, SET_COOKIE, X_CONTENT_TYPE_OPTIONS, X_FRAME_OPTIONS,
};
use axum::http::uri::{Authority, Uri};
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use axum::serve::IncomingStream;
use cookie::{Cookie, SameSite};
use fleet_core::caller::Caller;
use fleet_core::error::FleetError;
use fleet_runtime::FleetService;
use nix::unistd::{Pid, getpgid};
use serde::Deserialize;
use subtle::ConstantTimeEq;
use tokio::net::UnixListener;

use crate::error::ApiError;

pub const SESSION_COOKIE_NAME: &str = "fleet_session";

const DASHBOARD_CSP: &str = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self' ws: wss:; frame-ancestors 'none'; base-uri 'none'";

/// Kernel-verified peer process identity attached to incoming `admin.sock` connections.
#[derive(Debug, Clone, Copy, Default)]
pub struct UdsPeerInfo {
    pub uid: Option<u32>,
    pub pid: Option<i32>,
    pub pgid: Option<i32>,
}

impl Connected<IncomingStream<'_, UnixListener>> for UdsPeerInfo {
    fn connect_info(stream: IncomingStream<'_, UnixListener>) -> Self {
        let cred = stream.io().peer_cred().ok();
        let uid = cred.map(|c| c.uid());
        let pid = cred.and_then(|c| c.pid());
        let pgid = pid.and_then(|p| getpgid(Some(Pid::from_raw(p))).ok().map(Pid::as_raw));
        Self { uid, pid, pgid }
    }
}

#[derive(Clone)]
pub struct WebAuthConfig {
    /// Bearer token (`$FLEET_HOME/web.token`) accepted via `Authorization: Bearer` and `/auth?token=...`.
    pub token: Arc<String>,
    /// Separate browser cookie secret (`$FLEET_HOME/web.cookie`) accepted ONLY via `Cookie`.
    pub cookie_secret: Arc<String>,
    pub bind_host: Arc<String>,
}

impl std::fmt::Debug for WebAuthConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WebAuthConfig")
            .field("bind_host", &self.bind_host)
            .finish_non_exhaustive()
    }
}

#[derive(Clone)]
pub struct AuthExchangeState {
    pub auth: WebAuthConfig,
    pub service: Arc<FleetService>,
}

impl std::fmt::Debug for AuthExchangeState {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("AuthExchangeState")
            .field("auth", &self.auth)
            .finish_non_exhaustive()
    }
}

#[derive(Debug, Deserialize)]
pub struct AuthQuery {
    #[serde(default)]
    pub token: Option<String>,
    #[serde(default)]
    pub nonce: Option<String>,
    #[serde(default)]
    pub next: Option<String>,
}

/// Exchange either a single-use short-lived nonce (`?nonce=...`, preferred for `fleet open`)
/// or the local `web.token` (`?token=...`) for an `HttpOnly; SameSite=Strict` session cookie.
pub async fn auth_exchange(
    State(state): State<AuthExchangeState>,
    headers: HeaderMap,
    Query(q): Query<AuthQuery>,
) -> Response {
    if !host_header_is_allowed(&headers, &state.auth.bind_host) {
        return ApiError(FleetError::Forbidden("disallowed Host header".to_owned()))
            .into_response();
    }
    let authed = if let Some(nonce) = q.nonce.as_deref() {
        state.service.consume_web_auth_nonce(nonce).await
    } else if let Some(token) = q.token.as_deref() {
        constant_time_eq(token.as_bytes(), state.auth.token.as_bytes())
    } else {
        false
    };
    if !authed {
        return ApiError(FleetError::Unauthorized(
            "invalid or expired fleet web token".to_owned(),
        ))
        .into_response();
    }

    let cookie = Cookie::build((SESSION_COOKIE_NAME, state.auth.cookie_secret.as_str()))
        .http_only(true)
        .same_site(SameSite::Strict)
        .path("/")
        .build()
        .to_string();
    let redirect_target = q
        .next
        .as_deref()
        .filter(|s| is_safe_redirect_path(s))
        .unwrap_or("/");

    let mut resp = StatusCode::SEE_OTHER.into_response();
    if let Ok(val) = HeaderValue::from_str(&cookie) {
        resp.headers_mut().insert(SET_COOKIE, val);
    }
    if let Ok(loc) = HeaderValue::from_str(redirect_target) {
        resp.headers_mut().insert(LOCATION, loc);
    }
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    resp.headers_mut()
        .insert(REFERRER_POLICY, HeaderValue::from_static("no-referrer"));
    resp
}

fn is_safe_redirect_path(path: &str) -> bool {
    path.starts_with('/')
        && !path.starts_with("//")
        && !path.contains('\\')
        && !path.chars().any(char::is_control)
}

/// Apply standard defensive HTTP headers to every TCP web response.
pub async fn security_headers(req: Request, next: Next) -> Response {
    let mut resp = next.run(req).await;
    let headers = resp.headers_mut();
    headers
        .entry(CONTENT_SECURITY_POLICY)
        .or_insert_with(|| HeaderValue::from_static(DASHBOARD_CSP));
    headers
        .entry(X_FRAME_OPTIONS)
        .or_insert_with(|| HeaderValue::from_static("DENY"));
    headers
        .entry(X_CONTENT_TYPE_OPTIONS)
        .or_insert_with(|| HeaderValue::from_static("nosniff"));
    headers
        .entry(REFERRER_POLICY)
        .or_insert_with(|| HeaderValue::from_static("no-referrer"));
    resp
}

/// Middleware protecting TCP HTTP/WS `/api/*` endpoints against unauthenticated local processes
/// (including scoped running agents), cross-origin browser CSRF, and cross-port WS hijacking.
pub async fn require_web_operator(
    State(cfg): State<WebAuthConfig>,
    mut req: Request,
    next: Next,
) -> Response {
    if !host_is_allowed(&req, &cfg.bind_host) {
        return ApiError(FleetError::Forbidden("disallowed Host header".to_owned()))
            .into_response();
    }

    if !origin_header_is_allowed(&req) {
        return ApiError(FleetError::Forbidden(
            "cross-origin request blocked".to_owned(),
        ))
        .into_response();
    }

    let authed = if let Some(bearer) = extract_bearer(&req) {
        constant_time_eq(bearer.as_bytes(), cfg.token.as_bytes())
    } else if let Some(cookie) = extract_cookie(&req, SESSION_COOKIE_NAME) {
        constant_time_eq(cookie.as_bytes(), cfg.cookie_secret.as_bytes())
    } else {
        return ApiError(FleetError::Unauthorized(
            "missing fleet session cookie or bearer token (run `fleet open`)".to_owned(),
        ))
        .into_response();
    };

    if !authed {
        return ApiError(FleetError::Unauthorized(
            "invalid fleet web token or session cookie".to_owned(),
        ))
        .into_response();
    }

    req.extensions_mut().insert(Caller::Operator);
    next.run(req).await
}

/// Middleware for `admin.sock`: fails CLOSED unless kernel peer credentials (`uid`, `pid`, `pgid`)
/// match the daemon's effective UID and do NOT belong to an active supervised agent process group.
pub async fn inject_uds_operator(
    State(service): State<Arc<FleetService>>,
    mut req: Request,
    next: Next,
) -> Response {
    let Some(ConnectInfo(peer)) = req.extensions().get::<ConnectInfo<UdsPeerInfo>>().copied()
    else {
        tracing::warn!("blocked admin.sock request with missing kernel peer credentials");
        return ApiError(FleetError::Forbidden(
            "admin.sock requires kernel-verified peer credentials".to_owned(),
        ))
        .into_response();
    };

    #[cfg(unix)]
    {
        let expected_uid = nix::unistd::geteuid().as_raw();
        if peer.uid != Some(expected_uid) {
            tracing::warn!(
                peer_uid = ?peer.uid,
                expected_uid,
                "blocked admin.sock peer with mismatched UID"
            );
            return ApiError(FleetError::Forbidden(
                "admin.sock peer UID does not match daemon owner".to_owned(),
            ))
            .into_response();
        }
    }

    let (Some(pid), Some(pgid)) = (peer.pid, peer.pgid) else {
        tracing::warn!(
            peer_pid = ?peer.pid,
            peer_pgid = ?peer.pgid,
            "blocked admin.sock request with unresolvable peer PID/PGID"
        );
        return ApiError(FleetError::Forbidden(
            "admin.sock could not verify peer process group".to_owned(),
        ))
        .into_response();
    };

    if service.is_active_session_pgid(pgid) {
        tracing::warn!(
            peer_pid = pid,
            peer_pgid = pgid,
            "blocked active agent session from accessing operator admin.sock"
        );
        return ApiError(FleetError::Forbidden(
            "active agent sessions cannot access admin.sock; use FLEET_AGENT_SOCKET with FLEET_RUN_TOKEN"
                .to_owned(),
        ))
        .into_response();
    }

    req.extensions_mut().insert(Caller::Operator);
    next.run(req).await
}

/// Middleware for `agent.sock`: REQUIRES a valid `Authorization: Bearer <FLEET_RUN_TOKEN>`
/// and injects `Caller::Agent(auth)`. Never falls back to operator privileges.
pub async fn require_agent_token(
    State(service): State<Arc<FleetService>>,
    mut req: Request,
    next: Next,
) -> Response {
    let Some(token) = extract_bearer(&req) else {
        return ApiError(FleetError::Unauthorized(
            "agent socket requires Authorization: Bearer <FLEET_RUN_TOKEN>".to_owned(),
        ))
        .into_response();
    };
    let Some(auth) = service.authenticate_agent_token(&token).await else {
        return ApiError(FleetError::Unauthorized(
            "invalid or expired FLEET_RUN_TOKEN".to_owned(),
        ))
        .into_response();
    };
    req.extensions_mut().insert(Caller::Agent(auth));
    next.run(req).await
}

fn extract_bearer(req: &Request) -> Option<String> {
    let raw = req.headers().get(AUTHORIZATION)?.to_str().ok()?;
    let token = raw.strip_prefix("Bearer ")?.trim();
    (!token.is_empty()).then(|| token.to_owned())
}

fn extract_cookie(req: &Request, name: &str) -> Option<String> {
    for header in req.headers().get_all(COOKIE) {
        let Ok(raw) = header.to_str() else {
            continue;
        };
        for pair in Cookie::split_parse(raw).flatten() {
            if pair.name() == name && !pair.value().is_empty() {
                return Some(pair.value().to_owned());
            }
        }
    }
    None
}

fn origin_header_is_allowed(req: &Request) -> bool {
    let Some(raw) = req.headers().get(ORIGIN) else {
        return true;
    };
    let Ok(origin) = raw.to_str() else {
        return false;
    };
    origin_matches_host(origin, req)
}

fn parse_host_authority(headers: &HeaderMap) -> Option<Authority> {
    let host_raw = headers.get(HOST)?.to_str().ok()?;
    let auth: Authority = host_raw.parse().ok()?;
    (!auth.as_str().contains('@')).then_some(auth)
}

fn host_header_is_allowed(headers: &HeaderMap, bind_host: &str) -> bool {
    let Some(auth) = parse_host_authority(headers) else {
        return false;
    };
    let host = auth.host();
    host.eq_ignore_ascii_case("127.0.0.1")
        || host.eq_ignore_ascii_case("localhost")
        || host == "[::1]"
        || host.eq_ignore_ascii_case(bind_host)
}

fn host_is_allowed(req: &Request, bind_host: &str) -> bool {
    host_header_is_allowed(req.headers(), bind_host)
}

fn origin_matches_host(origin: &str, req: &Request) -> bool {
    let Some(host_auth) = parse_host_authority(req.headers()) else {
        return false;
    };
    if origin.ends_with('/') {
        return false;
    }
    let Ok(uri) = origin.parse::<Uri>() else {
        return false;
    };
    if !matches!(uri.scheme_str(), Some("http" | "https"))
        || uri.path() != "/"
        || uri.query().is_some()
    {
        return false;
    }
    let Some(origin_auth) = uri.authority() else {
        return false;
    };
    !origin_auth.as_str().contains('@')
        && origin_auth.host().eq_ignore_ascii_case(host_auth.host())
        && origin_auth.port_u16() == host_auth.port_u16()
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    bool::from(a.ct_eq(b))
}

#[cfg(test)]
mod tests {
    use axum::body::Body;

    use super::*;

    #[test]
    fn constant_time_eq_works() {
        assert!(constant_time_eq(b"secret", b"secret"));
        assert!(!constant_time_eq(b"secret", b"secrex"));
        assert!(!constant_time_eq(b"secret", b"short"));
    }

    #[test]
    fn redirect_path_rejects_protocol_relative_backslashes_and_controls() {
        assert!(is_safe_redirect_path("/"));
        assert!(is_safe_redirect_path("/agents/demo"));
        assert!(!is_safe_redirect_path("//evil.example"));
        assert!(!is_safe_redirect_path("/\\evil.example"));
        assert!(!is_safe_redirect_path("https://evil.example"));
        assert!(!is_safe_redirect_path("/foo\r\nSet-Cookie: x=1"));
    }

    #[test]
    fn host_and_origin_guards_reject_missing_host_and_cross_port_origins() {
        let no_host = Request::builder()
            .uri("/api/live")
            .body(Body::empty())
            .unwrap();
        assert!(!host_is_allowed(&no_host, "127.0.0.1"));

        let cross_port_ws = Request::builder()
            .uri("/api/live")
            .header(HOST, "127.0.0.1:7420")
            .header(ORIGIN, "http://127.0.0.1:3000")
            .body(Body::empty())
            .unwrap();
        assert!(host_is_allowed(&cross_port_ws, "127.0.0.1"));
        assert!(!origin_header_is_allowed(&cross_port_ws));

        let same_origin_ws = Request::builder()
            .uri("/api/live")
            .header(HOST, "127.0.0.1:7420")
            .header(ORIGIN, "http://127.0.0.1:7420")
            .body(Body::empty())
            .unwrap();
        assert!(origin_header_is_allowed(&same_origin_ws));

        let non_ascii_origin = Request::builder()
            .uri("/api/live")
            .header(HOST, "127.0.0.1:7420")
            .header(ORIGIN, HeaderValue::from_bytes(b"http://\xff").unwrap())
            .body(Body::empty())
            .unwrap();
        assert!(!origin_header_is_allowed(&non_ascii_origin));

        let ipv6_same_origin = Request::builder()
            .uri("/api/live")
            .header(HOST, "[::1]:7420")
            .header(ORIGIN, "http://[::1]:7420")
            .body(Body::empty())
            .unwrap();
        assert!(host_is_allowed(&ipv6_same_origin, "127.0.0.1"));
        assert!(origin_header_is_allowed(&ipv6_same_origin));

        let origin_with_path = Request::builder()
            .uri("/api/live")
            .header(HOST, "127.0.0.1:7420")
            .header(ORIGIN, "http://127.0.0.1:7420/evil")
            .body(Body::empty())
            .unwrap();
        assert!(!origin_header_is_allowed(&origin_with_path));

        let cookie_req = Request::builder()
            .uri("/api/live")
            .header(COOKIE, "other=1; fleet_session=tok123; trailing=2")
            .body(Body::empty())
            .unwrap();
        assert_eq!(
            extract_cookie(&cookie_req, SESSION_COOKIE_NAME).as_deref(),
            Some("tok123")
        );
    }
}
