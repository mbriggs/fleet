use std::future::Future;
use std::path::Path;
use std::pin::Pin;
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use fleet_core::agent::{HandoffMode, PauseAction};
use fleet_core::caller::Caller;
use fleet_core::config::FleetConfig;
use fleet_core::error::{FleetError, Result};
use fleet_core::events::DomainEvent;
use fleet_core::ids::{AgentId, QuestionId};
use fleet_core::message::QuestionStatus;
use fleet_core::session::TriggerKind;
use fleet_runtime::{FleetService, OutboundChannel};
use fleet_store::SecretsStore;
use fleet_telegram::{InboundEvent, TelegramClient};
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

const MAX_CONCIERGE_WATCHERS: usize = 8;
const CONCIERGE_WATCH_TIMEOUT: Duration = Duration::from_mins(15);

/// Bridges [`TelegramClient`] into [`FleetService`]'s [`OutboundChannel`] trait.
pub struct TelegramOutbound {
    client: TelegramClient,
}

impl TelegramOutbound {
    #[must_use]
    pub const fn new(client: TelegramClient) -> Self {
        Self { client }
    }
}

impl OutboundChannel for TelegramOutbound {
    fn send_notification<'a>(
        &'a self,
        agent_id: Option<&'a AgentId>,
        body: &'a str,
    ) -> Pin<Box<dyn Future<Output = Result<Option<String>>> + Send + 'a>> {
        Box::pin(async move {
            let text = match agent_id {
                Some(a) => format!("[{a}] {body}"),
                None => body.to_owned(),
            };
            let msg_id = self.client.send_message(&text).await?;
            Ok((!msg_id.is_empty()).then_some(msg_id))
        })
    }

    fn send_question<'a>(
        &'a self,
        question_id: &'a QuestionId,
        agent_id: Option<&'a AgentId>,
        body: &'a str,
        options: &'a [String],
    ) -> Pin<Box<dyn Future<Output = Result<Option<String>>> + Send + 'a>> {
        Box::pin(async move {
            let msg_id = self
                .client
                .send_question(question_id, agent_id, body, options)
                .await?;
            Ok((!msg_id.is_empty()).then_some(msg_id))
        })
    }
}

/// Attempt to construct a [`TelegramClient`] from `config.toml` + `secrets.toml`.
pub async fn build_telegram_client(
    cfg: &FleetConfig,
    secrets_path: &Path,
) -> Option<TelegramClient> {
    if !cfg.telegram.enabled {
        return None;
    }
    let (token, allowed_user_id) = resolve_telegram_credentials(cfg, secrets_path).await?;
    match TelegramClient::new(
        &token,
        allowed_user_id,
        cfg.telegram.api_base_url.as_deref(),
    ) {
        Ok(client) => Some(client),
        Err(err) => {
            tracing::warn!(error = %err, "could not initialize Telegram client");
            None
        }
    }
}

async fn resolve_telegram_credentials(
    cfg: &FleetConfig,
    secrets_path: &Path,
) -> Option<(String, i64)> {
    let secrets = SecretsStore::load(secrets_path)
        .await
        .inspect_err(|e| tracing::warn!(error = %e, "failed to load secrets for Telegram"))
        .ok()?;
    let mut keys = vec![cfg.telegram.token_secret.as_str()];
    if let Some(uid_secret) = cfg.telegram.user_id_secret.as_deref() {
        keys.push(uid_secret);
    }
    let resolved = secrets
        .resolve_names(&keys, cfg.daemon_path.as_deref())
        .await
        .inspect_err(|e| tracing::warn!(error = %e, "could not resolve Telegram secrets"))
        .ok()?;
    let token = resolved.get(&cfg.telegram.token_secret)?.clone();
    let allowed_user_id = cfg.telegram.allowed_user_id.or_else(|| {
        cfg.telegram
            .user_id_secret
            .as_deref()
            .and_then(|k| resolved.get(k))
            .and_then(|v| v.trim().parse::<i64>().ok())
    })?;
    Some((token, allowed_user_id))
}

/// Long-polling Telegram loop routing verified DM updates into [`FleetService`].
pub async fn run_polling_loop(client: TelegramClient, service: Arc<FleetService>) {
    let mut offset = service.get_telegram_offset().await.unwrap_or(0);
    let shutdown = service.shutdown_token();
    let mut watchers: JoinSet<()> = JoinSet::new();
    let mut backoff_secs: u64 = 2;

    loop {
        while watchers.try_join_next().is_some() {}
        let updates = tokio::select! {
            () = shutdown.cancelled() => {
                watchers.abort_all();
                return;
            }
            res = client.poll_updates(offset, 25) => res,
        };
        match updates {
            Ok(batch) => {
                backoff_secs = 2;
                offset =
                    process_update_batch(&client, &service, offset, batch, &mut watchers).await;
            }
            Err(err) => {
                tracing::warn!(error = %err, backoff_secs, "Telegram poll failed");
                tokio::select! {
                    () = shutdown.cancelled() => {
                        watchers.abort_all();
                        return;
                    }
                    () = tokio::time::sleep(Duration::from_secs(backoff_secs)) => {}
                }
                backoff_secs = (backoff_secs.saturating_mul(2)).min(60);
            }
        }
    }
}

async fn process_update_batch(
    client: &TelegramClient,
    service: &Arc<FleetService>,
    mut offset: i64,
    batch: fleet_telegram::PollBatch,
    watchers: &mut JoinSet<()>,
) -> i64 {
    for update in batch.updates {
        offset = offset.max(update.update_id.saturating_add(1));
        if let Err(err) = service.set_telegram_offset(offset).await {
            tracing::warn!(error = %err, "failed to persist Telegram offset");
        }
        handle_event(client, service, update.event, watchers).await;
    }
    if let Some(raw_next) = batch.next_offset
        && raw_next > offset
    {
        offset = raw_next;
        if let Err(err) = service.set_telegram_offset(offset).await {
            tracing::warn!(error = %err, "failed to persist Telegram offset");
        }
    }
    offset
}

async fn handle_event(
    client: &TelegramClient,
    service: &Arc<FleetService>,
    event: InboundEvent,
    watchers: &mut JoinSet<()>,
) {
    match event {
        InboundEvent::CallbackAnswer {
            callback_id,
            question_id,
            option_index,
        } => {
            handle_callback_answer(client, service, &callback_id, &question_id, option_index).await;
        }
        InboundEvent::ReplyToMessage {
            reply_to_external_id,
            text,
        } => handle_reply_message(client, service, &reply_to_external_id, &text, watchers).await,
        InboundEvent::SlashCommand { command, args } => {
            let reply = handle_slash_command(service, &command, &args).await;
            let _ = client.send_message(&reply).await;
        }
        InboundEvent::FreeformMessage { text } => {
            forward_to_concierge(client, service, &text, watchers).await;
        }
    }
}

fn safe_telegram_error(err: &FleetError) -> String {
    match err {
        FleetError::NotFound { .. }
        | FleetError::InvalidInput(_)
        | FleetError::Conflict(_)
        | FleetError::Forbidden(_)
        | FleetError::InvalidTransition { .. } => err.to_string(),
        _ => "internal daemon error (check fleet logs)".to_owned(),
    }
}

async fn handle_callback_answer(
    client: &TelegramClient,
    service: &Arc<FleetService>,
    callback_id: &str,
    question_id: &QuestionId,
    option_index: usize,
) {
    let feedback = match resolve_callback_option(service, question_id, option_index).await {
        Ok(answer) => match service
            .answer_question(&Caller::Operator, question_id, &answer)
            .await
        {
            Ok(_) => format!("Answered: {answer}"),
            Err(err) => format!("Error: {}", safe_telegram_error(&err)),
        },
        Err(msg) => msg.to_owned(),
    };
    let _ = client.answer_callback(callback_id, &feedback).await;
}

async fn resolve_callback_option(
    service: &Arc<FleetService>,
    question_id: &QuestionId,
    option_index: usize,
) -> std::result::Result<String, &'static str> {
    let q = service
        .get_question(question_id)
        .await
        .ok()
        .flatten()
        .ok_or("Question not found")?;
    if q.status != QuestionStatus::Pending {
        return Err("Already answered");
    }
    q.options.get(option_index).cloned().ok_or("Invalid option")
}

async fn handle_reply_message(
    client: &TelegramClient,
    service: &Arc<FleetService>,
    reply_to_external_id: &str,
    text: &str,
    watchers: &mut JoinSet<()>,
) {
    if let Ok(Some(q)) = service
        .find_question_by_external_id(reply_to_external_id)
        .await
        && q.status == QuestionStatus::Pending
    {
        let reply = answer_question_reply(service, &q.id, text).await;
        let _ = client.send_message(&reply).await;
        return;
    }
    if let Some(rest) = text.strip_prefix('/') {
        let mut parts = rest.splitn(2, char::is_whitespace);
        let raw_cmd = parts.next().unwrap_or("");
        let command = raw_cmd.split('@').next().unwrap_or("").to_ascii_lowercase();
        let args = parts.next().unwrap_or("").trim();
        let reply = handle_slash_command(service, &command, args).await;
        let _ = client.send_message(&reply).await;
        return;
    }
    forward_to_concierge(client, service, text, watchers).await;
}

async fn answer_question_reply(
    service: &Arc<FleetService>,
    question_id: &QuestionId,
    text: &str,
) -> String {
    match service
        .answer_question(&Caller::Operator, question_id, text)
        .await
    {
        Ok((_, Some(resumed))) => format!(
            "Answered {}; resumed session {}.",
            question_id.short(),
            resumed.id.short()
        ),
        Ok((_, None)) => format!("Answered {}.", question_id.short()),
        Err(err) => format!("Could not answer: {}", safe_telegram_error(&err)),
    }
}

async fn handle_slash_command(service: &Arc<FleetService>, cmd: &str, args: &str) -> String {
    match cmd {
        "status" => cmd_status(service).await,
        "agents" => cmd_agents(service).await,
        "run" => cmd_run(service, args).await,
        "pause" => cmd_pause(service, args, PauseAction::Pause).await,
        "unpause" => cmd_pause(service, args, PauseAction::Unpause).await,
        "send" | "ask" | "design" => cmd_handoff(service, cmd, args).await,
        "memory" => cmd_memory(service, args).await,
        _ => "Commands: /status, /agents, /run <agent>, /pause <agent>, /unpause <agent>, /send|ask|design <agent> <brief>, /memory <query>".to_owned(),
    }
}

async fn cmd_status(service: &Arc<FleetService>) -> String {
    match service.health_summary().await {
        Ok(h) => format!(
            "Agents: {} | Running: {} | Parked: {} | Pending questions: {}",
            h.agents_count, h.running_sessions, h.parked_sessions, h.pending_questions
        ),
        Err(err) => format!("Error: {err}"),
    }
}

async fn cmd_agents(service: &Arc<FleetService>) -> String {
    match service.list_agent_summaries().await {
        Ok(list) if list.is_empty() => "No agents configured.".to_owned(),
        Ok(list) => list
            .into_iter()
            .map(|a| {
                let st = if a.runtime.schedule_state.is_paused() {
                    "paused"
                } else if a.running > 0 {
                    "running"
                } else {
                    "idle"
                };
                format!("- {} ({:?}, {})", a.agent.meta.name, a.kind, st)
            })
            .collect::<Vec<_>>()
            .join("\n"),
        Err(err) => format!("Error: {err}"),
    }
}

async fn cmd_run(service: &Arc<FleetService>, args: &str) -> String {
    let Ok(id) = AgentId::new(args) else {
        return "Usage: /run <agent>".to_owned();
    };
    match service
        .trigger_agent(&Caller::Operator, &id, TriggerKind::Telegram, None)
        .await
    {
        Ok(s) => format!("Started '{}' ({})", s.agent_id, s.id.short()),
        Err(err) => format!("Error: {err}"),
    }
}

async fn cmd_pause(service: &Arc<FleetService>, args: &str, action: PauseAction) -> String {
    let verb = match action {
        PauseAction::Pause => "pause",
        PauseAction::Unpause => "unpause",
    };
    let Ok(id) = AgentId::new(args) else {
        return format!("Usage: /{verb} <agent>");
    };
    match service
        .set_agent_paused(&Caller::Operator, &id, action)
        .await
    {
        Ok(_) => format!("{verb}d '{id}'."),
        Err(err) => format!("Error: {err}"),
    }
}

async fn cmd_handoff(service: &Arc<FleetService>, cmd: &str, args: &str) -> String {
    let mut parts = args.splitn(2, char::is_whitespace);
    let target = parts.next().unwrap_or("");
    let text = parts.next().unwrap_or("").trim();
    match (AgentId::new(target), HandoffMode::from_str(cmd)) {
        (Ok(id), Ok(mode)) if !text.is_empty() => match service
            .send_message(&Caller::Operator, &id, text, Some(mode))
            .await
        {
            Ok(s) => format!("Dispatched {mode} to '{id}' ({}).", s.id.short()),
            Err(err) => format!("Error: {err}"),
        },
        _ => format!("Usage: /{cmd} <agent> <brief>"),
    }
}

async fn cmd_memory(service: &Arc<FleetService>, query: &str) -> String {
    match service.search_memory(query, 8).await {
        Ok(hits) if hits.is_empty() => "No memory matches.".to_owned(),
        Ok(hits) => hits
            .into_iter()
            .map(|h| format!("- {}: {}", h.path, h.snippet))
            .collect::<Vec<_>>()
            .join("\n"),
        Err(err) => format!("Error: {err}"),
    }
}

async fn forward_to_concierge(
    client: &TelegramClient,
    service: &Arc<FleetService>,
    text: &str,
    watchers: &mut JoinSet<()>,
) {
    while watchers.try_join_next().is_some() {}
    let Ok(Some(concierge)) = service.find_telegram_concierge().await else {
        let _ = client
            .send_message("No concierge agent configured (create one with `fleet agent init concierge --template concierge`).")
            .await;
        return;
    };

    match service
        .send_message(&Caller::Operator, &concierge.meta.name, text, None)
        .await
    {
        Ok(session) => {
            if watchers.len() >= MAX_CONCIERGE_WATCHERS {
                tracing::warn!(
                    "max concurrent Telegram concierge watchers reached; skipping reply watcher"
                );
                return;
            }
            let client_clone = client.clone();
            let svc_clone = Arc::clone(service);
            let sid = session.id.clone();
            watchers.spawn(async move {
                let _ = tokio::time::timeout(
                    CONCIERGE_WATCH_TIMEOUT,
                    watch_concierge_reply(client_clone, svc_clone, sid),
                )
                .await;
            });
        }
        Err(err) => {
            let _ = client
                .send_message(&format!("Error: {}", safe_telegram_error(&err)))
                .await;
        }
    }
}

async fn watch_concierge_reply(
    client: TelegramClient,
    service: Arc<FleetService>,
    sid: fleet_core::ids::SessionId,
) {
    let mut events = service.subscribe_events();
    let shutdown = service.shutdown_token();
    loop {
        let Ok(done) = service.wait_for_session(&sid).await else {
            return;
        };
        if done.status != fleet_core::session::SessionStatus::Parked {
            if let Some(msg) = format_concierge_reply(&done) {
                let _ = client.send_message(&msg).await;
            }
            return;
        }
        if !wait_for_session_unpark(&service, &sid, &mut events, &shutdown).await {
            return;
        }
    }
}

async fn wait_for_session_unpark(
    service: &FleetService,
    sid: &fleet_core::ids::SessionId,
    events: &mut tokio::sync::broadcast::Receiver<DomainEvent>,
    shutdown: &CancellationToken,
) -> bool {
    loop {
        tokio::select! {
            () = shutdown.cancelled() => return false,
            ev = events.recv() => match ev {
                Ok(DomainEvent::SessionUpdated { session_id, status, .. })
                    if &session_id == sid && status != fleet_core::session::SessionStatus::Parked =>
                {
                    return true;
                }
                Ok(_) => {}
                Err(tokio::sync::broadcast::error::RecvError::Lagged(_)) => {
                    if service
                        .get_session_detail(sid.as_str())
                        .await
                        .is_ok_and(|(s, _, _)| s.status != fleet_core::session::SessionStatus::Parked)
                    {
                        return true;
                    }
                }
                Err(tokio::sync::broadcast::error::RecvError::Closed) => return false,
            }
        }
    }
}

fn format_concierge_reply(done: &fleet_core::session::SessionRecord) -> Option<String> {
    match done.status {
        fleet_core::session::SessionStatus::Completed => {
            done.summary.clone().filter(|s| !s.trim().is_empty())
        }
        fleet_core::session::SessionStatus::Parked => None,
        other => {
            let detail = done
                .error
                .as_deref()
                .map(str::trim)
                .filter(|e| !e.is_empty())
                .map_or_else(
                    || format!("Concierge session ended with status `{other}`."),
                    str::to_owned,
                );
            Some(format!("Error ({other}): {detail}"))
        }
    }
}

#[cfg(test)]
mod tests {
    use fleet_core::agent::{AgentTemplate, HarnessKind};
    use fleet_core::config::FleetPaths;
    use fleet_runtime::CreateAgentInput;

    use super::*;

    #[tokio::test]
    async fn slash_commands_report_status_agents_pause_and_memory() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let id = AgentId::new("ops").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: id,
                template: AgentTemplate::Default,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

        let st = handle_slash_command(&svc, "status", "").await;
        assert!(st.contains("Agents: 1"));

        let list = handle_slash_command(&svc, "agents", "").await;
        assert!(list.contains("ops"));

        let paused = handle_slash_command(&svc, "pause", "ops").await;
        assert!(paused.contains("paused 'ops'"));

        let unpaused = handle_slash_command(&svc, "unpause", "ops").await;
        assert!(unpaused.contains("unpaused 'ops'"));

        let mem = handle_slash_command(&svc, "memory", "nothing").await;
        assert_eq!(mem, "No memory matches.");

        let help = handle_slash_command(&svc, "unknown", "").await;
        assert!(help.contains("Commands:"));

        // Telegram credential resolution returns None when disabled and builds client when configured.
        let mut cfg = FleetConfig::default();
        assert!(
            build_telegram_client(&cfg, &tmp.path().join("secrets.toml"))
                .await
                .is_none()
        );
        let secrets_path = tmp.path().join("secrets.toml");
        let mut secrets = SecretsStore::default();
        secrets
            .values
            .insert("TELEGRAM_BOT_TOKEN".to_owned(), "123:ABC".to_owned());
        secrets.save(&secrets_path).await.unwrap();
        cfg.telegram.enabled = true;
        cfg.telegram.allowed_user_id = Some(42);
        assert!(build_telegram_client(&cfg, &secrets_path).await.is_some());
    }

    #[tokio::test]
    async fn process_update_batch_persists_offset_for_rejected_batches_and_concierge_replies_accurately()
     {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();
        let client = TelegramClient::new("TEST_TOKEN", 42, Some("http://127.0.0.1:9")).unwrap();

        let mut watchers = JoinSet::new();
        // Rejected-only batch (no verified updates) still advances and persists offset.
        let next = process_update_batch(
            &client,
            &svc,
            10,
            fleet_telegram::PollBatch {
                next_offset: Some(15),
                updates: Vec::new(),
            },
            &mut watchers,
        )
        .await;
        assert_eq!(next, 15);
        assert_eq!(svc.get_telegram_offset().await.unwrap(), 15);

        // Verified update batch processes update and advances offset.
        let next2 = process_update_batch(
            &client,
            &svc,
            next,
            fleet_telegram::PollBatch {
                next_offset: Some(20),
                updates: vec![fleet_telegram::VerifiedUpdate {
                    update_id: 17,
                    event: InboundEvent::SlashCommand {
                        command: "status".to_owned(),
                        args: String::new(),
                    },
                }],
            },
            &mut watchers,
        )
        .await;
        assert_eq!(next2, 20);
        assert_eq!(svc.get_telegram_offset().await.unwrap(), 20);

        // Failed resumed concierge run returns an error, never resending stale summary.
        let cid = AgentId::new("concierge").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: cid.clone(),
                template: AgentTemplate::Concierge,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
        let md = "---\nname: concierge\ndescription: Concierge\nenabled: true\nharness: script\nworkspace: readonly\ndelivery: report\nchannel: telegram_default\n---\necho \"FLEET_SESSION_ID=c1\"\nif [ -n \"${FLEET_RESUME_SESSION_ID:-}\" ]; then\n  exit 2\nfi\necho \"FLEET_SUMMARY=first-reply\"\n";
        svc.update_agent_source(&Caller::Operator, &cid, md)
            .await
            .unwrap();

        let s1 = svc
            .send_message(&Caller::Operator, &cid, "hi", None)
            .await
            .unwrap();
        let d1 = svc.wait_for_session(&s1.id).await.unwrap();
        assert_eq!(format_concierge_reply(&d1).as_deref(), Some("first-reply"));

        let s2 = svc
            .send_message(&Caller::Operator, &cid, "fail now", None)
            .await
            .unwrap();
        let d2 = svc.wait_for_session(&s2.id).await.unwrap();
        let err_reply = format_concierge_reply(&d2).unwrap();
        assert!(err_reply.starts_with("Error (failed):"));
        assert!(!err_reply.contains("first-reply"));

        // Exercise forward_to_concierge directly as well (non-fatal send to closed mock port).
        forward_to_concierge(&client, &svc, "ping", &mut watchers).await;
        watchers.abort_all();

        // Exercise wait_for_session_unpark with both shutdown and unpark events.
        let (tx, mut rx) = tokio::sync::broadcast::channel(8);
        let cancel = CancellationToken::new();
        let target_sid = s1.id.clone();
        tx.send(DomainEvent::SessionUpdated {
            session_id: target_sid.clone(),
            agent_id: cid.clone(),
            status: fleet_core::session::SessionStatus::Running,
        })
        .unwrap();
        assert!(wait_for_session_unpark(&svc, &target_sid, &mut rx, &cancel).await);
        cancel.cancel();
        assert!(!wait_for_session_unpark(&svc, &target_sid, &mut rx, &cancel).await);
    }
}
