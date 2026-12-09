use std::collections::HashSet;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::Utc;
use tokio::sync::watch;

use crate::config::expand_tilde;
use crate::domain::{MissedSchedulePolicy, TriggerKind};
use crate::jobs;
use crate::runner::Runner;

/// Background scheduler loop for cron jobs, one-shots, missed-wake catch-up,
/// and periodic `bin/worktree teardown --prune-merged` cleanup.
pub async fn run_scheduler_loop(runner: Arc<Runner>, mut shutdown: watch::Receiver<bool>) {
    let mut last_prune = Instant::now();
    let boot_time = Utc::now();

    loop {
        if *shutdown.borrow() {
            break;
        }

        if let Err(err) = tick_once(&runner, boot_time).await {
            tracing::warn!(error = %err, "scheduler tick error");
        }

        if last_prune.elapsed() >= Duration::from_secs(900) {
            prune_known_lane_repos(&runner).await;
            last_prune = Instant::now();
        }

        tokio::select! {
            _ = shutdown.changed() => break,
            () = tokio::time::sleep(Duration::from_secs(5)) => {}
        }
    }
}

async fn tick_once(runner: &Arc<Runner>, boot_time: chrono::DateTime<Utc>) -> anyhow::Result<()> {
    let now = Utc::now();

    // 1. Trigger due one-shots.
    let due_one_shots = runner.db().take_due_one_shots(now)?;
    for one_shot in due_one_shots {
        match runner
            .trigger_job(
                &one_shot.job_name,
                TriggerKind::OneShot,
                one_shot.prompt_override.clone(),
            )
            .await
        {
            Ok(run) => {
                let _ = runner.db().set_one_shot_run_id(&one_shot.id, &run.id);
                tracing::info!(
                    one_shot = %one_shot.id,
                    job = %one_shot.job_name,
                    run_id = %run.id,
                    "triggered one-shot schedule"
                );
            }
            Err(err) => {
                tracing::warn!(
                    one_shot = %one_shot.id,
                    job = %one_shot.job_name,
                    error = %err,
                    "failed triggering one-shot"
                );
            }
        }
    }

    // 2. Evaluate recurring cron jobs.
    let all_jobs = jobs::load_jobs(&runner.paths().jobs_dir)?;
    for job in all_jobs {
        if !job.meta.enabled {
            continue;
        }
        let Some(cron_expr) = &job.meta.schedule else {
            continue;
        };

        let mut rt = runner.db().get_job_runtime(&job.meta.name)?;
        if rt.paused || rt.circuit_tripped {
            continue;
        }

        let reference = rt.last_scheduled_at.unwrap_or(boot_time);
        let Some(next_due) = jobs::next_cron_after(cron_expr, reference)? else {
            continue;
        };

        if next_due <= now {
            // Check missed-schedule policy if we woke up significantly after `next_due`.
            let missed_by_secs = (now - next_due).num_seconds();
            let should_fire = match job.meta.missed_schedule {
                MissedSchedulePolicy::Coalesce => true,
                MissedSchedulePolicy::Skip => missed_by_secs <= 120,
            };

            if !should_fire {
                rt.last_scheduled_at = Some(now);
                runner.db().upsert_job_runtime(&rt)?;
                continue;
            }

            match runner
                .trigger_job(&job.meta.name, TriggerKind::Schedule, None)
                .await
            {
                Ok(run) => {
                    rt.last_scheduled_at = Some(now);
                    runner.db().upsert_job_runtime(&rt)?;
                    tracing::info!(
                        job = %job.meta.name,
                        run_id = %run.id,
                        "triggered recurring schedule"
                    );
                }
                Err(err) => {
                    let msg = err.to_string();
                    if msg.contains("overlap=skip") {
                        // Intentional overlap skip: advance watermark past this slot.
                        rt.last_scheduled_at = Some(now);
                        runner.db().upsert_job_runtime(&rt)?;
                    }
                    tracing::info!(
                        job = %job.meta.name,
                        reason = %msg,
                        "recurring schedule did not start run"
                    );
                }
            }
        }
    }

    Ok(())
}

async fn prune_known_lane_repos(runner: &Arc<Runner>) {
    let Ok(all_jobs) = jobs::load_jobs(&runner.paths().jobs_dir) else {
        return;
    };
    let cfg = runner.config();
    let mut seen: HashSet<PathBuf> = HashSet::new();
    for job in all_jobs {
        if let Some(repo) = &job.meta.repo
            && let Ok(path) = expand_tilde(repo)
            && seen.insert(path.clone())
        {
            let _ = runner
                .workspaces()
                .prune_merged_lanes(&path, cfg.daemon_path.as_deref())
                .await;
        }
    }
}
