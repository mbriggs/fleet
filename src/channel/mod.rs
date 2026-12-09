pub mod macos;
pub mod telegram;

use std::collections::HashMap;
use std::sync::Arc;

use anyhow::Result;
use tokio::sync::{Mutex, broadcast, oneshot};

use crate::config::{FleetConfig, SecretsStore};
use crate::db::{Database, NewMessage};
use crate::domain::{DashboardEvent, MessageKind, MessageRecord, MessageStatus};

/// Coordinates outbound notifications/questions across Dashboard SSE, Telegram, and macOS,
/// and wakes inline `fleet ask` waiters when an answer arrives promptly.
#[derive(Clone)]
pub struct ChannelHub {
    db: Database,
    events_tx: broadcast::Sender<DashboardEvent>,
    telegram: Option<Arc<telegram::TelegramClient>>,
    telegram_error: Option<String>,
    macos_enabled: bool,
    pending_waiters: Arc<Mutex<HashMap<String, oneshot::Sender<String>>>>,
}

impl std::fmt::Debug for ChannelHub {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ChannelHub")
            .field("telegram_configured", &self.telegram.is_some())
            .field("telegram_error", &self.telegram_error)
            .field("macos_enabled", &self.macos_enabled)
            .finish_non_exhaustive()
    }
}

impl ChannelHub {
    #[must_use]
    pub fn new(
        db: Database,
        config: &FleetConfig,
        secrets: &SecretsStore,
        events_tx: broadcast::Sender<DashboardEvent>,
    ) -> Self {
        let (telegram, telegram_error) = if config.telegram.enabled {
            let mut keys: Vec<&str> = vec![config.telegram.token_secret.as_str()];
            if let Some(uid_key) = config.telegram.user_id_secret.as_deref() {
                keys.push(uid_key);
            }
            match secrets.resolve_many(&keys, config.daemon_path.as_deref()) {
                Ok(resolved) => {
                    let token = resolved.get(&config.telegram.token_secret).cloned();
                    let chat_id = if let Some(id) = config.telegram.allowed_user_id {
                        Ok(Some(id))
                    } else if let Some(uid_key) = config.telegram.user_id_secret.as_deref() {
                        match resolved.get(uid_key) {
                            Some(raw_id) => raw_id
                                .trim()
                                .parse::<i64>()
                                .map(Some)
                                .map_err(|_| format!("secret '{uid_key}' did not resolve to a numeric Telegram user ID")),
                            None => Ok(None),
                        }
                    } else {
                        Ok(None)
                    };

                    match (token, chat_id) {
                        (Some(tok), Ok(Some(id))) => (
                            Some(Arc::new(telegram::TelegramClient::new(
                                tok,
                                id,
                                config.telegram.api_base_url.clone(),
                            ))),
                            None,
                        ),
                        (_, Err(err)) => {
                            tracing::warn!(error = %err, "invalid Telegram user ID secret");
                            (None, Some(err))
                        }
                        _ => {
                            let msg = format!(
                                "telegram is enabled in config.toml but token secret '{}' or allowed_user_id is missing",
                                config.telegram.token_secret
                            );
                            tracing::warn!("{msg}");
                            (None, Some(msg))
                        }
                    }
                }
                Err(err) => {
                    let msg = format!("failed resolving Telegram secrets: {err}");
                    tracing::warn!("{msg}");
                    (None, Some(msg))
                }
            }
        } else {
            (None, None)
        };

        Self {
            db,
            events_tx,
            telegram,
            telegram_error,
            macos_enabled: config.macos_notifications,
            pending_waiters: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    #[must_use]
    pub fn telegram_client(&self) -> Option<Arc<telegram::TelegramClient>> {
        self.telegram.clone()
    }

    #[must_use]
    pub fn telegram_error(&self) -> Option<&str> {
        self.telegram_error.as_deref()
    }

    pub fn emit_dashboard(&self, event: DashboardEvent) {
        let _ = self.events_tx.send(event);
    }

    /// Record and broadcast a fire-and-forget notification.
    pub async fn notify(
        &self,
        run_id: Option<&str>,
        job_name: Option<&str>,
        body: &str,
    ) -> Result<MessageRecord> {
        let id = uuid::Uuid::new_v4().to_string();
        let mut msg = self.db.create_message(&NewMessage {
            id: &id,
            run_id,
            job_name,
            kind: MessageKind::Notification,
            status: MessageStatus::Sent,
            body,
            options: &[],
        })?;

        if let Some(tg) = &self.telegram {
            let prefix = match (job_name, run_id) {
                (Some(j), Some(r)) => format!("[{j} · {}]\n", &r[..r.len().min(8)]),
                (Some(j), None) => format!("[{j}]\n"),
                _ => String::new(),
            };
            match tg.send_text(&format!("{prefix}{body}")).await {
                Ok(tg_id) => {
                    let ext = format!("telegram:{tg_id}");
                    let _ = self.db.set_message_external_id(&msg.id, &ext);
                    msg.external_id = Some(ext);
                }
                Err(err) => {
                    tracing::warn!(error = %err, "failed to send telegram notification");
                }
            }
        }

        if self.macos_enabled {
            let title = job_name.unwrap_or("fleet");
            macos::send_notification(title, body).await;
        }

        self.emit_dashboard(DashboardEvent::MessageCreated {
            message: msg.clone(),
        });
        Ok(msg)
    }

    /// Record a pending question, send it to channels, and register an inline waiter channel.
    pub async fn ask(
        &self,
        run_id: Option<&str>,
        job_name: Option<&str>,
        body: &str,
        options: &[String],
    ) -> Result<(MessageRecord, oneshot::Receiver<String>)> {
        let id = uuid::Uuid::new_v4().to_string();
        let mut msg = self.db.create_message(&NewMessage {
            id: &id,
            run_id,
            job_name,
            kind: MessageKind::Question,
            status: MessageStatus::Pending,
            body,
            options,
        })?;

        let (tx, rx) = oneshot::channel();
        {
            let mut waiters = self.pending_waiters.lock().await;
            waiters.insert(msg.id.clone(), tx);
        }

        if let Some(tg) = &self.telegram {
            let header = match (job_name, run_id) {
                (Some(j), Some(r)) => format!("Question from {j} ({}):\n\n", &r[..r.len().min(8)]),
                (Some(j), None) => format!("Question from {j}:\n\n"),
                _ => "Question from fleet:\n\n".to_owned(),
            };
            match tg
                .send_question(&msg.id, &format!("{header}{body}"), options)
                .await
            {
                Ok(tg_id) => {
                    let ext = format!("telegram:{tg_id}");
                    let _ = self.db.set_message_external_id(&msg.id, &ext);
                    msg.external_id = Some(ext);
                }
                Err(err) => {
                    tracing::warn!(error = %err, "failed to send telegram question");
                }
            }
        }

        if self.macos_enabled {
            let title = format!("fleet asks ({})", job_name.unwrap_or("agent"));
            macos::send_notification(&title, body).await;
        }

        self.emit_dashboard(DashboardEvent::MessageCreated {
            message: msg.clone(),
        });
        Ok((msg, rx))
    }

    /// Remove an expired inline waiter (when `fleet ask` transitions to parked mode).
    pub async fn drop_inline_waiter(&self, message_id: &str) {
        let mut waiters = self.pending_waiters.lock().await;
        waiters.remove(message_id);
    }

    /// Record an answer to a pending question. Returns `(message, delivered_inline)`.
    /// If `delivered_inline` is false, the caller should resume the parked run!
    pub async fn deliver_answer(&self, message_id: &str, answer: &str) -> Result<(MessageRecord, bool)> {
        let updated = self.db.answer_message(message_id, answer)?;
        self.emit_dashboard(DashboardEvent::MessageAnswered {
            message_id: message_id.to_owned(),
            answer: answer.to_owned(),
        });

        let waiter = {
            let mut waiters = self.pending_waiters.lock().await;
            waiters.remove(message_id)
        };
        let delivered_inline = waiter.is_some_and(|tx| tx.send(answer.to_owned()).is_ok());
        Ok((updated, delivered_inline))
    }
}
