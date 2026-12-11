use std::str::FromStr;

use anyhow::{Context, Result, bail};
use chrono::{DateTime, Duration, Utc};
use fleet_api::{
    AddArtifactRequest, AddScheduleRequest, AgentSourceResponse, AgentSummaryDto,
    AnswerQuestionRequest, AnswerQuestionResponse, AppendMemoryRequest, AppendMemoryResponse,
    ArtifactsListResponse, AskRequest, AskResponse, AuthNonceResponse, CancelScheduleResponse,
    CreateAgentRequest, CreateRoutineRequest, HealthResponse, MemoryFileResponse,
    MemoryListResponse, MemorySearchResponse, MetricsListResponse, NotificationsListResponse,
    NotifyRequest, QuestionDto, RateSessionRequest, RawLogResponse, RecordMetricRequest,
    ResumeSessionRequest, RoutineSourceResponse, RoutineSummaryDto, SchedulesListResponse,
    SendMessageRequest, SendMessageResponse, SessionDetailResponse, SessionSummaryDto,
    TriggerAgentRequest, UpdateRoutineSourceRequest,
};
use fleet_core::agent::{
    AgentTemplate, CalibrationSuggestion, DeliveryPolicy, HandoffMode, HarnessKind, WorkspacePolicy,
};
use fleet_core::config::{FleetPaths, format_url_host, is_loopback_host};
use fleet_core::health::{TelegramHealthState, parse_duration_secs};
use fleet_core::ids::{
    AgentId, RelMemoryPath, RoutineId, SecretKey, parse_agent_or_routine_target,
    validate_native_session_id,
};
use fleet_core::message::{AskOutcome, MemoryTarget, OneShotSchedule};
use fleet_core::routine::RoutineTemplate;
use fleet_core::session::TriggerKind;
use fleet_harness::adapter_for;
use fleet_store::{
    SecretsStore, load_config_sync, load_or_create_web_token_sync, save_config_sync,
};
use percent_encoding::{NON_ALPHANUMERIC, utf8_percent_encode};
use tokio::process::Command;

use crate::args::{
    AgentCmd, ArtifactCmd, MemoryCmd, MetricCmd, RoutineCmd, ScheduleCmd, SecretCmd, TelegramCmd,
};
use crate::client::UdsClient;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum OutputFormat {
    Human,
    Json,
}

impl OutputFormat {
    #[expect(
        clippy::fn_params_excessive_bools,
        reason = "converts clap --json boolean flag into typed OutputFormat"
    )]
    #[must_use]
    pub const fn from_json_flag(json: bool) -> Self {
        if json { Self::Json } else { Self::Human }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WaitMode {
    Detach,
    Wait,
}

impl WaitMode {
    #[expect(
        clippy::fn_params_excessive_bools,
        reason = "converts clap --wait boolean flag into typed WaitMode"
    )]
    #[must_use]
    pub const fn from_wait_flag(wait: bool) -> Self {
        if wait { Self::Wait } else { Self::Detach }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LogView {
    Events,
    Raw,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AttachTarget {
    Terminal,
    Rex,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QuestionFilter {
    All,
    PendingOnly,
}

fn enc(s: &str) -> String {
    utf8_percent_encode(s, NON_ALPHANUMERIC).to_string()
}

fn print_json<T: serde::Serialize>(val: &T) -> Result<()> {
    println!("{}", serde_json::to_string_pretty(val)?);
    Ok(())
}

pub async fn handle_status(client: &UdsClient, fmt: OutputFormat) -> Result<()> {
    let health: HealthResponse = client.get("/api/health").await?;
    if fmt == OutputFormat::Json {
        return print_json(&health);
    }
    println!(
        "fleet v{} (running · uptime {})",
        health.version,
        format_uptime(health.uptime_secs)
    );
    println!("  dashboard:  {}", health.dashboard_url);
    println!("  agents:     {}", health.agents_count);
    println!("  running:    {}", health.running_sessions);
    println!("  parked:     {}", health.parked_sessions);
    println!("  questions:  {}", health.pending_questions);
    println!("  telegram:   {}", format_telegram_health(&health.telegram));
    if health.tripped_circuits > 0 || health.failed_notifications > 0 {
        println!(
            "  alerts:     {} tripped · {} failed deliver(ies)",
            health.tripped_circuits, health.failed_notifications
        );
    }
    if let Some(wd) = &health.ops_watchdog
        && wd.consecutive_alerts > 0
    {
        println!(
            "  watchdog:   ALERT #{} ({})",
            wd.consecutive_alerts,
            wd.last_reason.as_deref().unwrap_or("ops overdue")
        );
    }
    Ok(())
}

pub async fn handle_notifications(
    client: &UdsClient,
    agent: Option<String>,
    since: Option<String>,
    limit: usize,
    fmt: OutputFormat,
) -> Result<()> {
    let mut query = vec![format!("limit={limit}")];
    if let Some(a) = agent.as_deref() {
        query.push(format!("agent={}", enc(a)));
    }
    if let Some(raw_since) = since.as_deref() {
        let ts = parse_since_param(raw_since)?;
        query.push(format!("since={}", enc(&ts.to_rfc3339())));
    }
    let items: NotificationsListResponse = client
        .get(&format!("/api/notifications?{}", query.join("&")))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&items);
    }
    if items.is_empty() {
        println!("No notifications.");
        return Ok(());
    }
    for n in items {
        let who = n.agent_id.as_ref().map_or("fleet", AgentId::as_str);
        let err_tag = n
            .delivery_error
            .as_deref()
            .map_or(String::new(), |e| format!(" ({e})"));
        println!(
            "{}  {:<8}  {:<10}  {:<12}  {}{}",
            n.created_at.format("%Y-%m-%d %H:%M"),
            n.source,
            n.delivery_status,
            who,
            n.body.replace('\n', " "),
            err_tag
        );
    }
    Ok(())
}

fn parse_since_param(raw: &str) -> Result<DateTime<Utc>> {
    if let Ok(dt) = DateTime::parse_from_rfc3339(raw.trim()) {
        return Ok(dt.with_timezone(&Utc));
    }
    let secs = parse_duration_secs(raw)?;
    let delta = i64::try_from(secs)
        .ok()
        .and_then(Duration::try_seconds)
        .ok_or_else(|| anyhow::anyhow!("duration '{raw}' is out of range"))?;
    Utc::now()
        .checked_sub_signed(delta)
        .ok_or_else(|| anyhow::anyhow!("duration '{raw}' is out of range"))
}

fn format_uptime(secs: u64) -> String {
    if secs < 60 {
        format!("{secs}s")
    } else if secs < 3_600 {
        format!("{}m", secs / 60)
    } else if secs < 86_400 {
        format!("{}h {}m", secs / 3_600, (secs % 3_600) / 60)
    } else {
        format!("{}d {}h", secs / 86_400, (secs % 86_400) / 3_600)
    }
}

fn format_telegram_health(tg: &TelegramHealthState) -> String {
    match tg {
        TelegramHealthState::Disabled => "disabled".to_owned(),
        TelegramHealthState::Connected {
            failed_deliveries: 0,
            ..
        } => "connected".to_owned(),
        TelegramHealthState::Connected {
            failed_deliveries, ..
        } => format!("connected ({failed_deliveries} failed deliver(ies))"),
        TelegramHealthState::Degraded {
            last_error,
            failed_deliveries,
            ..
        } => format!("DEGRADED ({failed_deliveries} failed): {last_error}"),
    }
}

pub async fn handle_open(client: &UdsClient, paths: &FleetPaths) -> Result<()> {
    let url = build_authenticated_dashboard_url(client, paths).await?;
    if cfg!(target_os = "macos") {
        let status = Command::new("/usr/bin/open").arg(&url).status().await?;
        if !status.success() {
            bail!("failed to launch default browser for fleet dashboard (exit {status})");
        }
    } else {
        println!("{url}");
    }
    Ok(())
}

async fn build_authenticated_dashboard_url(
    client: &UdsClient,
    paths: &FleetPaths,
) -> Result<String> {
    let cfg = load_config_sync(&paths.config_file)?;
    cfg.validate_bind_host()?;
    if !is_loopback_host(&cfg.bind_host) {
        bail!(
            "refusing to open plaintext HTTP auth URL for non-loopback bind_host '{}'",
            cfg.bind_host
        );
    }
    let port = paths.effective_port(&cfg);
    let url_host = format_url_host(&cfg.bind_host);

    // Prefer a short-lived, single-use nonce from the running daemon so `web.token` never
    // appears in browser history or `open` process arguments.
    if let Ok(resp) = client
        .post_empty::<AuthNonceResponse>("/api/auth/nonce")
        .await
    {
        return Ok(format!(
            "http://{url_host}:{port}/auth?nonce={}",
            enc(&resp.nonce)
        ));
    }

    let token = load_or_create_web_token_sync(&paths.web_token_path)?;
    Ok(format!(
        "http://{url_host}:{port}/auth?token={}",
        enc(&token)
    ))
}

pub async fn handle_agent(client: &UdsClient, cmd: AgentCmd) -> Result<()> {
    match cmd {
        AgentCmd::List { json } => agent_list(client, OutputFormat::from_json_flag(json)).await,
        AgentCmd::Init {
            name,
            template,
            harness,
            repo,
            description,
            workspace,
            delivery,
        } => {
            agent_init(
                client,
                AgentInitArgs {
                    name,
                    template,
                    harness,
                    repo,
                    description,
                    workspace,
                    delivery,
                },
            )
            .await
        }
        AgentCmd::Show { name } => agent_show(client, &name).await,
        AgentCmd::Calibrate { name, apply, json } => {
            let mode = if apply {
                CalibrationApply::Apply
            } else {
                CalibrationApply::DryRun
            };
            agent_calibrate(client, &name, mode, OutputFormat::from_json_flag(json)).await
        }
        AgentCmd::Delete { name } => agent_delete(client, &name).await,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum CalibrationApply {
    DryRun,
    Apply,
}

struct AgentInitArgs {
    name: String,
    template: String,
    harness: Option<String>,
    repo: Option<String>,
    description: Option<String>,
    workspace: Option<String>,
    delivery: Option<String>,
}

fn format_agent_state(a: &AgentSummaryDto) -> &'static str {
    if a.paused {
        "paused"
    } else if a.circuit_tripped {
        "tripped"
    } else if a.running > 0 {
        "running"
    } else {
        "idle"
    }
}

async fn agent_list(client: &UdsClient, fmt: OutputFormat) -> Result<()> {
    let agents: Vec<AgentSummaryDto> = client.get("/api/agents").await?;
    if fmt == OutputFormat::Json {
        return print_json(&agents);
    }
    for a in agents {
        let routine_tag = if a.routines.is_empty() {
            String::new()
        } else {
            let names: Vec<&str> = a.routines.iter().map(|r| r.name.as_str()).collect();
            format!(" [routines: {}]", names.join(", "))
        };
        println!(
            "{:<20} {:<10} {:<8} {:<10} {}{}",
            a.name,
            format!("{:?}", a.kind).to_ascii_lowercase(),
            a.harness,
            format_agent_state(&a),
            a.description,
            routine_tag
        );
    }
    Ok(())
}

async fn agent_init(client: &UdsClient, args: AgentInitArgs) -> Result<()> {
    let req = build_create_agent_request(args)?;
    let created: AgentSummaryDto = client.post("/api/agents", &req).await?;
    println!("Created agent '{}'", created.name);
    Ok(())
}

fn build_create_agent_request(args: AgentInitArgs) -> Result<CreateAgentRequest> {
    Ok(CreateAgentRequest {
        name: AgentId::new(args.name)?,
        template: AgentTemplate::from_str(&args.template)?,
        harness: args
            .harness
            .map(|h| HarnessKind::from_str(&h))
            .transpose()?,
        repo: args.repo,
        description: args.description,
        workspace: args
            .workspace
            .map(|w| WorkspacePolicy::from_str(&w))
            .transpose()?,
        delivery: args
            .delivery
            .map(|d| DeliveryPolicy::from_str(&d))
            .transpose()?,
        post_check: None,
    })
}

async fn agent_show(client: &UdsClient, name: &str) -> Result<()> {
    let src: AgentSourceResponse = client
        .get(&format!("/api/agents/{}/source", enc(name)))
        .await?;
    println!("{}", src.content);
    Ok(())
}

pub async fn handle_pause(client: &UdsClient, target: &str) -> Result<()> {
    let (agent_id, maybe_routine) = parse_agent_or_routine_target(target)?;
    if let Some(routine_id) = maybe_routine {
        let _: serde_json::Value = client
            .post_empty(&format!(
                "/api/agents/{}/routines/{}/pause",
                enc(agent_id.as_str()),
                enc(routine_id.as_str())
            ))
            .await?;
        println!("Paused routine '{agent_id}:{routine_id}'.");
        return Ok(());
    }
    let _: serde_json::Value = client
        .post_empty(&format!("/api/agents/{}/pause", enc(agent_id.as_str())))
        .await?;
    println!("Paused '{agent_id}'.");
    Ok(())
}

pub async fn handle_unpause(client: &UdsClient, target: &str) -> Result<()> {
    let (agent_id, maybe_routine) = parse_agent_or_routine_target(target)?;
    if let Some(routine_id) = maybe_routine {
        let _: serde_json::Value = client
            .post_empty(&format!(
                "/api/agents/{}/routines/{}/unpause",
                enc(agent_id.as_str()),
                enc(routine_id.as_str())
            ))
            .await?;
        println!("Unpaused routine '{agent_id}:{routine_id}'.");
        return Ok(());
    }
    let _: serde_json::Value = client
        .post_empty(&format!("/api/agents/{}/unpause", enc(agent_id.as_str())))
        .await?;
    println!("Unpaused '{agent_id}'.");
    Ok(())
}

async fn agent_calibrate(
    client: &UdsClient,
    name: &str,
    mode: CalibrationApply,
    fmt: OutputFormat,
) -> Result<()> {
    let (suffix, tag) = match mode {
        CalibrationApply::Apply => ("calibrate/apply", " (applied)"),
        CalibrationApply::DryRun => ("calibrate", " (dry run)"),
    };
    let sug: CalibrationSuggestion = client
        .post_empty(&format!("/api/agents/{}/{suffix}", enc(name)))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&sug);
    }
    println!(
        "Calibration for '{}' ({} completed sessions): timeout={}s, turns={:?}, budget={:?}{tag}",
        sug.agent_id,
        sug.sample_sessions,
        sug.suggested.timeout_secs,
        sug.suggested.max_turns,
        sug.suggested.max_budget_usd,
    );
    Ok(())
}

async fn agent_delete(client: &UdsClient, name: &str) -> Result<()> {
    let _: serde_json::Value = client.delete(&format!("/api/agents/{}", enc(name))).await?;
    println!("Deleted '{name}'.");
    Ok(())
}

pub async fn handle_routine(client: &UdsClient, cmd: RoutineCmd) -> Result<()> {
    match cmd {
        RoutineCmd::List { agent, all, json } => {
            let scope = if all {
                RoutineListScope::All
            } else if let Some(a) = agent {
                RoutineListScope::Agent(a)
            } else {
                RoutineListScope::Default
            };
            routine_list(client, scope, OutputFormat::from_json_flag(json)).await
        }
        RoutineCmd::Init {
            target,
            template,
            schedule,
            description,
            instructions,
            instructions_stdin,
        } => {
            routine_init(
                client,
                RoutineInitArgs {
                    target,
                    template,
                    schedule,
                    description,
                    instructions,
                    instructions_stdin,
                },
            )
            .await
        }
        RoutineCmd::Show { target } => routine_show(client, &target).await,
        RoutineCmd::Edit {
            target,
            stdin,
            file,
        } => {
            let source = if stdin {
                RoutineEditSource::Stdin
            } else {
                RoutineEditSource::File(file)
            };
            routine_edit(client, &target, source).await
        }
        RoutineCmd::Delete { target } => routine_delete(client, &target).await,
    }
}

struct RoutineInitArgs {
    target: String,
    template: String,
    schedule: Option<String>,
    description: Option<String>,
    instructions: Option<String>,
    instructions_stdin: bool,
}

enum RoutineEditSource {
    Stdin,
    File(Option<String>),
}

async fn routine_init(client: &UdsClient, args: RoutineInitArgs) -> Result<()> {
    let (agent_id, routine_id) = resolve_routine_target(&args.target)?;
    let resolved_instructions = if args.instructions_stdin {
        Some(read_stdin_text("routine instructions")?)
    } else {
        args.instructions
    };
    let req = CreateRoutineRequest {
        name: routine_id,
        template: RoutineTemplate::from_str(&args.template)?,
        schedule: args.schedule,
        description: args.description,
        instructions: resolved_instructions,
    };
    let created: RoutineSummaryDto = client
        .post(
            &format!("/api/agents/{}/routines", enc(agent_id.as_str())),
            &req,
        )
        .await?;
    println!("Created routine '{agent_id}:{}'", created.name);
    Ok(())
}

async fn routine_show(client: &UdsClient, target: &str) -> Result<()> {
    let (agent_id, routine_id) = resolve_routine_target(target)?;
    let src: RoutineSourceResponse = client
        .get(&format!(
            "/api/agents/{}/routines/{}/source",
            enc(agent_id.as_str()),
            enc(routine_id.as_str())
        ))
        .await?;
    println!("{}", src.content);
    Ok(())
}

async fn routine_edit(client: &UdsClient, target: &str, source: RoutineEditSource) -> Result<()> {
    let (agent_id, routine_id) = resolve_routine_target(target)?;
    let content = match source {
        RoutineEditSource::Stdin => read_stdin_text("routine Markdown source")?,
        RoutineEditSource::File(Some(path)) => std::fs::read_to_string(&path)
            .with_context(|| format!("reading routine source from '{path}'"))?,
        RoutineEditSource::File(None) => {
            bail!("pass --stdin or --file <path> to update routine source")
        }
    };
    let _: serde_json::Value = client
        .put(
            &format!(
                "/api/agents/{}/routines/{}/source",
                enc(agent_id.as_str()),
                enc(routine_id.as_str())
            ),
            &UpdateRoutineSourceRequest { content },
        )
        .await?;
    println!("Updated routine '{agent_id}:{routine_id}'.");
    Ok(())
}

async fn routine_delete(client: &UdsClient, target: &str) -> Result<()> {
    let (agent_id, routine_id) = resolve_routine_target(target)?;
    let _: serde_json::Value = client
        .delete(&format!(
            "/api/agents/{}/routines/{}",
            enc(agent_id.as_str()),
            enc(routine_id.as_str())
        ))
        .await?;
    println!("Deleted routine '{agent_id}:{routine_id}'.");
    Ok(())
}

fn resolve_routine_target(target: &str) -> Result<(AgentId, RoutineId)> {
    resolve_routine_target_with_env(target, std::env::var("FLEET_AGENT_ID").ok().as_deref())
}

fn resolve_routine_target_with_env(
    target: &str,
    env_agent: Option<&str>,
) -> Result<(AgentId, RoutineId)> {
    if target.contains(':') {
        let (a, maybe_r) = parse_agent_or_routine_target(target)?;
        let r = maybe_r.context("missing routine name after ':'")?;
        return Ok((a, r));
    }
    let agent_name = env_agent.filter(|s| !s.trim().is_empty()).context(
        "specify '<agent>:<routine>' (agent prefix can only be omitted inside an active session)",
    )?;
    Ok((AgentId::new(agent_name)?, RoutineId::new(target)?))
}

fn read_stdin_text(label: &str) -> Result<String> {
    use std::io::Read;
    let mut buf = String::new();
    std::io::stdin()
        .take(256 * 1024)
        .read_to_string(&mut buf)
        .with_context(|| format!("reading {label} from stdin"))?;
    if buf.trim().is_empty() {
        bail!("{label} read from stdin was empty");
    }
    Ok(buf)
}

fn format_routine_state(r: &RoutineSummaryDto) -> &'static str {
    if r.circuit_tripped {
        "tripped"
    } else if r.paused {
        "paused"
    } else if r.schedule.is_some() {
        "active"
    } else {
        "manual"
    }
}

fn print_routine_row(agent_id: &AgentId, r: &RoutineSummaryDto) {
    println!(
        "{:<24} {:<16} {:<10} {}",
        format!("{agent_id}:{}", r.name),
        r.schedule.as_deref().unwrap_or("manual"),
        format_routine_state(r),
        r.description
    );
}

enum RoutineListScope {
    All,
    Agent(String),
    Default,
}

async fn routine_list(
    client: &UdsClient,
    scope: RoutineListScope,
    fmt: OutputFormat,
) -> Result<()> {
    let env_agent = std::env::var("FLEET_AGENT_ID").ok();
    if let Some(a) = resolve_routine_list_agent(scope, env_agent.as_deref()) {
        return routine_list_for_agent(client, &a, fmt).await;
    }
    routine_list_all_agents(client, fmt).await
}

fn resolve_routine_list_agent(scope: RoutineListScope, env_agent: Option<&str>) -> Option<String> {
    match scope {
        RoutineListScope::All => None,
        RoutineListScope::Agent(a) => Some(a),
        RoutineListScope::Default => env_agent
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned),
    }
}

async fn routine_list_for_agent(client: &UdsClient, agent: &str, fmt: OutputFormat) -> Result<()> {
    let agent_id = AgentId::new(agent)?;
    let routines: Vec<RoutineSummaryDto> = client
        .get(&format!("/api/agents/{}/routines", enc(agent_id.as_str())))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&routines);
    }
    for r in &routines {
        print_routine_row(&agent_id, r);
    }
    Ok(())
}

async fn routine_list_all_agents(client: &UdsClient, fmt: OutputFormat) -> Result<()> {
    let agents: Vec<AgentSummaryDto> = client.get("/api/agents").await?;
    if fmt == OutputFormat::Json {
        let rows: Vec<serde_json::Value> = agents
            .into_iter()
            .flat_map(|a| {
                let agent_name = a.name;
                a.routines.into_iter().map(move |r| {
                    serde_json::json!({
                        "agent_id": agent_name,
                        "routine": r,
                    })
                })
            })
            .collect();
        return print_json(&rows);
    }
    for a in &agents {
        for r in &a.routines {
            print_routine_row(&a.name, r);
        }
    }
    Ok(())
}

async fn trigger_routine_call(
    client: &UdsClient,
    agent_id: &AgentId,
    routine_id: &RoutineId,
    prompt: Option<String>,
    trigger: TriggerKind,
    wait: WaitMode,
    fmt: OutputFormat,
) -> Result<()> {
    let req = TriggerAgentRequest {
        trigger: Some(trigger),
        prompt_override: prompt,
        wait: wait == WaitMode::Wait,
    };
    let session: SessionSummaryDto = client
        .post(
            &format!(
                "/api/agents/{}/routines/{}/run",
                enc(agent_id.as_str()),
                enc(routine_id.as_str())
            ),
            &req,
        )
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&session);
    }
    println!(
        "{} {}:{} ({})",
        session.id.short(),
        session.agent_id,
        routine_id,
        session.status
    );
    Ok(())
}

pub async fn handle_run(
    client: &UdsClient,
    agent: String,
    prompt: Option<String>,
    trigger: TriggerKind,
    wait: WaitMode,
    fmt: OutputFormat,
) -> Result<()> {
    let (agent_id, maybe_routine) = parse_agent_or_routine_target(&agent)?;
    if let Some(routine_id) = maybe_routine {
        return trigger_routine_call(client, &agent_id, &routine_id, prompt, trigger, wait, fmt)
            .await;
    }
    let req = TriggerAgentRequest {
        trigger: Some(trigger),
        prompt_override: prompt,
        wait: wait == WaitMode::Wait,
    };
    let session: SessionSummaryDto = client
        .post(&format!("/api/agents/{}/run", enc(agent_id.as_str())), &req)
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&session);
    }
    println!(
        "{} {} ({})",
        session.id.short(),
        session.agent_id,
        session.status
    );
    Ok(())
}

pub async fn handle_message(
    client: &UdsClient,
    agent: String,
    text: String,
    mode: Option<String>,
    wait: WaitMode,
    fmt: OutputFormat,
) -> Result<()> {
    let req = SendMessageRequest {
        text,
        mode: mode.map(|m| HandoffMode::from_str(&m)).transpose()?,
        wait: wait == WaitMode::Wait,
    };
    let resp: SendMessageResponse = client
        .post(&format!("/api/agents/{}/messages", enc(&agent)), &req)
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&resp);
    }
    println!(
        "{} {} ({})",
        resp.session_id.short(),
        resp.session.agent_id,
        resp.session.status
    );
    Ok(())
}

pub async fn handle_sessions(
    client: &UdsClient,
    agent: Option<String>,
    limit: usize,
    fmt: OutputFormat,
) -> Result<()> {
    let mut url = format!("/api/sessions?limit={limit}");
    if let Some(a) = agent {
        use std::fmt::Write as _;
        let _ = write!(url, "&agent={}", enc(&a));
    }
    let sessions: Vec<SessionSummaryDto> = client.get(&url).await?;
    if fmt == OutputFormat::Json {
        return print_json(&sessions);
    }
    for s in sessions {
        let label = match &s.routine_id {
            Some(r) => format!("{}:{r}", s.agent_id),
            None => s.agent_id.to_string(),
        };
        println!(
            "{}  {:<24} {:<12} {:<8} {}",
            s.id.short(),
            label,
            s.status,
            s.harness,
            s.created_at.format("%Y-%m-%d %H:%M UTC")
        );
    }
    Ok(())
}

pub async fn handle_logs(
    client: &UdsClient,
    session_id: String,
    view: LogView,
    fmt: OutputFormat,
) -> Result<()> {
    match view {
        LogView::Raw => print_raw_logs(client, &session_id, fmt).await,
        LogView::Events => print_event_logs(client, &session_id, fmt).await,
    }
}

async fn print_raw_logs(client: &UdsClient, session_id: &str, fmt: OutputFormat) -> Result<()> {
    let resp: RawLogResponse = client
        .get(&format!("/api/sessions/{}/raw", enc(session_id)))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&resp);
    }
    print!("{}", resp.raw);
    Ok(())
}

async fn print_event_logs(client: &UdsClient, session_id: &str, fmt: OutputFormat) -> Result<()> {
    let detail: SessionDetailResponse = client
        .get(&format!("/api/sessions/{}", enc(session_id)))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&detail);
    }
    for ev in detail.events {
        println!("[{}] {}", ev.kind, ev.text.unwrap_or_default());
    }
    Ok(())
}

pub async fn handle_resume(
    client: &UdsClient,
    session_id: String,
    prompt: String,
    wait: WaitMode,
    fmt: OutputFormat,
) -> Result<()> {
    let session: SessionSummaryDto = client
        .post(
            &format!("/api/sessions/{}/resume", enc(&session_id)),
            &ResumeSessionRequest {
                prompt,
                wait: wait == WaitMode::Wait,
            },
        )
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&session);
    }
    println!("Resumed {} ({})", session.id.short(), session.status);
    Ok(())
}

pub async fn handle_attach(
    client: &UdsClient,
    session_id: String,
    target: AttachTarget,
) -> Result<()> {
    let detail: SessionDetailResponse = client
        .get(&format!("/api/sessions/{}", enc(&session_id)))
        .await?;
    let raw_native_id = detail
        .session
        .native_session_id
        .context("session has no native harness session ID to attach to")?;
    let native_id = validate_native_session_id(&raw_native_id)?;
    let canonical_workdir = std::fs::canonicalize(&detail.session.workdir)
        .with_context(|| format!("invalid session workdir '{}'", detail.session.workdir))?;
    let workdir_str = canonical_workdir.display().to_string();
    let cmd_spec = adapter_for(detail.session.harness).build_interactive_attach(&native_id);
    match target {
        AttachTarget::Rex => attach_via_rex(&workdir_str, &cmd_spec.program, &cmd_spec.args).await,
        AttachTarget::Terminal => {
            attach_in_terminal(&workdir_str, &cmd_spec.program, &cmd_spec.args).await
        }
    }
}

async fn attach_via_rex(workdir: &str, program: &str, cmd_args: &[String]) -> Result<()> {
    let mut args = vec![
        "win".to_owned(),
        "new".to_owned(),
        format!("--cwd={workdir}"),
        "--".to_owned(),
        program.to_owned(),
    ];
    args.extend(cmd_args.iter().cloned());
    let status = Command::new("rex").args(&args).status().await?;
    if !status.success() {
        bail!("rex exited with {status}");
    }
    Ok(())
}

async fn attach_in_terminal(workdir: &str, program: &str, cmd_args: &[String]) -> Result<()> {
    let status = Command::new(program)
        .args(cmd_args)
        .current_dir(workdir)
        .status()
        .await?;
    if !status.success() {
        bail!("{program} exited with {status}");
    }
    Ok(())
}

pub async fn handle_cancel(client: &UdsClient, session_id: String) -> Result<()> {
    let session: SessionSummaryDto = client
        .post_empty(&format!("/api/sessions/{}/cancel", enc(&session_id)))
        .await?;
    println!("Session {} -> {}", session.id.short(), session.status);
    Ok(())
}

pub async fn handle_rate(
    client: &UdsClient,
    session_id: String,
    rating: i32,
    note: Option<String>,
) -> Result<()> {
    let session: SessionSummaryDto = client
        .post(
            &format!("/api/sessions/{}/rate", enc(&session_id)),
            &RateSessionRequest { rating, note },
        )
        .await?;
    println!("Rated {} = {}", session.id.short(), rating);
    Ok(())
}

/// Returns exit code (`0` if answered inline, `75` if parked).
pub async fn handle_ask(
    client: &UdsClient,
    question: String,
    options: Vec<String>,
    wait_secs: Option<u64>,
    fmt: OutputFormat,
) -> Result<i32> {
    let resp: AskResponse = client
        .post(
            "/api/questions/ask",
            &AskRequest {
                body: question,
                options,
                wait_secs,
            },
        )
        .await?;
    render_ask_response(&resp, fmt)
}

fn render_ask_response(resp: &AskResponse, fmt: OutputFormat) -> Result<i32> {
    if fmt == OutputFormat::Json {
        print_json(resp)?;
        return Ok(match resp.outcome {
            AskOutcome::Answered { .. } => 0,
            AskOutcome::Parked { .. } => 75,
        });
    }
    match &resp.outcome {
        AskOutcome::Answered { answer, .. } => {
            println!("{answer}");
            Ok(0)
        }
        AskOutcome::Parked { question_id } => {
            println!(
                "PARKED {}: waiting for human answer — stop and end your turn now.",
                question_id.short()
            );
            Ok(75)
        }
    }
}

pub async fn handle_notify(client: &UdsClient, body: String, agent: Option<String>) -> Result<()> {
    let agent_id = agent.map(AgentId::new).transpose()?;
    let _: serde_json::Value = client
        .post("/api/notify", &NotifyRequest { body, agent_id })
        .await?;
    Ok(())
}

pub async fn handle_answer(client: &UdsClient, question_id: String, answer: String) -> Result<()> {
    let resp: AnswerQuestionResponse = client
        .post(
            &format!("/api/questions/{}/answer", enc(&question_id)),
            &AnswerQuestionRequest { answer },
        )
        .await?;
    if let Some(sid) = resp.resumed_session_id {
        println!(
            "Answered {}; resumed session {}.",
            resp.question.id.short(),
            sid.short()
        );
    } else {
        println!("Answered {}.", resp.question.id.short());
    }
    Ok(())
}

pub async fn handle_questions(
    client: &UdsClient,
    filter: QuestionFilter,
    limit: usize,
    fmt: OutputFormat,
) -> Result<()> {
    let pending = filter == QuestionFilter::PendingOnly;
    let qs: Vec<QuestionDto> = client
        .get(&format!("/api/questions?pending={pending}&limit={limit}"))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&qs);
    }
    for q in qs {
        println!(
            "{}  [{:?}] {} — {}",
            q.id.short(),
            q.status,
            q.agent_id.as_ref().map_or("-", AgentId::as_str),
            q.body
        );
    }
    Ok(())
}

pub async fn handle_memory(client: &UdsClient, cmd: MemoryCmd) -> Result<()> {
    match cmd {
        MemoryCmd::List { json } => memory_list(client, OutputFormat::from_json_flag(json)).await,
        MemoryCmd::Show {
            path,
            long_term,
            daily,
            agent,
        } => {
            memory_show(
                client,
                MemoryShowOpts {
                    path,
                    long_term,
                    daily,
                    agent,
                },
            )
            .await
        }
        MemoryCmd::Append {
            note,
            long_term,
            daily,
            agent,
        } => {
            memory_append(
                client,
                note,
                MemoryAppendOpts {
                    long_term,
                    daily,
                    agent,
                },
            )
            .await
        }
        MemoryCmd::Search { query, limit, json } => {
            memory_search(client, &query, limit, OutputFormat::from_json_flag(json)).await
        }
    }
}

#[expect(
    clippy::option_option,
    reason = "mirrors clap optional-value CLI flag semantics"
)]
struct MemoryShowOpts {
    path: Option<String>,
    long_term: bool,
    daily: bool,
    agent: Option<Option<String>>,
}

#[expect(
    clippy::option_option,
    reason = "mirrors clap optional-value CLI flag semantics"
)]
struct MemoryAppendOpts {
    long_term: bool,
    daily: Option<Option<String>>,
    agent: Option<Option<String>>,
}

async fn memory_list(client: &UdsClient, fmt: OutputFormat) -> Result<()> {
    let files: MemoryListResponse = client.get("/api/memory").await?;
    if fmt == OutputFormat::Json {
        return print_json(&files);
    }
    for f in files {
        println!("{:<32} {:>6} B  ({})", f.path, f.bytes, f.scope);
    }
    Ok(())
}

async fn memory_show(client: &UdsClient, opts: MemoryShowOpts) -> Result<()> {
    let rel = resolve_memory_show_path(opts)?;
    let resp: MemoryFileResponse = client
        .get(&format!("/api/memory/file?path={}", enc(rel.as_str())))
        .await?;
    print!("{}", resp.content);
    Ok(())
}

fn resolve_memory_show_path(opts: MemoryShowOpts) -> Result<RelMemoryPath> {
    if let Some(p) = opts.path {
        return Ok(RelMemoryPath::parse(p)?);
    }
    if opts.long_term {
        return Ok(RelMemoryPath::long_term());
    }
    if opts.daily {
        return Ok(RelMemoryPath::daily(
            &Utc::now().format("%Y-%m-%d").to_string(),
        )?);
    }
    if let Some(maybe_agent) = opts.agent {
        let name = match maybe_agent {
            Some(a) => a,
            None => std::env::var("FLEET_AGENT_ID").map_err(|_| {
                anyhow::anyhow!(
                    "--agent without a name requires an active session (FLEET_AGENT_ID)"
                )
            })?,
        };
        return Ok(RelMemoryPath::for_agent(&AgentId::new(name)?));
    }
    Ok(match std::env::var("FLEET_AGENT_ID").ok() {
        Some(a) => RelMemoryPath::for_agent(&AgentId::new(a)?),
        None => RelMemoryPath::long_term(),
    })
}

async fn memory_append(client: &UdsClient, note: String, opts: MemoryAppendOpts) -> Result<()> {
    let target = resolve_memory_append_target(opts)?;
    let resp: AppendMemoryResponse = client
        .post("/api/memory/append", &AppendMemoryRequest { target, note })
        .await?;
    println!("Appended to {}", resp.path);
    Ok(())
}

fn resolve_memory_append_target(opts: MemoryAppendOpts) -> Result<MemoryTarget> {
    if opts.long_term {
        return Ok(MemoryTarget::LongTerm);
    }
    if let Some(maybe_agent) = opts.agent {
        return Ok(match maybe_agent {
            Some(name) => MemoryTarget::Agent {
                agent_id: AgentId::new(name)?,
            },
            None => MemoryTarget::AgentSelf,
        });
    }
    Ok(MemoryTarget::Daily {
        date: opts.daily.flatten(),
    })
}

async fn memory_search(
    client: &UdsClient,
    query: &str,
    limit: usize,
    fmt: OutputFormat,
) -> Result<()> {
    let hits: MemorySearchResponse = client
        .get(&format!(
            "/api/memory/search?q={}&limit={limit}",
            enc(query)
        ))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&hits);
    }
    for h in hits {
        println!("{}: {}", h.path, h.snippet);
    }
    Ok(())
}

pub async fn handle_metric(client: &UdsClient, cmd: MetricCmd) -> Result<()> {
    match cmd {
        MetricCmd::Record {
            name,
            value,
            unit,
            agent,
        } => metric_record(client, name, value, unit, agent).await,
        MetricCmd::List {
            agent,
            name,
            limit,
            json,
        } => {
            metric_list(
                client,
                agent,
                name,
                limit,
                OutputFormat::from_json_flag(json),
            )
            .await
        }
    }
}

async fn metric_record(
    client: &UdsClient,
    name: String,
    value: f64,
    unit: Option<String>,
    agent: Option<String>,
) -> Result<()> {
    let req = RecordMetricRequest {
        agent_id: agent.map(AgentId::new).transpose()?,
        name,
        value,
        unit,
        tags: None,
    };
    let _: serde_json::Value = client.post("/api/metrics", &req).await?;
    Ok(())
}

fn build_metrics_url(agent: Option<&str>, name: Option<&str>, limit: usize) -> String {
    use std::fmt::Write as _;
    let mut url = format!("/api/metrics?limit={limit}");
    if let Some(a) = agent {
        let _ = write!(url, "&agent={}", enc(a));
    }
    if let Some(n) = name {
        let _ = write!(url, "&name={}", enc(n));
    }
    url
}

async fn metric_list(
    client: &UdsClient,
    agent: Option<String>,
    name: Option<String>,
    limit: usize,
    fmt: OutputFormat,
) -> Result<()> {
    let url = build_metrics_url(agent.as_deref(), name.as_deref(), limit);
    let points: MetricsListResponse = client.get(&url).await?;
    if fmt == OutputFormat::Json {
        return print_json(&points);
    }
    for p in points {
        println!(
            "{}  {:<16} {:<16} {} {}",
            p.recorded_at.format("%Y-%m-%d %H:%M"),
            p.agent_id,
            p.name,
            p.value,
            p.unit.unwrap_or_default()
        );
    }
    Ok(())
}

pub async fn handle_artifact(client: &UdsClient, cmd: ArtifactCmd) -> Result<()> {
    match cmd {
        ArtifactCmd::Add {
            kind,
            label,
            location,
        } => {
            let _: serde_json::Value = client
                .post(
                    "/api/artifacts",
                    &AddArtifactRequest {
                        kind,
                        label,
                        location,
                    },
                )
                .await?;
            Ok(())
        }
        ArtifactCmd::List { session_id, json } => {
            artifact_list(client, &session_id, OutputFormat::from_json_flag(json)).await
        }
    }
}

async fn artifact_list(client: &UdsClient, session_id: &str, fmt: OutputFormat) -> Result<()> {
    let list: ArtifactsListResponse = client
        .get(&format!("/api/sessions/{}/artifacts", enc(session_id)))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&list);
    }
    for a in list {
        println!("[{}] {} — {}", a.kind, a.label, a.location);
    }
    Ok(())
}

pub async fn handle_schedule(client: &UdsClient, cmd: ScheduleCmd) -> Result<()> {
    match cmd {
        ScheduleCmd::Add { target, at, prompt } => schedule_add(client, target, &at, prompt).await,
        ScheduleCmd::List { all, json } => {
            let scope = if all {
                ScheduleScope::All
            } else {
                ScheduleScope::PendingOnly
            };
            schedule_list(client, scope, OutputFormat::from_json_flag(json)).await
        }
        ScheduleCmd::Cancel { id } => schedule_cancel(client, &id).await,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ScheduleScope {
    PendingOnly,
    All,
}

async fn schedule_add(
    client: &UdsClient,
    target: String,
    at: &str,
    prompt: Option<String>,
) -> Result<()> {
    let run_at = parse_run_at(at, Utc::now())?;
    let (agent_id, routine_id) = parse_agent_or_routine_target(&target)?;
    let sched: OneShotSchedule = client
        .post(
            "/api/schedules",
            &AddScheduleRequest {
                agent_id,
                routine_id,
                run_at,
                prompt_override: prompt,
            },
        )
        .await?;
    let label = match &sched.routine_id {
        Some(r) => format!("{}:{r}", sched.agent_id),
        None => sched.agent_id.to_string(),
    };
    println!(
        "Scheduled {} for '{label}' at {}",
        sched.id.short(),
        sched.run_at
    );
    Ok(())
}

async fn schedule_list(client: &UdsClient, scope: ScheduleScope, fmt: OutputFormat) -> Result<()> {
    let pending = scope == ScheduleScope::PendingOnly;
    let list: SchedulesListResponse = client
        .get(&format!("/api/schedules?pending={pending}"))
        .await?;
    if fmt == OutputFormat::Json {
        return print_json(&list);
    }
    for s in list {
        let label = match &s.routine_id {
            Some(r) => format!("{}:{r}", s.agent_id),
            None => s.agent_id.to_string(),
        };
        println!(
            "{}  {:<24} {:?}  {}",
            s.id.short(),
            label,
            s.status,
            s.run_at
        );
    }
    Ok(())
}

async fn schedule_cancel(client: &UdsClient, id: &str) -> Result<()> {
    let resp: CancelScheduleResponse = client
        .delete(&format!("/api/schedules/{}", enc(id)))
        .await?;
    let state = if resp.cancelled {
        "cancelled"
    } else {
        "not pending"
    };
    println!("Schedule {}: {state}", resp.id.short());
    Ok(())
}

enum SecretInputSource {
    Arg(Option<String>),
    Stdin,
}

pub async fn handle_secret(paths: &FleetPaths, cmd: SecretCmd) -> Result<()> {
    match cmd {
        SecretCmd::List => secret_list(paths).await,
        SecretCmd::Set { key, value, stdin } => {
            let source = if stdin {
                SecretInputSource::Stdin
            } else {
                SecretInputSource::Arg(value)
            };
            let resolved = resolve_secret_input(source, "secret value")?;
            secret_set(paths, key, resolved).await
        }
        SecretCmd::Delete { key } => secret_delete(paths, &key).await,
        SecretCmd::Sync => secret_sync(paths).await,
    }
}

fn resolve_secret_input(source: SecretInputSource, label: &str) -> Result<String> {
    use std::io::Read;
    match source {
        SecretInputSource::Stdin => {
            let mut buf = String::new();
            std::io::stdin()
                .take(64 * 1024)
                .read_to_string(&mut buf)
                .with_context(|| format!("reading {label} from stdin"))?;
            let trimmed = buf.trim_end_matches(['\r', '\n']).to_owned();
            if trimmed.is_empty() {
                bail!("{label} read from stdin was empty");
            }
            Ok(trimmed)
        }
        SecretInputSource::Arg(Some(val)) => Ok(val),
        SecretInputSource::Arg(None) => {
            bail!("provide {label} as an argument or pass --stdin");
        }
    }
}

async fn secret_list(paths: &FleetPaths) -> Result<()> {
    let store = SecretsStore::load(&paths.secrets_file).await?;
    for key in store.values.keys() {
        println!("{key}");
    }
    Ok(())
}

async fn secret_set(paths: &FleetPaths, key: String, value: String) -> Result<()> {
    let valid = SecretKey::parse(key)?;
    let mut store = SecretsStore::load(&paths.secrets_file).await?;
    store.values.insert(valid.as_str().to_owned(), value);
    store.save(&paths.secrets_file).await?;
    println!("Saved secret '{valid}'.");
    Ok(())
}

async fn secret_delete(paths: &FleetPaths, key: &str) -> Result<()> {
    let mut store = SecretsStore::load(&paths.secrets_file).await?;
    if let Some(prev) = store.values.remove(key) {
        store.save(&paths.secrets_file).await?;
        let op_ref = prev.starts_with("op://").then_some(prev.as_str());
        store.delete_keychain_entry(key, op_ref).await;
        println!("Deleted secret '{key}'.");
    } else {
        println!("Secret '{key}' not found.");
    }
    Ok(())
}

async fn secret_sync(paths: &FleetPaths) -> Result<()> {
    let cfg = load_config_sync(&paths.config_file)?;
    let store = SecretsStore::load(&paths.secrets_file).await?;
    let synced = store
        .sync_op_to_keychain(cfg.daemon_path.as_deref())
        .await?;
    println!("Synced {} secret(s) to macOS Keychain.", synced.len());
    Ok(())
}

pub async fn handle_telegram(paths: &FleetPaths, cmd: TelegramCmd) -> Result<()> {
    match cmd {
        TelegramCmd::Setup {
            token,
            token_stdin,
            user_id,
        } => {
            let source = if token_stdin {
                SecretInputSource::Stdin
            } else {
                SecretInputSource::Arg(token)
            };
            let resolved = resolve_secret_input(source, "Telegram bot token")?;
            telegram_setup(paths, resolved, user_id).await
        }
        TelegramCmd::Disable => telegram_disable(paths),
    }
}

async fn telegram_setup(paths: &FleetPaths, token: String, user_id: i64) -> Result<()> {
    if user_id <= 0 {
        bail!("--user-id must be a positive numeric Telegram user ID");
    }
    let mut cfg = load_config_sync(&paths.config_file)?;
    let mut secrets = SecretsStore::load(&paths.secrets_file).await?;
    secrets
        .values
        .insert(cfg.telegram.token_secret.clone(), token);
    secrets.save(&paths.secrets_file).await?;
    cfg.telegram.enabled = true;
    cfg.telegram.allowed_user_id = Some(user_id);
    save_config_sync(&paths.config_file, &cfg)?;
    println!("Configured Telegram bot for user {user_id}. Run `fleet restart` to apply.");
    Ok(())
}

fn telegram_disable(paths: &FleetPaths) -> Result<()> {
    let mut cfg = load_config_sync(&paths.config_file)?;
    cfg.telegram.enabled = false;
    save_config_sync(&paths.config_file, &cfg)?;
    println!("Disabled Telegram bot. Run `fleet restart` to apply.");
    Ok(())
}

/// Parse an RFC3339 timestamp or relative offset (`+30s`, `+15m`, `+2h`, `+1d`) safely on UTF-8.
pub fn parse_run_at(raw: &str, now: DateTime<Utc>) -> Result<DateTime<Utc>> {
    let trimmed = raw.trim();
    if let Some(rest) = trimmed.strip_prefix('+') {
        let mut chars = rest.chars();
        let Some(unit) = chars.next_back() else {
            bail!("empty relative duration '{raw}'");
        };
        let amount: i64 = chars
            .as_str()
            .parse()
            .with_context(|| format!("invalid relative duration '{raw}'"))?;
        if amount <= 0 {
            bail!("relative duration '{raw}' must be positive");
        }
        let delta = match unit {
            's' | 'S' => Duration::try_seconds(amount),
            'm' | 'M' => Duration::try_minutes(amount),
            'h' | 'H' => Duration::try_hours(amount),
            'd' | 'D' => Duration::try_days(amount),
            other => bail!("unknown duration unit '{other}' in '{raw}' (use s, m, h, or d)"),
        }
        .with_context(|| format!("relative duration '{raw}' is out of range"))?;
        return now
            .checked_add_signed(delta)
            .with_context(|| format!("timestamp overflow for relative duration '{raw}'"));
    }

    DateTime::parse_from_rfc3339(trimmed)
        .map(|dt| dt.with_timezone(&Utc))
        .with_context(|| format!("invalid timestamp '{raw}' (expected RFC3339 or +30m/+2h/+1d)"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_run_at_handles_relative_rfc3339_and_multibyte_without_panicking() {
        let now = Utc::now();
        let plus_30m = parse_run_at("+30m", now).unwrap();
        assert_eq!((plus_30m - now).num_minutes(), 30);

        let fixed = parse_run_at("2026-12-09T03:00:00Z", now).unwrap();
        assert_eq!(fixed.to_rfc3339(), "2026-12-09T03:00:00+00:00");

        // Regression test: multibyte suffix must return Err, never panic.
        assert!(parse_run_at("+5µ", now).is_err());
        assert!(parse_run_at("+", now).is_err());
    }

    #[test]
    fn memory_target_resolution_maps_flags_cleanly() {
        assert_eq!(
            resolve_memory_append_target(MemoryAppendOpts {
                long_term: true,
                daily: None,
                agent: None,
            })
            .unwrap(),
            MemoryTarget::LongTerm
        );
        assert_eq!(
            resolve_memory_append_target(MemoryAppendOpts {
                long_term: false,
                daily: None,
                agent: Some(None),
            })
            .unwrap(),
            MemoryTarget::AgentSelf
        );
        assert_eq!(
            resolve_memory_append_target(MemoryAppendOpts {
                long_term: false,
                daily: None,
                agent: Some(Some("triage".to_owned())),
            })
            .unwrap(),
            MemoryTarget::Agent {
                agent_id: AgentId::new("triage").unwrap()
            }
        );
        assert_eq!(
            resolve_memory_append_target(MemoryAppendOpts {
                long_term: false,
                daily: Some(Some("2026-12-08".to_owned())),
                agent: None,
            })
            .unwrap(),
            MemoryTarget::Daily {
                date: Some("2026-12-08".to_owned())
            }
        );
        assert_eq!(
            resolve_memory_show_path(MemoryShowOpts {
                path: Some("MEMORY.md".to_owned()),
                long_term: false,
                daily: false,
                agent: None,
            })
            .unwrap()
            .as_str(),
            "MEMORY.md"
        );
        assert_eq!(
            resolve_memory_show_path(MemoryShowOpts {
                path: None,
                long_term: true,
                daily: false,
                agent: None,
            })
            .unwrap()
            .as_str(),
            "MEMORY.md"
        );
        let daily_path = resolve_memory_show_path(MemoryShowOpts {
            path: None,
            long_term: false,
            daily: true,
            agent: None,
        })
        .unwrap();
        assert!(
            std::path::Path::new(daily_path.as_str())
                .extension()
                .and_then(std::ffi::OsStr::to_str)
                == Some("md")
                && daily_path.as_str() != "MEMORY.md"
        );
        assert_eq!(
            resolve_memory_show_path(MemoryShowOpts {
                path: None,
                long_term: false,
                daily: false,
                agent: Some(Some("ops".to_owned())),
            })
            .unwrap()
            .as_str(),
            "agents/ops.md"
        );
    }

    #[test]
    fn ask_exit_codes_agent_init_request_and_metrics_url() {
        let qid = fleet_core::ids::QuestionId::parse("q-1").unwrap();
        let answered = AskResponse {
            outcome: AskOutcome::Answered {
                question_id: qid.clone(),
                answer: "yes".to_owned(),
            },
        };
        let parked = AskResponse {
            outcome: AskOutcome::Parked { question_id: qid },
        };
        assert_eq!(
            render_ask_response(&answered, OutputFormat::Human).unwrap(),
            0
        );
        assert_eq!(
            render_ask_response(&answered, OutputFormat::Json).unwrap(),
            0
        );
        assert_eq!(
            render_ask_response(&parked, OutputFormat::Human).unwrap(),
            75
        );
        assert_eq!(
            render_ask_response(&parked, OutputFormat::Json).unwrap(),
            75
        );

        let req = build_create_agent_request(AgentInitArgs {
            name: "perf".to_owned(),
            template: "workspace".to_owned(),
            harness: Some("claude".to_owned()),
            repo: Some("~/src/app".to_owned()),
            description: Some("Benchmarks".to_owned()),
            workspace: Some("readonly".to_owned()),
            delivery: Some("report".to_owned()),
        })
        .unwrap();
        assert_eq!(req.name.as_str(), "perf");
        assert_eq!(req.harness, Some(HarnessKind::Claude));

        let url = build_metrics_url(Some("perf"), Some("p95 ms"), 25);
        assert_eq!(url, "/api/metrics?limit=25&agent=perf&name=p95%20ms");

        let (a, r) = resolve_routine_target_with_env("gs:triage", None).unwrap();
        assert_eq!(a.as_str(), "gs");
        assert_eq!(r.as_str(), "triage");

        let (a, r) = resolve_routine_target_with_env("perf", Some("gs")).unwrap();
        assert_eq!(a.as_str(), "gs");
        assert_eq!(r.as_str(), "perf");

        assert!(resolve_routine_target_with_env("perf", None).is_err());
    }

    #[tokio::test]
    async fn dashboard_url_and_telegram_setup_behaviors() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 7432);
        paths.ensure_dirs().unwrap();

        let client = UdsClient::for_admin(&paths);
        let url = build_authenticated_dashboard_url(&client, &paths)
            .await
            .unwrap();
        assert!(url.starts_with("http://127.0.0.1:7432/auth?token="));

        let non_loopback = fleet_core::config::FleetConfig {
            bind_host: "10.0.0.5".to_owned(),
            ..Default::default()
        };
        save_config_sync(&paths.config_file, &non_loopback).unwrap();
        assert!(
            build_authenticated_dashboard_url(&client, &paths)
                .await
                .is_err()
        );

        save_config_sync(
            &paths.config_file,
            &fleet_core::config::FleetConfig::default(),
        )
        .unwrap();
        assert!(
            telegram_setup(&paths, "123:tok".to_owned(), 0)
                .await
                .is_err()
        );
        telegram_setup(&paths, "123:tok".to_owned(), 98765)
            .await
            .unwrap();
        let cfg = load_config_sync(&paths.config_file).unwrap();
        assert!(cfg.telegram.enabled);
        assert_eq!(cfg.telegram.allowed_user_id, Some(98765));
        let secrets = SecretsStore::load(&paths.secrets_file).await.unwrap();
        assert_eq!(
            secrets
                .values
                .get(&cfg.telegram.token_secret)
                .map(String::as_str),
            Some("123:tok")
        );
    }

    #[test]
    fn parse_since_param_handles_rfc3339_durations_and_rejects_bad_inputs() {
        assert!(parse_since_param("2026-01-01T00:00:00Z").is_ok());
        assert!(parse_since_param("24h").is_ok());
        assert!(parse_since_param("1µ").is_err());
        assert!(parse_since_param("18446744073709551615s").is_err());
        assert!(parse_since_param("9999999999999999d").is_err());
    }

    #[test]
    fn resolve_routine_list_agent_respects_all_override_and_session_env() {
        assert_eq!(
            resolve_routine_list_agent(RoutineListScope::Default, Some("ops")),
            Some("ops".to_owned())
        );
        assert_eq!(
            resolve_routine_list_agent(RoutineListScope::All, Some("ops")),
            None
        );
        assert_eq!(
            resolve_routine_list_agent(RoutineListScope::Agent("gs".to_owned()), Some("ops")),
            Some("gs".to_owned())
        );
        assert_eq!(
            resolve_routine_list_agent(RoutineListScope::Default, None),
            None
        );
    }
}
