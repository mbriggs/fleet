//! Zero-TLS HTTP/1.1 client over Unix domain sockets (`admin.sock` or `agent.sock`).

use std::path::PathBuf;

use anyhow::{Context, Result, bail};
use bytes::Bytes;
use fleet_api::ErrorResponse;
use fleet_core::config::FleetPaths;
use http::{Method, Request, StatusCode};
use http_body_util::{BodyExt, Full, Limited};
use hyper::client::conn::http1;
use hyper_util::rt::TokioIo;
use serde::Serialize;
use serde::de::DeserializeOwned;
use tokio::net::UnixStream;

const MAX_RESPONSE_BYTES: usize = 16 * 1024 * 1024;

/// True when the current process appears to be running inside a supervised Fleet agent session.
///
/// Checks session-scoped markers (`FLEET_RUN_TOKEN`, `FLEET_RUN_ID`, `FLEET_AGENT_ID`) rather
/// than path overrides like `FLEET_AGENT_SOCKET`, which operators and test harnesses legitimately
/// pass when starting a daemon or pointing the CLI at an isolated lane.
#[must_use]
pub fn is_agent_env() -> bool {
    ["FLEET_RUN_TOKEN", "FLEET_RUN_ID", "FLEET_AGENT_ID"]
        .into_iter()
        .any(|key| std::env::var(key).is_ok_and(|val| !val.trim().is_empty()))
}

/// Lightweight HTTP/1.1 client talking to the daemon over `admin.sock` or `agent.sock`.
#[derive(Clone)]
pub struct UdsClient {
    socket_path: PathBuf,
    bearer_token: Option<String>,
}

impl std::fmt::Debug for UdsClient {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("UdsClient")
            .field("socket_path", &self.socket_path)
            .field("has_bearer_token", &self.bearer_token.is_some())
            .finish()
    }
}

impl UdsClient {
    /// Resolve the appropriate daemon socket from environment:
    /// inside an agent session (`FLEET_RUN_TOKEN`, `FLEET_RUN_ID`, or `FLEET_AGENT_ID` set),
    /// always connects to `agent.sock` and never falls back to `admin.sock`.
    #[must_use]
    pub fn from_env(paths: &FleetPaths) -> Self {
        let token = std::env::var("FLEET_RUN_TOKEN")
            .ok()
            .map(|t| t.trim().to_owned())
            .filter(|t| !t.is_empty());
        if is_agent_env() {
            return Self {
                socket_path: paths.agent_socket.clone(),
                bearer_token: token,
            };
        }
        Self {
            socket_path: paths.admin_socket.clone(),
            bearer_token: None,
        }
    }

    #[must_use]
    pub fn for_admin(paths: &FleetPaths) -> Self {
        Self {
            socket_path: paths.admin_socket.clone(),
            bearer_token: None,
        }
    }

    pub async fn get<R: DeserializeOwned>(&self, path_and_query: &str) -> Result<R> {
        self.send_json(Method::GET, path_and_query, Option::<&()>::None)
            .await
    }

    pub async fn post<B: Serialize, R: DeserializeOwned>(
        &self,
        path_and_query: &str,
        body: &B,
    ) -> Result<R> {
        self.send_json(Method::POST, path_and_query, Some(body))
            .await
    }

    pub async fn post_empty<R: DeserializeOwned>(&self, path_and_query: &str) -> Result<R> {
        self.send_json(Method::POST, path_and_query, Option::<&()>::None)
            .await
    }

    pub async fn put<B: Serialize, R: DeserializeOwned>(
        &self,
        path_and_query: &str,
        body: &B,
    ) -> Result<R> {
        self.send_json(Method::PUT, path_and_query, Some(body))
            .await
    }

    pub async fn delete<R: DeserializeOwned>(&self, path_and_query: &str) -> Result<R> {
        self.send_json(Method::DELETE, path_and_query, Option::<&()>::None)
            .await
    }

    async fn send_json<B: Serialize, R: DeserializeOwned>(
        &self,
        method: Method,
        path_and_query: &str,
        body: Option<&B>,
    ) -> Result<R> {
        let stream = UnixStream::connect(&self.socket_path)
            .await
            .with_context(|| {
                format!(
                    "could not connect to fleet daemon at {} (is `fleet daemon` running?)",
                    self.socket_path.display()
                )
            })?;

        #[cfg(unix)]
        {
            let expected_uid = nix::unistd::geteuid().as_raw();
            let peer_uid = stream
                .peer_cred()
                .context("reading daemon socket peer credentials")?
                .uid();
            if peer_uid != expected_uid {
                bail!(
                    "refusing to communicate with daemon socket {} owned by uid {peer_uid} (expected {expected_uid})",
                    self.socket_path.display()
                );
            }
        }

        let (mut sender, conn) = http1::handshake(TokioIo::new(stream))
            .await
            .context("HTTP handshake over Unix socket failed")?;

        tokio::spawn(async move {
            let _ = conn.await;
        });

        let payload = match body {
            Some(b) => Bytes::from(serde_json::to_vec(b).context("serializing request body")?),
            None => Bytes::new(),
        };

        let mut builder = Request::builder()
            .method(method)
            .uri(path_and_query)
            .header("host", "localhost");

        if !payload.is_empty() {
            builder = builder.header("content-type", "application/json");
        }
        if let Some(token) = &self.bearer_token {
            builder = builder.header("authorization", format!("Bearer {token}"));
        }

        let req = builder
            .body(Full::new(payload))
            .context("building HTTP request")?;

        let resp = sender
            .send_request(req)
            .await
            .context("sending request to fleet daemon")?;

        let status = resp.status();
        let bytes = Limited::new(resp.into_body(), MAX_RESPONSE_BYTES)
            .collect()
            .await
            .map_err(|e| anyhow::anyhow!("reading response body: {e}"))?
            .to_bytes();

        if !status.is_success() {
            let detail = serde_json::from_slice::<ErrorResponse>(&bytes).map_or_else(
                |_| String::from_utf8_lossy(&bytes).into_owned(),
                |e| e.error,
            );
            bail!(format_http_error(status, &detail));
        }

        serde_json::from_slice(&bytes).with_context(|| {
            format!(
                "decoding JSON response from {path_and_query}: {}",
                String::from_utf8_lossy(&bytes)
            )
        })
    }
}

fn format_http_error(status: StatusCode, detail: &str) -> String {
    if detail.trim().is_empty() {
        format!("daemon returned HTTP {status}")
    } else {
        detail.trim().to_owned()
    }
}
