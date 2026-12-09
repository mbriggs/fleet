use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result};
use serde::Deserialize;
use serde_json::json;

use crate::config::TelegramConfig;
use crate::db::Database;
use crate::domain::{HandoffMode, HandoffRequest, MessageStatus, TriggerKind};
use crate::jobs;
use crate::memory;
use crate::runner::Runner;
use crate::workspaces::WorkspaceRegistry;

const DEFAULT_API_BASE: &str = "https://api.telegram.org";

/// HTTP client for the Telegram Bot API (outbound messages + long-polling).
#[derive(Debug, Clone)]
pub struct TelegramClient {
    http: reqwest::Client,
    token: String,
    allowed_user_id: i64,
    api_base: String,
}

impl TelegramClient {
    #[must_use]
    pub fn new(token: String, allowed_user_id: i64, api_base: Option<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(45))
            .build()
            .unwrap_or_else(|_| reqwest::Client::new());
        let api_base = api_base
            .unwrap_or_else(|| DEFAULT_API_BASE.to_owned())
            .trim_end_matches('/')
            .to_owned();
        Self {
            http,
            token,
            allowed_user_id,
            api_base,
        }
    }

    #[must_use]
    pub const fn allowed_user_id(&self) -> i64 {
        self.allowed_user_id
    }

    fn url(&self, method: &str) -> String {
        format!("{}/bot{}/{}", self.api_base, self.token, method)
    }

    pub async fn get_me(&self) -> Result<String> {
        let resp: TgResponse<TgUser> = self
            .http
            .get(self.url("getMe"))
            .send()
            .await
            .context("calling Telegram getMe")?
            .json()
            .await
            .context("parsing Telegram getMe")?;
        if !resp.ok {
            anyhow::bail!(
                "Telegram getMe failed: {}",
                resp.description.unwrap_or_default()
            );
        }
        let user = resp.result.context("Telegram getMe missing result")?;
        Ok(user.username.unwrap_or_else(|| user.id.to_string()))
    }

    pub async fn send_text(&self, text: &str) -> Result<i64> {
        let truncated = truncate_telegram(text);
        let resp: TgResponse<TgMessage> = self
            .http
            .post(self.url("sendMessage"))
            .json(&json!({
                "chat_id": self.allowed_user_id,
                "text": truncated,
            }))
            .send()
            .await
            .context("calling Telegram sendMessage")?
            .json()
            .await
            .context("parsing Telegram sendMessage")?;
        if !resp.ok {
            anyhow::bail!(
                "Telegram sendMessage failed: {}",
                resp.description.unwrap_or_default()
            );
        }
        let msg = resp.result.context("Telegram sendMessage missing result")?;
        Ok(msg.message_id)
    }

    pub async fn send_question(
        &self,
        message_id: &str,
        text: &str,
        options: &[String],
    ) -> Result<i64> {
        let truncated = truncate_telegram(text);
        let mut payload = json!({
            "chat_id": self.allowed_user_id,
            "text": truncated,
        });

        if !options.is_empty() {
            let short_id = &message_id[..message_id.len().min(36)];
            let rows: Vec<serde_json::Value> = options
                .iter()
                .enumerate()
                .map(|(idx, opt)| {
                    json!([{
                        "text": opt,
                        "callback_data": format!("ask:{short_id}:{idx}")
                    }])
                })
                .collect();
            payload["reply_markup"] = json!({
                "inline_keyboard": rows
            });
        }

        let resp: TgResponse<TgMessage> = self
            .http
            .post(self.url("sendMessage"))
            .json(&payload)
            .send()
            .await
            .context("calling Telegram sendMessage (question)")?
            .json()
            .await
            .context("parsing Telegram sendMessage (question)")?;
        if !resp.ok {
            anyhow::bail!(
                "Telegram sendMessage failed: {}",
                resp.description.unwrap_or_default()
            );
        }
        let msg = resp.result.context("Telegram sendMessage missing result")?;
        Ok(msg.message_id)
    }

    pub async fn answer_callback_query(&self, callback_id: &str, text: &str) -> Result<()> {
        let _ = self
            .http
            .post(self.url("answerCallbackQuery"))
            .json(&json!({
                "callback_query_id": callback_id,
                "text": text,
            }))
            .send()
            .await?;
        Ok(())
    }

    pub async fn get_updates(&self, offset: Option<i64>, timeout_secs: u64) -> Result<Vec<TgUpdate>> {
        let mut payload = json!({
            "timeout": timeout_secs,
            "allowed_updates": ["message", "callback_query"]
        });
        if let Some(off) = offset {
            payload["offset"] = json!(off);
        }
        let resp: TgResponse<Vec<TgUpdate>> = self
            .http
            .post(self.url("getUpdates"))
            .json(&payload)
            .send()
            .await
            .context("calling Telegram getUpdates")?
            .json()
            .await
            .context("parsing Telegram getUpdates")?;
        if !resp.ok {
            anyhow::bail!(
                "Telegram getUpdates failed: {}",
                resp.description.unwrap_or_default()
            );
        }
        Ok(resp.result.unwrap_or_default())
    }
}

/// Long-polling Telegram loop handling button replies, reply-to-message resumes,
/// deterministic slash commands, and the Telegram-facing concierge agent.
pub async fn run_polling_loop(
    client: Arc<TelegramClient>,
    tg_config: TelegramConfig,
    db: Database,
    runner: Arc<Runner>,
    mut shutdown: tokio::sync::watch::Receiver<bool>,
) {
    let mut offset: Option<i64> = db
        .get_meta("telegram_offset")
        .ok()
        .flatten()
        .and_then(|s| s.parse::<i64>().ok());

    tracing::info!(
        allowed_user_id = client.allowed_user_id(),
        concierge_job = %tg_config.concierge_job,
        "starting Telegram long-polling loop"
    );

    loop {
        if *shutdown.borrow() {
            break;
        }
        let updates = tokio::select! {
            _ = shutdown.changed() => break,
            res = client.get_updates(offset, 25) => res,
        };

        let updates = match updates {
            Ok(list) => list,
            Err(err) => {
                tracing::warn!(error = %err, "Telegram getUpdates error; backing off");
                tokio::select! {
                    _ = shutdown.changed() => break,
                    () = tokio::time::sleep(Duration::from_secs(5)) => continue,
                }
            }
        };

        for update in updates {
            let next_offset = update.update_id + 1;
            offset = Some(next_offset);
            let _ = db.set_meta("telegram_offset", &next_offset.to_string());

            if let Err(err) =
                handle_update(&client, &db, &runner, update).await
            {
                tracing::warn!(error = %err, "failed handling Telegram update");
            }
        }
    }
}

async fn handle_update(
    client: &Arc<TelegramClient>,
    db: &Database,
    runner: &Arc<Runner>,
    update: TgUpdate,
) -> Result<()> {
    if let Some(cb) = update.callback_query {
        if cb.from.id != client.allowed_user_id() {
            tracing::warn!(user_id = cb.from.id, "ignoring Telegram callback from unauthorized user");
            return Ok(());
        }
        if let Some(data) = cb.data
            && let Some(rest) = data.strip_prefix("ask:")
            && let Some((msg_id, idx_s)) = rest.rsplit_once(':')
            && let Ok(idx) = idx_s.parse::<usize>()
        {
            if let Some(msg) = db.get_message(msg_id)? {
                let chosen = msg
                    .options
                    .get(idx)
                    .cloned()
                    .unwrap_or_else(|| idx_s.to_owned());
                let _ = client
                    .answer_callback_query(&cb.id, &format!("Selected: {chosen}"))
                    .await;
                runner.answer_question(&msg.id, &chosen).await?;
                let _ = client.send_text(&format!("Recorded answer: {chosen}")).await;
            } else {
                let _ = client
                    .answer_callback_query(&cb.id, "Question no longer active")
                    .await;
            }
        }
        return Ok(());
    }

    let Some(msg) = update.message else {
        return Ok(());
    };
    let Some(from) = msg.from else {
        return Ok(());
    };
    if from.id != client.allowed_user_id() {
        tracing::warn!(user_id = from.id, "ignoring Telegram message from unauthorized user");
        return Ok(());
    }
    let Some(text) = msg.text else {
        return Ok(());
    };
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return Ok(());
    }

    // 1. Reply-to-message: answer a pending question OR resume the run tied to that message.
    if let Some(reply) = msg.reply_to_message {
        let ext = format!("telegram:{}", reply.message_id);
        if let Some(record) = db.find_message_by_external_id(&ext)? {
            if record.status == MessageStatus::Pending {
                runner.answer_question(&record.id, trimmed).await?;
                let _ = client.send_text("Got it — resuming run.").await;
                return Ok(());
            }
            if let Some(run_id) = record.run_id {
                let resumed = runner.resume_run(&run_id, trimmed).await?;
                let _ = client
                    .send_text(&format!(
                        "Resumed run {} ({})",
                        &resumed.id[..resumed.id.len().min(8)],
                        resumed.job_name
                    ))
                    .await;
                return Ok(());
            }
        }
    }

    // 2. Deterministic slash commands (zero LLM cost).
    if trimmed.starts_with('/') {
        handle_slash_command(client, db, runner, trimmed).await?;
        return Ok(());
    }

    // 3. Free-form text -> Telegram-facing concierge agent (serialized onto the single persistent session).
    let client_c = Arc::clone(client);
    let runner_c = Arc::clone(runner);
    let user_text = trimmed.to_owned();
    tokio::spawn(async move {
        if let Err(err) = handle_concierge_message(client_c, runner_c, user_text).await {
            tracing::warn!(error = %err, "failed handling concierge message");
        }
    });
    Ok(())
}

async fn handle_slash_command(
    client: &Arc<TelegramClient>,
    db: &Database,
    runner: &Arc<Runner>,
    cmd_line: &str,
) -> Result<()> {
    let mut parts = cmd_line.split_whitespace();
    let cmd = parts.next().unwrap_or("");
    let rest: Vec<&str> = parts.collect();

    let reply = match cmd {
        "/help" | "/start" => {
            "fleet commands:\n/status - daemon & pending questions\n/workspaces - registered repos\n/send <ws> <brief> - autonomous handoff + ketchup report\n/ask <ws> <question> - read-only Q&A (reply for follow-ups)\n/design <ws> <topic> - back-and-forth design, then build + report\n/handoff <ws> [send|ask|design] <brief> - dispatch handoff\n/memory [query] - show MEMORY.md or search memory\n/jobs - list scheduled jobs\n/runs [job] - recent runs\n/run <job> - trigger a job now\n/pause <job> - pause a job\n/resume <job> - unpause a job\n/new - flush & start a fresh concierge session\n\nSend any normal message to talk to the concierge, or reply directly to any question/notification."
                .to_owned()
        }
        "/workspaces" => match WorkspaceRegistry::load(&runner.paths().workspaces_file) {
            Ok(reg) => {
                let list = reg.list();
                if list.is_empty() {
                    "No workspaces registered yet. Add one with `fleet workspace add <name> <path>`."
                        .to_owned()
                } else {
                    list.iter()
                        .map(|w| {
                            let h = w
                                .default_harness
                                .map_or_else(|| "default".to_owned(), |k| k.to_string());
                            let desc = if w.description.is_empty() {
                                String::new()
                            } else {
                                format!(" — {}", w.description)
                            };
                            format!(
                                "• {} ({}, {}){}",
                                w.name, w.default_workspace_mode, h, desc
                            )
                        })
                        .collect::<Vec<_>>()
                        .join("\n")
                }
            }
            Err(e) => format!("Failed reading workspaces: {e}"),
        },
        "/send" | "/ask" | "/design" => {
            let mode = match cmd {
                "/ask" => HandoffMode::Ask,
                "/design" => HandoffMode::Design,
                _ => HandoffMode::Send,
            };
            if rest.len() >= 2 {
                let ws = rest[0].to_owned();
                let prompt = rest[1..].join(" ");
                dispatch_telegram_handoff(runner, ws, mode, prompt).await
            } else {
                format!("Usage: {cmd} <workspace> <brief>")
            }
        }
        "/handoff" => {
            if rest.len() >= 2 {
                let ws = rest[0].to_owned();
                let (mode, prompt) = if rest.len() >= 3
                    && let Ok(parsed) = HandoffMode::from_str(rest[1])
                {
                    (parsed, rest[2..].join(" "))
                } else {
                    (HandoffMode::Send, rest[1..].join(" "))
                };
                dispatch_telegram_handoff(runner, ws, mode, prompt).await
            } else {
                "Usage: /handoff <workspace> [send|ask|design] <brief>".to_owned()
            }
        }
        "/memory" => {
            if rest.is_empty() {
                let raw = memory::read_memory_file(&runner.paths().memory_dir, "MEMORY.md")
                    .unwrap_or_default();
                if raw.trim().is_empty() {
                    "MEMORY.md is empty. Use `fleet memory append` or tell the concierge what to remember."
                        .to_owned()
                } else {
                    truncate_telegram(raw.trim())
                }
            } else {
                let query = rest.join(" ");
                match db.search_memory(&query, 6) {
                    Ok(hits) if hits.is_empty() => format!("No memory matches for '{query}'."),
                    Ok(hits) => hits
                        .iter()
                        .map(|h| format!("• {} ({}): {}", h.path, h.scope, h.snippet))
                        .collect::<Vec<_>>()
                        .join("\n"),
                    Err(e) => format!("Memory search failed: {e}"),
                }
            }
        }
        "/status" => {
            let runs = db.list_runs(None, 5)?;
            let pending = db.list_messages(Some(MessageStatus::Pending), 10)?;
            let active = runs.iter().filter(|r| r.status.is_active()).count();
            format!(
                "fleet is running.\nActive runs: {active}\nPending questions: {}\nLatest run: {}",
                pending.len(),
                runs.first()
                    .map(|r| format!("{} ({}) [{}]", r.job_name, r.status, &r.id[..r.id.len().min(8)]))
                    .unwrap_or_else(|| "none".to_owned())
            )
        }
        "/jobs" => {
            let list = jobs::load_jobs(&runner.paths().jobs_dir)?;
            if list.is_empty() {
                "No jobs configured yet.".to_owned()
            } else {
                list.iter()
                    .map(|j| {
                        let sched = j.meta.schedule.as_deref().unwrap_or("manual");
                        let state = if j.meta.enabled { "on" } else { "off" };
                        format!("• {} [{}] ({}, {})", j.meta.name, state, j.meta.harness, sched)
                    })
                    .collect::<Vec<_>>()
                    .join("\n")
            }
        }
        "/runs" => {
            let job_filter = rest.first().copied();
            let list = db.list_runs(job_filter, 8)?;
            if list.is_empty() {
                "No runs yet.".to_owned()
            } else {
                list.iter()
                    .map(|r| {
                        format!(
                            "• {} {} [{}] {}",
                            &r.id[..r.id.len().min(8)],
                            r.job_name,
                            r.status,
                            r.summary
                                .as_deref()
                                .map(|s| s.lines().next().unwrap_or("").chars().take(60).collect::<String>())
                                .unwrap_or_default()
                        )
                    })
                    .collect::<Vec<_>>()
                    .join("\n")
            }
        }
        "/run" => {
            if let Some(job_name) = rest.first() {
                let prompt_override = if rest.len() > 1 {
                    Some(rest[1..].join(" "))
                } else {
                    None
                };
                match runner
                    .trigger_job(job_name, TriggerKind::Telegram, prompt_override)
                    .await
                {
                    Ok(run) => format!(
                        "Started {} ({})",
                        run.job_name,
                        &run.id[..run.id.len().min(8)]
                    ),
                    Err(e) => format!("Failed to start '{job_name}': {e}"),
                }
            } else {
                "Usage: /run <job> [prompt override]".to_owned()
            }
        }
        "/pause" => {
            if let Some(job_name) = rest.first() {
                let mut rt = db.get_job_runtime(job_name)?;
                rt.paused = true;
                db.upsert_job_runtime(&rt)?;
                format!("Paused '{job_name}'.")
            } else {
                "Usage: /pause <job>".to_owned()
            }
        }
        "/resume" => {
            if let Some(job_name) = rest.first() {
                let mut rt = db.get_job_runtime(job_name)?;
                rt.paused = false;
                rt.circuit_tripped = false;
                rt.consecutive_failures = 0;
                db.upsert_job_runtime(&rt)?;
                format!("Resumed '{job_name}' (circuit breaker reset).")
            } else {
                "Usage: /resume <job>".to_owned()
            }
        }
        "/new" => {
            crate::concierge::start_new_thread(runner).await;
            "Saved what matters to memory. Your next message starts a fresh thread.".to_owned()
        }
        _ => format!("Unknown command '{cmd}'. Send /help for commands."),
    };

    let _ = client.send_text(&reply).await;
    Ok(())
}

async fn dispatch_telegram_handoff(
    runner: &Arc<Runner>,
    workspace: String,
    mode: HandoffMode,
    prompt: String,
) -> String {
    match runner
        .trigger_handoff(HandoffRequest {
            workspace: workspace.clone(),
            mode,
            prompt,
            harness: None,
            model: None,
            workspace_mode: None,
            delivery: None,
        })
        .await
    {
        Ok(run) => format!(
            "Dispatched {mode} handoff to {workspace} ({}).",
            &run.id[..run.id.len().min(8)]
        ),
        Err(e) => format!("Handoff failed: {e}"),
    }
}

async fn handle_concierge_message(
    client: Arc<TelegramClient>,
    runner: Arc<Runner>,
    user_text: String,
) -> Result<()> {
    let run = crate::concierge::converse(&runner, &user_text).await?;
    if let Ok(finished) = runner.wait_for_run(&run.id).await {
        crate::concierge::touch(&runner);
        let reply = finished
            .summary
            .filter(|s| !s.trim().is_empty())
            .or(finished.error)
            .unwrap_or_else(|| format!("Concierge finished ({}).", finished.status));
        let _ = client.send_text(&reply).await;
    }
    Ok(())
}

fn truncate_telegram(text: &str) -> String {
    const MAX_LEN: usize = 3900;
    if text.chars().count() <= MAX_LEN {
        return text.to_owned();
    }
    let mut out: String = text.chars().take(MAX_LEN).collect();
    out.push_str("\n…(truncated)");
    out
}

#[derive(Debug, Deserialize)]
struct TgResponse<T> {
    ok: bool,
    result: Option<T>,
    description: Option<String>,
}

#[derive(Debug, Deserialize)]
pub struct TgUser {
    pub id: i64,
    pub username: Option<String>,
}

#[derive(Debug, Deserialize)]
pub struct TgUpdate {
    pub update_id: i64,
    pub message: Option<TgMessage>,
    pub callback_query: Option<TgCallbackQuery>,
}

#[derive(Debug, Deserialize)]
pub struct TgMessage {
    pub message_id: i64,
    pub from: Option<TgUser>,
    pub text: Option<String>,
    pub reply_to_message: Option<Box<TgMessage>>,
}

#[derive(Debug, Deserialize)]
pub struct TgCallbackQuery {
    pub id: String,
    pub from: TgUser,
    pub data: Option<String>,
}
