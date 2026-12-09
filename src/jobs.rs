use std::fs;
use std::path::Path;
use std::str::FromStr;

use anyhow::{Context, Result, bail};
use chrono::{DateTime, Local, Utc};
use cron::Schedule;

use crate::domain::{
    CalibrationSuggestion, DeliveryPolicy, Guardrails, HarnessKind, JobDef, JobFrontmatter,
    PermissionMode, RunRecord, RunStatus, WorkspacePolicy,
};

/// Load every `*.md` job definition from `jobs_dir`.
pub fn load_jobs(jobs_dir: &Path) -> Result<Vec<JobDef>> {
    if !jobs_dir.exists() {
        return Ok(Vec::new());
    }
    let mut jobs = Vec::new();
    let mut entries: Vec<_> = fs::read_dir(jobs_dir)
        .with_context(|| format!("reading jobs dir {}", jobs_dir.display()))?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    entries.sort_by_key(fs::DirEntry::path);

    for entry in entries {
        let path = entry.path();
        if path.extension().and_then(|s| s.to_str()) != Some("md") {
            continue;
        }
        let job = load_job_file(&path)?;
        jobs.push(job);
    }
    Ok(jobs)
}

/// Load a single job file by name from `jobs_dir`.
pub fn load_job_by_name(jobs_dir: &Path, name: &str) -> Result<JobDef> {
    let direct = jobs_dir.join(format!("{name}.md"));
    if direct.exists() {
        return load_job_file(&direct);
    }
    let all = load_jobs(jobs_dir)?;
    all.into_iter()
        .find(|j| j.meta.name == name)
        .with_context(|| format!("job '{name}' not found in {}", jobs_dir.display()))
}

/// Parse a `jobs/<name>.md` file with YAML frontmatter delimited by `---`.
pub fn load_job_file(path: &Path) -> Result<JobDef> {
    let raw = fs::read_to_string(path)
        .with_context(|| format!("reading job file {}", path.display()))?;
    parse_job_markdown(&raw, path)
}

pub fn parse_job_markdown(raw: &str, path: &Path) -> Result<JobDef> {
    let trimmed = raw.trim_start_matches('\u{feff}');
    let Some(after_open) = trimmed.strip_prefix("---\n").or_else(|| trimmed.strip_prefix("---\r\n"))
    else {
        bail!(
            "job file {} must start with YAML frontmatter delimited by '---'",
            path.display()
        );
    };

    let (yaml_part, body_part) = if let Some(idx) = after_open.find("\n---\n") {
        (&after_open[..idx], &after_open[idx + 5..])
    } else if let Some(idx) = after_open.find("\r\n---\r\n") {
        (&after_open[..idx], &after_open[idx + 7..])
    } else if let Some(idx) = after_open.find("\n---") {
        let rest = &after_open[idx + 4..];
        if rest.trim().is_empty() {
            (&after_open[..idx], "")
        } else {
            bail!("unterminated YAML frontmatter in {}", path.display());
        }
    } else {
        bail!("unterminated YAML frontmatter in {}", path.display());
    };

    let meta: JobFrontmatter = serde_yaml::from_str(yaml_part)
        .with_context(|| format!("parsing YAML frontmatter in {}", path.display()))?;

    validate_job_meta(&meta)?;

    Ok(JobDef {
        meta,
        prompt: body_part.trim().to_owned(),
        source_path: path.to_path_buf(),
    })
}

/// Serialize a `JobDef` back into Markdown + YAML frontmatter.
pub fn render_job_markdown(job: &JobDef) -> Result<String> {
    let yaml = serde_yaml::to_string(&job.meta).context("serializing job frontmatter")?;
    let mut out = String::new();
    out.push_str("---\n");
    out.push_str(&yaml);
    if !yaml.ends_with('\n') {
        out.push('\n');
    }
    out.push_str("---\n\n");
    out.push_str(job.prompt.trim());
    out.push('\n');
    Ok(out)
}

/// Save a `JobDef` back to its `source_path`.
pub fn save_job_file(job: &JobDef) -> Result<()> {
    validate_job_meta(&job.meta)?;
    if let Some(parent) = job.source_path.parent() {
        fs::create_dir_all(parent)?;
    }
    let rendered = render_job_markdown(job)?;
    fs::write(&job.source_path, rendered)
        .with_context(|| format!("writing job file {}", job.source_path.display()))
}

pub fn validate_job_meta(meta: &JobFrontmatter) -> Result<()> {
    if meta.name.trim().is_empty() {
        bail!("job name cannot be empty");
    }
    if !meta
        .name
        .chars()
        .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-' || c == '_')
    {
        bail!(
            "job name '{}' must use lowercase ASCII letters, digits, '-' or '_'",
            meta.name
        );
    }
    if let Some(expr) = &meta.schedule {
        let _ = parse_cron_schedule(expr)?;
    }
    if meta.guardrails.timeout_secs == 0 {
        bail!("guardrails.timeout_secs must be greater than 0");
    }
    Ok(())
}

/// Parse standard 5-field cron (`min hour dom month dow`) or 6/7-field cron.
/// Standard 5-field cron is prefixed with `0 ` (seconds = 0) and suffixed with ` *` (year)
/// to match the `cron` crate's syntax.
pub fn parse_cron_schedule(expr: &str) -> Result<Schedule> {
    let parts: Vec<&str> = expr.split_whitespace().collect();
    let normalized = match parts.len() {
        5 => format!("0 {} *", parts.join(" ")),
        6 => format!("{} *", parts.join(" ")),
        7 => parts.join(" "),
        n => bail!("cron expression '{expr}' must have 5, 6, or 7 fields (found {n})"),
    };
    Schedule::from_str(&normalized)
        .with_context(|| format!("invalid cron expression '{expr}' (normalized '{normalized}')"))
}

/// Compute the next UTC trigger timestamp for a cron expression strictly after `after_utc`,
/// evaluated in the machine's local timezone so `"0 8 * * *"` fires at 8:00 AM local time.
pub fn next_cron_after(expr: &str, after_utc: DateTime<Utc>) -> Result<Option<DateTime<Utc>>> {
    let schedule = parse_cron_schedule(expr)?;
    let after_local = after_utc.with_timezone(&Local);
    Ok(schedule
        .after(&after_local)
        .next()
        .map(|dt| dt.with_timezone(&Utc)))
}

/// Suggest guardrails with generous headroom from completed/calibration runs.
#[must_use]
pub fn suggest_guardrails(job_name: &str, runs: &[RunRecord]) -> Option<CalibrationSuggestion> {
    let completed: Vec<&RunRecord> = runs
        .iter()
        .filter(|r| matches!(r.status, RunStatus::Completed | RunStatus::WaitingForHuman))
        .collect();
    if completed.is_empty() {
        return None;
    }

    let max_dur_ms = completed
        .iter()
        .filter_map(|r| r.duration_ms.and_then(|ms| u64::try_from(ms).ok()))
        .max()
        .unwrap_or(0);
    let max_dur_secs = max_dur_ms.div_ceil(1000);

    let max_turns = completed
        .iter()
        .map(|r| u32::try_from(r.turns.max(0)).unwrap_or(u32::MAX))
        .max()
        .unwrap_or(0);

    let max_cost = completed
        .iter()
        .filter_map(|r| r.cost_usd)
        .reduce(f64::max);

    // Generous headroom: 3x duration (floor 10 min), 3x turns (floor 20), 4x cost (floor $1.00).
    let suggested_timeout = max_dur_secs.saturating_mul(3).max(600);
    let suggested_turns = if max_turns > 0 {
        Some(max_turns.saturating_mul(3).max(20))
    } else {
        None
    };
    let suggested_budget = max_cost.map(|c| ((c * 4.0).max(1.0) * 100.0).ceil() / 100.0);

    Some(CalibrationSuggestion {
        job_name: job_name.to_owned(),
        sample_runs: completed.len(),
        max_observed_duration_secs: max_dur_secs,
        max_observed_turns: max_turns,
        max_observed_cost_usd: max_cost,
        suggested: Guardrails {
            timeout_secs: suggested_timeout,
            max_budget_usd: suggested_budget,
            max_turns: suggested_turns,
            max_consecutive_failures: 3,
            ask_park_grace_secs: 20,
        },
    })
}

/// Built-in starter templates for `fleet job init`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum JobTemplate {
    Default,
    IssueTriage,
    PerfMonitor,
    InfraMonitor,
    Retro,
    Concierge,
}

impl FromStr for JobTemplate {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        match s.trim().to_ascii_lowercase().as_str() {
            "default" | "basic" => Ok(Self::Default),
            "issue-triage" | "triage" => Ok(Self::IssueTriage),
            "perf" | "perf-monitor" => Ok(Self::PerfMonitor),
            "infra" | "infra-monitor" => Ok(Self::InfraMonitor),
            "retro" | "retrospective" => Ok(Self::Retro),
            "concierge" | "telegram" => Ok(Self::Concierge),
            other => Err(format!(
                "unknown template '{other}' (expected: default, issue-triage, perf-monitor, infra-monitor, retro, concierge)"
            )),
        }
    }
}

#[must_use]
pub fn build_template_job(
    name: &str,
    template: JobTemplate,
    harness: HarnessKind,
    repo: Option<String>,
    dest: std::path::PathBuf,
) -> JobDef {
    let mut meta = JobFrontmatter {
        name: name.to_owned(),
        description: String::new(),
        enabled: false,
        schedule: None,
        harness,
        model: None,
        effort: None,
        repo,
        workspace: WorkspacePolicy::Auto,
        delivery: DeliveryPolicy::Report,
        permissions: PermissionMode::WorkspaceWrite,
        overlap: crate::domain::OverlapPolicy::Skip,
        missed_schedule: crate::domain::MissedSchedulePolicy::Coalesce,
        notify: crate::domain::NotifyPolicy::Quiet,
        pre_check: None,
        post_check: None,
        secrets: Vec::new(),
        env: std::collections::BTreeMap::new(),
        guardrails: Guardrails::default(),
        extra_args: Vec::new(),
    };

    let prompt = match template {
        JobTemplate::Default => {
            meta.description = "Scheduled automation job".to_owned();
            "Describe what this automation should check or build.\n\nUse `fleet memory`, `fleet metric`, `fleet notify`, and `fleet ask` as needed.".to_owned()
        }
        JobTemplate::IssueTriage => {
            meta.description =
                "Triage new issues and implement clear, decision-free fixes in a PR".to_owned();
            meta.schedule = Some("0 9 * * 1-5".to_owned());
            meta.workspace = WorkspacePolicy::Lane;
            meta.delivery = DeliveryPolicy::Pr;
            meta.permissions = PermissionMode::WorkspaceWrite;
            "Check open GitHub issues via `gh issue list` (through hallpass).\n\n1. Read `fleet memory show --job` so you skip issues already triaged or with open PRs.\n2. Pick at most one clear, self-contained bug or chore that needs no product decision.\n3. If an issue is ambiguous or needs a judgment call, either record it as needing decision and `fleet notify` or call `fleet ask` with concrete options.\n4. For a clear fix, implement it in this worktree lane, run tests, open a PR via `bin/worktree land` (or `gh pr create`), register the PR with `fleet artifact add`, and record it via `fleet memory append \"triaged: #<id>\" --job`.\n5. If nothing needs action, exit quietly without calling `fleet notify`.".to_owned()
        }
        JobTemplate::PerfMonitor => {
            meta.description = "Collect performance metrics and propose optimizations on regressions".to_owned();
            meta.schedule = Some("0 3 * * *".to_owned());
            meta.workspace = WorkspacePolicy::Lane;
            meta.delivery = DeliveryPolicy::Pr;
            meta.permissions = PermissionMode::WorkspaceWrite;
            "Run the repository's performance checks or fetch latest telemetry.\n\n1. Record each key metric with `fleet metric record <name> <value> --unit <unit>`.\n2. Compare against recent baselines (`fleet metric list --job $FLEET_JOB_NAME`).\n3. If everything is within baseline, exit quietly.\n4. If you spot a clear regression or concrete optimization, prototype it in this lane, measure before/after, open a PR with the numbers, and call `fleet notify`.".to_owned()
        }
        JobTemplate::InfraMonitor => {
            meta.description = "Review infra health and surface optimization recommendations".to_owned();
            meta.schedule = Some("0 8 * * 1".to_owned());
            meta.workspace = WorkspacePolicy::Readonly;
            meta.delivery = DeliveryPolicy::Report;
            meta.permissions = PermissionMode::ReadOnly;
            "Inspect infrastructure health, spend, and utilization.\n\n1. Record key infra metrics with `fleet metric record`.\n2. Read `fleet memory show --job` so you do not repeat dismissed advice.\n3. Only call `fleet notify` if you find a genuinely new, actionable issue or optimization.\n4. Record what you checked via `fleet memory append \"...\" --job`.".to_owned()
        }
        JobTemplate::Retro => {
            meta.description = "Review recent fleet runs and propose prompt/guardrail/skill improvements".to_owned();
            meta.schedule = Some("0 10 * * 0".to_owned());
            meta.workspace = WorkspacePolicy::Auto;
            meta.delivery = DeliveryPolicy::Pr;
            meta.permissions = PermissionMode::WorkspaceWrite;
            "Run a retrospective and memory consolidation over the past week of fleet runs.\n\n1. Inspect recent runs, failures, `fleet ask` interruptions, token/cost outliers, and human ratings/notes via `fleet runs --json`.\n2. Read recent daily logs (`fleet memory show --daily`) and `MEMORY.md` (`fleet memory show`), promote durable preferences/patterns/decisions into `MEMORY.md` (`fleet memory append --long-term`), and keep `MEMORY.md` crisp.\n3. Identify recurring job friction (bad instructions, missing pre-checks, stale state, poor guardrails) and propose concrete edits to affected job `.md` files or skills as a PR (never silently rewrite jobs without review).\n4. Summarize the findings using your global `ketchup` skill via `fleet notify`.".to_owned()
        }
        JobTemplate::Concierge => {
            meta.description = "Telegram-facing personal agent with access to fleet CLI, memory, and workspace handoffs".to_owned();
            meta.enabled = true;
            meta.workspace = WorkspacePolicy::Readonly;
            meta.delivery = DeliveryPolicy::Report;
            meta.permissions = PermissionMode::WorkspaceWrite;
            "You are Matt's Telegram-facing fleet concierge. Be concise, phone-safe Markdown (follow your global `ketchup` and `decisions` skills).\n\nCapabilities via `fleet` CLI:\n- Dispatch one-off workspace runs: `fleet workspace list`, then `fleet handoff <workspace> \"<brief>\" --mode send|ask|design` (`send`: autonomous build + ketchup report; `ask`: read-only Q&A with resumable follow-ups; `design`: back-and-forth alignment via `fleet ask`, then build + ketchup report).\n- Read/write OpenClaw-style Markdown memory: `fleet memory show`, `fleet memory append \"<note>\" [--daily|--long-term|--workspace <name>]`, `fleet memory search \"<query>\"`.\n- Manage scheduled jobs: `fleet runs`, `fleet run <job>`, `fleet schedule add`, `fleet job pause|unpause`.\n\nAnswer directly when possible; delegate repo research or code work via `fleet handoff` rather than editing repos directly.".to_owned()
        }
    };

    JobDef {
        meta,
        prompt,
        source_path: dest,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use chrono::TimeZone;

    #[test]
    fn parse_and_roundtrip_job_markdown() {
        let md = r#"---
name: issue-triage
description: Triage issues
enabled: true
schedule: "0 9 * * 1-5"
harness: claude
workspace: lane
delivery: pr
permissions: workspace-write
guardrails:
  timeout_secs: 1200
  max_budget_usd: 2.5
---

Check open issues and open a PR for clear fixes.
"#;
        let path = std::path::PathBuf::from("/tmp/issue-triage.md");
        let parsed = parse_job_markdown(md, &path).unwrap();
        assert_eq!(parsed.meta.name, "issue-triage");
        assert_eq!(parsed.meta.harness, HarnessKind::Claude);
        assert_eq!(parsed.meta.guardrails.timeout_secs, 1200);
        assert_eq!(parsed.prompt, "Check open issues and open a PR for clear fixes.");

        let rendered = render_job_markdown(&parsed).unwrap();
        let reparsed = parse_job_markdown(&rendered, &path).unwrap();
        assert_eq!(parsed, reparsed);
    }

    #[test]
    fn parses_five_field_cron() {
        let after = Utc.with_ymd_and_hms(2026, 12, 8, 12, 0, 0).unwrap();
        let next = next_cron_after("30 14 * * *", after).unwrap();
        assert!(next.is_some());
        assert!(next.unwrap() > after);
    }

    #[test]
    fn calibration_adds_headroom() {
        let now = Utc::now();
        let run = RunRecord {
            id: "r1".to_owned(),
            job_name: "perf".to_owned(),
            trigger: crate::domain::TriggerKind::Calibration,
            status: RunStatus::Completed,
            harness: HarnessKind::Claude,
            model: None,
            native_session_id: None,
            workdir: "/tmp".to_owned(),
            lane_branch: None,
            workspace_mode: crate::domain::ResolvedWorkspaceMode::Readonly,
            prompt: "test".to_owned(),
            summary: None,
            error: None,
            exit_code: Some(0),
            input_tokens: 1000,
            output_tokens: 500,
            cost_usd: Some(0.50),
            turns: 12,
            duration_ms: Some(300_000),
            post_check_passed: Some(true),
            pr_url: None,
            rating: None,
            feedback_note: None,
            log_path: "/tmp/log".to_owned(),
            created_at: now,
            started_at: Some(now),
            finished_at: Some(now),
        };
        let suggestion = suggest_guardrails("perf", &[run]).unwrap();
        assert_eq!(suggestion.suggested.timeout_secs, 900);
        assert_eq!(suggestion.suggested.max_turns, Some(36));
        assert_eq!(suggestion.suggested.max_budget_usd, Some(2.0));
    }
}
