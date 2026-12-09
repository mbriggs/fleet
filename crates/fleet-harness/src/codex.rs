use std::collections::BTreeMap;

use fleet_core::agent::{HarnessKind, PermissionMode};
use fleet_core::ids::validate_native_session_id;
use fleet_core::session::SessionEventKind;
use serde_json::Value;

use crate::{
    ApprovalDecision, ApprovalRequest, CommandSpec, HarnessAdapter, OutputParser, ParsedOutput,
    PriorUsage, RunSpec, TailBuffer, combine_prompt, filter_extra_args, plain_stdout,
    summarize_approval,
};

const FALLBACK_LINE_CAP: usize = 12;

#[derive(Debug, Clone, Copy)]
pub(crate) struct CodexAdapter;

impl HarnessAdapter for CodexAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Codex
    }

    fn binary_name(&self) -> &'static str {
        "codex"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut args = vec!["exec".to_owned()];

        if let Some(session_id) = &spec.resume_session_id
            && let Ok(valid_id) = validate_native_session_id(session_id)
        {
            args.push("resume".to_owned());
            args.push("--json".to_owned());
            append_common_flags(&mut args, spec);
            args.push(valid_id);
            args.push("-".to_owned());
        } else {
            args.push("--json".to_owned());
            args.push("-C".to_owned());
            args.push(spec.workdir.display().to_string());
            append_common_flags(&mut args, spec);
            args.push("-".to_owned());
        }

        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload: Some(combine_prompt(spec)),
            env: BTreeMap::new(),
            interactive_stdin: false,
        }
    }

    fn build_interactive_attach(&self, session_id: &str) -> CommandSpec {
        let mut args = vec!["resume".to_owned()];
        if let Ok(valid) = validate_native_session_id(session_id) {
            args.push(valid);
        }
        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload: None,
            env: BTreeMap::new(),
            interactive_stdin: false,
        }
    }

    fn new_parser(&self, _prior: PriorUsage) -> Box<dyn OutputParser> {
        Box::new(CodexParser {
            tail: TailBuffer::new(FALLBACK_LINE_CAP),
            captured_session_id: false,
        })
    }

    fn format_approval_response(
        &self,
        req: &ApprovalRequest,
        decision: &ApprovalDecision,
    ) -> Option<String> {
        let decision_str = match decision {
            ApprovalDecision::Allow => "approved",
            ApprovalDecision::Deny { .. } => "denied",
        };
        let payload = serde_json::json!({
            "jsonrpc": "2.0",
            "id": req.request_id,
            "result": {
                "decision": decision_str,
            }
        });
        Some(format!("{payload}\n"))
    }
}

/// Apply identical model, filtered `extra_args`, and authoritative permission/sandbox flags
/// on BOTH fresh and resumed runs.
fn append_common_flags(args: &mut Vec<String>, spec: &RunSpec) {
    if let Some(model) = &spec.model {
        args.push("--model".to_owned());
        args.push(model.clone());
    }
    args.push("--skip-git-repo-check".to_owned());
    // Filtered extra_args go BEFORE authoritative sandbox/approval flags.
    args.extend(filter_extra_args(&spec.extra_args, spec.permissions));

    match spec.permissions {
        PermissionMode::ReadOnly => {
            args.push("-c".to_owned());
            args.push("sandbox_mode=read-only".to_owned());
            args.push("-c".to_owned());
            args.push("approval_policy=never".to_owned());
        }
        PermissionMode::WorkspaceWrite => {
            args.push("-c".to_owned());
            args.push("sandbox_mode=workspace-write".to_owned());
            args.push("-c".to_owned());
            args.push("approval_policy=on-request".to_owned());
            args.push("-c".to_owned());
            args.push("approvals_reviewer=auto_review".to_owned());
        }
        PermissionMode::FullAccess => {
            args.push("--dangerously-bypass-approvals-and-sandbox".to_owned());
        }
    }
}

struct CodexParser {
    tail: TailBuffer,
    captured_session_id: bool,
}

impl OutputParser for CodexParser {
    fn parse_line(&mut self, line: &str) -> ParsedOutput {
        let Ok(val) = serde_json::from_str::<Value>(line) else {
            self.tail.push_trimmed(line);
            return plain_stdout(line);
        };

        let session_id = if self.captured_session_id {
            None
        } else {
            val.get("thread_id")
                .or_else(|| val.get("session_id"))
                .and_then(Value::as_str)
                .and_then(|raw| validate_native_session_id(raw).ok())
                .inspect(|_| self.captured_session_id = true)
        };

        let mut out = ParsedOutput {
            session_id,
            ..ParsedOutput::default()
        };

        if let Some(method) = val.get("method").and_then(Value::as_str)
            && matches!(
                method,
                "exec_command_approval" | "apply_patch_approval" | "approval_request"
            )
        {
            parse_rpc_approval(&val, method, &mut out);
            return out;
        }

        match val.get("type").and_then(Value::as_str).unwrap_or("") {
            "item.completed" => self.parse_item(&val, &mut out),
            "turn.completed" => parse_turn_usage(&val, &mut out),
            _ => {}
        }

        out
    }

    fn fallback_summary(&self) -> Option<String> {
        self.tail.join()
    }
}

impl CodexParser {
    fn parse_item(&mut self, val: &Value, out: &mut ParsedOutput) {
        let Some(item) = val.get("item") else {
            return;
        };
        let item_type = item.get("type").and_then(Value::as_str).unwrap_or("");
        match item_type {
            "agent_message" => {
                if let Some(text) = item.get("text").and_then(Value::as_str) {
                    let trimmed = text.trim();
                    if !trimmed.is_empty() {
                        self.tail.push_trimmed(trimmed);
                        out.final_summary = Some(trimmed.to_owned());
                        out.events.push(SessionEventKind::Assistant {
                            text: trimmed.to_owned(),
                        });
                    }
                }
            }
            "command_execution" => {
                if let Some(cmd) = item.get("command").and_then(Value::as_str) {
                    out.events.push(SessionEventKind::Tool {
                        id: item.get("id").and_then(Value::as_str).map(str::to_owned),
                        name: "Bash".to_owned(),
                        input: Some(serde_json::json!({ "command": cmd })),
                    });
                }
            }
            "error" => {
                if let Some(msg) = item.get("message").and_then(Value::as_str) {
                    out.events.push(SessionEventKind::Warning {
                        text: msg.to_owned(),
                    });
                }
            }
            _ => {
                if let Some(text) = item.get("text").and_then(Value::as_str) {
                    self.tail.push_trimmed(text);
                    out.events.push(SessionEventKind::Stdout {
                        text: text.to_owned(),
                    });
                }
            }
        }
    }
}

fn parse_rpc_approval(val: &Value, method: &str, out: &mut ParsedOutput) {
    let Some(id_val) = val.get("id") else {
        return;
    };
    let request_id = match id_val {
        Value::String(s) => s.clone(),
        Value::Number(n) => n.to_string(),
        _ => return,
    };
    let params = val
        .get("params")
        .cloned()
        .unwrap_or_else(|| serde_json::json!({}));
    let tool_name = match method {
        "exec_command_approval" => "Bash".to_owned(),
        "apply_patch_approval" => "ApplyPatch".to_owned(),
        _ => params
            .get("tool_name")
            .and_then(Value::as_str)
            .unwrap_or("tool")
            .to_owned(),
    };
    let summary = summarize_approval(&tool_name, &params);
    out.approval_requests.push(ApprovalRequest {
        request_id,
        tool_name,
        tool_input: params,
        summary,
    });
}

fn parse_turn_usage(val: &Value, out: &mut ParsedOutput) {
    out.usage_delta.turns = 1;
    out.turn_completed = true;
    if let Some(usage) = val.get("usage") {
        let base_in = usage
            .get("input_tokens")
            .and_then(Value::as_i64)
            .unwrap_or(0)
            .max(0);
        let cache_write = usage
            .get("cache_write_input_tokens")
            .and_then(Value::as_i64)
            .unwrap_or(0)
            .max(0);
        let base_out = usage
            .get("output_tokens")
            .and_then(Value::as_i64)
            .unwrap_or(0)
            .max(0);
        let reasoning = usage
            .get("reasoning_output_tokens")
            .and_then(Value::as_i64)
            .unwrap_or(0)
            .max(0);
        out.usage_delta.input_tokens = base_in.saturating_add(cache_write);
        out.usage_delta.output_tokens = base_out.saturating_add(reasoning);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn codex_resume_preserves_readonly_and_workspace_write_auto_review() {
        let ro = CodexAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "continue".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: None,
            extra_args: vec![
                "-c".to_owned(),
                "sandbox_mode=danger-full-access".to_owned(),
            ],
            resume_session_id: Some("thread-1".to_owned()),
            runtime_context: None,
            message: None,
        });
        assert!(ro.args.contains(&"sandbox_mode=read-only".to_owned()));
        assert!(
            !ro.args
                .contains(&"sandbox_mode=danger-full-access".to_owned())
        );
        assert!(!ro.args.contains(&"--sandbox".to_owned()));
        assert!(
            !ro.args
                .contains(&"--dangerously-bypass-approvals-and-sandbox".to_owned())
        );

        let ww = CodexAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "continue".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::WorkspaceWrite,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: Some("thread-1".to_owned()),
            runtime_context: None,
            message: None,
        });
        assert!(ww.args.contains(&"sandbox_mode=workspace-write".to_owned()));
        assert!(ww.args.contains(&"approval_policy=on-request".to_owned()));
        assert!(
            ww.args
                .contains(&"approvals_reviewer=auto_review".to_owned())
        );
        assert!(!ww.args.contains(&"--sandbox".to_owned()));
        assert!(!ww.args.contains(&"--approve-for-me".to_owned()));
        assert!(
            !ww.args
                .contains(&"--dangerously-bypass-approvals-and-sandbox".to_owned())
        );
    }

    #[test]
    fn codex_parses_structured_commands_and_reasoning_tokens() {
        let mut parser = CodexAdapter.new_parser(PriorUsage::default());
        let cmd = parser.parse_line(
            r#"{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"cargo test"}}"#,
        );
        assert!(matches!(
            &cmd.events[0],
            SessionEventKind::Tool { name, input: Some(v), .. }
            if name == "Bash" && v["command"] == "cargo test"
        ));

        let msg = parser.parse_line(
            r#"{"type":"item.completed","item":{"type":"agent_message","text":"All checks passed"}}"#,
        );
        assert_eq!(msg.final_summary.as_deref(), Some("All checks passed"));
        assert!(
            matches!(&msg.events[0], SessionEventKind::Assistant { text } if text == "All checks passed")
        );

        let err = parser.parse_line(
            r#"{"type":"item.completed","item":{"type":"error","message":"rate limited"}}"#,
        );
        assert!(
            matches!(&err.events[0], SessionEventKind::Warning { text } if text == "rate limited")
        );

        let other =
            parser.parse_line(r#"{"type":"item.completed","item":{"type":"note","text":"extra"}}"#);
        assert!(matches!(&other.events[0], SessionEventKind::Stdout { text } if text == "extra"));

        let turn = parser.parse_line(
            r#"{"type":"turn.completed","usage":{"input_tokens":100,"cache_write_input_tokens":20,"output_tokens":10,"reasoning_output_tokens":5}}"#,
        );
        assert_eq!(turn.usage_delta.input_tokens, 120);
        assert_eq!(turn.usage_delta.output_tokens, 15);
        assert_eq!(turn.usage_delta.turns, 1);
    }

    #[test]
    fn codex_parses_rpc_approval_requests() {
        let mut parser = CodexAdapter.new_parser(PriorUsage::default());
        let exec = parser.parse_line(
            r#"{"id":"req-1","method":"exec_command_approval","params":{"command":"rm -rf tmp"}}"#,
        );
        assert_eq!(exec.approval_requests.len(), 1);
        assert_eq!(exec.approval_requests[0].request_id, "req-1");
        assert_eq!(exec.approval_requests[0].tool_name, "Bash");
        assert!(exec.approval_requests[0].summary.contains("rm -rf tmp"));

        let patch = parser.parse_line(
            r#"{"id":7,"method":"apply_patch_approval","params":{"file_path":"src/main.rs"}}"#,
        );
        assert_eq!(patch.approval_requests.len(), 1);
        assert_eq!(patch.approval_requests[0].request_id, "7");
        assert_eq!(patch.approval_requests[0].tool_name, "ApplyPatch");

        let custom = parser.parse_line(
            r#"{"id":8,"method":"approval_request","params":{"tool_name":"WebFetch","url":"https://example.com"}}"#,
        );
        assert_eq!(custom.approval_requests.len(), 1);
        assert_eq!(custom.approval_requests[0].tool_name, "WebFetch");

        let no_id = parser.parse_line(r#"{"method":"exec_command_approval","params":{}}"#);
        assert!(no_id.approval_requests.is_empty());

        let bad_id =
            parser.parse_line(r#"{"id":true,"method":"exec_command_approval","params":{}}"#);
        assert!(bad_id.approval_requests.is_empty());
    }
}
