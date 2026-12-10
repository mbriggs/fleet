use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{DateTime, Utc};
use fleet_core::agent::{MissedSchedulePolicy, next_cron_after};
use fleet_core::caller::Caller;
use fleet_core::config::expand_tilde;
use fleet_core::error::FleetError;
use fleet_core::session::TriggerKind;

use crate::FleetService;

const TICK_INTERVAL: Duration = Duration::from_secs(5);
const WATCHDOG_INTERVAL: Duration = Duration::from_secs(60);
const LANE_PRUNE_INTERVAL: Duration = Duration::from_mins(15);

/// Background scheduler loop driving routine crons, one-shot schedules, `ops` watchdog, and merged-lane pruning.
pub async fn run_scheduler_loop(service: Arc<FleetService>) {
    let boot_time = Utc::now();
    let mut last_prune = Instant::now();
    let mut last_watchdog = Instant::now();
    let shutdown = service.shutdown_token();

    loop {
        run_scheduler_iteration(&service, boot_time, &mut last_watchdog, &mut last_prune).await;
        tokio::select! {
            () = shutdown.cancelled() => {
                tracing::info!("scheduler shutting down");
                return;
            }
            () = tokio::time::sleep(TICK_INTERVAL) => {}
        }
    }
}

async fn run_scheduler_iteration(
    service: &Arc<FleetService>,
    boot_time: DateTime<Utc>,
    last_watchdog: &mut Instant,
    last_prune: &mut Instant,
) {
    match tick_once(service, boot_time).await {
        Ok(()) => service.report_scheduler_tick_ok(),
        Err(err) => {
            tracing::warn!(error = %err, "scheduler tick error");
            service.report_scheduler_tick_error(&err.to_string());
        }
    }
    if last_watchdog.elapsed() >= WATCHDOG_INTERVAL {
        if let Err(err) = service.evaluate_ops_watchdog_at(Utc::now()).await {
            tracing::warn!(error = %err, "ops watchdog evaluation failed");
        }
        *last_watchdog = Instant::now();
    }
    if last_prune.elapsed() >= LANE_PRUNE_INTERVAL {
        prune_known_lane_repos(service).await;
        *last_prune = Instant::now();
    }
}

async fn tick_once(
    service: &Arc<FleetService>,
    boot_time: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    let now = Utc::now();
    let mut first_error: Option<FleetError> = None;
    if let Err(err) = fire_due_one_shots(service, now).await {
        tracing::warn!(error = %err, "one-shot scheduling pass failed");
        first_error.get_or_insert(err);
    }
    for agent in service.agents.list().await? {
        if agent.routines.is_empty() {
            continue;
        }
        // Pausing a workspace agent acts as a master pause across all of its routines.
        let agent_rt = match service.db.get_runtime(agent.meta.name.clone(), None).await {
            Ok(rt) => rt,
            Err(err) => {
                tracing::warn!(agent = %agent.meta.name, error = %err, "failed to load agent runtime");
                first_error.get_or_insert(err);
                continue;
            }
        };
        if !agent_rt.schedule_state.allows_scheduled_run() {
            continue;
        }
        for routine in &agent.routines {
            if let Err(err) = evaluate_cron_routine(service, &agent, routine, boot_time, now).await
            {
                tracing::warn!(
                    agent = %agent.meta.name,
                    routine = %routine.meta.name,
                    error = %err,
                    "failed evaluating cron schedule for routine"
                );
                first_error.get_or_insert(err);
            }
        }
    }
    first_error.map_or(Ok(()), Err)
}

async fn fire_due_one_shots(
    service: &Arc<FleetService>,
    now: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    for os in service.db.list_due_one_shots(now).await? {
        let agent_rt = match service.db.get_runtime(os.agent_id.clone(), None).await {
            Ok(rt) => rt,
            Err(err) => {
                tracing::error!(one_shot = %os.id, agent = %os.agent_id, error = %err, "failed to load runtime for one-shot");
                continue;
            }
        };
        let routine_allows = match &os.routine_id {
            Some(rid) => match service
                .db
                .get_runtime(os.agent_id.clone(), Some(rid.clone()))
                .await
            {
                Ok(rt) => rt.schedule_state.allows_scheduled_run(),
                Err(err) => {
                    tracing::error!(one_shot = %os.id, agent = %os.agent_id, routine = %rid, error = %err, "failed to load routine runtime for one-shot");
                    continue;
                }
            },
            None => true,
        };
        if !agent_rt.schedule_state.allows_scheduled_run() || !routine_allows {
            tracing::debug!(
                one_shot = %os.id,
                agent = %os.agent_id,
                "deferring due one-shot while target is paused or circuit-tripped"
            );
            continue;
        }
        match service
            .trigger_one_shot(
                os.id.clone(),
                &os.agent_id,
                os.routine_id.as_ref(),
                os.prompt_override,
            )
            .await
        {
            Ok(_) => {}
            Err(FleetError::NotFound { .. }) => {
                tracing::warn!(one_shot = %os.id, agent = %os.agent_id, "cancelling one-shot for missing target");
                let _ = service.db.cancel_one_shot(os.id).await;
            }
            Err(FleetError::Conflict(msg)) => {
                tracing::debug!(one_shot = %os.id, agent = %os.agent_id, reason = %msg, "one-shot deferred or already claimed");
            }
            Err(err) => {
                tracing::error!(one_shot = %os.id, agent = %os.agent_id, error = %err, "failed to fire one-shot");
            }
        }
    }
    Ok(())
}

async fn evaluate_cron_routine(
    service: &Arc<FleetService>,
    agent: &fleet_core::agent::AgentDef,
    routine: &fleet_core::routine::RoutineDef,
    boot_time: DateTime<Utc>,
    now: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    let Some(expr) = routine.meta.schedule.as_deref() else {
        return Ok(());
    };
    let rt = service
        .db
        .get_runtime(agent.meta.name.clone(), Some(routine.meta.name.clone()))
        .await?;
    if !rt.schedule_state.allows_scheduled_run() {
        return Ok(());
    }
    let reference = rt.last_scheduled_at.unwrap_or(boot_time);
    let Ok(Some(next_fire)) = next_cron_after(expr, reference) else {
        return Ok(());
    };
    if next_fire > now {
        return Ok(());
    }
    if (now - next_fire).num_seconds() > 60
        && routine.meta.missed_schedule == MissedSchedulePolicy::Skip
    {
        let _ = service
            .db
            .set_last_scheduled_at(
                agent.meta.name.clone(),
                Some(routine.meta.name.clone()),
                now,
            )
            .await;
        return Ok(());
    }
    trigger_scheduled_routine(service, &agent.meta.name, &routine.meta.name, now).await;
    Ok(())
}

async fn trigger_scheduled_routine(
    service: &Arc<FleetService>,
    agent_id: &fleet_core::ids::AgentId,
    routine_id: &fleet_core::ids::RoutineId,
    now: DateTime<Utc>,
) {
    match service
        .trigger_routine(
            &Caller::Operator,
            agent_id,
            routine_id,
            TriggerKind::Schedule,
            None,
        )
        .await
    {
        Ok(_) => {
            let _ = service
                .db
                .set_last_scheduled_at(agent_id.clone(), Some(routine_id.clone()), now)
                .await;
        }
        Err(FleetError::Conflict(msg)) => {
            tracing::debug!(agent = %agent_id, routine = %routine_id, reason = %msg, "scheduled routine skipped");
            let _ = service
                .db
                .set_last_scheduled_at(agent_id.clone(), Some(routine_id.clone()), now)
                .await;
        }
        Err(err) => {
            tracing::warn!(agent = %agent_id, routine = %routine_id, error = %err, "failed scheduled routine trigger");
        }
    }
}

async fn prune_known_lane_repos(service: &Arc<FleetService>) {
    let Ok(agents) = service.agents.list().await else {
        return;
    };
    let cfg = service.config();
    let repos: BTreeSet<_> = agents
        .iter()
        .filter(|a| {
            a.meta.workspace != fleet_core::agent::WorkspacePolicy::Readonly
                && (a.meta.delivery != fleet_core::agent::DeliveryPolicy::Report
                    || a.routines.iter().any(|r| {
                        r.meta.delivery.unwrap_or(a.meta.delivery)
                            != fleet_core::agent::DeliveryPolicy::Report
                    }))
        })
        .filter_map(|a| a.meta.repo.as_deref())
        .filter_map(|r| expand_tilde(r).ok())
        .collect();
    for repo in repos {
        if let Err(err) = service
            .workspaces
            .prune_merged_lanes(&repo, cfg.daemon_path.as_deref())
            .await
        {
            tracing::warn!(repo = %repo.display(), error = %err, "prune_merged_lanes failed");
        }
    }
}

#[cfg(test)]
mod tests {
    use chrono::Duration;
    use fleet_core::agent::{
        AgentTemplate, DeliveryPolicy, HarnessKind, PauseAction, WorkspacePolicy,
    };
    use fleet_core::config::{FleetConfig, FleetPaths};
    use fleet_core::ids::{AgentId, RoutineId};
    use fleet_core::routine::RoutineTemplate;

    use super::*;
    use crate::{CreateAgentInput, CreateRoutineInput};

    #[tokio::test]
    async fn tick_once_fires_due_one_shot_and_skips_paused_agent() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let active = AgentId::new("active-agent").unwrap();
        let paused = AgentId::new("paused-agent").unwrap();
        for id in [&active, &paused] {
            svc.create_agent(
                &Caller::Operator,
                CreateAgentInput {
                    name: id.clone(),
                    template: AgentTemplate::Workspace,
                    harness: Some(HarnessKind::Script),
                    repo: None,
                    description: None,
                    workspace: Some(WorkspacePolicy::Readonly),
                    delivery: Some(DeliveryPolicy::Report),
                    post_check: None,
                },
            )
            .await
            .unwrap();
        }
        svc.set_paused(&Caller::Operator, &paused, None, PauseAction::Pause)
            .await
            .unwrap();

        let due = Utc::now() - Duration::seconds(2);
        svc.add_one_shot(&Caller::Operator, active.clone(), None, due, None)
            .await
            .unwrap();
        svc.add_one_shot(&Caller::Operator, paused.clone(), None, due, None)
            .await
            .unwrap();

        let mut last_wd = Instant::now();
        let mut last_prune = Instant::now();
        run_scheduler_iteration(&svc, Utc::now(), &mut last_wd, &mut last_prune).await;

        let active_sessions = svc.list_sessions(Some(active), 10).await.unwrap();
        let paused_sessions = svc.list_sessions(Some(paused.clone()), 10).await.unwrap();
        assert_eq!(active_sessions.len(), 1);
        assert!(paused_sessions.is_empty());
        let pending = svc
            .list_one_shots(Some(fleet_core::message::OneShotStatus::Pending))
            .await
            .unwrap();
        assert_eq!(pending.len(), 1);
        assert_eq!(pending[0].agent_id, paused);
        svc.wait_for_session(&active_sessions[0].id).await.unwrap();
    }

    #[tokio::test]
    async fn evaluate_cron_routine_handles_coalesce_skip_and_overlap_skip() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let ws = AgentId::new("gs").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: ws.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: Some(WorkspacePolicy::Readonly),
                delivery: Some(DeliveryPolicy::Report),
                post_check: None,
            },
        )
        .await
        .unwrap();

        let coalesce_id = RoutineId::new("cron-coalesce").unwrap();
        let skip_id = RoutineId::new("cron-skip").unwrap();
        for (rid, missed, body) in [
            (&coalesce_id, "coalesce", "sleep 0.3\necho done\n"),
            (&skip_id, "skip", "echo skipped-test\n"),
        ] {
            svc.create_routine(
                &Caller::Operator,
                &ws,
                CreateRoutineInput {
                    name: rid.clone(),
                    template: RoutineTemplate::Default,
                    schedule: Some("* * * * *".to_owned()),
                    description: None,
                    instructions: Some(body.to_owned()),
                },
            )
            .await
            .unwrap();
            let md = format!(
                "---\nname: {rid}\ndescription: cron test\nschedule: \"* * * * *\"\nmissed_schedule: {missed}\noverlap: skip\n---\n{body}"
            );
            svc.update_routine_source(&Caller::Operator, &ws, rid, &md)
                .await
                .unwrap();
        }

        let now = Utc::now();
        let long_ago = now - Duration::minutes(5);
        let agent = svc.agents.get(&ws).await.unwrap();
        let coalesce_r = agent.routine(&coalesce_id).unwrap().clone();
        let skip_r = agent.routine(&skip_id).unwrap().clone();

        // MissedSchedulePolicy::Skip advances last_scheduled_at without spawning a session.
        evaluate_cron_routine(&svc, &agent, &skip_r, long_ago, now)
            .await
            .unwrap();
        assert!(
            svc.list_sessions(Some(ws.clone()), 10)
                .await
                .unwrap()
                .is_empty()
        );

        // MissedSchedulePolicy::Coalesce fires once, and OverlapPolicy::Skip skips a concurrent tick.
        evaluate_cron_routine(&svc, &agent, &coalesce_r, long_ago, now)
            .await
            .unwrap();
        evaluate_cron_routine(
            &svc,
            &agent,
            &coalesce_r,
            long_ago,
            now + Duration::minutes(2),
        )
        .await
        .unwrap();
        let sessions = svc.list_sessions(Some(ws), 10).await.unwrap();
        assert_eq!(sessions.len(), 1);
        assert_eq!(sessions[0].routine_id.as_ref(), Some(&coalesce_id));
        svc.wait_for_session(&sessions[0].id).await.unwrap();
    }

    #[tokio::test]
    async fn tick_once_fires_routines_and_respects_agent_master_pause() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let ws = AgentId::new("gs").unwrap();
        svc.create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: ws.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: Some(tmp.path().display().to_string()),
                description: None,
                workspace: Some(WorkspacePolicy::Readonly),
                delivery: Some(DeliveryPolicy::Report),
                post_check: None,
            },
        )
        .await
        .unwrap();

        let cron_r = RoutineId::new("cron-check").unwrap();
        svc.create_routine(
            &Caller::Operator,
            &ws,
            CreateRoutineInput {
                name: cron_r.clone(),
                template: RoutineTemplate::Default,
                schedule: Some("* * * * *".to_owned()),
                description: None,
                instructions: Some("echo cron-routine-ran\n".to_owned()),
            },
        )
        .await
        .unwrap();

        let oneshot_r = RoutineId::new("oneshot-check").unwrap();
        svc.create_routine(
            &Caller::Operator,
            &ws,
            CreateRoutineInput {
                name: oneshot_r.clone(),
                template: RoutineTemplate::Default,
                schedule: None,
                description: None,
                instructions: Some("echo oneshot-routine-ran\n".to_owned()),
            },
        )
        .await
        .unwrap();

        svc.add_one_shot(
            &Caller::Operator,
            ws.clone(),
            Some(oneshot_r.clone()),
            Utc::now() - Duration::seconds(2),
            None,
        )
        .await
        .unwrap();

        // Pausing the parent workspace agent pauses both its cron routines and routine one-shots.
        svc.set_paused(&Caller::Operator, &ws, None, PauseAction::Pause)
            .await
            .unwrap();
        let past = Utc::now() - Duration::minutes(2);
        tick_once(&svc, past).await.unwrap();
        assert!(
            svc.list_sessions(Some(ws.clone()), 10)
                .await
                .unwrap()
                .is_empty()
        );

        // Unpausing lets both fire on the next tick.
        svc.set_paused(&Caller::Operator, &ws, None, PauseAction::Unpause)
            .await
            .unwrap();
        tick_once(&svc, past).await.unwrap();

        let sessions = svc.list_sessions(Some(ws), 10).await.unwrap();
        assert_eq!(sessions.len(), 2);
        let routine_names: BTreeSet<_> = sessions
            .iter()
            .filter_map(|s| s.routine_id.as_ref().map(RoutineId::as_str))
            .collect();
        assert!(routine_names.contains("cron-check"));
        assert!(routine_names.contains("oneshot-check"));
        for s in &sessions {
            svc.wait_for_session(&s.id).await.unwrap();
        }
    }
}
