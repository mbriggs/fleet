use std::io::{Read, Seek, SeekFrom};
use std::path::Path;

use chrono::Utc;
use fleet_core::agent::{RuntimeState, ScheduleState, next_cron_after, suggest_guardrails};
use fleet_core::briefing::last_line_of;
use fleet_core::error::{FleetError, Result};
use fleet_core::ids::{AgentId, RelMemoryPath, SessionId};
use fleet_core::message::{ArtifactRecord, OneShotStatus, QuestionStatus};
use fleet_core::session::{SessionEvent, SessionRecord};
use fleet_store::AgentRosterStats;

use super::{
    AgentDetail, AgentSummary, ConversationSession, FleetService, HealthSummary, RawLogSlice,
    RoutineSummary,
};

const MAX_RAW_LOG_BYTES: u64 = 256 * 1024;

impl FleetService {
    pub async fn health_summary(&self) -> Result<HealthSummary> {
        let agents = self.agents.list().await?;
        let (running_sessions, parked_sessions) = self.db.count_sessions_by_status().await?;
        let pending = self
            .db
            .list_questions(Some(QuestionStatus::Pending), 200)
            .await?;
        Ok(HealthSummary {
            agents_count: agents.len(),
            running_sessions,
            parked_sessions,
            pending_questions: pending.len(),
        })
    }

    pub async fn list_agent_summaries(&self) -> Result<Vec<AgentSummary>> {
        let agents = self.agents.list().await?;
        let ids: Vec<AgentId> = agents.iter().map(|a| a.meta.name.clone()).collect();
        let mut stats_map = self.db.list_agent_roster_stats(ids).await?;
        let mut summaries = Vec::with_capacity(agents.len());
        for agent in agents {
            let stats = stats_map
                .remove(&agent.meta.name)
                .ok_or_else(|| FleetError::Internal("missing roster stats".to_owned()))?;
            summaries.push(build_agent_summary(agent, stats));
        }
        Ok(summaries)
    }

    pub async fn get_agent_detail(&self, id: &AgentId) -> Result<AgentDetail> {
        let agent = self.agents.get(id).await?;
        let mut stats_map = self.db.list_agent_roster_stats(vec![id.clone()]).await?;
        let stats = stats_map
            .remove(id)
            .ok_or_else(|| FleetError::Internal("missing roster stats".to_owned()))?;
        let summary = build_agent_summary(agent.clone(), stats);
        let sessions = self.db.list_sessions(Some(id.clone()), 40).await?;
        let calibration =
            suggest_guardrails(id, &sessions, agent.meta.guardrails.ask_park_grace_secs).ok();
        let one_shots = self
            .db
            .list_one_shots(Some(OneShotStatus::Pending))
            .await?
            .into_iter()
            .filter(|os| &os.agent_id == id)
            .collect();

        Ok(AgentDetail {
            summary,
            calibration,
            one_shots,
            sessions,
        })
    }

    pub async fn get_conversation(
        &self,
        agent_id: &AgentId,
        sessions_limit: usize,
    ) -> Result<Vec<ConversationSession>> {
        let mut sessions = self
            .db
            .list_sessions(Some(agent_id.clone()), sessions_limit)
            .await?;
        sessions.reverse();

        let ids: Vec<SessionId> = sessions.iter().map(|s| s.id.clone()).collect();
        let mut events_map = self.db.list_events_batch(ids.clone(), 5_000).await?;
        let mut questions_map = self.db.list_questions_for_sessions(ids).await?;
        let all_notifications = self
            .db
            .list_notifications_for_agent(agent_id.clone(), 200)
            .await?;

        let mut notifications_by_session: std::collections::HashMap<
            SessionId,
            Vec<fleet_core::message::NotificationRecord>,
        > = std::collections::HashMap::new();
        let mut detached_notifications = Vec::new();
        for notif in all_notifications {
            if let Some(sid) = &notif.session_id {
                notifications_by_session
                    .entry(sid.clone())
                    .or_default()
                    .push(notif);
            } else {
                detached_notifications.push(notif);
            }
        }

        let last_idx = sessions.len().saturating_sub(1);
        let mut out = Vec::with_capacity(sessions.len());
        for (idx, session) in sessions.into_iter().enumerate() {
            let events = events_map.remove(&session.id).unwrap_or_default();
            let questions = questions_map.remove(&session.id).unwrap_or_default();
            let mut notifications = notifications_by_session
                .remove(&session.id)
                .unwrap_or_default();
            if idx == last_idx && !detached_notifications.is_empty() {
                notifications.append(&mut detached_notifications);
                notifications.sort_by_key(|n| n.created_at);
            }
            out.push(ConversationSession {
                session,
                events,
                questions,
                notifications,
            });
        }
        Ok(out)
    }

    pub async fn list_sessions(
        &self,
        agent_id: Option<AgentId>,
        limit: usize,
    ) -> Result<Vec<SessionRecord>> {
        self.db.list_sessions(agent_id, limit).await
    }

    pub async fn get_session_detail(
        &self,
        id_or_prefix: &str,
    ) -> Result<(SessionRecord, Vec<SessionEvent>, Vec<ArtifactRecord>)> {
        let session = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        let events = self.db.list_events(session.id.clone(), 5_000).await?;
        let artifacts = self.db.list_artifacts(session.id.clone()).await?;
        Ok((session, events, artifacts))
    }

    /// Read at most the last 256 KiB of a session's `raw.log` using `SeekFrom::End`
    /// without loading unbounded files into RAM or slicing mid-UTF-8 codepoint.
    pub async fn read_raw_log_tail(&self, id_or_prefix: &str) -> Result<RawLogSlice> {
        let session = self.db.resolve_session(id_or_prefix.to_owned()).await?;
        let log_path = session.log_path.clone();
        tokio::task::spawn_blocking(move || read_tail_sync(Path::new(&log_path)))
            .await
            .map_err(|e| FleetError::Internal(format!("blocking raw log read failed: {e}")))?
    }
}

fn build_agent_summary(
    agent: fleet_core::agent::AgentDef,
    mut stats: AgentRosterStats,
) -> AgentSummary {
    let now = Utc::now();
    let id = agent.meta.name.clone();
    let kind = agent.meta.kind();
    let agent_allows = stats.runtime.schedule_state.allows_scheduled_run();
    let mut next_run_at: Option<chrono::DateTime<Utc>> = None;

    let routines: Vec<RoutineSummary> = agent
        .routines
        .iter()
        .map(|routine| {
            let runtime = stats
                .routine_runtimes
                .remove(&routine.meta.name)
                .unwrap_or_else(|| RuntimeState {
                    agent_id: id.clone(),
                    routine_id: Some(routine.meta.name.clone()),
                    schedule_state: ScheduleState::default(),
                    last_scheduled_at: None,
                    updated_at: now,
                });
            let r_next = match &routine.meta.schedule {
                Some(expr) if agent_allows && runtime.schedule_state.allows_scheduled_run() => {
                    next_cron_after(expr, now).ok().flatten()
                }
                _ => None,
            };
            if let Some(t) = r_next {
                next_run_at = Some(match next_run_at {
                    Some(existing) => existing.min(t),
                    None => t,
                });
            }
            RoutineSummary {
                routine: routine.clone(),
                runtime,
                next_run_at: r_next,
            }
        })
        .collect();

    let last_line = last_line_of(&stats.latest_events);
    let latest = stats.latest_session.as_ref();
    let notes_path = RelMemoryPath::for_agent(&id);
    AgentSummary {
        last_status: latest.map(|s| s.status),
        last_activity_at: latest.map(|s| s.finished_at.or(s.started_at).unwrap_or(s.created_at)),
        agent,
        kind,
        runtime: stats.runtime,
        routines,
        next_run_at,
        running: stats.running,
        waiting: stats.waiting,
        last_line,
        notes_path,
    }
}

fn read_tail_sync(path: &Path) -> Result<RawLogSlice> {
    let log_path = path.display().to_string();
    let mut opts = std::fs::OpenOptions::new();
    opts.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.custom_flags(libc::O_NOFOLLOW);
    }
    let mut file = match opts.open(path) {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            return Ok(RawLogSlice {
                raw: String::new(),
                log_path,
                truncated: false,
            });
        }
        #[cfg(unix)]
        Err(e) if e.raw_os_error() == Some(libc::ELOOP) => {
            return Err(FleetError::Forbidden(format!(
                "refusing to read symlinked log {log_path}"
            )));
        }
        Err(e) => return Err(FleetError::io(format!("opening {log_path}"), e)),
    };
    let meta = file
        .metadata()
        .map_err(|e| FleetError::io(format!("stat {log_path}"), e))?;
    if !meta.is_file() {
        return Ok(RawLogSlice {
            raw: String::new(),
            log_path,
            truncated: false,
        });
    }
    let len = meta.len();
    let truncated = len > MAX_RAW_LOG_BYTES;
    if truncated {
        let offset = i64::try_from(MAX_RAW_LOG_BYTES).unwrap_or(262_144);
        file.seek(SeekFrom::End(-offset))
            .map_err(|e| FleetError::io(format!("seeking {log_path}"), e))?;
    }
    let mut bytes = Vec::new();
    file.take(MAX_RAW_LOG_BYTES.saturating_add(4_096))
        .read_to_end(&mut bytes)
        .map_err(|e| FleetError::io(format!("reading {log_path}"), e))?;

    // If truncated mid-UTF-8 or mid-line, advance to the first clean newline.
    let slice = if truncated {
        match bytes.iter().position(|&b| b == b'\n') {
            Some(pos) => &bytes[pos + 1..],
            None => &bytes[..],
        }
    } else {
        &bytes[..]
    };

    Ok(RawLogSlice {
        raw: String::from_utf8_lossy(slice).into_owned(),
        log_path,
        truncated,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn read_tail_sync_handles_missing_small_and_truncated_utf8_logs() {
        let tmp = tempfile::tempdir().unwrap();
        let missing = read_tail_sync(&tmp.path().join("nope.log")).unwrap();
        assert!(!missing.truncated);
        assert!(missing.raw.is_empty());

        let small_path = tmp.path().join("small.log");
        std::fs::write(&small_path, "line1\nline2\n").unwrap();
        let small = read_tail_sync(&small_path).unwrap();
        assert!(!small.truncated);
        assert_eq!(small.raw, "line1\nline2\n");

        // Write >256 KiB of multibyte UTF-8 lines so the seek lands mid-line/codepoint.
        let big_path = tmp.path().join("big.log");
        let chunk = "ééé-payload-line\n";
        let repeats = (usize::try_from(MAX_RAW_LOG_BYTES).unwrap() / chunk.len()) + 50;
        let big_body = chunk.repeat(repeats);
        std::fs::write(&big_path, &big_body).unwrap();
        let big = read_tail_sync(&big_path).unwrap();
        assert!(big.truncated);
        assert!(big.raw.starts_with("ééé-payload-line\n"));
        assert!(big.raw.len() <= usize::try_from(MAX_RAW_LOG_BYTES).unwrap());
    }
}
