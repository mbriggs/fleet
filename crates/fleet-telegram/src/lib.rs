//! Isolated Telegram Bot API client (`reqwest` + `rustls`).
//! Compiles in parallel with `fleet-store`, `fleet-harness`, `fleet-runtime`, `fleet-web`, and `fleet-cli`.

pub mod format;

use std::time::Duration;

use fleet_core::error::{FleetError, Result};
use fleet_core::ids::{AgentId, QuestionId, clip_chars};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};

const MAX_TELEGRAM_LEN: usize = 3_900;
const MAX_OUTBOUND_CHUNKS: usize = 5;
const MAX_CALLBACK_TEXT_CHARS: usize = 200;
const MAX_RESPONSE_BYTES: usize = 4 * 1024 * 1024;
const PARSE_MODE_HTML: &str = "HTML";

/// Authenticated Telegram Bot API client locked strictly to one numeric user/DM chat ID.
#[derive(Clone)]
pub struct TelegramClient {
    http: reqwest::Client,
    token: String,
    api_base: String,
    allowed_user_id: i64,
}

impl std::fmt::Debug for TelegramClient {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("TelegramClient")
            .field("api_base", &self.api_base)
            .field("allowed_user_id", &self.allowed_user_id)
            .finish_non_exhaustive()
    }
}

/// Result of a `getUpdates` poll: always carries the raw next offset (even if every update
/// in the batch was rejected/unsupported) so the polling cursor never stalls or spins.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PollBatch {
    pub next_offset: Option<i64>,
    pub updates: Vec<VerifiedUpdate>,
}

/// Verified inbound Telegram event after strict sender & DM chat filtering.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InboundEvent {
    CallbackAnswer {
        callback_id: String,
        question_id: QuestionId,
        option_index: usize,
    },
    ReplyToMessage {
        reply_to_external_id: String,
        text: String,
    },
    SlashCommand {
        command: String,
        args: String,
    },
    FreeformMessage {
        text: String,
    },
}

/// A polled Telegram update bundled with its monotonic update ID.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VerifiedUpdate {
    pub update_id: i64,
    pub event: InboundEvent,
}

impl TelegramClient {
    pub fn new(token: &str, allowed_user_id: i64, api_base_url: Option<&str>) -> Result<Self> {
        if allowed_user_id <= 0 {
            return Err(FleetError::Config(
                "telegram.allowed_user_id must be a positive numeric Telegram user ID".to_owned(),
            ));
        }
        let token = validate_bot_token(token)?;
        let api_base = validate_api_base_url(api_base_url)?;

        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(10))
            .timeout(Duration::from_secs(45))
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .map_err(|e| FleetError::Internal(format!("building telegram HTTP client: {e}")))?;

        Ok(Self {
            http,
            token,
            api_base,
            allowed_user_id,
        })
    }

    #[must_use]
    pub const fn allowed_user_id(&self) -> i64 {
        self.allowed_user_id
    }

    fn endpoint(&self, method: &str) -> String {
        format!("{}/bot{}/{method}", self.api_base, self.token)
    }

    /// Redact the bot token and any `/bot.../` URL segment before surfacing or logging errors.
    fn redact(&self, text: &str) -> String {
        let mut out = if self.token.is_empty() {
            text.to_owned()
        } else {
            text.replace(&self.token, "<REDACTED>")
        };
        while let Some(pos) = out.find("/bot") {
            let after = &out[pos + 4..];
            let seg_len = after
                .find(|c: char| c == '/' || c.is_whitespace())
                .unwrap_or(after.len());
            if seg_len > 0 && &after[..seg_len] != "<REDACTED>" {
                out.replace_range(pos + 4..pos + 4 + seg_len, "<REDACTED>");
            } else {
                break;
            }
        }
        out
    }

    async fn decode_bounded_json<T: DeserializeOwned>(
        &self,
        mut resp: reqwest::Response,
        label: &str,
    ) -> Result<TgApiResponse<T>> {
        let mut bytes = Vec::new();
        while let Some(chunk) = resp.chunk().await.map_err(|e| {
            FleetError::Internal(self.redact(&format!("reading {label}: {}", e.without_url())))
        })? {
            if bytes.len().saturating_add(chunk.len()) > MAX_RESPONSE_BYTES {
                return Err(FleetError::Internal(format!(
                    "telegram {label} response exceeded {MAX_RESPONSE_BYTES} bytes"
                )));
            }
            bytes.extend_from_slice(&chunk);
        }
        serde_json::from_slice(&bytes)
            .map_err(|e| FleetError::Internal(self.redact(&format!("decoding {label}: {e}"))))
    }

    pub async fn get_me(&self) -> Result<String> {
        let resp = self
            .http
            .get(self.endpoint("getMe"))
            .send()
            .await
            .map_err(|e| {
                FleetError::Internal(
                    self.redact(&format!("telegram getMe failed: {}", e.without_url())),
                )
            })?;
        let parsed: TgApiResponse<TgUser> = self.decode_bounded_json(resp, "getMe").await?;
        if !parsed.ok {
            let desc = self.redact(parsed.description.as_deref().unwrap_or("unknown"));
            return Err(FleetError::Internal(format!(
                "telegram getMe error: {desc}"
            )));
        }
        Ok(parsed
            .result
            .and_then(|u| u.username)
            .unwrap_or_else(|| "bot".to_owned()))
    }

    pub async fn send_message(&self, text: &str) -> Result<String> {
        let html = format::markdown_to_telegram_html(text);
        self.send_html(&html, None).await
    }

    pub async fn send_notification(
        &self,
        agent_id: Option<&AgentId>,
        body: &str,
    ) -> Result<String> {
        let html = format::format_notification_html(agent_id, body);
        self.send_html(&html, None).await
    }

    pub async fn send_question(
        &self,
        question_id: &QuestionId,
        agent_id: Option<&AgentId>,
        body: &str,
        options: &[String],
    ) -> Result<String> {
        let html = format::format_question_html(agent_id, &question_id.short(), body);

        let reply_markup = if options.is_empty() {
            None
        } else {
            let rows: Vec<Vec<InlineKeyboardButton>> = options
                .iter()
                .enumerate()
                .map(|(idx, opt)| {
                    vec![InlineKeyboardButton {
                        text: clip_chars(opt, 64),
                        callback_data: format!("ask:{}:{idx}", question_id.as_str()),
                    }]
                })
                .collect();
            Some(InlineKeyboardMarkup {
                inline_keyboard: rows,
            })
        };

        self.send_html(&html, reply_markup).await
    }

    async fn send_html(
        &self,
        html: &str,
        mut reply_markup: Option<InlineKeyboardMarkup>,
    ) -> Result<String> {
        let chunks = format::split_telegram_html(html, MAX_TELEGRAM_LEN, MAX_OUTBOUND_CHUNKS);
        let last_idx = chunks.len().saturating_sub(1);
        let mut last_id = String::new();
        for (idx, chunk) in chunks.into_iter().enumerate() {
            let payload = SendMessagePayload {
                chat_id: self.allowed_user_id,
                text: chunk,
                parse_mode: Some(PARSE_MODE_HTML),
                reply_markup: if idx == last_idx {
                    reply_markup.take()
                } else {
                    None
                },
            };
            last_id = self.post_send_message(&payload).await?;
        }
        Ok(last_id)
    }

    pub async fn answer_callback(&self, callback_query_id: &str, text: &str) -> Result<()> {
        let clipped = clip_chars(text, MAX_CALLBACK_TEXT_CHARS);
        let resp = self
            .http
            .post(self.endpoint("answerCallbackQuery"))
            .json(&serde_json::json!({
                "callback_query_id": callback_query_id,
                "text": clipped,
            }))
            .send()
            .await
            .map_err(|e| {
                FleetError::Internal(
                    self.redact(&format!("answerCallbackQuery failed: {}", e.without_url())),
                )
            })?;
        if !resp.status().is_success() {
            return Err(FleetError::Internal(format!(
                "answerCallbackQuery HTTP {}",
                resp.status()
            )));
        }
        Ok(())
    }

    pub async fn poll_updates(&self, offset: i64, timeout_secs: u64) -> Result<PollBatch> {
        let resp = self
            .http
            .get(self.endpoint("getUpdates"))
            .query(&[
                ("offset", offset.to_string()),
                ("timeout", timeout_secs.to_string()),
                (
                    "allowed_updates",
                    "[\"message\",\"callback_query\"]".to_owned(),
                ),
            ])
            .send()
            .await
            .map_err(|e| {
                FleetError::Internal(
                    self.redact(&format!("telegram getUpdates failed: {}", e.without_url())),
                )
            })?;
        let parsed: TgApiResponse<Vec<TgUpdate>> =
            self.decode_bounded_json(resp, "getUpdates").await?;
        if !parsed.ok {
            let desc = self.redact(parsed.description.as_deref().unwrap_or("unknown"));
            return Err(FleetError::Internal(format!(
                "telegram getUpdates error: {desc}"
            )));
        }

        Ok(self.classify_batch(parsed.result.unwrap_or_default()))
    }

    fn classify_batch(&self, raw: Vec<TgUpdate>) -> PollBatch {
        let next_offset = raw.iter().map(|u| u.update_id.saturating_add(1)).max();
        let updates = raw
            .into_iter()
            .filter_map(|u| self.classify_update(u))
            .collect();
        PollBatch {
            next_offset,
            updates,
        }
    }

    fn classify_update(&self, update: TgUpdate) -> Option<VerifiedUpdate> {
        let event = if let Some(cb) = update.callback_query {
            self.classify_callback(cb)?
        } else {
            self.classify_message(update.message?)?
        };
        Some(VerifiedUpdate {
            update_id: update.update_id,
            event,
        })
    }

    fn classify_callback(&self, cb: TgCallbackQuery) -> Option<InboundEvent> {
        // Require non-bot sender AND an attached private DM message matching allowed_user_id.
        if cb.from.id != self.allowed_user_id || cb.from.is_bot == Some(true) {
            return None;
        }
        let msg = cb.message.as_ref()?;
        if msg.chat.id != self.allowed_user_id {
            return None;
        }
        if let Some(kind) = msg.chat.kind.as_deref()
            && kind != "private"
        {
            return None;
        }
        let (question_id, option_index) = parse_ask_callback(cb.data.as_deref()?)?;
        Some(InboundEvent::CallbackAnswer {
            callback_id: cb.id,
            question_id,
            option_index,
        })
    }

    fn classify_message(&self, msg: TgMessage) -> Option<InboundEvent> {
        let from = msg.from?;
        // Strict human user AND private DM chat allowlist; ignore bots and forwarded messages.
        if from.id != self.allowed_user_id
            || from.is_bot == Some(true)
            || msg.chat.id != self.allowed_user_id
        {
            return None;
        }
        if let Some(kind) = msg.chat.kind.as_deref()
            && kind != "private"
        {
            return None;
        }
        if msg.forward_origin.is_some() || msg.forward_date.is_some() {
            return None;
        }
        let text = msg.text?.trim().to_owned();
        if text.is_empty() {
            return None;
        }
        if let Some(reply) = msg.reply_to_message {
            return Some(InboundEvent::ReplyToMessage {
                reply_to_external_id: reply.message_id.to_string(),
                text,
            });
        }
        if let Some(rest) = text.strip_prefix('/') {
            let mut parts = rest.splitn(2, char::is_whitespace);
            let raw_cmd = parts.next().unwrap_or("");
            let command = raw_cmd.split('@').next().unwrap_or("").to_ascii_lowercase();
            let args = parts.next().unwrap_or("").trim().to_owned();
            return Some(InboundEvent::SlashCommand { command, args });
        }
        Some(InboundEvent::FreeformMessage { text })
    }

    async fn post_send_message(&self, payload: &SendMessagePayload) -> Result<String> {
        match self.post_send_message_once(payload).await {
            Ok(msg_id) => Ok(msg_id),
            Err(SendMessageError::EntityParse(desc)) if payload.parse_mode.is_some() => {
                tracing::warn!(
                    error = %desc,
                    "telegram rejected HTML entities; retrying chunk as plain text"
                );
                let fallback = SendMessagePayload {
                    chat_id: payload.chat_id,
                    text: format::strip_telegram_html(&payload.text),
                    parse_mode: None,
                    reply_markup: payload.reply_markup.clone(),
                };
                self.post_send_message_once(&fallback)
                    .await
                    .map_err(SendMessageError::into_fleet_error)
            }
            Err(err) => Err(err.into_fleet_error()),
        }
    }

    async fn post_send_message_once(
        &self,
        payload: &SendMessagePayload,
    ) -> std::result::Result<String, SendMessageError> {
        let resp = self
            .http
            .post(self.endpoint("sendMessage"))
            .json(payload)
            .send()
            .await
            .map_err(|e| {
                SendMessageError::Other(FleetError::Internal(
                    self.redact(&format!("telegram sendMessage failed: {}", e.without_url())),
                ))
            })?;
        let parsed: TgApiResponse<TgSentMessage> = self
            .decode_bounded_json(resp, "sendMessage")
            .await
            .map_err(SendMessageError::Other)?;
        if !parsed.ok {
            let desc = self.redact(parsed.description.as_deref().unwrap_or("unknown"));
            if is_entity_parse_error(parsed.error_code, &desc) {
                return Err(SendMessageError::EntityParse(desc));
            }
            return Err(SendMessageError::Other(FleetError::Internal(format!(
                "telegram sendMessage error: {desc}"
            ))));
        }
        Ok(parsed
            .result
            .map_or_else(String::new, |m| m.message_id.to_string()))
    }
}

fn validate_bot_token(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > 256 {
        return Err(FleetError::Config(
            "Telegram bot token must be non-empty and at most 256 bytes".to_owned(),
        ));
    }
    if trimmed
        .chars()
        .any(|c| c.is_whitespace() || c.is_control() || matches!(c, '/' | '?' | '#' | '@'))
    {
        return Err(FleetError::Config(
            "Telegram bot token contains invalid URL characters".to_owned(),
        ));
    }
    Ok(trimmed.to_owned())
}

fn validate_api_base_url(raw: Option<&str>) -> Result<String> {
    let base = raw
        .unwrap_or("https://api.telegram.org")
        .trim()
        .trim_end_matches('/');
    if base.starts_with("https://") {
        return Ok(base.to_owned());
    }
    if base.starts_with("http://127.0.0.1:")
        || base == "http://127.0.0.1"
        || base.starts_with("http://localhost:")
        || base == "http://localhost"
        || base.starts_with("http://[::1]:")
        || base == "http://[::1]"
    {
        return Ok(base.to_owned());
    }
    Err(FleetError::Config(format!(
        "telegram.api_base_url '{base}' must use https:// (or loopback http:// for local testing)"
    )))
}

fn parse_ask_callback(data: &str) -> Option<(QuestionId, usize)> {
    let rest = data.strip_prefix("ask:")?;
    let (id_part, idx_part) = rest.rsplit_once(':')?;
    let qid = QuestionId::parse(id_part).ok()?;
    let idx = idx_part.parse::<usize>().ok()?;
    Some((qid, idx))
}

enum SendMessageError {
    EntityParse(String),
    Other(FleetError),
}

impl SendMessageError {
    fn into_fleet_error(self) -> FleetError {
        match self {
            Self::EntityParse(desc) => {
                FleetError::Internal(format!("telegram sendMessage error: {desc}"))
            }
            Self::Other(err) => err,
        }
    }
}

fn is_entity_parse_error(error_code: Option<i64>, description: &str) -> bool {
    error_code.is_none_or(|code| code == 400)
        && description.to_ascii_lowercase().contains("parse entities")
}

#[derive(Debug, Serialize)]
struct SendMessagePayload {
    chat_id: i64,
    text: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    parse_mode: Option<&'static str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    reply_markup: Option<InlineKeyboardMarkup>,
}

#[derive(Debug, Clone, Serialize)]
struct InlineKeyboardMarkup {
    inline_keyboard: Vec<Vec<InlineKeyboardButton>>,
}

#[derive(Debug, Clone, Serialize)]
struct InlineKeyboardButton {
    text: String,
    callback_data: String,
}

#[derive(Debug, Deserialize)]
struct TgApiResponse<T> {
    ok: bool,
    result: Option<T>,
    #[serde(default)]
    error_code: Option<i64>,
    description: Option<String>,
}

#[derive(Debug, Deserialize)]
struct TgUser {
    id: i64,
    #[serde(default)]
    is_bot: Option<bool>,
    username: Option<String>,
}

#[derive(Debug, Deserialize)]
struct TgChat {
    id: i64,
    #[serde(default, rename = "type")]
    kind: Option<String>,
}

#[derive(Debug, Deserialize)]
struct TgSentMessage {
    message_id: i64,
}

#[derive(Debug, Deserialize)]
struct TgUpdate {
    update_id: i64,
    message: Option<TgMessage>,
    callback_query: Option<TgCallbackQuery>,
}

#[derive(Debug, Deserialize)]
struct TgMessage {
    from: Option<TgUser>,
    chat: TgChat,
    text: Option<String>,
    reply_to_message: Option<Box<TgReplyRef>>,
    #[serde(default)]
    forward_origin: Option<serde_json::Value>,
    #[serde(default)]
    forward_date: Option<i64>,
}

#[derive(Debug, Deserialize)]
struct TgReplyRef {
    message_id: i64,
}

#[derive(Debug, Deserialize)]
struct TgCallbackQuery {
    id: String,
    from: TgUser,
    message: Option<TgMessage>,
    data: Option<String>,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rejects_invalid_user_ids_tokens_and_insecure_api_base() {
        assert!(TelegramClient::new("secret-token", 0, None).is_err());
        assert!(TelegramClient::new("secret-token", -100, None).is_err());
        assert!(TelegramClient::new("bad/token", 42, None).is_err());
        assert!(TelegramClient::new("secret-token", 42, Some("http://evil.example")).is_err());
        assert!(TelegramClient::new("secret-token", 42, Some("http://127.0.0.1:9999")).is_ok());
    }

    #[test]
    fn drops_group_messages_bots_forwards_and_unauthorized_users() {
        let client = TelegramClient::new("secret-token", 42, None).unwrap();

        let group_update = TgUpdate {
            update_id: 1,
            message: Some(TgMessage {
                from: Some(TgUser {
                    id: 42,
                    is_bot: Some(false),
                    username: None,
                }),
                chat: TgChat {
                    id: -999,
                    kind: Some("group".to_owned()),
                },
                text: Some("hello".to_owned()),
                reply_to_message: None,
                forward_origin: None,
                forward_date: None,
            }),
            callback_query: None,
        };
        assert!(client.classify_update(group_update).is_none());

        let forwarded_update = TgUpdate {
            update_id: 2,
            message: Some(TgMessage {
                from: Some(TgUser {
                    id: 42,
                    is_bot: Some(false),
                    username: None,
                }),
                chat: TgChat {
                    id: 42,
                    kind: Some("private".to_owned()),
                },
                text: Some("/run deploy".to_owned()),
                reply_to_message: None,
                forward_origin: Some(serde_json::json!({"type": "user"})),
                forward_date: Some(1_700_000_000),
            }),
            callback_query: None,
        };
        assert!(client.classify_update(forwarded_update).is_none());

        let dm_update = TgUpdate {
            update_id: 3,
            message: Some(TgMessage {
                from: Some(TgUser {
                    id: 42,
                    is_bot: Some(false),
                    username: None,
                }),
                chat: TgChat {
                    id: 42,
                    kind: Some("private".to_owned()),
                },
                text: Some("/status".to_owned()),
                reply_to_message: None,
                forward_origin: None,
                forward_date: None,
            }),
            callback_query: None,
        };
        assert_eq!(
            client.classify_update(dm_update),
            Some(VerifiedUpdate {
                update_id: 3,
                event: InboundEvent::SlashCommand {
                    command: "status".to_owned(),
                    args: String::new(),
                },
            })
        );
    }

    #[test]
    fn classifies_callbacks_replies_and_freeform_messages() {
        let client = TelegramClient::new("secret-token", 42, None).unwrap();

        let bad_cb = TgUpdate {
            update_id: 3,
            message: None,
            callback_query: Some(TgCallbackQuery {
                id: "cb1".to_owned(),
                from: TgUser {
                    id: 99,
                    is_bot: None,
                    username: None,
                },
                message: None,
                data: Some("ask:q1:0".to_owned()),
            }),
        };
        assert!(client.classify_update(bad_cb).is_none());

        // Callback without attached message (inline mode) must be rejected.
        let inline_cb = TgUpdate {
            update_id: 3,
            message: None,
            callback_query: Some(TgCallbackQuery {
                id: "cb-inline".to_owned(),
                from: TgUser {
                    id: 42,
                    is_bot: Some(false),
                    username: None,
                },
                message: None,
                data: Some("ask:q1:0".to_owned()),
            }),
        };
        assert!(client.classify_update(inline_cb).is_none());

        let good_cb = TgUpdate {
            update_id: 4,
            message: None,
            callback_query: Some(TgCallbackQuery {
                id: "cb2".to_owned(),
                from: TgUser {
                    id: 42,
                    is_bot: Some(false),
                    username: None,
                },
                message: Some(TgMessage {
                    from: None,
                    chat: TgChat {
                        id: 42,
                        kind: Some("private".to_owned()),
                    },
                    text: None,
                    reply_to_message: None,
                    forward_origin: None,
                    forward_date: None,
                }),
                data: Some("ask:q1:1".to_owned()),
            }),
        };
        assert_eq!(
            client.classify_update(good_cb),
            Some(VerifiedUpdate {
                update_id: 4,
                event: InboundEvent::CallbackAnswer {
                    callback_id: "cb2".to_owned(),
                    question_id: QuestionId::parse("q1").unwrap(),
                    option_index: 1,
                },
            })
        );

        let reply = TgUpdate {
            update_id: 5,
            message: Some(TgMessage {
                from: Some(TgUser {
                    id: 42,
                    is_bot: None,
                    username: None,
                }),
                chat: TgChat {
                    id: 42,
                    kind: Some("private".to_owned()),
                },
                text: Some("Ship it".to_owned()),
                reply_to_message: Some(Box::new(TgReplyRef { message_id: 777 })),
                forward_origin: None,
                forward_date: None,
            }),
            callback_query: None,
        };
        assert_eq!(
            client.classify_update(reply),
            Some(VerifiedUpdate {
                update_id: 5,
                event: InboundEvent::ReplyToMessage {
                    reply_to_external_id: "777".to_owned(),
                    text: "Ship it".to_owned(),
                },
            })
        );

        let freeform = TgUpdate {
            update_id: 6,
            message: Some(TgMessage {
                from: Some(TgUser {
                    id: 42,
                    is_bot: None,
                    username: None,
                }),
                chat: TgChat {
                    id: 42,
                    kind: Some("private".to_owned()),
                },
                text: Some("check prod".to_owned()),
                reply_to_message: None,
                forward_origin: None,
                forward_date: None,
            }),
            callback_query: None,
        };
        assert_eq!(
            client.classify_update(freeform),
            Some(VerifiedUpdate {
                update_id: 6,
                event: InboundEvent::FreeformMessage {
                    text: "check prod".to_owned(),
                },
            })
        );
    }

    #[test]
    fn redacts_bot_token_from_errors() {
        let client = TelegramClient::new("123456:ABC-SECRET", 42, None).unwrap();
        let redacted =
            client.redact("error sending to https://api.telegram.org/bot123456:ABC-SECRET/getMe");
        assert!(!redacted.contains("ABC-SECRET"));
        assert!(redacted.contains("<REDACTED>"));
    }

    #[test]
    fn classify_batch_advances_offset_past_rejected_and_unsupported_updates() {
        let client = TelegramClient::new("secret-token", 42, None).unwrap();
        let batch = client.classify_batch(vec![
            TgUpdate {
                update_id: 100,
                message: Some(TgMessage {
                    from: Some(TgUser {
                        id: 999,
                        is_bot: None,
                        username: None,
                    }),
                    chat: TgChat {
                        id: 999,
                        kind: Some("private".to_owned()),
                    },
                    text: Some("stranger".to_owned()),
                    reply_to_message: None,
                    forward_origin: None,
                    forward_date: None,
                }),
                callback_query: None,
            },
            TgUpdate {
                update_id: 101,
                message: Some(TgMessage {
                    from: Some(TgUser {
                        id: 42,
                        is_bot: None,
                        username: None,
                    }),
                    chat: TgChat {
                        id: 42,
                        kind: Some("private".to_owned()),
                    },
                    text: None, // e.g. photo/sticker with no text
                    reply_to_message: None,
                    forward_origin: None,
                    forward_date: None,
                }),
                callback_query: None,
            },
        ]);
        assert!(batch.updates.is_empty());
        assert_eq!(batch.next_offset, Some(102));
    }
}
