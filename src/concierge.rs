//! The concierge: one long-lived conversation shared by Telegram and the dashboard.
//!
//! Each message continues the current Claude session. A new session starts only after the
//! configured idle window or an explicit `/new`; context growth inside a session is left to
//! the harness's own compaction. Before a thread ends, the old session gets one turn to save
//! anything durable to memory, and the new session starts with a briefing (see `agents`).

use std::sync::Arc;
use std::time::Duration;

use anyhow::Result;
use chrono::{DateTime, Utc};

use crate::domain::{RunRecord, RunStatus};
use crate::jobs;
use crate::runner::{Runner, SessionOpening};

const META_RUN_ID: &str = "concierge_run_id";
const META_LAST_ACTIVE: &str = "concierge_last_active";
const META_FLUSHED_RUN_ID: &str = "concierge_flushed_run_id";
const META_RESET_REASON: &str = "concierge_reset_reason";

const PRE_ROLLOVER_FLUSH_PROMPT: &str = "This conversation thread is about to reset. Silently flush any durable user preferences, decisions, or open threads to disk using `fleet memory append \"<note>\"` (daily log by default, `--workspace <name>` for repo context, `--long-term` only for enduring standing rules). Reply `NO_REPLY` if nothing needs saving.";

/// Serializes concierge turns so rapid messages land on one session instead of racing.
static TURN_LOCK: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

/// Send one message to the concierge and return the session run handling it.
/// Waits for a still-running previous turn first so turns never overlap.
pub async fn converse(runner: &Arc<Runner>, text: &str) -> Result<RunRecord> {
    let _turn = TURN_LOCK.lock().await;
    let db = runner.db();
    let cfg = runner.config();
    let job_name = cfg.telegram.concierge_job.clone();
    ensure_concierge_job(runner, &job_name)?;

    let idle_secs = i64::try_from(cfg.telegram.concierge_idle_minutes.saturating_mul(60))
        .unwrap_or(43_200);
    let active_run_id = db.get_meta(META_RUN_ID)?.filter(|s| !s.is_empty());
    let last_active = db
        .get_meta(META_LAST_ACTIVE)?
        .and_then(|s| DateTime::parse_from_rfc3339(&s).ok())
        .map(|dt| dt.with_timezone(&Utc));

    let mut reset_reason = db
        .get_meta(META_RESET_REASON)?
        .filter(|s| !s.is_empty());
    let mut reuse_run_id = None;

    if let Some(rid) = active_run_id
        && let Some(mut prev) = db.get_run(&rid)?
    {
        if prev.status.is_active() {
            let _ = runner.wait_for_run(&rid).await;
            if let Some(updated) = db.get_run(&rid)? {
                prev = updated;
            }
        }
        if prev.native_session_id.is_some() && prev.status.is_resumable() {
            let idle_for = last_active.map(|ts| (Utc::now() - ts).num_seconds());
            if idle_for.is_none_or(|secs| secs > idle_secs) {
                tracing::info!(run_id = %rid, "concierge idle window passed; flushing memory before a new thread");
                flush_memory_if_needed(runner, &rid).await;
                reset_reason = Some(match idle_for {
                    Some(secs) => format!("idle for {}", human_duration(secs)),
                    None => "idle".to_owned(),
                });
            } else {
                reuse_run_id = Some(rid);
            }
        }
    }

    let run = if let Some(rid) = reuse_run_id {
        runner.resume_run_as(&rid, text, "user", text, None).await?
    } else {
        let opening = SessionOpening {
            message: Some(text.to_owned()),
            reset_reason,
        };
        runner
            .start_session_with_message(&job_name, text, opening)
            .await?
    };

    let _ = db.set_meta(META_RUN_ID, &run.id);
    let _ = db.set_meta(META_LAST_ACTIVE, &Utc::now().to_rfc3339());
    let _ = db.set_meta(META_RESET_REASON, "");
    Ok(run)
}

/// Mark the concierge's activity time after a turn finishes.
pub fn touch(runner: &Runner) {
    let _ = runner
        .db()
        .set_meta(META_LAST_ACTIVE, &Utc::now().to_rfc3339());
}

/// `/new`: save what matters from the current thread, then start the next message fresh.
pub async fn start_new_thread(runner: &Arc<Runner>) {
    let _turn = TURN_LOCK.lock().await;
    if let Ok(Some(prev_id)) = runner.db().get_meta(META_RUN_ID)
        && !prev_id.is_empty()
    {
        flush_memory_if_needed(runner, &prev_id).await;
    }
    let _ = runner.db().set_meta(META_RUN_ID, "");
    let _ = runner
        .db()
        .set_meta(META_RESET_REASON, "you started a new thread");
}

fn ensure_concierge_job(runner: &Runner, job_name: &str) -> Result<()> {
    if jobs::load_job_by_name(&runner.paths().jobs_dir, job_name).is_ok() {
        return Ok(());
    }
    let dest = runner.paths().jobs_dir.join(format!("{job_name}.md"));
    let job = jobs::build_template_job(
        job_name,
        jobs::JobTemplate::Concierge,
        runner.config().default_harness,
        None,
        dest,
    );
    jobs::save_job_file(&job)
}

async fn flush_memory_if_needed(runner: &Arc<Runner>, run_id: &str) {
    let db = runner.db();
    let already_flushed = db
        .get_meta(META_FLUSHED_RUN_ID)
        .ok()
        .flatten()
        .is_some_and(|id| id == run_id);
    if already_flushed {
        return;
    }
    let can_resume = db
        .get_run(run_id)
        .ok()
        .flatten()
        .is_some_and(|r| r.native_session_id.is_some() && r.status != RunStatus::Running);
    if !can_resume {
        return;
    }
    let _ = db.set_meta(META_FLUSHED_RUN_ID, run_id);
    match runner
        .resume_run_as(
            run_id,
            PRE_ROLLOVER_FLUSH_PROMPT,
            "flush",
            "Saving anything worth keeping before this thread resets",
            None,
        )
        .await
    {
        Ok(flushed) => {
            let _ = tokio::time::timeout(Duration::from_secs(35), runner.wait_for_run(&flushed.id))
                .await;
        }
        Err(err) => tracing::warn!(run_id, error = %format!("{err:#}"), "concierge memory flush failed"),
    }
}

fn human_duration(secs: i64) -> String {
    let mins = secs / 60;
    if mins < 90 {
        format!("{mins} min")
    } else if mins < 48 * 60 {
        format!("{}h", mins / 60)
    } else {
        format!("{} days", mins / (60 * 24))
    }
}
