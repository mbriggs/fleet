use std::collections::BTreeMap;
use std::path::Path;

use crate::domain::HarnessKind;

use super::{CommandSpec, ConversationItem, HarnessAdapter, ParsedLine, RunSpec};

/// Deterministic shell harness (`/bin/sh -c <prompt>`).
/// Useful for deterministic metric/infra scripts and end-to-end tests.
#[derive(Debug, Clone, Copy)]
pub struct ScriptAdapter;

impl HarnessAdapter for ScriptAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Script
    }

    fn binary_name(&self) -> &'static str {
        "sh"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut env = BTreeMap::new();
        if let Some(session_id) = &spec.resume_session_id {
            env.insert("FLEET_RESUME_SESSION_ID".to_owned(), session_id.clone());
        }
        if let Some(ctx) = &spec.runtime_context {
            env.insert("FLEET_RESUME_PROMPT".to_owned(), ctx.clone());
            if spec.resume_session_id.is_none() {
                env.insert("FLEET_BRIEFING".to_owned(), ctx.clone());
            }
        }
        if let Some(message) = &spec.message {
            env.insert("FLEET_MESSAGE".to_owned(), message.clone());
        }
        let mut args = vec!["-c".to_owned(), spec.prompt.clone()];
        args.extend(spec.extra_args.iter().cloned());
        CommandSpec {
            program: "/bin/sh".to_owned(),
            args,
            stdin_payload: None,
            env,
        }
    }

    fn build_interactive_attach(&self, _session_id: &str, _workdir: &Path) -> CommandSpec {
        CommandSpec {
            program: "/bin/sh".to_owned(),
            args: Vec::new(),
            stdin_payload: None,
            env: BTreeMap::new(),
        }
    }

    fn parse_stdout_line(&self, line: &str) -> ParsedLine {
        // `FLEET_TOOL={"name":..,"input":..}` and `FLEET_COMPACT` let scripts emit the same
        // structured events an LLM harness does (used by the dashboard journey tests).
        if let Some(raw) = line.strip_prefix("FLEET_TOOL=")
            && let Ok(val) = serde_json::from_str::<serde_json::Value>(raw.trim())
        {
            let name = val
                .get("name")
                .and_then(serde_json::Value::as_str)
                .unwrap_or("tool")
                .to_owned();
            return ParsedLine {
                event_kind: Some("tool".to_owned()),
                text: Some(format!("[tool: {name}]")),
                items: vec![ConversationItem {
                    kind: "tool".to_owned(),
                    text: Some(name),
                    payload: Some(val),
                }],
                ..ParsedLine::default()
            };
        }
        if line.trim() == "FLEET_COMPACT" {
            return ParsedLine {
                event_kind: Some("compaction".to_owned()),
                items: vec![ConversationItem {
                    kind: "compaction".to_owned(),
                    text: Some("Context compacted".to_owned()),
                    payload: Some(serde_json::json!({ "trigger": "auto" })),
                }],
                ..ParsedLine::default()
            };
        }
        if let Some(sid) = line.strip_prefix("FLEET_SESSION_ID=") {
            return ParsedLine {
                session_id: Some(sid.trim().to_owned()),
                event_kind: Some("session".to_owned()),
                ..ParsedLine::default()
            };
        }
        if let Some(summary) = line.strip_prefix("FLEET_SUMMARY=") {
            return ParsedLine {
                event_kind: Some("result".to_owned()),
                text: Some(summary.trim().to_owned()),
                final_summary: Some(summary.trim().to_owned()),
                turns: 1,
                ..ParsedLine::default()
            };
        }
        ParsedLine {
            event_kind: Some("stdout".to_owned()),
            text: Some(line.to_owned()),
            ..ParsedLine::default()
        }
    }
}
