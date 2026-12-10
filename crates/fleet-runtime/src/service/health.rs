use std::collections::BTreeSet;
use std::path::Path;

use chrono::{DateTime, Duration, Utc};
use fleet_core::agent::{AgentCapability, AgentDef, AgentKind, ChannelBinding, ScheduleState};
use fleet_core::caller::Caller;
use fleet_core::config::{FleetConfig, expand_tilde};
use fleet_core::error::{FleetError, Result};
use fleet_core::events::{ChangeScope, DomainEvent};
use fleet_core::health::{
    OpsWatchdogState, SchedulerHealth, TelegramHealthState, watchdog_backoff_secs,
};
use fleet_core::ids::AgentId;
use fleet_core::message::{NotificationRecord, NotificationSource};
use fleet_store::SecretsStore;

use super::{FleetService, HealthSummary};

/// Single diagnostic check returned by `FleetService::run_doctor_checks`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DoctorCheck {
    pub name: String,
    pub ok: bool,
    pub detail: String,
}

/// Live in-memory subsystem health updated by daemon background loops.
#[derive(Debug, Clone)]
pub(crate) struct DaemonTelemetry {
    pub started_at: DateTime<Utc>,
    pub interrupted_on_boot: usize,
    pub telegram: TelegramHealthState,
    pub scheduler: SchedulerHealth,
}

impl DaemonTelemetry {
    pub fn new(
        started_at: DateTime<Utc>,
        interrupted_on_boot: usize,
        telegram: TelegramHealthState,
    ) -> Self {
        Self {
            started_at,
            interrupted_on_boot,
            telegram,
            scheduler: SchedulerHealth::default(),
        }
    }
}

impl FleetService {
    pub(crate) fn telemetry_snapshot(&self) -> DaemonTelemetry {
        match self.telemetry.read() {
            Ok(g) => g.clone(),
            Err(poisoned) => poisoned.into_inner().clone(),
        }
    }

    pub(crate) fn update_telemetry(&self, f: impl FnOnce(&mut DaemonTelemetry) -> bool) {
        let changed = match self.telemetry.write() {
            Ok(mut g) => f(&mut g),
            Err(poisoned) => f(&mut poisoned.into_inner()),
        };
        if changed {
            self.emit(DomainEvent::Changed {
                scope: ChangeScope::Health,
            });
        }
    }

    pub fn report_telegram_poll_ok(&self) {
        let now = Utc::now();
        self.update_telemetry(|t| {
            let was_degraded = t.telegram.is_degraded();
            t.telegram.record_poll_ok(now);
            was_degraded != t.telegram.is_degraded()
        });
    }

    pub fn report_telegram_poll_error(&self, err: &str) {
        self.update_telemetry(|t| {
            let prev = telegram_error_snapshot(&t.telegram);
            t.telegram.record_poll_error(err.to_owned());
            prev != telegram_error_snapshot(&t.telegram)
        });
    }

    pub fn report_telegram_init_error(&self, err: &str) {
        self.update_telemetry(|t| {
            t.telegram = TelegramHealthState::init_failed(err);
            true
        });
    }

    pub(crate) fn report_telegram_delivery_ok(&self) {
        self.update_telemetry(|t| {
            let was_degraded = t.telegram.is_degraded();
            t.telegram.record_delivery_ok();
            was_degraded != t.telegram.is_degraded()
        });
    }

    pub(crate) fn report_telegram_delivery_failure(&self, err: &str) {
        self.update_telemetry(|t| {
            let prev = telegram_error_snapshot(&t.telegram);
            t.telegram.record_delivery_failure(err.to_owned());
            prev != telegram_error_snapshot(&t.telegram)
        });
    }

    pub fn report_scheduler_tick_ok(&self) {
        let now = Utc::now();
        self.update_telemetry(|t| {
            let had_error = t.scheduler.last_error.is_some();
            t.scheduler.last_tick_at = Some(now);
            t.scheduler.last_error = None;
            had_error
        });
    }

    pub fn report_scheduler_tick_error(&self, err: &str) {
        self.update_telemetry(|t| {
            let changed = t.scheduler.last_error.as_deref() != Some(err);
            t.scheduler.tick_errors = t.scheduler.tick_errors.saturating_add(1);
            t.scheduler.last_error = Some(err.to_owned());
            changed
        });
    }

    /// Full fleet health summary powering `GET /api/health` and `fleet status`.
    pub async fn health_summary(&self) -> Result<HealthSummary> {
        let agents = self.agents.list().await?;
        let ops_id = find_ops_agent_id(&agents);
        let counts = self.db.collect_health_counts(ops_id).await?;
        let telemetry = self.telemetry_snapshot();
        let uptime_secs =
            u64::try_from((Utc::now() - telemetry.started_at).num_seconds().max(0)).unwrap_or(0);

        Ok(HealthSummary {
            agents_count: agents.len(),
            running_sessions: counts.running_sessions,
            parked_sessions: counts.parked_sessions,
            pending_questions: counts.pending_questions,
            started_at: telemetry.started_at,
            uptime_secs,
            interrupted_on_boot: telemetry.interrupted_on_boot,
            tripped_circuits: counts.tripped_circuits,
            failed_notifications: counts.failed_notifications,
            telegram: telemetry.telegram,
            scheduler: telemetry.scheduler,
            ops_watchdog: counts.watchdog_state,
        })
    }

    /// List persisted notifications (`Operator` and `ops` see all; workspace agents see their own).
    pub async fn list_notifications(
        &self,
        caller: &Caller,
        agent_id: Option<AgentId>,
        since: Option<DateTime<Utc>>,
        limit: usize,
    ) -> Result<Vec<NotificationRecord>> {
        let effective_agent = match caller {
            Caller::Operator => agent_id,
            Caller::Agent(auth) if auth.has(AgentCapability::DispatchAgents) => agent_id,
            Caller::Agent(auth) => {
                if let Some(target) = &agent_id
                    && target != &auth.agent_id
                {
                    return Err(FleetError::Forbidden(format!(
                        "agent '{}' cannot list notifications for '{target}'",
                        auth.agent_id
                    )));
                }
                Some(auth.agent_id.clone())
            }
        };
        self.db
            .list_notifications(effective_agent, since, limit)
            .await
    }

    /// Run daemon-side health diagnostics (`Operator` or `ops`).
    pub async fn run_doctor_checks(&self, caller: &Caller) -> Result<(String, Vec<DoctorCheck>)> {
        caller.require_dispatch()?;
        let cfg = self.config();
        let daemon_path = cfg
            .daemon_path
            .clone()
            .or_else(|| std::env::var("PATH").ok())
            .unwrap_or_default();

        let path_clone = daemon_path.clone();
        let mut checks = tokio::task::spawn_blocking(move || run_binary_checks_sync(&path_clone))
            .await
            .map_err(|e| FleetError::Internal(format!("doctor task failed: {e}")))?;

        let agents = self.agents.list().await?;
        self.append_telegram_doctor_check(&cfg, &mut checks);
        append_repo_doctor_checks(&agents, &mut checks);
        self.append_secrets_doctor_check(&agents, &mut checks).await;

        Ok((daemon_path, checks))
    }

    fn append_telegram_doctor_check(&self, cfg: &FleetConfig, checks: &mut Vec<DoctorCheck>) {
        if !cfg.telegram.enabled {
            return;
        }
        match self.telemetry_snapshot().telegram {
            TelegramHealthState::Connected {
                last_poll_ok_at,
                failed_deliveries,
            } => {
                let detail = match last_poll_ok_at {
                    Some(ts) => format!(
                        "connected (last poll {}, {} failed deliveries)",
                        ts.format("%H:%M:%S UTC"),
                        failed_deliveries
                    ),
                    None => format!("enabled ({failed_deliveries} failed deliveries)"),
                };
                checks.push(DoctorCheck {
                    name: "telegram".to_owned(),
                    ok: true,
                    detail,
                });
            }
            TelegramHealthState::Degraded {
                last_error,
                consecutive_errors,
                failed_deliveries,
                ..
            } => checks.push(DoctorCheck {
                name: "telegram".to_owned(),
                ok: false,
                detail: format!(
                    "degraded ({consecutive_errors} errors, {failed_deliveries} failed deliveries): {last_error}"
                ),
            }),
            TelegramHealthState::Disabled => checks.push(DoctorCheck {
                name: "telegram".to_owned(),
                ok: false,
                detail: "enabled in config but client is inactive (check secrets)".to_owned(),
            }),
        }
    }

    async fn append_secrets_doctor_check(
        &self,
        agents: &[AgentDef],
        checks: &mut Vec<DoctorCheck>,
    ) {
        let declared: BTreeSet<&str> = agents
            .iter()
            .flat_map(|a| {
                a.meta
                    .secrets
                    .iter()
                    .map(fleet_core::ids::SecretKey::as_str)
            })
            .collect();
        if declared.is_empty() {
            return;
        }
        match SecretsStore::load(&self.paths.secrets_file).await {
            Ok(store) => {
                let missing: Vec<&str> = declared
                    .into_iter()
                    .filter(|k| !store.values.contains_key(*k))
                    .collect();
                checks.push(DoctorCheck {
                    name: "secrets".to_owned(),
                    ok: missing.is_empty(),
                    detail: if missing.is_empty() {
                        "all declared agent secrets present in secrets.toml".to_owned()
                    } else {
                        format!("missing declared secrets: {}", missing.join(", "))
                    },
                });
            }
            Err(err) => checks.push(DoctorCheck {
                name: "secrets".to_owned(),
                ok: false,
                detail: format!("could not load secrets.toml: {err}"),
            }),
        }
    }

    /// Deterministic exponential-backoff check-in watchdog for `ops`.
    /// Returns `true` if a watchdog alert or recovery notification was emitted.
    pub async fn evaluate_ops_watchdog_at(&self, now: DateTime<Utc>) -> Result<bool> {
        let cfg = self.config();
        let Some((ops, scheduled)) = self.active_watchdog_target(&cfg).await? else {
            self.suppress_ops_watchdog_if_active(now).await?;
            return Ok(false);
        };

        let existing = self.db.get_ops_watchdog_state().await?;
        let started_at = self.telemetry_snapshot().started_at;
        let reason = if let Some(tripped) = self.find_ops_tripped_circuit(&ops, &scheduled).await? {
            Some(tripped)
        } else {
            if !self
                .has_unpaused_scheduled_routine(&ops, &scheduled)
                .await?
            {
                self.suppress_ops_watchdog_if_active(now).await?;
                return Ok(false);
            }
            self.detect_ops_silence_problem(
                &ops,
                existing.as_ref(),
                started_at,
                now,
                cfg.watchdog.max_silence_secs,
            )
            .await?
        };

        match reason {
            None => {
                self.handle_ops_watchdog_healthy(existing, &ops.meta.name, started_at, now)
                    .await
            }
            Some(problem) => {
                self.handle_ops_watchdog_alert(
                    existing,
                    &ops.meta.name,
                    problem,
                    started_at,
                    now,
                    &cfg.watchdog,
                )
                .await
            }
        }
    }

    async fn active_watchdog_target(
        &self,
        cfg: &FleetConfig,
    ) -> Result<Option<(AgentDef, Vec<fleet_core::routine::RoutineDef>)>> {
        if !cfg.watchdog.enabled {
            return Ok(None);
        }
        let Some(ops) = self.find_ops_agent().await? else {
            return Ok(None);
        };
        let scheduled: Vec<fleet_core::routine::RoutineDef> = ops
            .routines
            .iter()
            .filter(|r| r.meta.schedule.is_some())
            .cloned()
            .collect();
        if scheduled.is_empty() {
            return Ok(None);
        }
        let ops_rt = self.db.get_runtime(ops.meta.name.clone(), None).await?;
        if ops_rt.schedule_state.is_paused() {
            return Ok(None);
        }
        Ok(Some((ops, scheduled)))
    }

    async fn suppress_ops_watchdog_if_active(&self, now: DateTime<Utc>) -> Result<()> {
        if let Some(prev) = self.db.get_ops_watchdog_state().await?
            && prev.consecutive_alerts > 0
        {
            self.db
                .save_ops_watchdog_state(OpsWatchdogState {
                    consecutive_alerts: 0,
                    last_alert_at: prev.last_alert_at,
                    next_alert_at: None,
                    last_reason: None,
                    last_ok_at: Some(now),
                    updated_at: now,
                })
                .await?;
        }
        Ok(())
    }

    async fn find_ops_agent(&self) -> Result<Option<AgentDef>> {
        if let Some(tg_ops) = self.find_telegram_ops().await? {
            return Ok(Some(tg_ops));
        }
        let agents = self.agents.list().await?;
        Ok(agents.into_iter().find(|a| a.meta.kind() == AgentKind::Ops))
    }

    async fn find_ops_tripped_circuit(
        &self,
        ops: &AgentDef,
        scheduled_routines: &[fleet_core::routine::RoutineDef],
    ) -> Result<Option<String>> {
        let ops_rt = self.db.get_runtime(ops.meta.name.clone(), None).await?;
        if let ScheduleState::CircuitTripped {
            consecutive_failures,
            last_error,
        } = ops_rt.schedule_state
        {
            return Ok(Some(format!(
                "'{}' circuit breaker tripped after {consecutive_failures} consecutive failures ({})",
                ops.meta.name,
                last_error.as_deref().unwrap_or("unknown error")
            )));
        }
        for r in scheduled_routines {
            let rt = self
                .db
                .get_runtime(ops.meta.name.clone(), Some(r.meta.name.clone()))
                .await?;
            if let ScheduleState::CircuitTripped {
                consecutive_failures,
                last_error,
            } = rt.schedule_state
            {
                return Ok(Some(format!(
                    "'{}:{}' circuit breaker tripped after {consecutive_failures} consecutive failures ({})",
                    ops.meta.name,
                    r.meta.name,
                    last_error.as_deref().unwrap_or("unknown error")
                )));
            }
        }
        Ok(None)
    }

    async fn has_unpaused_scheduled_routine(
        &self,
        ops: &AgentDef,
        scheduled_routines: &[fleet_core::routine::RoutineDef],
    ) -> Result<bool> {
        for r in scheduled_routines {
            let rt = self
                .db
                .get_runtime(ops.meta.name.clone(), Some(r.meta.name.clone()))
                .await?;
            if !rt.schedule_state.is_paused() {
                return Ok(true);
            }
        }
        Ok(false)
    }

    async fn detect_ops_silence_problem(
        &self,
        ops: &AgentDef,
        existing: Option<&OpsWatchdogState>,
        started_at: DateTime<Utc>,
        now: DateTime<Utc>,
        max_silence_secs: u64,
    ) -> Result<Option<String>> {
        let counts = self
            .db
            .collect_health_counts(Some(ops.meta.name.clone()))
            .await?;
        if counts.last_ops_completed_at.is_none()
            && let Some(prev) = existing
            && prev.consecutive_alerts > 0
        {
            return Ok(Some(prev.last_reason.clone().unwrap_or_else(|| {
                format!("'{}' still has not completed a check-in", ops.meta.name)
            })));
        }
        let reference = counts
            .last_ops_completed_at
            .or_else(|| existing.and_then(|st| st.last_ok_at))
            .unwrap_or(started_at);
        let silence_secs = u64::try_from((now - reference).num_seconds().max(0)).unwrap_or(0);
        if silence_secs >= max_silence_secs {
            return Ok(Some(format!(
                "'{}' has not completed a check-in in {}m (threshold {}m)",
                ops.meta.name,
                silence_secs / 60,
                max_silence_secs / 60
            )));
        }
        Ok(None)
    }

    async fn handle_ops_watchdog_healthy(
        &self,
        existing: Option<OpsWatchdogState>,
        ops_id: &AgentId,
        started_at: DateTime<Utc>,
        now: DateTime<Utc>,
    ) -> Result<bool> {
        let Some(prev) = existing else {
            // Persist the initial observation baseline so restarts cannot reset silence detection.
            self.db
                .save_ops_watchdog_state(OpsWatchdogState {
                    consecutive_alerts: 0,
                    last_alert_at: None,
                    next_alert_at: None,
                    last_reason: None,
                    last_ok_at: Some(started_at),
                    updated_at: now,
                })
                .await?;
            return Ok(false);
        };
        if prev.consecutive_alerts == 0 {
            return Ok(false);
        }
        self.db
            .save_ops_watchdog_state(OpsWatchdogState {
                consecutive_alerts: 0,
                last_alert_at: prev.last_alert_at,
                next_alert_at: None,
                last_reason: None,
                last_ok_at: Some(now),
                updated_at: now,
            })
            .await?;
        let msg = format!("Watchdog: '{ops_id}' recovered and checked in.");
        let _ = self
            .send_notification_internal(
                None,
                Some(ops_id.clone()),
                NotificationSource::Watchdog,
                &msg,
            )
            .await;
        Ok(true)
    }

    async fn handle_ops_watchdog_alert(
        &self,
        existing: Option<OpsWatchdogState>,
        ops_id: &AgentId,
        reason: String,
        started_at: DateTime<Utc>,
        now: DateTime<Utc>,
        watchdog_cfg: &fleet_core::config::WatchdogConfig,
    ) -> Result<bool> {
        let prev = existing.unwrap_or_default();
        if prev.next_alert_at.is_some_and(|next| now < next) {
            return Ok(false);
        }
        let next_count = prev.consecutive_alerts.saturating_add(1);
        let backoff_secs = watchdog_backoff_secs(
            next_count,
            watchdog_cfg.base_backoff_secs,
            watchdog_cfg.max_backoff_secs,
        );
        let next_alert_at = i64::try_from(backoff_secs)
            .ok()
            .and_then(Duration::try_seconds)
            .and_then(|d| now.checked_add_signed(d));

        self.db
            .save_ops_watchdog_state(OpsWatchdogState {
                consecutive_alerts: next_count,
                last_alert_at: Some(now),
                next_alert_at,
                last_reason: Some(reason.clone()),
                last_ok_at: prev.last_ok_at.or(Some(started_at)),
                updated_at: now,
            })
            .await?;

        let msg = format!(
            "Watchdog alert #{next_count}: {reason}. Next reminder in {}m unless '{ops_id}' checks in.",
            backoff_secs.div_ceil(60)
        );
        let _ = self
            .send_notification_internal(
                None,
                Some(ops_id.clone()),
                NotificationSource::Watchdog,
                &msg,
            )
            .await;
        Ok(true)
    }
}

fn find_ops_agent_id(agents: &[AgentDef]) -> Option<AgentId> {
    agents
        .iter()
        .find(|a| a.meta.channel == Some(ChannelBinding::TelegramDefault))
        .or_else(|| agents.iter().find(|a| a.meta.kind() == AgentKind::Ops))
        .map(|a| a.meta.name.clone())
}

fn run_binary_checks_sync(path_env: &str) -> Vec<DoctorCheck> {
    let mut checks = Vec::new();
    for bin in ["claude", "codex", "agy", "git"] {
        let found = find_in_path(bin, path_env);
        checks.push(DoctorCheck {
            name: format!("harness:{bin}"),
            ok: found.is_some(),
            detail: found.map_or_else(
                || "not found on daemon PATH".to_owned(),
                |p| p.display().to_string(),
            ),
        });
    }
    let hallpass = Path::new("/opt/hallpass/bin/hallpass");
    checks.push(DoctorCheck {
        name: "hallpass".to_owned(),
        ok: hallpass.is_file(),
        detail: if hallpass.is_file() {
            hallpass.display().to_string()
        } else {
            "not installed (optional)".to_owned()
        },
    });
    checks
}

fn find_in_path(bin: &str, path_env: &str) -> Option<std::path::PathBuf> {
    for dir in std::env::split_paths(path_env) {
        let candidate = dir.join(bin);
        if candidate.is_file() {
            return Some(candidate);
        }
    }
    None
}

fn append_repo_doctor_checks(agents: &[AgentDef], checks: &mut Vec<DoctorCheck>) {
    for agent in agents {
        let Some(repo_raw) = agent.meta.repo.as_deref() else {
            continue;
        };
        let (ok, detail) = match expand_tilde(repo_raw) {
            Ok(p) if p.is_dir() => (true, p.display().to_string()),
            Ok(p) => (false, format!("missing directory: {}", p.display())),
            Err(e) => (false, format!("invalid path '{repo_raw}': {e}")),
        };
        checks.push(DoctorCheck {
            name: format!("repo:{}", agent.meta.name),
            ok,
            detail,
        });
    }
}

fn telegram_error_snapshot(state: &TelegramHealthState) -> (bool, Option<String>) {
    match state {
        TelegramHealthState::Degraded { last_error, .. } => (true, Some(last_error.clone())),
        TelegramHealthState::Disabled | TelegramHealthState::Connected { .. } => (false, None),
    }
}

#[cfg(test)]
mod tests {
    use std::future::Future;
    use std::pin::Pin;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, Ordering};

    use chrono::{Duration, Utc};
    use fleet_core::agent::{AgentCapability, AgentTemplate, HarnessKind, PauseAction};
    use fleet_core::caller::{Caller, SessionAuth};
    use fleet_core::config::{FleetConfig, FleetPaths};
    use fleet_core::error::FleetError;
    use fleet_core::health::TelegramHealthState;
    use fleet_core::ids::{AgentId, QuestionId, RoutineId, SessionId};
    use fleet_core::message::{DeliveryStatus, NotificationSource};
    use fleet_core::routine::RoutineTemplate;
    use fleet_core::session::{SessionStatus, TriggerKind};

    use crate::{CreateAgentInput, CreateRoutineInput, FleetService, OutboundChannel};

    struct ToggleOutbound {
        fail: Arc<AtomicBool>,
    }

    impl OutboundChannel for ToggleOutbound {
        fn send_notification<'a>(
            &'a self,
            _agent_id: Option<&'a AgentId>,
            _body: &'a str,
        ) -> Pin<Box<dyn Future<Output = fleet_core::error::Result<Option<String>>> + Send + 'a>>
        {
            let fail = self.fail.load(Ordering::Relaxed);
            Box::pin(async move {
                if fail {
                    Err(FleetError::Internal("simulated telegram 502".to_owned()))
                } else {
                    Ok(Some("tg-msg-1".to_owned()))
                }
            })
        }

        fn send_question<'a>(
            &'a self,
            _question_id: &'a QuestionId,
            _agent_id: Option<&'a AgentId>,
            _body: &'a str,
            _options: &'a [String],
        ) -> Pin<Box<dyn Future<Output = fleet_core::error::Result<Option<String>>> + Send + 'a>>
        {
            let fail = self.fail.load(Ordering::Relaxed);
            Box::pin(async move {
                if fail {
                    Err(FleetError::Internal("simulated telegram 502".to_owned()))
                } else {
                    Ok(Some("tg-q-1".to_owned()))
                }
            })
        }
    }

    fn ops_caller() -> Caller {
        Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: AgentId::new("ops").unwrap(),
            capabilities: vec![
                AgentCapability::DispatchAgents,
                AgentCapability::ManageSchedules,
                AgentCapability::WriteSharedMemory,
            ],
        })
    }

    fn worker_caller(name: &str) -> Caller {
        Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: AgentId::new(name).unwrap(),
            capabilities: Vec::new(),
        })
    }

    #[tokio::test]
    async fn ops_watchdog_fires_with_exponential_backoff_and_recovers_after_checkin() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let mut cfg = FleetConfig::default();
        cfg.watchdog.max_silence_secs = 3_600;
        cfg.watchdog.base_backoff_secs = 1_800;
        cfg.watchdog.max_backoff_secs = 7_200;
        let svc = FleetService::boot(paths, cfg, None).await.unwrap();

        let boot_time = Utc::now();
        assert!(
            !svc.evaluate_ops_watchdog_at(boot_time + Duration::hours(5))
                .await
                .unwrap()
        );

        let ops_id = AgentId::new("ops").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: ops_id.clone(),
                template: AgentTemplate::Ops,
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
        assert!(
            !svc.evaluate_ops_watchdog_at(boot_time + Duration::hours(5))
                .await
                .unwrap()
        );

        let patrol_id = RoutineId::new("patrol").unwrap();
        svc.create_routine(
            &Caller::Operator,
            &ops_id,
            CreateRoutineInput {
                name: patrol_id,
                template: RoutineTemplate::Patrol,
                schedule: Some("0 */4 * * *".to_owned()),
                description: None,
                instructions: Some("echo patrol-ok\n".to_owned()),
            },
        )
        .await
        .unwrap();

        assert!(
            !svc.evaluate_ops_watchdog_at(boot_time + Duration::minutes(30))
                .await
                .unwrap()
        );

        // Past 1h silence -> Alert #1 (30m backoff).
        let t1 = boot_time + Duration::minutes(65);
        assert!(svc.evaluate_ops_watchdog_at(t1).await.unwrap());
        assert_eq!(
            svc.db
                .get_ops_watchdog_state()
                .await
                .unwrap()
                .unwrap()
                .consecutive_alerts,
            1
        );
        assert!(
            !svc.evaluate_ops_watchdog_at(t1 + Duration::minutes(15))
                .await
                .unwrap()
        );

        // 31m later -> Alert #2 (60m backoff).
        let t2 = t1 + Duration::minutes(31);
        assert!(svc.evaluate_ops_watchdog_at(t2).await.unwrap());
        assert_eq!(
            svc.db
                .get_ops_watchdog_state()
                .await
                .unwrap()
                .unwrap()
                .consecutive_alerts,
            2
        );
        assert!(
            !svc.evaluate_ops_watchdog_at(t2 + Duration::minutes(45))
                .await
                .unwrap()
        );

        // Ops checks in -> resets backoff and sends recovery notification.
        let ops_script = "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\nchannel: telegram_default\ncapabilities:\n  - dispatch_agents\n  - manage_schedules\n  - write_shared_memory\n---\necho checked-in\n";
        svc.update_agent_source(&Caller::Operator, &ops_id, ops_script)
            .await
            .unwrap();
        let s = svc
            .trigger_agent(&Caller::Operator, &ops_id, TriggerKind::Manual, None)
            .await
            .unwrap();
        assert_eq!(
            svc.wait_for_session(&s.id).await.unwrap().status,
            SessionStatus::Completed
        );

        assert!(
            svc.evaluate_ops_watchdog_at(Utc::now() + Duration::seconds(5))
                .await
                .unwrap()
        );
        assert_eq!(
            svc.db
                .get_ops_watchdog_state()
                .await
                .unwrap()
                .unwrap()
                .consecutive_alerts,
            0
        );

        let wd_notifs: Vec<_> = svc
            .list_notifications(&Caller::Operator, None, None, 20)
            .await
            .unwrap()
            .into_iter()
            .filter(|n| n.source == NotificationSource::Watchdog)
            .collect();
        assert_eq!(wd_notifs.len(), 3);
        assert!(wd_notifs[0].body.contains("recovered"));
    }

    #[tokio::test]
    async fn ops_watchdog_survives_restart_without_false_recovery_and_respects_routine_pause() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let mut cfg = FleetConfig::default();
        cfg.watchdog.max_silence_secs = 3_600;
        cfg.watchdog.base_backoff_secs = 1_800;
        cfg.watchdog.max_backoff_secs = 7_200;

        let ops_id = AgentId::new("ops").unwrap();
        let patrol_id = RoutineId::new("patrol").unwrap();

        let t1 = {
            let svc = FleetService::boot(paths.clone(), cfg.clone(), None)
                .await
                .unwrap();
            let boot_time = Utc::now();
            svc.create_agent(
                &Caller::Operator,
                CreateAgentInput {
                    name: ops_id.clone(),
                    template: AgentTemplate::Ops,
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
            svc.create_routine(
                &Caller::Operator,
                &ops_id,
                CreateRoutineInput {
                    name: patrol_id.clone(),
                    template: RoutineTemplate::Patrol,
                    schedule: Some("0 */4 * * *".to_owned()),
                    description: None,
                    instructions: Some("echo patrol-ok\n".to_owned()),
                },
            )
            .await
            .unwrap();

            let t1 = boot_time + Duration::minutes(65);
            assert!(svc.evaluate_ops_watchdog_at(t1).await.unwrap());
            assert_eq!(
                svc.db
                    .get_ops_watchdog_state()
                    .await
                    .unwrap()
                    .unwrap()
                    .consecutive_alerts,
                1
            );
            t1
        };

        // Restart daemon without ops ever completing a session: must NOT emit false recovery.
        let restarted = FleetService::boot(paths, cfg, None).await.unwrap();
        assert!(
            !restarted
                .evaluate_ops_watchdog_at(t1 + Duration::minutes(5))
                .await
                .unwrap()
        );
        assert_eq!(
            restarted
                .db
                .get_ops_watchdog_state()
                .await
                .unwrap()
                .unwrap()
                .consecutive_alerts,
            1
        );
        let wd_notifs: Vec<_> = restarted
            .list_notifications(&Caller::Operator, None, None, 20)
            .await
            .unwrap()
            .into_iter()
            .filter(|n| n.source == NotificationSource::Watchdog)
            .collect();
        assert_eq!(wd_notifs.len(), 1);
        assert!(!wd_notifs[0].body.contains("recovered"));

        // Pausing ops:patrol suppresses overdue alerts and clears stale active watchdog state.
        restarted
            .set_paused(
                &Caller::Operator,
                &ops_id,
                Some(&patrol_id),
                PauseAction::Pause,
            )
            .await
            .unwrap();
        assert!(
            !restarted
                .evaluate_ops_watchdog_at(t1 + Duration::hours(3))
                .await
                .unwrap()
        );
        assert_eq!(
            restarted
                .db
                .get_ops_watchdog_state()
                .await
                .unwrap()
                .unwrap()
                .consecutive_alerts,
            0
        );
    }

    #[tokio::test]
    async fn notification_delivery_failure_scoping_doctor_and_health_events() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let fail_flag = Arc::new(AtomicBool::new(true));
        let outbound: Arc<dyn OutboundChannel> = Arc::new(ToggleOutbound {
            fail: fail_flag.clone(),
        });
        let mut cfg = FleetConfig::default();
        cfg.telegram.enabled = true;
        let svc = FleetService::boot(paths.clone(), cfg, Some(outbound))
            .await
            .unwrap();
        let mut rx = svc.subscribe_events();

        // Steady-state poll ok emits no health event.
        svc.report_telegram_poll_ok();
        assert!(rx.try_recv().is_err());

        // Poll error -> Connected->Degraded emits ChangeScope::Health.
        svc.report_telegram_poll_error("poll timeout");
        assert!(matches!(
            rx.try_recv(),
            Ok(fleet_core::events::DomainEvent::Changed {
                scope: fleet_core::events::ChangeScope::Health
            })
        ));
        svc.report_telegram_poll_ok();
        assert!(matches!(
            rx.try_recv(),
            Ok(fleet_core::events::DomainEvent::Changed {
                scope: fleet_core::events::ChangeScope::Health
            })
        ));

        let _ = svc
            .notify(
                &Caller::Operator,
                Some(AgentId::new("gs").unwrap()),
                "alert",
            )
            .await
            .unwrap();
        let health = svc.health_summary().await.unwrap();
        assert!(matches!(
            health.telegram,
            TelegramHealthState::Degraded { .. }
        ));
        assert_eq!(health.failed_notifications, 1);

        // Successful long-poll must NOT clear an unresolved outbound delivery failure.
        svc.report_telegram_poll_ok();
        assert!(matches!(
            svc.health_summary().await.unwrap().telegram,
            TelegramHealthState::Degraded { .. }
        ));

        // Only a subsequent successful outbound delivery restores Connected.
        fail_flag.store(false, Ordering::Relaxed);
        let _ = svc
            .notify(
                &Caller::Operator,
                Some(AgentId::new("gs").unwrap()),
                "recovered delivery",
            )
            .await
            .unwrap();
        assert!(matches!(
            svc.health_summary().await.unwrap().telegram,
            TelegramHealthState::Connected { .. }
        ));

        let ops = ops_caller();
        let worker = worker_caller("other");
        assert!(svc.run_doctor_checks(&ops).await.is_ok());
        assert!(svc.run_doctor_checks(&worker).await.is_err());

        let ops_notifs = svc.list_notifications(&ops, None, None, 10).await.unwrap();
        assert_eq!(ops_notifs.len(), 2);
        let failed = ops_notifs
            .iter()
            .find(|n| n.delivery_status == DeliveryStatus::Failed)
            .unwrap();
        assert_eq!(
            failed.delivery_error.as_deref(),
            Some("internal error: simulated telegram 502")
        );
        assert!(
            svc.list_notifications(&worker, Some(AgentId::new("gs").unwrap()), None, 10)
                .await
                .is_err()
        );

        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: AgentId::new("missing-repo").unwrap(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: Some(tmp.path().join("does-not-exist").display().to_string()),
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
        let (_, checks) = svc.run_doctor_checks(&ops).await.unwrap();
        assert!(
            checks
                .iter()
                .any(|c| c.name == "repo:missing-repo" && !c.ok)
        );
    }

    #[tokio::test]
    async fn telegram_init_failure_marks_degraded_and_records_failed_delivery() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let mut cfg = FleetConfig::default();
        cfg.telegram.enabled = true;
        let svc = FleetService::boot(paths, cfg, None).await.unwrap();

        let health = svc.health_summary().await.unwrap();
        assert!(health.telegram.is_degraded());

        let _ = svc
            .notify(
                &Caller::Operator,
                Some(AgentId::new("gs").unwrap()),
                "alert while tg init failed",
            )
            .await
            .unwrap();
        let notifs = svc
            .list_notifications(&Caller::Operator, None, None, 10)
            .await
            .unwrap();
        assert_eq!(notifs.len(), 1);
        assert_eq!(notifs[0].delivery_status, DeliveryStatus::Failed);
        assert!(notifs[0].delivery_error.is_some());

        assert!(super::super::should_force_macos_fallback(
            NotificationSource::Daemon,
            DeliveryStatus::Failed
        ));
        assert!(super::super::should_force_macos_fallback(
            NotificationSource::Watchdog,
            DeliveryStatus::Failed
        ));
        assert!(!super::super::should_force_macos_fallback(
            NotificationSource::Agent,
            DeliveryStatus::Failed
        ));
        assert!(!super::super::should_force_macos_fallback(
            NotificationSource::Daemon,
            DeliveryStatus::LocalOnly
        ));
    }
}
