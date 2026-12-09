//! Agents: the user-facing unit of fleet.
//!
//! An agent is either a job definition (scheduled or on call) or a registered workspace (a repo
//! agent fed by handoffs). Each run of an agent is one *session*; the dashboard joins an agent's
//! sessions into a single conversation. When a session starts fresh, [`build_briefing`] gives it
//! what it needs to continue that conversation: memory, sibling sessions running right now, and
//! the last messages of earlier sessions.

use std::collections::HashSet;
use std::path::Path;

use anyhow::Result;
use chrono::{DateTime, Utc};
use serde::Serialize;

use crate::db::Database;
use crate::domain::{
    HarnessKind, JobDef, MessageRecord, MessageStatus, RegisteredWorkspace, RunEvent, RunRecord,
    RunStatus,
};
use crate::memory;

/// Messages carried into a fresh session from earlier ones.
pub const BRIEFING_MESSAGES: usize = 20;
/// Upper bound on the briefing's carried conversation (~8k tokens).
const BRIEFING_MAX_CHARS: usize = 32_000;
const BRIEFING_MESSAGE_MAX_CHARS: usize = 1_200;

/// Event kinds that read as conversation (as opposed to process noise).
const CONVERSATION_KINDS: &[&str] = &[
    "user", "resume", "answer", "trigger", "assistant", "result", "tool", "memory",
];

/// Map a run's job name to the agent that owns it (`handoff:<ws>:<mode>` belongs to `<ws>`).
#[must_use]
pub fn agent_for_job(job_name: &str) -> &str {
    job_name
        .strip_prefix("handoff:")
        .and_then(|rest| rest.split(':').next())
        .filter(|ws| !ws.is_empty())
        .unwrap_or(job_name)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum AgentKind {
    /// The Telegram-facing assistant with one long-lived conversation.
    Concierge,
    /// A job definition: standing instructions, optionally on a schedule.
    Routine,
    /// A registered repository that receives handoffs.
    Repo,
}

/// The latest thing said in an agent's conversation, for the roster.
#[derive(Debug, Clone, Serialize)]
pub struct LastLine {
    pub from: &'static str,
    pub text: String,
    pub at: DateTime<Utc>,
}

#[derive(Debug, Clone, Serialize)]
pub struct AgentSummary {
    pub name: String,
    pub kind: AgentKind,
    pub description: String,
    pub harness: Option<HarnessKind>,
    pub model: Option<String>,
    pub schedule: Option<String>,
    pub next_run_at: Option<DateTime<Utc>>,
    pub paused: bool,
    pub circuit_tripped: bool,
    pub workspace_path: Option<String>,
    /// Sessions currently queued or running.
    pub running: usize,
    /// Questions waiting on the human.
    pub waiting: usize,
    pub last_status: Option<RunStatus>,
    pub last_activity_at: Option<DateTime<Utc>>,
    pub last_line: Option<LastLine>,
    /// Relative memory file holding this agent's own notes.
    pub notes_path: String,
}

/// One session of an agent's conversation, with its events and questions.
#[derive(Debug, Clone, Serialize)]
pub struct Session {
    pub run: RunRecord,
    pub events: Vec<RunEvent>,
    pub messages: Vec<MessageRecord>,
}

#[derive(Debug)]
pub struct AgentSources<'a> {
    pub jobs: &'a [JobDef],
    pub workspaces: &'a [RegisteredWorkspace],
    pub concierge_job: &'a str,
}

impl AgentSources<'_> {
    #[must_use]
    pub fn names(&self) -> Vec<String> {
        let mut seen = HashSet::new();
        let mut out = Vec::new();
        for name in self
            .jobs
            .iter()
            .map(|j| j.meta.name.as_str())
            .chain(self.workspaces.iter().map(|w| w.name.as_str()))
        {
            if seen.insert(name) {
                out.push(name.to_owned());
            }
        }
        out
    }

    #[must_use]
    pub fn job(&self, name: &str) -> Option<&JobDef> {
        self.jobs.iter().find(|j| j.meta.name == name)
    }

    #[must_use]
    pub fn workspace(&self, name: &str) -> Option<&RegisteredWorkspace> {
        self.workspaces.iter().find(|w| w.name == name)
    }

    #[must_use]
    pub fn kind(&self, name: &str) -> Option<AgentKind> {
        if name == self.concierge_job && self.job(name).is_some() {
            Some(AgentKind::Concierge)
        } else if self.job(name).is_some() {
            Some(AgentKind::Routine)
        } else if self.workspace(name).is_some() {
            Some(AgentKind::Repo)
        } else {
            None
        }
    }
}

/// Relative path of the memory file holding an agent's own notes.
#[must_use]
pub fn notes_path(kind: AgentKind, name: &str) -> String {
    match kind {
        AgentKind::Repo => format!("workspaces/{name}.md"),
        AgentKind::Concierge | AgentKind::Routine => format!("jobs/{name}.md"),
    }
}

pub fn summarize(
    db: &Database,
    sources: &AgentSources<'_>,
    name: &str,
    pending: &[MessageRecord],
) -> Result<Option<AgentSummary>> {
    let Some(kind) = sources.kind(name) else {
        return Ok(None);
    };
    let job = sources.job(name);
    let ws = sources.workspace(name);
    let runtime = db.get_job_runtime(name)?;
    let runs = db.list_runs_for_agent(name, 50)?;
    let run_ids: HashSet<&str> = runs.iter().map(|r| r.id.as_str()).collect();
    let waiting = pending
        .iter()
        .filter(|m| m.run_id.as_deref().is_some_and(|id| run_ids.contains(id)))
        .count();
    let running = runs.iter().filter(|r| r.status.is_active()).count();
    let latest = runs.first();

    let schedule = job.and_then(|j| j.meta.schedule.clone());
    let next_run_at = match (&schedule, job) {
        (Some(expr), Some(j)) if j.meta.enabled && !runtime.paused => {
            crate::jobs::next_cron_after(expr, Utc::now()).ok().flatten()
        }
        _ => None,
    };

    let last_line = match latest {
        Some(run) => last_line_of(&db.list_events(&run.id, 2_000)?),
        None => None,
    };

    Ok(Some(AgentSummary {
        name: name.to_owned(),
        kind,
        description: job
            .map(|j| j.meta.description.clone())
            .filter(|d| !d.trim().is_empty())
            .or_else(|| ws.map(|w| w.description.clone()).filter(|d| !d.trim().is_empty()))
            .unwrap_or_default(),
        harness: job
            .map(|j| j.meta.harness)
            .or_else(|| ws.and_then(|w| w.default_harness)),
        model: job
            .and_then(|j| j.meta.model.clone())
            .or_else(|| ws.and_then(|w| w.default_model.clone())),
        schedule,
        next_run_at,
        paused: runtime.paused,
        circuit_tripped: runtime.circuit_tripped,
        workspace_path: ws.map(|w| w.path.clone()),
        running,
        waiting,
        last_status: latest.map(|r| r.status),
        last_activity_at: latest.map(|r| r.finished_at.or(r.started_at).unwrap_or(r.created_at)),
        last_line,
        notes_path: notes_path(kind, name),
    }))
}

/// The latest thing said in a session. Raw output counts only when nobody has said anything,
/// so a script that just prints, or a session that failed, still shows what it is doing.
fn last_line_of(events: &[RunEvent]) -> Option<LastLine> {
    let line = |e: &RunEvent, from: &'static str| {
        let text = e.text.as_deref()?.trim();
        (!text.is_empty()).then(|| LastLine {
            from,
            text: clip(text, 280),
            at: e.created_at,
        })
    };
    let spoken = events.iter().rev().find_map(|e| match e.kind.as_str() {
        "assistant" if !e.text.as_deref().unwrap_or("").starts_with("[tool:") => line(e, "agent"),
        "result" => line(e, "agent"),
        "user" | "resume" | "answer" => line(e, "you"),
        _ => None,
    });
    spoken.or_else(|| {
        events.iter().rev().find_map(|e| match e.kind.as_str() {
            "error" | "stderr" => line(e, "agent"),
            "stdout" if !e.text.as_deref().unwrap_or("").starts_with("PARKED ") => {
                line(e, "agent")
            }
            _ => None,
        })
    })
}

/// An agent's recent sessions, oldest first, each with its events and questions.
pub fn conversation(db: &Database, agent: &str, sessions: usize) -> Result<Vec<Session>> {
    let mut runs = db.list_runs_for_agent(agent, sessions)?;
    runs.reverse();
    let ids: HashSet<String> = runs.iter().map(|r| r.id.clone()).collect();
    let messages: Vec<MessageRecord> = db
        .list_messages(None, 500)?
        .into_iter()
        .filter(|m| m.run_id.as_ref().is_some_and(|id| ids.contains(id)))
        .collect();
    let mut out = Vec::with_capacity(runs.len());
    for run in runs {
        let events = db.list_events(&run.id, 5_000)?;
        let mut msgs: Vec<MessageRecord> = messages
            .iter()
            .filter(|m| m.run_id.as_deref() == Some(run.id.as_str()))
            .cloned()
            .collect();
        msgs.sort_by_key(|m| m.created_at);
        out.push(Session {
            run,
            events,
            messages: msgs,
        });
    }
    Ok(out)
}

/// Pending questions across all agents.
pub fn pending_questions(db: &Database) -> Result<Vec<MessageRecord>> {
    db.list_messages(Some(MessageStatus::Pending), 200)
}

/// What a fresh session is told about the conversation it is joining.
#[derive(Debug, Clone, Default, Serialize)]
pub struct Briefing {
    #[serde(skip)]
    pub text: String,
    pub carried_messages: usize,
    pub running: Vec<String>,
    pub memory_files: Vec<String>,
}

pub fn build_briefing(
    db: &Database,
    memory_dir: &Path,
    agent: &str,
    notes_rel: &str,
    current_run_id: &str,
) -> Result<Briefing> {
    let mut briefing = Briefing::default();
    let mut sections = Vec::new();

    // 1. Memory: this agent's notes, then what every agent shares.
    let mut mem = Vec::new();
    if let Ok(notes) = memory::read_memory_file(memory_dir, notes_rel)
        && !notes.trim().is_empty()
    {
        mem.push(format!("### Your notes (`{notes_rel}`)\n{}", clip(notes.trim(), 4_000)));
        briefing.memory_files.push(notes_rel.to_owned());
    }
    let shared = memory::load_concierge_memory_context(memory_dir);
    if !shared.is_empty() {
        mem.push(shared);
        briefing.memory_files.push("shared".to_owned());
    }
    if !mem.is_empty() {
        sections.push(format!("## Your memory\n{}", mem.join("\n\n")));
    }

    let runs = db.list_runs_for_agent(agent, 60)?;

    // 2. Sibling sessions running right now.
    let mut running = Vec::new();
    for run in runs
        .iter()
        .filter(|r| r.id != current_run_id && r.status.is_active())
    {
        let events = db.list_events(&run.id, 2_000)?;
        let asked = events
            .iter()
            .find(|e| matches!(e.kind.as_str(), "user" | "trigger"))
            .and_then(|e| e.text.as_deref())
            .unwrap_or(run.prompt.as_str());
        let latest = events
            .iter()
            .rev()
            .find(|e| matches!(e.kind.as_str(), "assistant" | "tool" | "stdout"))
            .and_then(|e| e.text.as_deref());
        let started = run.started_at.unwrap_or(run.created_at);
        let mut line = format!(
            "- session {} ({}), started {} UTC, status {}\n  asked: {}",
            short(&run.id),
            run.trigger,
            started.format("%H:%M"),
            run.status,
            clip(asked.trim(), 300)
        );
        if let Some(l) = latest {
            line.push_str(&format!("\n  latest: {}", clip(l.trim(), 300)));
        }
        running.push(line);
        briefing.running.push(run.id.clone());
    }
    if !running.is_empty() {
        sections.push(format!(
            "## Running right now (other sessions of you, working in parallel; do not redo their work)\n{}",
            running.join("\n")
        ));
    }

    // 3. The tail of earlier sessions, oldest first.
    let mut carried: Vec<String> = Vec::new();
    let mut budget = BRIEFING_MAX_CHARS;
    'runs: for run in runs.iter().filter(|r| r.id != current_run_id && !r.status.is_active()) {
        let events = db.list_events(&run.id, 5_000)?;
        let lines = conversation_lines(&events);
        for line in lines.into_iter().rev() {
            if carried.len() >= BRIEFING_MESSAGES || line.len() > budget {
                break 'runs;
            }
            budget -= line.len();
            carried.push(line);
        }
    }
    carried.reverse();
    briefing.carried_messages = carried.len();
    if !carried.is_empty() {
        sections.push(format!(
            "## Earlier in this conversation (last {} messages, from previous sessions)\n{}",
            carried.len(),
            carried.join("\n")
        ));
    }

    if !sections.is_empty() {
        briefing.text = format!(
            "# Briefing\nYou are the `{agent}` agent. This session continues an ongoing conversation; use this to stay consistent with it.\n\n{}",
            sections.join("\n\n")
        );
    }
    Ok(briefing)
}

/// Render one session's conversational events as compact lines (`you:` / `agent:`).
fn conversation_lines(events: &[RunEvent]) -> Vec<String> {
    let mut out = Vec::new();
    let mut last_agent_text: Option<&str> = None;
    for e in events {
        if !CONVERSATION_KINDS.contains(&e.kind.as_str()) {
            continue;
        }
        let text = e.text.as_deref().unwrap_or("").trim();
        let line = match e.kind.as_str() {
            "user" | "resume" => format!("you: {}", clip(text, BRIEFING_MESSAGE_MAX_CHARS)),
            "answer" => format!("you (answering a question): {}", clip(text, BRIEFING_MESSAGE_MAX_CHARS)),
            "trigger" => format!("(session started by {})", e.payload_json.as_deref().and_then(trigger_of).unwrap_or("a trigger")),
            "assistant" => {
                last_agent_text = Some(text);
                format!("agent: {}", clip(text, BRIEFING_MESSAGE_MAX_CHARS))
            }
            "result" => {
                if last_agent_text == Some(text) || text.is_empty() {
                    continue;
                }
                format!("agent: {}", clip(text, BRIEFING_MESSAGE_MAX_CHARS))
            }
            "tool" => format!("agent ran {}", tool_one_liner(e)),
            "memory" => format!("agent saved to memory: {}", clip(text, 300)),
            _ => continue,
        };
        out.push(line);
    }
    out
}

fn trigger_of(payload: &str) -> Option<&'static str> {
    let v: serde_json::Value = serde_json::from_str(payload).ok()?;
    match v.get("trigger")?.as_str()? {
        "schedule" => Some("its schedule"),
        "manual" => Some("a manual run"),
        "one_shot" => Some("a one-off schedule"),
        "calibration" => Some("a calibration run"),
        "retro" => Some("the retro"),
        _ => None,
    }
}

fn tool_one_liner(e: &RunEvent) -> String {
    let name = e.text.as_deref().unwrap_or("a tool");
    let input = e
        .payload_json
        .as_deref()
        .and_then(|p| serde_json::from_str::<serde_json::Value>(p).ok())
        .and_then(|v| v.get("input").cloned());
    let detail = input.and_then(|i| {
        ["command", "file_path", "path", "pattern", "url", "query"]
            .iter()
            .find_map(|k| i.get(*k).and_then(|v| v.as_str()).map(str::to_owned))
    });
    match detail {
        Some(d) => format!("{name}: {}", clip(&d, 200)),
        None => name.to_owned(),
    }
}

fn short(id: &str) -> &str {
    &id[..id.len().min(8)]
}

fn clip(s: &str, max: usize) -> String {
    if s.chars().count() <= max {
        return s.to_owned();
    }
    let mut out: String = s.chars().take(max).collect();
    out.push('…');
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn handoff_runs_belong_to_their_repo_agent() {
        assert_eq!(agent_for_job("handoff:fleet:send"), "fleet");
        assert_eq!(agent_for_job("handoff:web-app:ask"), "web-app");
        assert_eq!(agent_for_job("perf-check"), "perf-check");
        assert_eq!(agent_for_job("handoff:"), "handoff:");
    }
}
