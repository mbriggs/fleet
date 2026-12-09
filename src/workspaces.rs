use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};

use crate::config::expand_tilde;
use crate::domain::{
    DeliveryPolicy, Guardrails, HandoffMode, HandoffRequest, HarnessKind, JobDef, JobFrontmatter,
    MissedSchedulePolicy, NotifyPolicy, OverlapPolicy, PermissionMode, RegisteredWorkspace,
    WorkspacePolicy,
};

/// Persistent registry of named local repositories stored in `$FLEET_HOME/workspaces.toml`.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct WorkspaceRegistry {
    #[serde(default)]
    pub workspaces: BTreeMap<String, RegisteredWorkspace>,
}

impl WorkspaceRegistry {
    pub fn load(path: &Path) -> Result<Self> {
        if !path.exists() {
            return Ok(Self::default());
        }
        let raw = fs::read_to_string(path)
            .with_context(|| format!("reading workspace registry {}", path.display()))?;
        toml::from_str(&raw)
            .with_context(|| format!("parsing workspace registry {}", path.display()))
    }

    pub fn save(&self, path: &Path) -> Result<()> {
        if let Some(parent) = path.parent() {
            fs::create_dir_all(parent)?;
        }
        let rendered =
            toml::to_string_pretty(self).context("serializing workspace registry")?;
        fs::write(path, rendered)
            .with_context(|| format!("writing workspace registry {}", path.display()))
    }

    pub fn upsert(&mut self, mut entry: RegisteredWorkspace) -> Result<RegisteredWorkspace> {
        validate_workspace_name(&entry.name)?;
        let expanded = expand_tilde(&entry.path)?;
        if !expanded.exists() {
            bail!(
                "workspace path '{}' does not exist",
                expanded.display()
            );
        }
        let canonical = fs::canonicalize(&expanded).unwrap_or(expanded);
        entry.path = canonical.display().to_string();
        if entry.default_workspace_mode == WorkspacePolicy::Auto {
            entry.default_workspace_mode = if canonical.join("bin/worktree").is_file() {
                WorkspacePolicy::Lane
            } else {
                WorkspacePolicy::Main
            };
        }
        self.workspaces.insert(entry.name.clone(), entry.clone());
        Ok(entry)
    }

    pub fn remove(&mut self, name: &str) -> bool {
        self.workspaces.remove(name).is_some()
    }

    #[must_use]
    pub fn get(&self, name: &str) -> Option<&RegisteredWorkspace> {
        self.workspaces.get(name)
    }

    #[must_use]
    pub fn list(&self) -> Vec<RegisteredWorkspace> {
        self.workspaces.values().cloned().collect()
    }
}

pub fn validate_workspace_name(name: &str) -> Result<()> {
    if name.is_empty()
        || name.len() > 64
        || !name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-' || b == b'_')
    {
        bail!(
            "invalid workspace name '{name}': use lowercase letters, digits, '-' or '_'"
        );
    }
    Ok(())
}

/// Construct a synthetic `JobDef` and mode-tailored prompt for a one-off workspace handoff.
#[must_use]
pub fn build_handoff_job(
    ws: &RegisteredWorkspace,
    req: &HandoffRequest,
    default_harness: HarnessKind,
    workspace_memory: Option<&str>,
) -> (JobDef, String) {
    let harness = req
        .harness
        .or(ws.default_harness)
        .unwrap_or(default_harness);
    let model = req.model.clone().or_else(|| ws.default_model.clone());

    let (workspace_policy, delivery_policy, permissions, notify_policy) = match req.mode {
        HandoffMode::Ask => (
            req.workspace_mode.unwrap_or(WorkspacePolicy::Readonly),
            req.delivery.unwrap_or(DeliveryPolicy::Report),
            PermissionMode::ReadOnly,
            NotifyPolicy::Always,
        ),
        HandoffMode::Send | HandoffMode::Design => {
            let ws_mode = req.workspace_mode.unwrap_or(ws.default_workspace_mode);
            let deliv = req.delivery.unwrap_or(ws.default_delivery);
            (
                ws_mode,
                deliv,
                PermissionMode::WorkspaceWrite,
                NotifyPolicy::Always,
            )
        }
    };

    let job_name = format!("handoff:{}:{}", ws.name, req.mode.as_str());
    let mode_instructions = match req.mode {
        HandoffMode::Send => concat!(
            "Handoff mode: SEND IT (autonomous execution to completion).\n",
            "1. Execute the requested work completely without unnecessary interruption. ",
            "Apply relevant global skills (coding standards, testing, debugging, prove-it-works).\n",
            "2. Verify your work against the real build/tests/artifact before declaring done.\n",
            "3. Only call `fleet ask` if you hit a genuinely irreversible or ambiguous product decision.\n",
            "4. At the end, deliver a concise plain-English status report following your global `ketchup` skill ",
            "(60-120 words, bold headline, phone-safe plain Markdown, zero internal exhaust, honest about any bug fixed or open call), ",
            "and attach any PR URL with `fleet artifact add pr <label> <url>`."
        ),
        HandoffMode::Ask => concat!(
            "Handoff mode: ASK (read-only research & Q&A with potential follow-ups).\n",
            "1. Inspect the codebase, git history, configs, or logs directly to answer with primary evidence.\n",
            "2. Do not mutate files or git branches.\n",
            "3. Answer concisely in phone-safe plain Markdown (no fluff, cite concrete evidence when helpful). ",
            "If the user replies with a follow-up question, this session will resume with full context."
        ),
        HandoffMode::Design => concat!(
            "Handoff mode: DESIGN (back-and-forth alignment, then execution, then ketchup status).\n",
            "Phase 1 — Alignment:\n",
            "- First research the codebase thoroughly so you never ask questions you can answer yourself.\n",
            "- Follow your global `decisions` skill strictly: walk the user through open design/plan decisions ",
            "ONE decision per `fleet ask` message (comprehension-first opener, `*My pick:*`, concise connected paragraphs, ",
            "concrete code/table when seeing beats reading, phone-safe plain Markdown, ending with one plain question).\n",
            "- Remember: if `fleet ask` prints PARKED, end your turn immediately so the daemon resumes you once the user replies.\n",
            "Phase 2 — Build & Verify:\n",
            "- Once all decisions are settled and the user confirms, play back the settled plan briefly, then execute the work ",
            "in this workspace using your global coding/testing/`prove-it-works` skills.\n",
            "Phase 3 — Report:\n",
            "- End with a concise plain-English status report following your global `ketchup` skill ",
            "(and record any PR URL with `fleet artifact add pr <label> <url>`)."
        ),
    };

    let memory_block = workspace_memory
        .filter(|m| !m.trim().is_empty())
        .map(|m| format!("\n\nWorkspace memory (`memory/workspaces/{}.md`):\n{}", ws.name, m.trim()))
        .unwrap_or_default();

    let prompt = format!(
        "{mode_instructions}{memory_block}\n\n---\nHandoff brief for workspace `{}` ({}):\n{}",
        ws.name, ws.path, req.prompt
    );

    let guardrails = if ws.guardrails == Guardrails::default() {
        Guardrails::default()
    } else {
        ws.guardrails.clone()
    };

    let job = JobDef {
        meta: JobFrontmatter {
            name: job_name,
            description: format!("{} handoff for {}", req.mode, ws.name),
            enabled: true,
            schedule: None,
            harness,
            model,
            effort: None,
            repo: Some(ws.path.clone()),
            workspace: workspace_policy,
            delivery: delivery_policy,
            permissions,
            overlap: OverlapPolicy::Allow,
            missed_schedule: MissedSchedulePolicy::Skip,
            notify: notify_policy,
            pre_check: None,
            post_check: if req.mode == HandoffMode::Ask {
                None
            } else {
                ws.post_check.clone()
            },
            secrets: Vec::new(),
            env: BTreeMap::new(),
            guardrails,
            extra_args: Vec::new(),
        },
        prompt: prompt.clone(),
        source_path: Path::new(&ws.path).to_path_buf(),
    };

    (job, prompt)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn registry_upsert_and_handoff_modes_work() {
        let dir = tempfile::tempdir().unwrap();
        let repo = dir.path().join("demo");
        fs::create_dir_all(repo.join("bin")).unwrap();
        fs::write(repo.join("bin/worktree"), "#!/bin/sh\n").unwrap();

        let reg_path = dir.path().join("workspaces.toml");
        let mut reg = WorkspaceRegistry::default();
        let ws = reg
            .upsert(RegisteredWorkspace {
                name: "demo".to_owned(),
                path: repo.display().to_string(),
                description: "Demo repo".to_owned(),
                default_harness: Some(HarnessKind::Claude),
                default_model: None,
                default_workspace_mode: WorkspacePolicy::Auto,
                default_delivery: DeliveryPolicy::Pr,
                post_check: Some("cargo test".to_owned()),
                guardrails: Guardrails::default(),
            })
            .unwrap();
        assert_eq!(ws.default_workspace_mode, WorkspacePolicy::Lane);
        reg.save(&reg_path).unwrap();

        let loaded = WorkspaceRegistry::load(&reg_path).unwrap();
        assert!(loaded.get("demo").is_some());

        let (ask_job, ask_prompt) = build_handoff_job(
            &ws,
            &HandoffRequest {
                workspace: "demo".to_owned(),
                mode: HandoffMode::Ask,
                prompt: "How does auth work?".to_owned(),
                harness: None,
                model: None,
                workspace_mode: None,
                delivery: None,
            },
            HarnessKind::Codex,
            None,
        );
        assert_eq!(ask_job.meta.workspace, WorkspacePolicy::Readonly);
        assert_eq!(ask_job.meta.permissions, PermissionMode::ReadOnly);
        assert!(ask_job.meta.post_check.is_none());
        assert!(ask_prompt.contains("Handoff mode: ASK"));

        let (design_job, design_prompt) = build_handoff_job(
            &ws,
            &HandoffRequest {
                workspace: "demo".to_owned(),
                mode: HandoffMode::Design,
                prompt: "Design caching layer".to_owned(),
                harness: None,
                model: None,
                workspace_mode: None,
                delivery: None,
            },
            HarnessKind::Codex,
            Some("Uses Redis for session state."),
        );
        assert_eq!(design_job.meta.workspace, WorkspacePolicy::Lane);
        assert!(design_prompt.contains("global `decisions` skill"));
        assert!(design_prompt.contains("global `ketchup` skill"));
        assert!(design_prompt.contains("Uses Redis for session state."));
    }
}
