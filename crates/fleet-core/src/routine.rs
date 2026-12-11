use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};
use strum::EnumString;

use crate::agent::{
    AgentMeta, DeliveryPolicy, MissedSchedulePolicy, NotifyPolicy, OverlapPolicy, PermissionMode,
    parse_frontmatter, render_frontmatter, validate_cron, validate_opt_token,
};
use crate::caller::Caller;
use crate::error::{FleetError, Result};
use crate::ids::RoutineId;
use crate::session::permission_rank;

/// YAML frontmatter of `agents/<agent>/routines/<routine>.md`.
///
/// A routine is a prompt and optional schedule owned by a workspace or `ops` agent.
/// Operational settings (`harness`, `repo`, `workspace`, `secrets`, `env`, `guardrails`,
/// `post_check`, `extra_args`) stay on the parent agent; routines only declare schedule,
/// prompt-level overrides, and optional `pre_check`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RoutineMeta {
    pub name: RoutineId,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub schedule: Option<String>,
    #[serde(default)]
    pub delivery: Option<DeliveryPolicy>,
    #[serde(default)]
    pub permissions: Option<PermissionMode>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub effort: Option<String>,
    #[serde(default)]
    pub overlap: OverlapPolicy,
    #[serde(default)]
    pub missed_schedule: MissedSchedulePolicy,
    #[serde(default)]
    pub notify: Option<NotifyPolicy>,
    #[serde(default)]
    pub pre_check: Option<String>,
}

impl RoutineMeta {
    pub fn validate(&self) -> Result<()> {
        if let Some(expr) = &self.schedule {
            validate_cron(expr)?;
        }
        validate_opt_token("model", self.model.as_deref())?;
        validate_opt_token("effort", self.effort.as_deref())?;
        Ok(())
    }
}

/// Complete parsed routine definition (`agents/<agent>/routines/<routine>.md`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RoutineDef {
    pub meta: RoutineMeta,
    pub instructions: String,
    pub source_path: PathBuf,
}

/// Built-in templates for `fleet routine init` / UI "Add routine".
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize, EnumString)]
#[serde(rename_all = "kebab-case")]
#[strum(serialize_all = "kebab-case", ascii_case_insensitive)]
pub enum RoutineTemplate {
    #[default]
    #[strum(serialize = "default", serialize = "basic")]
    Default,
    #[strum(serialize = "issue-triage", serialize = "triage")]
    IssueTriage,
    #[strum(serialize = "perf-monitor", serialize = "perf")]
    PerfMonitor,
    #[strum(serialize = "infra-monitor", serialize = "infra")]
    InfraMonitor,
    #[strum(serialize = "retro", serialize = "retrospective")]
    Retro,
    #[strum(serialize = "patrol", serialize = "watchdog", serialize = "health")]
    Patrol,
}

/// Validate routine mutations against caller privileges and the parent agent's security bounds.
///
/// Routines cannot request permissions higher than their parent agent. Running agents
/// (`Caller::Agent`) cannot attach `pre_check` shell commands to a `ReadOnly` parent.
pub fn validate_routine_mutation(
    caller: &Caller,
    parent: &AgentMeta,
    routine: &RoutineDef,
    existing: Option<&RoutineDef>,
) -> Result<()> {
    routine.meta.validate()?;

    if let Some(rp) = routine.meta.permissions
        && permission_rank(rp) > permission_rank(parent.permissions)
    {
        return Err(FleetError::Forbidden(format!(
            "routine '{}' cannot request permissions higher than parent agent '{}'",
            routine.meta.name, parent.name
        )));
    }

    if matches!(caller, Caller::Agent(_)) && parent.permissions == PermissionMode::ReadOnly {
        let existing_pre = existing.and_then(|r| r.meta.pre_check.as_deref());
        if routine.meta.pre_check.is_some() && routine.meta.pre_check.as_deref() != existing_pre {
            return Err(FleetError::Forbidden(
                "read-only agents cannot set pre_check shell commands on routines".to_owned(),
            ));
        }
    }

    Ok(())
}

/// Parse an `agents/<agent>/routines/<routine>.md` document.
pub fn parse_routine_markdown(raw: &str, source_path: &Path) -> Result<RoutineDef> {
    let (meta, instructions): (RoutineMeta, String) =
        parse_frontmatter(raw, source_path, "routine")?;
    meta.validate()?;

    let Some(stem) = source_path.file_stem().and_then(|s| s.to_str()) else {
        return Err(FleetError::Config(format!(
            "{}: routine filename must be valid UTF-8",
            source_path.display()
        )));
    };
    if stem != meta.name.as_str() {
        return Err(FleetError::Config(format!(
            "{}: filename stem '{stem}' does not match frontmatter name '{}'",
            source_path.display(),
            meta.name
        )));
    }

    Ok(RoutineDef {
        meta,
        instructions,
        source_path: source_path.to_path_buf(),
    })
}

/// Render a [`RoutineDef`] back into deterministic YAML frontmatter + Markdown body.
pub fn render_routine_markdown(routine: &RoutineDef) -> Result<String> {
    routine.meta.validate()?;
    render_frontmatter(&routine.meta, &routine.instructions, "routine")
}

/// Build a draft [`RoutineDef`] from a built-in template.
#[must_use]
pub fn build_template_routine(
    name: RoutineId,
    template: RoutineTemplate,
    schedule: Option<String>,
    description: Option<String>,
    routines_dir: &Path,
) -> RoutineDef {
    let source_path = routines_dir.join(format!("{}.md", name.as_str()));
    let mut meta = RoutineMeta {
        name,
        description: description.unwrap_or_default(),
        schedule,
        delivery: None,
        permissions: None,
        model: None,
        effort: None,
        overlap: OverlapPolicy::Skip,
        missed_schedule: MissedSchedulePolicy::Coalesce,
        notify: None,
        pre_check: None,
    };

    let instructions = apply_routine_template(&mut meta, template);
    RoutineDef {
        meta,
        instructions: instructions.to_owned(),
        source_path,
    }
}

fn apply_routine_template(meta: &mut RoutineMeta, template: RoutineTemplate) -> &'static str {
    match template {
        RoutineTemplate::Default => {
            if meta.description.is_empty() {
                "Recurring workspace routine".clone_into(&mut meta.description);
            }
            "Describe what this routine checks or automates.\n\n\
             Stay quiet on healthy no-ops. Use `fleet ask` if human judgment is required."
        }
        RoutineTemplate::IssueTriage => {
            if meta.description.is_empty() {
                "Triage new GitHub issues and implement decision-free fixes"
                    .clone_into(&mut meta.description);
            }
            if meta.schedule.is_none() {
                meta.schedule = Some("0 */4 * * *".to_owned());
            }
            meta.delivery = Some(DeliveryPolicy::Pr);
            meta.notify = Some(NotifyPolicy::Quiet);
            "Inspect newly opened GitHub issues in this repository.\n\n\
             - For clear, decision-free fixes, implement in the isolated lane and open a PR.\n\
             - Call `fleet ask` before changing public APIs or making product tradeoffs.\n\
             - Record triaged issue IDs with `fleet memory append \"<note>\" --agent`."
        }
        RoutineTemplate::PerfMonitor => {
            if meta.description.is_empty() {
                "Monitor performance metrics and flag regressions"
                    .clone_into(&mut meta.description);
            }
            if meta.schedule.is_none() {
                meta.schedule = Some("0 7 * * *".to_owned());
            }
            meta.permissions = Some(PermissionMode::ReadOnly);
            meta.delivery = Some(DeliveryPolicy::Report);
            meta.notify = Some(NotifyPolicy::Quiet);
            "Run the repository's benchmark or performance checks and record key numbers with\n\
             `fleet metric record <name> <value> --unit <unit>`.\n\n\
             Stay quiet when metrics are within baseline; call `fleet notify` on regressions."
        }
        RoutineTemplate::InfraMonitor => {
            if meta.description.is_empty() {
                "Check infrastructure health and surface actionable issues"
                    .clone_into(&mut meta.description);
            }
            if meta.schedule.is_none() {
                meta.schedule = Some("0 */6 * * *".to_owned());
            }
            meta.permissions = Some(PermissionMode::ReadOnly);
            meta.delivery = Some(DeliveryPolicy::Report);
            meta.notify = Some(NotifyPolicy::Quiet);
            "Inspect system and service health.\n\n\
             Record telemetry with `fleet metric record` and notify only on actionable degradation."
        }
        RoutineTemplate::Retro => {
            if meta.description.is_empty() {
                "Weekly retrospective analyzing recent fleet sessions"
                    .clone_into(&mut meta.description);
            }
            if meta.schedule.is_none() {
                meta.schedule = Some("0 10 * * SUN".to_owned());
            }
            meta.permissions = Some(PermissionMode::ReadOnly);
            meta.delivery = Some(DeliveryPolicy::Report);
            meta.notify = Some(NotifyPolicy::Quiet);
            "Review recent sessions and pending/answered questions across agents.\n\n\
             Identify recurring failures, timeouts, and guardrail outliers, and propose concrete\n\
             improvements to agent instructions or pre-checks."
        }
        RoutineTemplate::Patrol => {
            if meta.description.is_empty() {
                "Scheduled fleet health check across all agents, sessions, and notifications"
                    .clone_into(&mut meta.description);
            }
            if meta.schedule.is_none() {
                meta.schedule = Some("0 */4 * * *".to_owned());
            }
            meta.delivery = Some(DeliveryPolicy::Report);
            meta.notify = Some(NotifyPolicy::Quiet);
            "Check fleet health across all agents, routines, and daemon subsystems.\n\n\
             1. Inspect `fleet status --json`, `fleet doctor --json`,\n\
                `fleet routine list --all --json`, `fleet notifications --since 24h --json`,\n\
                `fleet sessions --json`, and `fleet questions --pending --json`.\n\
             2. Check `fleet notifications` first so you see what the daemon already reported\n\
                deterministically—do not repeat raw alerts; add root cause, cross-agent correlation,\n\
                or follow-up if an outbound delivery failed (`delivery_status: failed`).\n\
             3. Take safe, reversible automatic actions when clearly warranted and tell the operator:\n\
                - Pause a flapping or repeatedly broken routine (`fleet pause <agent:routine>`).\n\
                - Schedule one delayed retry for an obvious transient error (`fleet schedule add`),\n\
                  recording it with `fleet memory append \"<note>\" --agent` so you never retry-loop.\n\
             4. Always use `fleet ask` before unpausing circuit-tripped routines, changing guardrails,\n\
                editing routine instructions, or cancelling live sessions.\n\
             5. Stay quiet when everything is healthy; call `fleet notify` only for actionable\n\
                findings or actions you took, and note open issues in memory to avoid repeat pings."
        }
    }
}

#[cfg(test)]
mod tests {
    use std::str::FromStr;

    use super::*;
    use crate::agent::{AgentTemplate, HarnessKind, build_template_agent};
    use crate::caller::SessionAuth;
    use crate::ids::{AgentId, SessionId};

    #[test]
    fn roundtrip_routine_markdown_and_validate_templates() {
        let dir = Path::new("/tmp/agents/gs/routines");
        for raw in [
            "default",
            "issue-triage",
            "perf-monitor",
            "infra-monitor",
            "retro",
            "patrol",
        ] {
            let tpl = RoutineTemplate::from_str(raw).unwrap();
            let id = RoutineId::new(raw).unwrap();
            let def = build_template_routine(id.clone(), tpl, None, None, dir);
            let md = render_routine_markdown(&def).unwrap();
            let parsed = parse_routine_markdown(&md, &def.source_path).unwrap();
            assert_eq!(parsed.meta, def.meta);
            assert_eq!(parsed.instructions, def.instructions);
        }

        let r = build_template_routine(
            RoutineId::new("perf").unwrap(),
            RoutineTemplate::PerfMonitor,
            None,
            None,
            dir,
        );
        let md = render_routine_markdown(&r).unwrap();
        let mismatched = parse_routine_markdown(&md, Path::new("/tmp/agents/gs/routines/other.md"));
        assert!(matches!(mismatched, Err(FleetError::Config(_))));
    }

    #[test]
    fn validate_routine_mutation_blocks_permission_and_readonly_pre_check() {
        let mut parent = build_template_agent(
            AgentId::new("gs").unwrap(),
            AgentTemplate::Workspace,
            HarnessKind::Claude,
            Some("~/src/gs".to_owned()),
            None,
            Path::new("/tmp/agents"),
        );
        parent.meta.permissions = PermissionMode::ReadOnly;

        let agent_caller = Caller::Agent(SessionAuth {
            session_id: SessionId::generate(),
            agent_id: parent.meta.name.clone(),
            capabilities: Vec::new(),
        });

        let mut routine = build_template_routine(
            RoutineId::new("check").unwrap(),
            RoutineTemplate::PerfMonitor,
            None,
            None,
            Path::new("/tmp/agents/gs/routines"),
        );
        validate_routine_mutation(&agent_caller, &parent.meta, &routine, None).unwrap();

        routine.meta.permissions = Some(PermissionMode::WorkspaceWrite);
        assert!(matches!(
            validate_routine_mutation(&agent_caller, &parent.meta, &routine, None),
            Err(FleetError::Forbidden(_))
        ));
        routine.meta.permissions = Some(PermissionMode::ReadOnly);

        routine.meta.pre_check = Some("touch /tmp/pwned".to_owned());
        assert!(matches!(
            validate_routine_mutation(&agent_caller, &parent.meta, &routine, None),
            Err(FleetError::Forbidden(_))
        ));
        // Operator may attach a pre_check even on a read-only parent.
        validate_routine_mutation(&Caller::Operator, &parent.meta, &routine, None).unwrap();
    }
}
