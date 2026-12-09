use std::collections::BTreeMap;
use std::path::Path;

use serde_json::Value;

use crate::domain::{HarnessKind, PermissionMode};

use super::{CommandSpec, HarnessAdapter, ParsedLine, RunSpec, UsageAccounting, combine_prompt};

#[derive(Debug, Clone, Copy)]
pub struct CodexAdapter;

impl HarnessAdapter for CodexAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Codex
    }

    fn binary_name(&self) -> &'static str {
        "codex"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut args = vec!["exec".to_owned()];

        if let Some(session_id) = &spec.resume_session_id {
            args.push("resume".to_owned());
            args.push("--json".to_owned());
            if let Some(model) = &spec.model {
                args.push("--model".to_owned());
                args.push(model.clone());
            }
            if matches!(
                spec.permissions,
                PermissionMode::WorkspaceWrite | PermissionMode::FullAccess
            ) {
                args.push("--dangerously-bypass-approvals-and-sandbox".to_owned());
            }
            args.push("--skip-git-repo-check".to_owned());
            args.extend(spec.extra_args.iter().cloned());
            args.push(session_id.clone());
            args.push("-".to_owned());
        } else {
            args.push("--json".to_owned());
            args.push("-C".to_owned());
            args.push(spec.workdir.display().to_string());
            if let Some(model) = &spec.model {
                args.push("--model".to_owned());
                args.push(model.clone());
            }
            match spec.permissions {
                PermissionMode::ReadOnly => {
                    args.push("--sandbox".to_owned());
                    args.push("read-only".to_owned());
                }
                PermissionMode::WorkspaceWrite => {
                    args.push("--sandbox".to_owned());
                    args.push("workspace-write".to_owned());
                    args.push("--approve-for-me".to_owned());
                }
                PermissionMode::FullAccess => {
                    args.push("--dangerously-bypass-approvals-and-sandbox".to_owned());
                }
            }
            args.push("--skip-git-repo-check".to_owned());
            args.extend(spec.extra_args.iter().cloned());
            args.push("-".to_owned());
        }

        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload: Some(combine_prompt(spec)),
            env: BTreeMap::new(),
        }
    }

    fn build_interactive_attach(&self, session_id: &str, _workdir: &Path) -> CommandSpec {
        CommandSpec {
            program: self.binary_name().to_owned(),
            args: vec!["resume".to_owned(), session_id.to_owned()],
            stdin_payload: None,
            env: BTreeMap::new(),
        }
    }

    fn parse_stdout_line(&self, line: &str) -> ParsedLine {
        let Ok(val) = serde_json::from_str::<Value>(line) else {
            return ParsedLine {
                event_kind: Some("stdout".to_owned()),
                text: Some(line.to_owned()),
                ..ParsedLine::default()
            };
        };

        let mut out = ParsedLine::default();
        let ev_type = val.get("type").and_then(Value::as_str).unwrap_or("json");
        out.event_kind = Some(ev_type.to_owned());

        if let Some(tid) = val
            .get("thread_id")
            .or_else(|| val.get("session_id"))
            .and_then(Value::as_str)
        {
            out.session_id = Some(tid.to_owned());
        }

        match ev_type {
            "item.completed" => {
                if let Some(item) = val.get("item") {
                    let item_type = item.get("type").and_then(Value::as_str).unwrap_or("");
                    match item_type {
                        "agent_message" => {
                            if let Some(text) = item.get("text").and_then(Value::as_str) {
                                out.text = Some(text.to_owned());
                                out.final_summary = Some(text.to_owned());
                            }
                        }
                        "command_execution" => {
                            if let Some(cmd) = item.get("command").and_then(Value::as_str) {
                                out.text = Some(format!("[command: {cmd}]"));
                            }
                        }
                        "error" => {
                            if let Some(msg) = item.get("message").and_then(Value::as_str) {
                                out.event_kind = Some("warning".to_owned());
                                out.text = Some(msg.to_owned());
                            }
                        }
                        _ => {
                            if let Some(text) = item.get("text").and_then(Value::as_str) {
                                out.text = Some(text.to_owned());
                            }
                        }
                    }
                }
            }
            "turn.completed" => {
                out.usage_accounting = UsageAccounting::Delta;
                out.turns = 1;
                if let Some(usage) = val.get("usage") {
                    out.input_tokens = usage
                        .get("input_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0);
                    out.output_tokens = usage
                        .get("output_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0);
                }
            }
            _ => {}
        }

        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_real_codex_exec_and_resume_events() {
        let adapter = CodexAdapter;
        let start = adapter.parse_stdout_line(
            r#"{"type":"thread.started","thread_id":"01a25735-7265-7ab2-8a3e-4233dc8a42a8"}"#,
        );
        assert_eq!(
            start.session_id.as_deref(),
            Some("01a25735-7265-7ab2-8a3e-4233dc8a42a8")
        );

        let warn = adapter.parse_stdout_line(
            r#"{"type":"item.completed","item":{"id":"item_0","type":"error","message":"deprecated feature"}}"#,
        );
        assert_eq!(warn.event_kind.as_deref(), Some("warning"));
        assert!(warn.final_summary.is_none());

        let msg = adapter.parse_stdout_line(
            r#"{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"PONG"}}"#,
        );
        assert_eq!(msg.final_summary.as_deref(), Some("PONG"));

        let turn = adapter.parse_stdout_line(
            r#"{"type":"turn.completed","usage":{"input_tokens":18334,"cached_input_tokens":12160,"cache_write_input_tokens":0,"output_tokens":6,"reasoning_output_tokens":0}}"#,
        );
        assert_eq!(turn.turns, 1);
        assert_eq!(turn.input_tokens, 18_334);
        assert_eq!(turn.output_tokens, 6);
        assert_eq!(turn.usage_accounting, UsageAccounting::Delta);
    }
}
