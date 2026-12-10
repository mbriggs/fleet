use std::collections::HashMap;
use std::str::FromStr;

use chrono::{DateTime, Utc};
use fleet_core::agent::{PauseAction, RuntimeState, ScheduleState};
use fleet_core::error::{FleetError, Result};
use fleet_core::health::OpsWatchdogState;
use fleet_core::ids::{
    AgentId, OneShotId, QuestionId, RelMemoryPath, RoutineId, SessionId, validate_artifact_location,
};
use fleet_core::message::{
    ArtifactRecord, MemorySearchHit, MetricPoint, NotificationRecord, OneShotSchedule,
    OneShotStatus, QuestionRecord, QuestionStatus,
};
use fleet_core::session::{
    SessionEvent, SessionEventKind, SessionRecord, SessionStatus, UsageDelta,
};
use rusqlite::{
    Connection, OptionalExtension, Params, Row, Statement, Transaction, TransactionBehavior, params,
};

use super::schema::{
    SESSION_COLUMNS, escape_like_prefix, fmt_ts, parse_ts, row_to_artifact, row_to_event,
    row_to_memory_hit, row_to_metric, row_to_notification, row_to_one_shot, row_to_question,
    row_to_runtime, row_to_session, row_to_watchdog_state, sql_err,
};
use super::{
    AgentRosterStats, FinishSessionUpdate, HealthDbCounts, InterruptedSession, NewNotification,
    NewQuestion, NewSession, OutcomeCircuitResult,
};

const QUESTION_COLUMNS: &str = "id, session_id, agent_id, status, body, options_json, answer, external_id, created_at, answered_at";
const NOTIFICATION_COLUMNS: &str = "id, session_id, agent_id, source, delivery_status, delivery_error, body, external_id, created_at";
const RUNTIME_COLUMNS: &str = "agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at";
const ONE_SHOT_COLUMNS: &str =
    "id, agent_id, routine_id, prompt_override, run_at, status, session_id, created_at";

fn begin_immediate(conn: &mut Connection) -> Result<Transaction<'_>> {
    conn.transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(sql_err)
}

fn collect_stmt<T, P: Params>(
    stmt: &mut Statement<'_>,
    params: P,
    mut map: impl FnMut(&Row<'_>) -> Result<T>,
) -> Result<Vec<T>> {
    let mut out = Vec::new();
    for item in stmt.query_map(params, |r| Ok(map(r))).map_err(sql_err)? {
        out.push(item.map_err(sql_err)??);
    }
    Ok(out)
}

fn query_list<T, P: Params>(
    conn: &Connection,
    sql: &str,
    params: P,
    map: impl FnMut(&Row<'_>) -> Result<T>,
) -> Result<Vec<T>> {
    let mut stmt = conn.prepare(sql).map_err(sql_err)?;
    collect_stmt(&mut stmt, params, map)
}

pub(crate) fn recover_interrupted(conn: &mut Connection) -> Result<Vec<InterruptedSession>> {
    let now = fmt_ts(Utc::now());
    let exec_list = SessionStatus::EXECUTING_SQL_LIST;
    let tx = begin_immediate(conn)?;
    let mut rows = Vec::new();
    {
        let sql =
            format!("SELECT id, pgid, pgid_started_at FROM sessions WHERE status IN ({exec_list})");
        let mut stmt = tx.prepare(&sql).map_err(sql_err)?;
        let iter = stmt
            .query_map([], |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, Option<i32>>(1)?,
                    row.get::<_, Option<i64>>(2)?,
                ))
            })
            .map_err(sql_err)?;
        for item in iter {
            let (id_str, pgid, pgid_started_at) = item.map_err(sql_err)?;
            rows.push(InterruptedSession {
                session_id: SessionId::parse(id_str)?,
                pgid,
                pgid_started_at,
            });
        }
    }
    let update_sessions = format!(
        "UPDATE sessions
         SET status = 'interrupted',
             error = COALESCE(error, 'daemon restarted while session was active'),
             finished_at = COALESCE(finished_at, ?1),
             pgid = NULL,
             pgid_started_at = NULL
         WHERE status IN ({exec_list})"
    );
    tx.execute(&update_sessions, params![now])
        .map_err(sql_err)?;
    for row in &rows {
        tx.execute(
            "UPDATE questions SET status = 'expired' WHERE session_id = ?1 AND status = 'pending'",
            params![row.session_id.as_str()],
        )
        .map_err(sql_err)?;
    }
    tx.commit().map_err(sql_err)?;
    Ok(rows)
}

/// Controls whether `insert_session` rejects creation when the agent already has an executing session.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum InsertOverlapGuard {
    AllowConcurrent,
    RejectIfExecuting,
}

pub(crate) fn insert_session(
    conn: &mut Connection,
    req: NewSession,
    overlap_guard: InsertOverlapGuard,
) -> Result<SessionRecord> {
    let created_at = Utc::now();
    let routine_id = req.snapshot.routine_id.clone();
    let snapshot_json = serde_json::to_string(&req.snapshot)
        .map_err(|e| FleetError::Store(format!("serializing snapshot: {e}")))?;
    let status = SessionStatus::Queued;
    let handoff_str = req.handoff_mode.map(fleet_core::agent::HandoffMode::as_str);

    let tx = begin_immediate(conn)?;
    if overlap_guard == InsertOverlapGuard::RejectIfExecuting {
        let exec_list = SessionStatus::EXECUTING_SQL_LIST;
        let active_count: i64 = if let Some(rid) = &routine_id {
            let check_sql = format!(
                "SELECT COUNT(*) FROM sessions
                 WHERE agent_id = ?1 AND routine_id = ?2 AND status IN ({exec_list})"
            );
            tx.query_row(
                &check_sql,
                params![req.agent_id.as_str(), rid.as_str()],
                |r| r.get(0),
            )
            .map_err(sql_err)?
        } else {
            let check_sql = format!(
                "SELECT COUNT(*) FROM sessions
                 WHERE agent_id = ?1 AND routine_id IS NULL AND status IN ({exec_list})"
            );
            tx.query_row(&check_sql, params![req.agent_id.as_str()], |r| r.get(0))
                .map_err(sql_err)?
        };
        if active_count > 0 {
            let target = match &routine_id {
                Some(rid) => format!("routine '{}:{rid}'", req.agent_id),
                None => format!("agent '{}'", req.agent_id),
            };
            return Err(FleetError::Conflict(format!(
                "{target} already has {active_count} active session(s); skipped per overlap=skip"
            )));
        }
    }
    tx.execute(
        "INSERT INTO sessions (
            id, agent_id, routine_id, trigger_kind, handoff_mode, status, snapshot_json,
            harness, model, workdir, lane_branch, workspace_mode, prompt, log_path, created_at
         ) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15)",
        params![
            req.id.as_str(),
            req.agent_id.as_str(),
            routine_id.as_ref().map(RoutineId::as_str),
            req.trigger.as_str(),
            handoff_str,
            status.as_str(),
            snapshot_json,
            req.snapshot.harness.as_str(),
            req.snapshot.model,
            req.workdir,
            req.lane_branch,
            req.workspace_mode.as_str(),
            req.prompt,
            req.log_path,
            fmt_ts(created_at),
        ],
    )
    .map_err(sql_err)?;

    if let Some(one_shot_id) = &req.one_shot_id {
        let changed = tx
            .execute(
                "UPDATE one_shots SET status = 'triggered', session_id = ?1
                 WHERE id = ?2 AND status = 'pending'",
                params![req.id.as_str(), one_shot_id.as_str()],
            )
            .map_err(sql_err)?;
        if changed == 0 {
            return Err(FleetError::Conflict(format!(
                "one-shot '{one_shot_id}' was already claimed or cancelled"
            )));
        }
    }

    tx.commit().map_err(sql_err)?;

    Ok(SessionRecord {
        id: req.id,
        agent_id: req.agent_id,
        routine_id,
        trigger: req.trigger,
        handoff_mode: req.handoff_mode,
        status,
        harness: req.snapshot.harness,
        model: req.snapshot.model.clone(),
        snapshot: req.snapshot,
        native_session_id: None,
        workdir: req.workdir,
        lane_branch: req.lane_branch,
        workspace_mode: req.workspace_mode,
        pgid: None,
        prompt: req.prompt,
        summary: None,
        error: None,
        exit_code: None,
        input_tokens: 0,
        output_tokens: 0,
        cost_usd: None,
        turns: 0,
        duration_ms: None,
        post_check_passed: None,
        pr_url: None,
        rating: None,
        feedback_note: None,
        log_path: req.log_path,
        created_at,
        started_at: None,
        finished_at: None,
    })
}

pub(crate) fn transition_session(
    conn: &mut Connection,
    id: &SessionId,
    next: SessionStatus,
    error: Option<&str>,
) -> Result<SessionRecord> {
    let tx = begin_immediate(conn)?;
    let current =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    if current.status == next {
        return Ok(current);
    }
    if !current.status.can_transition_to(next) {
        return Err(FleetError::InvalidTransition {
            entity: "session",
            id: id.to_string(),
            from: current.status.to_string(),
            to: next.to_string(),
        });
    }
    let now = fmt_ts(Utc::now());
    let finished_at = next.is_terminal().then_some(now.as_str());
    let started_at = matches!(next, SessionStatus::Running).then_some(now.as_str());

    let updated = tx
        .execute(
            "UPDATE sessions
             SET status = ?1,
                 error = COALESCE(?2, error),
                 started_at = COALESCE(started_at, ?3),
                 finished_at = CASE WHEN ?4 IS NOT NULL THEN ?4 ELSE CASE WHEN ?5 THEN NULL ELSE finished_at END END
             WHERE id = ?6 AND status = ?7",
            params![
                next.as_str(),
                error,
                started_at,
                finished_at,
                next.is_executing() || next.is_parked(),
                id.as_str(),
                current.status.as_str(),
            ],
        )
        .map_err(sql_err)?;
    if updated == 0 {
        return Err(FleetError::Conflict(format!(
            "concurrent status change on session {id}"
        )));
    }
    if next.is_terminal() {
        tx.execute(
            "UPDATE questions SET status = 'expired' WHERE session_id = ?1 AND status = 'pending'",
            params![id.as_str()],
        )
        .map_err(sql_err)?;
    }
    let record =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    tx.commit().map_err(sql_err)?;
    Ok(record)
}

pub(crate) fn mark_session_running(
    conn: &mut Connection,
    id: &SessionId,
    workdir: &str,
    lane_branch: Option<&str>,
    workspace_mode: fleet_core::agent::ResolvedWorkspaceMode,
) -> Result<SessionRecord> {
    let tx = begin_immediate(conn)?;
    let current =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    if !current.status.can_transition_to(SessionStatus::Running) {
        return Err(FleetError::InvalidTransition {
            entity: "session",
            id: id.to_string(),
            from: current.status.to_string(),
            to: SessionStatus::Running.to_string(),
        });
    }
    let now = fmt_ts(Utc::now());
    tx.execute(
        "UPDATE sessions
         SET status = 'running',
             workdir = ?1,
             lane_branch = COALESCE(?2, lane_branch),
             workspace_mode = ?3,
             started_at = COALESCE(started_at, ?4),
             finished_at = NULL,
             error = NULL
         WHERE id = ?5 AND status = ?6",
        params![
            workdir,
            lane_branch,
            workspace_mode.as_str(),
            now,
            id.as_str(),
            current.status.as_str(),
        ],
    )
    .map_err(sql_err)?;
    let record =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    tx.commit().map_err(sql_err)?;
    Ok(record)
}

pub(crate) fn finish_session(
    conn: &mut Connection,
    id: &SessionId,
    upd: &FinishSessionUpdate,
) -> Result<SessionRecord> {
    let tx = begin_immediate(conn)?;
    let current =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    if current.status == upd.status {
        // Idempotent: avoid double-counting tokens, cost, turns, or duration.
        return Ok(current);
    }
    if !current.status.can_transition_to(upd.status) {
        return Err(FleetError::InvalidTransition {
            entity: "session",
            id: id.to_string(),
            from: current.status.to_string(),
            to: upd.status.to_string(),
        });
    }
    let now = fmt_ts(Utc::now());
    let finished_at = upd.status.is_terminal().then_some(now.as_str());
    let post_check = upd.post_check_passed.map(i64::from);
    let UsageDelta {
        input_tokens,
        output_tokens,
        cost_usd,
        turns,
    } = upd.usage_delta;
    let input_tokens = input_tokens.max(0);
    let output_tokens = output_tokens.max(0);
    let turns = turns.max(0);
    let cost_usd = cost_usd.filter(|c| c.is_finite() && *c >= 0.0);
    let duration_ms = upd.duration_ms.max(0);

    let updated = tx
        .execute(
            "UPDATE sessions
             SET status = ?1,
                 native_session_id = COALESCE(?2, native_session_id),
                 summary = COALESCE(?3, summary),
                 error = ?4,
                 exit_code = COALESCE(?5, exit_code),
                 input_tokens = input_tokens + ?6,
                 output_tokens = output_tokens + ?7,
                 cost_usd = CASE
                     WHEN ?8 IS NULL THEN cost_usd
                     ELSE COALESCE(cost_usd, 0.0) + ?8
                 END,
                 turns = turns + ?9,
                 duration_ms = COALESCE(duration_ms, 0) + ?10,
                 post_check_passed = COALESCE(?11, post_check_passed),
                 pr_url = COALESCE(?12, pr_url),
                 pgid = NULL,
                 pgid_started_at = NULL,
                 finished_at = ?13
             WHERE id = ?14 AND status = ?15",
            params![
                upd.status.as_str(),
                upd.native_session_id,
                upd.summary,
                upd.error,
                upd.exit_code,
                input_tokens,
                output_tokens,
                cost_usd,
                turns,
                duration_ms,
                post_check,
                upd.pr_url,
                finished_at,
                id.as_str(),
                current.status.as_str(),
            ],
        )
        .map_err(sql_err)?;
    if updated == 0 {
        return Err(FleetError::Conflict(format!(
            "concurrent status change on session {id}"
        )));
    }
    if upd.status.is_terminal() {
        tx.execute(
            "UPDATE questions SET status = 'expired' WHERE session_id = ?1 AND status = 'pending'",
            params![id.as_str()],
        )
        .map_err(sql_err)?;
    }
    let record =
        fetch_session(&tx, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))?;
    tx.commit().map_err(sql_err)?;
    Ok(record)
}

pub(crate) fn update_session_native_id(
    conn: &Connection,
    id: &SessionId,
    native_id: &str,
) -> Result<()> {
    conn.execute(
        "UPDATE sessions SET native_session_id = ?1 WHERE id = ?2",
        params![native_id, id.as_str()],
    )
    .map_err(sql_err)?;
    Ok(())
}

pub(crate) fn update_session_workspace(
    conn: &Connection,
    id: &SessionId,
    workdir: &str,
    lane_branch: Option<&str>,
) -> Result<()> {
    conn.execute(
        "UPDATE sessions SET workdir = ?1, lane_branch = COALESCE(?2, lane_branch) WHERE id = ?3",
        params![workdir, lane_branch, id.as_str()],
    )
    .map_err(sql_err)?;
    Ok(())
}

pub(crate) fn update_session_pgid(
    conn: &Connection,
    id: &SessionId,
    pgid: Option<i32>,
    pgid_started_at: Option<i64>,
) -> Result<()> {
    conn.execute(
        "UPDATE sessions SET pgid = ?1, pgid_started_at = ?2 WHERE id = ?3",
        params![pgid, pgid_started_at, id.as_str()],
    )
    .map_err(sql_err)?;
    Ok(())
}

pub(crate) fn rate_session(
    conn: &Connection,
    id: &SessionId,
    rating: i32,
    note: Option<&str>,
) -> Result<SessionRecord> {
    let changed = conn
        .execute(
            "UPDATE sessions SET rating = ?1, feedback_note = COALESCE(?2, feedback_note) WHERE id = ?3",
            params![rating, note, id.as_str()],
        )
        .map_err(sql_err)?;
    if changed == 0 {
        return Err(FleetError::not_found("session", id.as_str()));
    }
    fetch_session(conn, id)?.ok_or_else(|| FleetError::not_found("session", id.as_str()))
}

pub(crate) fn fetch_session(conn: &Connection, id: &SessionId) -> Result<Option<SessionRecord>> {
    let sql = format!("SELECT {SESSION_COLUMNS} FROM sessions WHERE id = ?1");
    conn.query_row(&sql, params![id.as_str()], |r| Ok(row_to_session(r)))
        .optional()
        .map_err(sql_err)?
        .transpose()
}

pub(crate) fn resolve_session(conn: &Connection, id_or_prefix: &str) -> Result<SessionRecord> {
    let trimmed = id_or_prefix.trim();
    if trimmed.is_empty() {
        return Err(FleetError::InvalidInput(
            "session id or prefix cannot be empty".to_owned(),
        ));
    }
    let exact_sql = format!("SELECT {SESSION_COLUMNS} FROM sessions WHERE id = ?1");
    if let Some(res) = conn
        .query_row(&exact_sql, params![trimmed], |r| Ok(row_to_session(r)))
        .optional()
        .map_err(sql_err)?
    {
        return res;
    }

    let pattern = escape_like_prefix(trimmed);
    let prefix_sql =
        format!("SELECT {SESSION_COLUMNS} FROM sessions WHERE id LIKE ?1 ESCAPE '\\' LIMIT 3");
    let matches = query_list(conn, &prefix_sql, params![pattern], row_to_session)?;
    match matches.len() {
        0 => Err(FleetError::not_found("session", trimmed)),
        1 => matches
            .into_iter()
            .next()
            .ok_or_else(|| FleetError::not_found("session", trimmed)),
        _ => Err(FleetError::Conflict(format!(
            "session prefix '{trimmed}' is ambiguous"
        ))),
    }
}

pub(crate) fn list_sessions(
    conn: &Connection,
    agent_id: Option<&AgentId>,
    limit: usize,
) -> Result<Vec<SessionRecord>> {
    let lim = i64::try_from(limit.min(1_000)).unwrap_or(100);
    if let Some(agent) = agent_id {
        let sql = format!(
            "SELECT {SESSION_COLUMNS} FROM sessions WHERE agent_id = ?1 ORDER BY created_at DESC LIMIT ?2"
        );
        query_list(conn, &sql, params![agent.as_str(), lim], row_to_session)
    } else {
        let sql =
            format!("SELECT {SESSION_COLUMNS} FROM sessions ORDER BY created_at DESC LIMIT ?1");
        query_list(conn, &sql, params![lim], row_to_session)
    }
}

pub(crate) fn list_executing_sessions(
    conn: &Connection,
    agent_id: &AgentId,
) -> Result<Vec<SessionRecord>> {
    let exec_list = SessionStatus::EXECUTING_SQL_LIST;
    let sql = format!(
        "SELECT {SESSION_COLUMNS} FROM sessions
         WHERE agent_id = ?1 AND status IN ({exec_list})
         ORDER BY created_at DESC"
    );
    query_list(conn, &sql, params![agent_id.as_str()], row_to_session)
}

pub(crate) fn list_executing_sessions_for_routine(
    conn: &Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
) -> Result<Vec<SessionRecord>> {
    let exec_list = SessionStatus::EXECUTING_SQL_LIST;
    if let Some(rid) = routine_id {
        let sql = format!(
            "SELECT {SESSION_COLUMNS} FROM sessions
             WHERE agent_id = ?1 AND routine_id = ?2 AND status IN ({exec_list})
             ORDER BY created_at DESC"
        );
        query_list(
            conn,
            &sql,
            params![agent_id.as_str(), rid.as_str()],
            row_to_session,
        )
    } else {
        let sql = format!(
            "SELECT {SESSION_COLUMNS} FROM sessions
             WHERE agent_id = ?1 AND routine_id IS NULL AND status IN ({exec_list})
             ORDER BY created_at DESC"
        );
        query_list(conn, &sql, params![agent_id.as_str()], row_to_session)
    }
}

pub(crate) fn count_sessions_by_status(conn: &Connection) -> Result<(usize, usize)> {
    let exec_list = SessionStatus::EXECUTING_SQL_LIST;
    let running_sql = format!("SELECT COUNT(*) FROM sessions WHERE status IN ({exec_list})");
    let running: i64 = conn
        .query_row(&running_sql, [], |r| r.get(0))
        .map_err(sql_err)?;
    let parked: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM sessions WHERE status = 'parked'",
            [],
            |r| r.get(0),
        )
        .map_err(sql_err)?;
    Ok((
        usize::try_from(running.max(0)).unwrap_or(0),
        usize::try_from(parked.max(0)).unwrap_or(0),
    ))
}

pub(crate) fn append_event(
    conn: &mut Connection,
    session_id: &SessionId,
    event: SessionEventKind,
) -> Result<SessionEvent> {
    let mut inserted = append_events_batch(conn, session_id, vec![event])?;
    inserted
        .pop()
        .ok_or_else(|| FleetError::Store("append_events_batch returned empty result".to_owned()))
}

pub(crate) fn append_events_batch(
    conn: &mut Connection,
    session_id: &SessionId,
    events: Vec<SessionEventKind>,
) -> Result<Vec<SessionEvent>> {
    if events.is_empty() {
        return Ok(Vec::new());
    }
    let tx = begin_immediate(conn)?;
    let mut next_seq: i64 = tx
        .query_row(
            "SELECT COALESCE(MAX(seq), 0) + 1 FROM session_events WHERE session_id = ?1",
            params![session_id.as_str()],
            |r| r.get(0),
        )
        .map_err(sql_err)?;
    let mut out = Vec::with_capacity(events.len());
    {
        let mut stmt = tx
            .prepare(
                "INSERT INTO session_events (session_id, seq, event_json, created_at)
                 VALUES (?1, ?2, ?3, ?4)",
            )
            .map_err(sql_err)?;
        for event in events {
            let created_at = Utc::now();
            let event_json = serde_json::to_string(&event)
                .map_err(|e| FleetError::Store(format!("serializing event: {e}")))?;
            stmt.execute(params![
                session_id.as_str(),
                next_seq,
                event_json,
                fmt_ts(created_at)
            ])
            .map_err(sql_err)?;
            let id = tx.last_insert_rowid();
            out.push(SessionEvent {
                id,
                session_id: session_id.clone(),
                seq: next_seq,
                event,
                created_at,
            });
            next_seq += 1;
        }
    }
    tx.commit().map_err(sql_err)?;
    Ok(out)
}

pub(crate) fn list_agent_roster_stats(
    conn: &Connection,
    agent_ids: &[AgentId],
) -> Result<HashMap<AgentId, AgentRosterStats>> {
    let (runtimes, mut all_routine_runtimes) = load_all_runtimes(conn)?;
    let running_counts = load_executing_counts_by_agent(conn)?;
    let waiting_counts = load_pending_question_counts_by_agent(conn)?;

    let latest_sql = format!(
        "SELECT {SESSION_COLUMNS} FROM sessions WHERE agent_id = ?1 ORDER BY created_at DESC, rowid DESC LIMIT 1"
    );
    let mut latest_stmt = conn.prepare(&latest_sql).map_err(sql_err)?;

    let mut out = HashMap::with_capacity(agent_ids.len());
    for agent_id in agent_ids {
        let runtime = runtimes
            .get(agent_id)
            .cloned()
            .unwrap_or_else(|| default_runtime(agent_id, None));
        let routine_runtimes = all_routine_runtimes.remove(agent_id).unwrap_or_default();
        let running = running_counts.get(agent_id).copied().unwrap_or(0);
        let waiting = waiting_counts.get(agent_id).copied().unwrap_or(0);
        let latest_session = latest_stmt
            .query_row(params![agent_id.as_str()], |r| Ok(row_to_session(r)))
            .optional()
            .map_err(sql_err)?
            .transpose()?;
        let latest_events = match &latest_session {
            Some(s) => list_events(conn, &s.id, 60)?,
            None => Vec::new(),
        };
        out.insert(
            agent_id.clone(),
            AgentRosterStats {
                runtime,
                routine_runtimes,
                running,
                waiting,
                latest_session,
                latest_events,
            },
        );
    }
    Ok(out)
}

fn default_runtime(agent_id: &AgentId, routine_id: Option<&RoutineId>) -> RuntimeState {
    RuntimeState {
        agent_id: agent_id.clone(),
        routine_id: routine_id.cloned(),
        schedule_state: ScheduleState::default(),
        last_scheduled_at: None,
        updated_at: Utc::now(),
    }
}

type AllRuntimesMap = (
    HashMap<AgentId, RuntimeState>,
    HashMap<AgentId, HashMap<RoutineId, RuntimeState>>,
);

fn load_all_runtimes(conn: &Connection) -> Result<AllRuntimesMap> {
    let sql = format!("SELECT {RUNTIME_COLUMNS} FROM schedule_runtime");
    let rows = query_list(conn, &sql, [], row_to_runtime)?;
    let mut agent_map = HashMap::new();
    let mut routine_map: HashMap<AgentId, HashMap<RoutineId, RuntimeState>> = HashMap::new();
    for row in rows {
        match row.routine_id.clone() {
            Some(rid) => {
                routine_map
                    .entry(row.agent_id.clone())
                    .or_default()
                    .insert(rid, row);
            }
            None => {
                agent_map.insert(row.agent_id.clone(), row);
            }
        }
    }
    Ok((agent_map, routine_map))
}

fn load_executing_counts_by_agent(conn: &Connection) -> Result<HashMap<AgentId, usize>> {
    let exec_list = SessionStatus::EXECUTING_SQL_LIST;
    let sql = format!(
        "SELECT agent_id, COUNT(*) AS cnt FROM sessions WHERE status IN ({exec_list}) GROUP BY agent_id"
    );
    collect_agent_counts(conn, &sql)
}

fn load_pending_question_counts_by_agent(conn: &Connection) -> Result<HashMap<AgentId, usize>> {
    let sql = "SELECT COALESCE(q.agent_id, s.agent_id) AS agent_id, COUNT(*) AS cnt
               FROM questions q
               LEFT JOIN sessions s ON q.session_id = s.id
               WHERE q.status = 'pending' AND COALESCE(q.agent_id, s.agent_id) IS NOT NULL
               GROUP BY COALESCE(q.agent_id, s.agent_id)";
    collect_agent_counts(conn, sql)
}

fn collect_agent_counts(conn: &Connection, sql: &str) -> Result<HashMap<AgentId, usize>> {
    let mut stmt = conn.prepare(sql).map_err(sql_err)?;
    let mut map = HashMap::new();
    for item in stmt
        .query_map([], |r| {
            Ok((r.get::<_, String>("agent_id")?, r.get::<_, i64>("cnt")?))
        })
        .map_err(sql_err)?
    {
        let (aid_str, cnt) = item.map_err(sql_err)?;
        if let Ok(aid) = AgentId::new(aid_str) {
            map.insert(aid, usize::try_from(cnt.max(0)).unwrap_or(0));
        }
    }
    Ok(map)
}

pub(crate) fn list_events(
    conn: &Connection,
    session_id: &SessionId,
    limit: usize,
) -> Result<Vec<SessionEvent>> {
    let lim = i64::try_from(limit.min(5_000)).unwrap_or(500);
    query_list(
        conn,
        "SELECT id, session_id, seq, event_json, created_at
         FROM (
             SELECT id, session_id, seq, event_json, created_at
             FROM session_events WHERE session_id = ?1 ORDER BY seq DESC LIMIT ?2
         )
         ORDER BY seq ASC",
        params![session_id.as_str(), lim],
        row_to_event,
    )
}

pub(crate) fn list_events_batch(
    conn: &Connection,
    session_ids: &[SessionId],
    per_session_limit: usize,
) -> Result<HashMap<SessionId, Vec<SessionEvent>>> {
    let mut map: HashMap<SessionId, Vec<SessionEvent>> = HashMap::with_capacity(session_ids.len());
    for sid in session_ids {
        let events = list_events(conn, sid, per_session_limit)?;
        map.insert(sid.clone(), events);
    }
    Ok(map)
}

pub(crate) fn create_question(conn: &Connection, req: NewQuestion) -> Result<QuestionRecord> {
    let created_at = Utc::now();
    let options_json = serde_json::to_string(&req.options)
        .map_err(|e| FleetError::Store(format!("serializing options: {e}")))?;
    conn.execute(
        "INSERT INTO questions (id, session_id, agent_id, status, body, options_json, created_at)
         VALUES (?1, ?2, ?3, 'pending', ?4, ?5, ?6)",
        params![
            req.id.as_str(),
            req.session_id.as_ref().map(SessionId::as_str),
            req.agent_id.as_ref().map(AgentId::as_str),
            req.body,
            options_json,
            fmt_ts(created_at),
        ],
    )
    .map_err(sql_err)?;

    Ok(QuestionRecord {
        id: req.id,
        session_id: req.session_id,
        agent_id: req.agent_id,
        status: QuestionStatus::Pending,
        body: req.body,
        options: req.options,
        answer: None,
        external_id: None,
        created_at,
        answered_at: None,
    })
}

pub(crate) fn set_question_external_id(
    conn: &Connection,
    id: &QuestionId,
    external_id: &str,
) -> Result<()> {
    conn.execute(
        "UPDATE questions SET external_id = ?1 WHERE id = ?2",
        params![external_id, id.as_str()],
    )
    .map_err(sql_err)?;
    Ok(())
}

/// Atomically transition a question from `pending` -> `answered` (rejects replays).
pub(crate) fn answer_question(
    conn: &mut Connection,
    id: &QuestionId,
    answer: &str,
) -> Result<QuestionRecord> {
    let tx = begin_immediate(conn)?;
    let existing: Option<String> = tx
        .query_row(
            "SELECT status FROM questions WHERE id = ?1",
            params![id.as_str()],
            |r| r.get(0),
        )
        .optional()
        .map_err(sql_err)?;
    let Some(status_str) = existing else {
        return Err(FleetError::not_found("question", id.as_str()));
    };
    let status = QuestionStatus::from_str(&status_str)?;
    if status != QuestionStatus::Pending {
        return Err(FleetError::InvalidTransition {
            entity: "question",
            id: id.to_string(),
            from: status.to_string(),
            to: QuestionStatus::Answered.to_string(),
        });
    }
    let now = fmt_ts(Utc::now());
    let updated_rows = tx
        .execute(
            "UPDATE questions SET status = 'answered', answer = ?1, answered_at = ?2
             WHERE id = ?3 AND status = 'pending'",
            params![answer, now, id.as_str()],
        )
        .map_err(sql_err)?;
    if updated_rows == 0 {
        return Err(FleetError::InvalidTransition {
            entity: "question",
            id: id.to_string(),
            from: status.to_string(),
            to: QuestionStatus::Answered.to_string(),
        });
    }
    let updated =
        get_question(&tx, id)?.ok_or_else(|| FleetError::not_found("question", id.as_str()))?;
    tx.commit().map_err(sql_err)?;
    Ok(updated)
}

pub(crate) fn expire_question(conn: &Connection, id: &QuestionId) -> Result<bool> {
    let changed = conn
        .execute(
            "UPDATE questions SET status = 'expired' WHERE id = ?1 AND status = 'pending'",
            params![id.as_str()],
        )
        .map_err(sql_err)?;
    Ok(changed > 0)
}

pub(crate) fn find_question_by_external_id(
    conn: &Connection,
    external_id: &str,
) -> Result<Option<QuestionRecord>> {
    let sql = format!("SELECT {QUESTION_COLUMNS} FROM questions WHERE external_id = ?1 LIMIT 1");
    conn.query_row(&sql, params![external_id], |r| Ok(row_to_question(r)))
        .optional()
        .map_err(sql_err)?
        .transpose()
}

pub(crate) fn get_question(conn: &Connection, id: &QuestionId) -> Result<Option<QuestionRecord>> {
    let sql = format!("SELECT {QUESTION_COLUMNS} FROM questions WHERE id = ?1");
    conn.query_row(&sql, params![id.as_str()], |r| Ok(row_to_question(r)))
        .optional()
        .map_err(sql_err)?
        .transpose()
}

pub(crate) fn list_questions(
    conn: &Connection,
    status: Option<QuestionStatus>,
    limit: usize,
) -> Result<Vec<QuestionRecord>> {
    let lim = i64::try_from(limit.min(500)).unwrap_or(100);
    if let Some(st) = status {
        let sql = format!(
            "SELECT {QUESTION_COLUMNS} FROM questions WHERE status = ?1 ORDER BY created_at DESC LIMIT ?2"
        );
        query_list(conn, &sql, params![st.as_str(), lim], row_to_question)
    } else {
        let sql =
            format!("SELECT {QUESTION_COLUMNS} FROM questions ORDER BY created_at DESC LIMIT ?1");
        query_list(conn, &sql, params![lim], row_to_question)
    }
}

pub(crate) fn list_questions_for_sessions(
    conn: &Connection,
    session_ids: &[SessionId],
) -> Result<HashMap<SessionId, Vec<QuestionRecord>>> {
    let mut map: HashMap<SessionId, Vec<QuestionRecord>> =
        HashMap::with_capacity(session_ids.len());
    let sql = format!(
        "SELECT {QUESTION_COLUMNS} FROM questions WHERE session_id = ?1 ORDER BY created_at ASC LIMIT 200"
    );
    let mut stmt = conn.prepare(&sql).map_err(sql_err)?;
    for sid in session_ids {
        let list = collect_stmt(&mut stmt, params![sid.as_str()], row_to_question)?;
        map.insert(sid.clone(), list);
    }
    Ok(map)
}

pub(crate) fn create_notification(
    conn: &Connection,
    req: NewNotification,
) -> Result<NotificationRecord> {
    let created_at = Utc::now();
    conn.execute(
        "INSERT INTO notifications (id, session_id, agent_id, source, delivery_status, delivery_error, body, external_id, created_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)",
        params![
            req.id.as_str(),
            req.session_id.as_ref().map(SessionId::as_str),
            req.agent_id.as_ref().map(AgentId::as_str),
            req.source.as_str(),
            req.delivery_status.as_str(),
            req.delivery_error,
            req.body,
            req.external_id,
            fmt_ts(created_at),
        ],
    )
    .map_err(sql_err)?;
    Ok(NotificationRecord {
        id: req.id,
        session_id: req.session_id,
        agent_id: req.agent_id,
        source: req.source,
        delivery_status: req.delivery_status,
        delivery_error: req.delivery_error,
        body: req.body,
        external_id: req.external_id,
        created_at,
    })
}

pub(crate) fn list_notifications_for_agent(
    conn: &Connection,
    agent_id: &AgentId,
    limit: usize,
) -> Result<Vec<NotificationRecord>> {
    let lim = i64::try_from(limit.min(500)).unwrap_or(100);
    let sql = format!(
        "SELECT {NOTIFICATION_COLUMNS}
         FROM (
             SELECT {NOTIFICATION_COLUMNS}
             FROM notifications WHERE agent_id = ?1 ORDER BY created_at DESC LIMIT ?2
         )
         ORDER BY created_at ASC"
    );
    query_list(
        conn,
        &sql,
        params![agent_id.as_str(), lim],
        row_to_notification,
    )
}

pub(crate) fn list_notifications(
    conn: &Connection,
    agent_id: Option<&AgentId>,
    since: Option<DateTime<Utc>>,
    limit: usize,
) -> Result<Vec<NotificationRecord>> {
    let lim = i64::try_from(limit.min(500)).unwrap_or(100);
    let since_str = since.map(fmt_ts);
    let sql = format!(
        "SELECT {NOTIFICATION_COLUMNS}
         FROM notifications
         WHERE (?1 IS NULL OR agent_id = ?1)
           AND (?2 IS NULL OR created_at >= ?2)
         ORDER BY created_at DESC
         LIMIT ?3"
    );
    query_list(
        conn,
        &sql,
        params![agent_id.map(AgentId::as_str), since_str, lim],
        row_to_notification,
    )
}

pub(crate) fn record_metric(
    conn: &Connection,
    agent_id: &AgentId,
    session_id: Option<&SessionId>,
    name: &str,
    value: f64,
    unit: Option<&str>,
    tags: Option<&serde_json::Value>,
) -> Result<MetricPoint> {
    if !value.is_finite() {
        return Err(FleetError::InvalidInput(
            "metric value must be a finite number".to_owned(),
        ));
    }
    let recorded_at = Utc::now();
    let tags_json = tags.map(ToString::to_string);
    conn.execute(
        "INSERT INTO metrics (agent_id, session_id, name, value, unit, tags_json, recorded_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
        params![
            agent_id.as_str(),
            session_id.map(SessionId::as_str),
            name,
            value,
            unit,
            tags_json,
            fmt_ts(recorded_at),
        ],
    )
    .map_err(sql_err)?;
    Ok(MetricPoint {
        id: conn.last_insert_rowid(),
        agent_id: agent_id.clone(),
        session_id: session_id.cloned(),
        name: name.to_owned(),
        value,
        unit: unit.map(str::to_owned),
        tags: tags.cloned(),
        recorded_at,
    })
}

pub(crate) fn list_metrics(
    conn: &Connection,
    agent_id: Option<&AgentId>,
    metric_name: Option<&str>,
    limit: usize,
) -> Result<Vec<MetricPoint>> {
    let lim = i64::try_from(limit.min(2_000)).unwrap_or(200);
    query_list(
        conn,
        "SELECT id, agent_id, session_id, name, value, unit, tags_json, recorded_at
         FROM metrics
         WHERE (?1 IS NULL OR agent_id = ?1) AND (?2 IS NULL OR name = ?2)
         ORDER BY recorded_at DESC
         LIMIT ?3",
        params![agent_id.map(AgentId::as_str), metric_name, lim],
        row_to_metric,
    )
}

pub(crate) fn add_artifact(
    conn: &mut Connection,
    session_id: &SessionId,
    agent_id: &AgentId,
    kind: &str,
    label: &str,
    location: &str,
) -> Result<ArtifactRecord> {
    let location = validate_artifact_location(location)?;
    let created_at = Utc::now();
    let tx = begin_immediate(conn)?;
    tx.execute(
        "INSERT INTO artifacts (session_id, agent_id, kind, label, location, created_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6)",
        params![
            session_id.as_str(),
            agent_id.as_str(),
            kind,
            label,
            location,
            fmt_ts(created_at),
        ],
    )
    .map_err(sql_err)?;
    let id = tx.last_insert_rowid();
    let is_http_url = location.starts_with("https://") || location.starts_with("http://");
    if is_http_url && (kind.eq_ignore_ascii_case("pr") || location.contains("/pull/")) {
        tx.execute(
            "UPDATE sessions SET pr_url = ?1 WHERE id = ?2",
            params![location, session_id.as_str()],
        )
        .map_err(sql_err)?;
    }
    tx.commit().map_err(sql_err)?;
    Ok(ArtifactRecord {
        id,
        session_id: session_id.clone(),
        agent_id: agent_id.clone(),
        kind: kind.to_owned(),
        label: label.to_owned(),
        location,
        created_at,
    })
}

pub(crate) fn list_artifacts(
    conn: &Connection,
    session_id: &SessionId,
) -> Result<Vec<ArtifactRecord>> {
    query_list(
        conn,
        "SELECT id, session_id, agent_id, kind, label, location, created_at
         FROM artifacts WHERE session_id = ?1 ORDER BY created_at ASC LIMIT 200",
        params![session_id.as_str()],
        row_to_artifact,
    )
}

pub(crate) fn add_one_shot(
    conn: &Connection,
    id: OneShotId,
    agent_id: AgentId,
    routine_id: Option<RoutineId>,
    prompt_override: Option<String>,
    run_at: DateTime<Utc>,
) -> Result<OneShotSchedule> {
    let created_at = Utc::now();
    conn.execute(
        "INSERT INTO one_shots (id, agent_id, routine_id, prompt_override, run_at, status, created_at)
         VALUES (?1, ?2, ?3, ?4, ?5, 'pending', ?6)",
        params![
            id.as_str(),
            agent_id.as_str(),
            routine_id.as_ref().map(RoutineId::as_str),
            prompt_override,
            fmt_ts(run_at),
            fmt_ts(created_at),
        ],
    )
    .map_err(sql_err)?;
    Ok(OneShotSchedule {
        id,
        agent_id,
        routine_id,
        prompt_override,
        run_at,
        status: OneShotStatus::Pending,
        session_id: None,
        created_at,
    })
}

pub(crate) fn list_one_shots(
    conn: &Connection,
    status: Option<OneShotStatus>,
) -> Result<Vec<OneShotSchedule>> {
    let sql = if status.is_some() {
        format!(
            "SELECT {ONE_SHOT_COLUMNS} FROM one_shots WHERE status = ?1 ORDER BY run_at ASC LIMIT 500"
        )
    } else {
        format!(
            "SELECT {ONE_SHOT_COLUMNS} FROM one_shots WHERE ?1 IS NULL ORDER BY run_at DESC LIMIT 200"
        )
    };
    query_list(
        conn,
        &sql,
        params![status.map(OneShotStatus::as_str)],
        row_to_one_shot,
    )
}

pub(crate) fn list_due_one_shots(
    conn: &Connection,
    now: DateTime<Utc>,
) -> Result<Vec<OneShotSchedule>> {
    let sql = format!(
        "SELECT {ONE_SHOT_COLUMNS} FROM one_shots WHERE status = 'pending' AND run_at <= ?1 ORDER BY run_at ASC"
    );
    query_list(conn, &sql, params![fmt_ts(now)], row_to_one_shot)
}

pub(crate) fn cancel_one_shot(conn: &Connection, id: &OneShotId) -> Result<bool> {
    let changed = conn
        .execute(
            "UPDATE one_shots SET status = 'cancelled' WHERE id = ?1 AND status = 'pending'",
            params![id.as_str()],
        )
        .map_err(sql_err)?;
    Ok(changed > 0)
}

// --- Atomic column-level schedule_runtime mutations (agent master + per-routine) ---

fn routine_key(routine_id: Option<&RoutineId>) -> &str {
    routine_id.map_or("", RoutineId::as_str)
}

pub(crate) fn get_runtime(
    conn: &Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
) -> Result<RuntimeState> {
    let sql = format!(
        "SELECT {RUNTIME_COLUMNS} FROM schedule_runtime WHERE agent_id = ?1 AND routine_id = ?2"
    );
    let found = conn
        .query_row(
            &sql,
            params![agent_id.as_str(), routine_key(routine_id)],
            |r| Ok(row_to_runtime(r)),
        )
        .optional()
        .map_err(sql_err)?
        .transpose()?;

    Ok(found.unwrap_or_else(|| default_runtime(agent_id, routine_id)))
}

pub(crate) fn list_routine_runtimes_for_agent(
    conn: &Connection,
    agent_id: &AgentId,
) -> Result<HashMap<RoutineId, RuntimeState>> {
    let sql = format!(
        "SELECT {RUNTIME_COLUMNS} FROM schedule_runtime WHERE agent_id = ?1 AND routine_id != ''"
    );
    let rows = query_list(conn, &sql, params![agent_id.as_str()], row_to_runtime)?;
    Ok(rows
        .into_iter()
        .filter_map(|r| r.routine_id.clone().map(|rid| (rid, r)))
        .collect())
}

pub(crate) fn set_paused(
    conn: &mut Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
    action: PauseAction,
) -> Result<RuntimeState> {
    let tx = begin_immediate(conn)?;
    let now = fmt_ts(Utc::now());
    let state = match action {
        PauseAction::Pause => "paused",
        PauseAction::Unpause => "active",
    };
    tx.execute(
        "INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, updated_at)
         VALUES (?1, ?2, ?3, 0, NULL, ?4)
         ON CONFLICT(agent_id, routine_id) DO UPDATE SET
             schedule_state = excluded.schedule_state,
             consecutive_failures = CASE WHEN excluded.schedule_state = 'active' THEN 0 ELSE consecutive_failures END,
             tripped_error = CASE WHEN excluded.schedule_state = 'active' THEN NULL ELSE tripped_error END,
             updated_at = excluded.updated_at",
        params![agent_id.as_str(), routine_key(routine_id), state, now],
    )
    .map_err(sql_err)?;
    let updated = get_runtime(&tx, agent_id, routine_id)?;
    tx.commit().map_err(sql_err)?;
    Ok(updated)
}

pub(crate) fn set_last_scheduled_at(
    conn: &Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
    at: DateTime<Utc>,
) -> Result<()> {
    let now = fmt_ts(Utc::now());
    let at_str = fmt_ts(at);
    conn.execute(
        "INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, last_scheduled_at, updated_at)
         VALUES (?1, ?2, 'active', 0, ?3, ?4)
         ON CONFLICT(agent_id, routine_id) DO UPDATE SET
             last_scheduled_at = excluded.last_scheduled_at,
             updated_at = excluded.updated_at",
        params![agent_id.as_str(), routine_key(routine_id), at_str, now],
    )
    .map_err(sql_err)?;
    Ok(())
}

fn compute_next_circuit_state(
    current: &ScheduleState,
    status: SessionStatus,
    max_consecutive_failures: u32,
    error: Option<&str>,
) -> Option<(&'static str, u32, Option<String>, bool)> {
    if status.is_failure() {
        let failures = current.consecutive_failures().saturating_add(1);
        if current.is_paused() {
            Some(("paused", failures, None, false))
        } else if max_consecutive_failures > 0
            && failures >= max_consecutive_failures
            && !current.is_circuit_tripped()
        {
            Some(("circuit_tripped", failures, error.map(str::to_owned), true))
        } else if current.is_circuit_tripped() {
            Some(("circuit_tripped", failures, error.map(str::to_owned), false))
        } else {
            Some(("active", failures, None, false))
        }
    } else if status == SessionStatus::Completed {
        if current.is_paused() {
            Some(("paused", 0, None, false))
        } else {
            Some(("active", 0, None, false))
        }
    } else {
        None
    }
}

/// Atomically record a session outcome and trip the circuit breaker when threshold is reached.
pub(crate) fn record_circuit_outcome(
    conn: &mut Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
    status: SessionStatus,
    max_consecutive_failures: u32,
    error: Option<&str>,
) -> Result<OutcomeCircuitResult> {
    let tx = begin_immediate(conn)?;
    let current = get_runtime(&tx, agent_id, routine_id)?;
    let Some((next_state, next_failures, next_err, newly_tripped)) = compute_next_circuit_state(
        &current.schedule_state,
        status,
        max_consecutive_failures,
        error,
    ) else {
        tx.commit().map_err(sql_err)?;
        return Ok(OutcomeCircuitResult {
            runtime: current,
            newly_tripped: false,
        });
    };

    let now = fmt_ts(Utc::now());
    tx.execute(
        "INSERT INTO schedule_runtime (agent_id, routine_id, schedule_state, consecutive_failures, tripped_error, last_scheduled_at, updated_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)
         ON CONFLICT(agent_id, routine_id) DO UPDATE SET
             schedule_state = excluded.schedule_state,
             consecutive_failures = excluded.consecutive_failures,
             tripped_error = excluded.tripped_error,
             updated_at = excluded.updated_at",
        params![
            agent_id.as_str(),
            routine_key(routine_id),
            next_state,
            i64::from(next_failures),
            next_err,
            current.last_scheduled_at.map(fmt_ts),
            now,
        ],
    )
    .map_err(sql_err)?;

    let runtime = get_runtime(&tx, agent_id, routine_id)?;
    tx.commit().map_err(sql_err)?;

    Ok(OutcomeCircuitResult {
        runtime,
        newly_tripped,
    })
}

pub(crate) fn delete_runtime(
    conn: &Connection,
    agent_id: &AgentId,
    routine_id: Option<&RoutineId>,
) -> Result<()> {
    match routine_id {
        Some(rid) => {
            conn.execute(
                "DELETE FROM schedule_runtime WHERE agent_id = ?1 AND routine_id = ?2",
                params![agent_id.as_str(), rid.as_str()],
            )
            .map_err(sql_err)?;
        }
        None => {
            conn.execute(
                "DELETE FROM schedule_runtime WHERE agent_id = ?1",
                params![agent_id.as_str()],
            )
            .map_err(sql_err)?;
        }
    }
    Ok(())
}

// --- Telegram offset state ---

pub(crate) fn get_telegram_offset(conn: &Connection) -> Result<i64> {
    let val: Option<i64> = conn
        .query_row(
            "SELECT last_update_id FROM telegram_state WHERE id = 1",
            [],
            |r| r.get(0),
        )
        .optional()
        .map_err(sql_err)?;
    Ok(val.unwrap_or(0))
}

pub(crate) fn set_telegram_offset(conn: &Connection, offset: i64) -> Result<()> {
    conn.execute(
        "INSERT INTO telegram_state (id, last_update_id) VALUES (1, ?1)
         ON CONFLICT(id) DO UPDATE SET last_update_id = MAX(last_update_id, excluded.last_update_id)",
        params![offset],
    )
    .map_err(sql_err)?;
    Ok(())
}

// --- Watchdog state and lightweight health counters ---

pub(crate) fn get_ops_watchdog_state(conn: &Connection) -> Result<Option<OpsWatchdogState>> {
    conn.query_row(
        "SELECT consecutive_alerts, last_alert_at, next_alert_at, last_reason, last_ok_at, updated_at
         FROM ops_watchdog_state WHERE id = 1",
        [],
        |r| Ok(row_to_watchdog_state(r)),
    )
    .optional()
    .map_err(sql_err)?
    .transpose()
}

pub(crate) fn save_ops_watchdog_state(conn: &Connection, state: &OpsWatchdogState) -> Result<()> {
    conn.execute(
        "INSERT INTO ops_watchdog_state
            (id, consecutive_alerts, last_alert_at, next_alert_at, last_reason, last_ok_at, updated_at)
         VALUES (1, ?1, ?2, ?3, ?4, ?5, ?6)
         ON CONFLICT(id) DO UPDATE SET
            consecutive_alerts = excluded.consecutive_alerts,
            last_alert_at = excluded.last_alert_at,
            next_alert_at = excluded.next_alert_at,
            last_reason = excluded.last_reason,
            last_ok_at = excluded.last_ok_at,
            updated_at = excluded.updated_at",
        params![
            i64::from(state.consecutive_alerts),
            state.last_alert_at.map(fmt_ts),
            state.next_alert_at.map(fmt_ts),
            state.last_reason,
            state.last_ok_at.map(fmt_ts),
            fmt_ts(state.updated_at),
        ],
    )
    .map_err(sql_err)?;
    Ok(())
}

const FAILED_NOTIFICATIONS_WINDOW_HOURS: i64 = 24;

pub(crate) fn collect_health_counts(
    conn: &Connection,
    ops_agent_id: Option<&AgentId>,
) -> Result<HealthDbCounts> {
    let (running_sessions, parked_sessions) = count_sessions_by_status(conn)?;
    let pending_questions = query_count(
        conn,
        "SELECT COUNT(*) FROM questions WHERE status = 'pending'",
        [],
    )?;
    let tripped_circuits = query_count(
        conn,
        "SELECT COUNT(*) FROM schedule_runtime WHERE schedule_state = 'circuit_tripped'",
        [],
    )?;
    let last_ops_completed_at = match ops_agent_id {
        Some(id) => load_latest_completed_at(conn, id)?,
        None => None,
    };
    let failed_since =
        fmt_ts(Utc::now() - chrono::Duration::hours(FAILED_NOTIFICATIONS_WINDOW_HOURS));
    let failed_notifications = query_count(
        conn,
        "SELECT COUNT(*) FROM notifications
         WHERE delivery_status = 'failed'
           AND created_at >= ?1",
        params![failed_since],
    )?;
    let watchdog_state = get_ops_watchdog_state(conn)?;

    Ok(HealthDbCounts {
        running_sessions,
        parked_sessions,
        pending_questions,
        tripped_circuits,
        failed_notifications,
        last_ops_completed_at,
        watchdog_state,
    })
}

fn query_count<P: Params>(conn: &Connection, sql: &str, params: P) -> Result<usize> {
    let count: i64 = conn.query_row(sql, params, |r| r.get(0)).map_err(sql_err)?;
    Ok(usize::try_from(count.max(0)).unwrap_or(0))
}

fn load_latest_completed_at(
    conn: &Connection,
    agent_id: &AgentId,
) -> Result<Option<DateTime<Utc>>> {
    let raw: Option<String> = conn
        .query_row(
            "SELECT COALESCE(finished_at, created_at)
             FROM sessions
             WHERE agent_id = ?1 AND status = 'completed'
             ORDER BY COALESCE(finished_at, created_at) DESC
             LIMIT 1",
            params![agent_id.as_str()],
            |r| r.get(0),
        )
        .optional()
        .map_err(sql_err)?;
    raw.as_deref().map(parse_ts).transpose()
}

// --- Derived FTS5 search index ---

pub(crate) fn upsert_memory_doc(
    conn: &mut Connection,
    path: &RelMemoryPath,
    scope: &str,
    content: &str,
) -> Result<()> {
    let tx = begin_immediate(conn)?;
    tx.execute(
        "DELETE FROM memory_fts WHERE path = ?1",
        params![path.as_str()],
    )
    .map_err(sql_err)?;
    tx.execute(
        "INSERT INTO memory_fts (path, scope, content) VALUES (?1, ?2, ?3)",
        params![path.as_str(), scope, content],
    )
    .map_err(sql_err)?;
    tx.commit().map_err(sql_err)?;
    Ok(())
}

pub(crate) fn apply_memory_fts_delta(
    conn: &mut Connection,
    upserts: &[(RelMemoryPath, String, String)],
    removals: &[RelMemoryPath],
) -> Result<()> {
    let tx = begin_immediate(conn)?;
    for rel in removals {
        tx.execute(
            "DELETE FROM memory_fts WHERE path = ?1",
            params![rel.as_str()],
        )
        .map_err(sql_err)?;
    }
    for (rel, scope, content) in upserts {
        tx.execute(
            "DELETE FROM memory_fts WHERE path = ?1",
            params![rel.as_str()],
        )
        .map_err(sql_err)?;
        tx.execute(
            "INSERT INTO memory_fts (path, scope, content) VALUES (?1, ?2, ?3)",
            params![rel.as_str(), scope, content],
        )
        .map_err(sql_err)?;
    }
    tx.commit().map_err(sql_err)?;
    Ok(())
}

pub(crate) fn list_indexed_memory_paths(conn: &Connection) -> Result<Vec<RelMemoryPath>> {
    let mut stmt = conn
        .prepare("SELECT path FROM memory_fts")
        .map_err(sql_err)?;
    let mut out = Vec::new();
    for item in stmt
        .query_map([], |r| r.get::<_, String>(0))
        .map_err(sql_err)?
    {
        let raw = item.map_err(sql_err)?;
        if let Ok(rel) = RelMemoryPath::parse(raw) {
            out.push(rel);
        }
    }
    Ok(out)
}

pub(crate) fn search_memory(
    conn: &Connection,
    query: &str,
    limit: usize,
) -> Result<Vec<MemorySearchHit>> {
    let sanitized = sanitize_fts_query(query);
    if sanitized.is_empty() {
        return Ok(Vec::new());
    }
    let lim = i64::try_from(limit.min(100)).unwrap_or(20);
    query_list(
        conn,
        "SELECT path, scope, snippet(memory_fts, 2, '[', ']', '…', 20) AS snippet
         FROM memory_fts WHERE memory_fts MATCH ?1 ORDER BY bm25(memory_fts) LIMIT ?2",
        params![sanitized, lim],
        row_to_memory_hit,
    )
}

fn sanitize_fts_query(raw: &str) -> String {
    let clipped: String = raw.chars().take(512).collect();
    clipped
        .split_whitespace()
        .filter_map(|tok| {
            let cleaned: String = tok
                .chars()
                .filter(|c| c.is_alphanumeric() || *c == '_' || *c == '-')
                .take(64)
                .collect();
            if cleaned.is_empty() {
                None
            } else if cleaned.chars().count() >= 2 {
                Some(format!("\"{cleaned}\"*"))
            } else {
                Some(format!("\"{cleaned}\""))
            }
        })
        .take(16)
        .collect::<Vec<_>>()
        .join(" ")
}
