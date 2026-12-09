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
const LANE_PRUNE_INTERVAL: Duration = Duration::from_mins(15);

/// Background scheduler loop driving cron agents, one-shot schedules, and merged-lane pruning.
pub async fn run_scheduler_loop(service: Arc<FleetService>) {
    let boot_time = Utc::now();
    let mut last_prune = Instant::now();
    let shutdown = service.shutdown_token();

    loop {
        if let Err(err) = tick_once(&service, boot_time).await {
            tracing::warn!(error = %err, "scheduler tick error");
        }
        if last_prune.elapsed() >= LANE_PRUNE_INTERVAL {
            prune_known_lane_repos(&service).await;
            last_prune = Instant::now();
        }
        tokio::select! {
            () = shutdown.cancelled() => {
                tracing::info!("scheduler shutting down");
                return;
            }
            () = tokio::time::sleep(TICK_INTERVAL) => {}
        }
    }
}

async fn tick_once(
    service: &Arc<FleetService>,
    boot_time: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    let now = Utc::now();
    if let Err(err) = fire_due_one_shots(service, now).await {
        tracing::warn!(error = %err, "one-shot scheduling pass failed");
    }
    for agent in service.agents.list().await? {
        if let Err(err) = evaluate_cron_agent(service, &agent, boot_time, now).await {
            tracing::warn!(
                agent = %agent.meta.name,
                error = %err,
                "failed evaluating cron schedule for agent"
            );
        }
    }
    Ok(())
}

async fn fire_due_one_shots(
    service: &Arc<FleetService>,
    now: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    for os in service.db.list_due_one_shots(now).await? {
        let rt = match service.db.get_agent_runtime(os.agent_id.clone()).await {
            Ok(rt) => rt,
            Err(err) => {
                tracing::error!(one_shot = %os.id, agent = %os.agent_id, error = %err, "failed to load runtime for one-shot");
                continue;
            }
        };
        if !rt.schedule_state.allows_scheduled_run() {
            tracing::debug!(
                one_shot = %os.id,
                agent = %os.agent_id,
                "deferring due one-shot while agent is paused or circuit-tripped"
            );
            continue;
        }
        match service
            .trigger_one_shot(os.id.clone(), &os.agent_id, os.prompt_override)
            .await
        {
            Ok(_) => {}
            Err(FleetError::NotFound { .. }) => {
                tracing::warn!(one_shot = %os.id, agent = %os.agent_id, "cancelling one-shot for missing agent");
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

async fn evaluate_cron_agent(
    service: &Arc<FleetService>,
    agent: &fleet_core::agent::AgentDef,
    boot_time: DateTime<Utc>,
    now: DateTime<Utc>,
) -> fleet_core::error::Result<()> {
    if !agent.meta.enabled {
        return Ok(());
    }
    let Some(expr) = agent.meta.schedule.as_deref() else {
        return Ok(());
    };
    let rt = service
        .db
        .get_agent_runtime(agent.meta.name.clone())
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
        && agent.meta.missed_schedule == MissedSchedulePolicy::Skip
    {
        let _ = service
            .db
            .set_last_scheduled_at(agent.meta.name.clone(), now)
            .await;
        return Ok(());
    }
    trigger_scheduled_agent(service, &agent.meta.name, now).await;
    Ok(())
}

async fn trigger_scheduled_agent(
    service: &Arc<FleetService>,
    agent_id: &fleet_core::ids::AgentId,
    now: DateTime<Utc>,
) {
    match service
        .trigger_agent(&Caller::Operator, agent_id, TriggerKind::Schedule, None)
        .await
    {
        Ok(_) => {
            let _ = service
                .db
                .set_last_scheduled_at(agent_id.clone(), now)
                .await;
        }
        Err(FleetError::Conflict(msg)) => {
            tracing::debug!(agent = %agent_id, reason = %msg, "scheduled trigger skipped");
            let _ = service
                .db
                .set_last_scheduled_at(agent_id.clone(), now)
                .await;
        }
        Err(err) => {
            tracing::warn!(agent = %agent_id, error = %err, "failed scheduled trigger");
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
                && a.meta.delivery != fleet_core::agent::DeliveryPolicy::Report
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
    use fleet_core::agent::{AgentTemplate, HarnessKind, PauseAction};
    use fleet_core::config::{FleetConfig, FleetPaths};
    use fleet_core::ids::AgentId;

    use super::*;
    use crate::CreateAgentInput;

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
        }
        svc.set_agent_paused(&Caller::Operator, &paused, PauseAction::Pause)
            .await
            .unwrap();

        let due = Utc::now() - Duration::seconds(2);
        svc.add_one_shot(&Caller::Operator, active.clone(), due, None)
            .await
            .unwrap();
        svc.add_one_shot(&Caller::Operator, paused.clone(), due, None)
            .await
            .unwrap();

        tick_once(&svc, Utc::now()).await.unwrap();

        let active_sessions = svc.list_sessions(Some(active), 10).await.unwrap();
        let paused_sessions = svc.list_sessions(Some(paused.clone()), 10).await.unwrap();
        assert_eq!(active_sessions.len(), 1);
        assert!(paused_sessions.is_empty());
        // Paused agent's one-shot remains pending (not silently consumed) until unpaused.
        let pending = svc
            .list_one_shots(Some(fleet_core::message::OneShotStatus::Pending))
            .await
            .unwrap();
        assert_eq!(pending.len(), 1);
        assert_eq!(pending[0].agent_id, paused);
        svc.wait_for_session(&active_sessions[0].id).await.unwrap();
    }

    #[tokio::test]
    async fn evaluate_cron_agent_handles_coalesce_skip_and_overlap_skip() {
        let tmp = tempfile::tempdir().unwrap();
        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
        let svc = FleetService::boot(paths, FleetConfig::default(), None)
            .await
            .unwrap();

        let coalesce_id = AgentId::new("cron-coalesce").unwrap();
        let skip_id = AgentId::new("cron-skip").unwrap();
        for (id, missed, body) in [
            (&coalesce_id, "coalesce", "sleep 0.3\necho done\n"),
            (&skip_id, "skip", "echo skipped-test\n"),
        ] {
            svc.create_agent(
                &Caller::Operator,
                CreateAgentInput {
                    name: id.clone(),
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
            let md = format!(
                "---\nname: {id}\ndescription: cron test\nenabled: true\nharness: script\nschedule: \"* * * * *\"\nmissed_schedule: {missed}\noverlap: skip\nworkspace: readonly\ndelivery: report\n---\n{body}"
            );
            svc.update_agent_source(&Caller::Operator, id, &md)
                .await
                .unwrap();
        }

        let now = Utc::now();
        let long_ago = now - Duration::minutes(5);
        let coalesce_agent = svc.agents.get(&coalesce_id).await.unwrap();
        let skip_agent = svc.agents.get(&skip_id).await.unwrap();

        // MissedSchedulePolicy::Skip advances last_scheduled_at without spawning a session.
        evaluate_cron_agent(&svc, &skip_agent, long_ago, now)
            .await
            .unwrap();
        assert!(
            svc.list_sessions(Some(skip_id), 10)
                .await
                .unwrap()
                .is_empty()
        );

        // MissedSchedulePolicy::Coalesce fires once, and OverlapPolicy::Skip skips a concurrent tick.
        evaluate_cron_agent(&svc, &coalesce_agent, long_ago, now)
            .await
            .unwrap();
        evaluate_cron_agent(&svc, &coalesce_agent, long_ago, now + Duration::minutes(2))
            .await
            .unwrap();
        let sessions = svc.list_sessions(Some(coalesce_id), 10).await.unwrap();
        assert_eq!(sessions.len(), 1);
        svc.wait_for_session(&sessions[0].id).await.unwrap();
    }
}
