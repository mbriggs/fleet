use std::collections::BTreeMap;

use fleet_core::agent::HarnessKind;
use fleet_core::ids::validate_native_session_id;
use fleet_core::session::SessionEventKind;
use serde_json::Value;

use crate::{
    ApprovalDecision, ApprovalRequest, CommandSpec, HarnessAdapter, OutputParser, ParsedOutput,
    PriorUsage, RunSpec, TailBuffer, clip_tool_input, summarize_approval,
};

const FALLBACK_LINE_CAP: usize = 12;

/// Deterministic shell harness (`/bin/sh -c <instructions>`).
#[derive(Debug, Clone, Copy)]
pub(crate) struct ScriptAdapter;

impl HarnessAdapter for ScriptAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Script
    }

    fn binary_name(&self) -> &'static str {
        "sh"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut env = BTreeMap::new();
        env.insert("FLEET_PROMPT".to_owned(), spec.prompt.clone());
        if let Some(session_id) = &spec.resume_session_id {
            env.insert("FLEET_RESUME_SESSION_ID".to_owned(), session_id.clone());
            env.insert("FLEET_RESUME_PROMPT".to_owned(), spec.prompt.clone());
        } else if let Some(ctx) = &spec.runtime_context {
            env.insert("FLEET_BRIEFING".to_owned(), ctx.clone());
        }
        if let Some(message) = &spec.message {
            env.insert("FLEET_MESSAGE".to_owned(), message.clone());
        }

        // Never execute untrusted `spec.prompt` as shell code; require standing instructions.
        let script_body = if spec.instructions.trim().is_empty() {
            "echo 'fleet script agent has empty instructions' >&2; exit 1".to_owned()
        } else {
            spec.instructions.clone()
        };
        let interactive_stdin = script_body.contains("FLEET_APPROVAL_REQUEST");
        let mut args = vec!["-c".to_owned(), script_body];
        args.extend(spec.extra_args.iter().cloned());

        CommandSpec {
            program: "/bin/sh".to_owned(),
            args,
            stdin_payload: None,
            env,
            interactive_stdin,
        }
    }

    fn build_interactive_attach(&self, _session_id: &str) -> CommandSpec {
        CommandSpec {
            program: "/bin/sh".to_owned(),
            args: Vec::new(),
            stdin_payload: None,
            env: BTreeMap::new(),
            interactive_stdin: false,
        }
    }

    fn new_parser(&self, _prior: PriorUsage) -> Box<dyn OutputParser> {
        Box::new(ScriptParser {
            tail: TailBuffer::new(FALLBACK_LINE_CAP),
            captured_session_id: false,
        })
    }

    fn format_approval_response(
        &self,
        req: &ApprovalRequest,
        decision: &ApprovalDecision,
    ) -> Option<String> {
        let payload = match decision {
            ApprovalDecision::Allow => serde_json::json!({
                "request_id": req.request_id,
                "decision": "allow",
            }),
            ApprovalDecision::Deny { reason } => serde_json::json!({
                "request_id": req.request_id,
                "decision": "deny",
                "reason": reason,
            }),
        };
        Some(format!("FLEET_APPROVAL_RESPONSE={payload}\n"))
    }
}

struct ScriptParser {
    tail: TailBuffer,
    captured_session_id: bool,
}

impl OutputParser for ScriptParser {
    fn parse_line(&mut self, line: &str) -> ParsedOutput {
        if let Some(raw) = line.strip_prefix("FLEET_APPROVAL_REQUEST=")
            && let Ok(val) = serde_json::from_str::<Value>(raw.trim())
            && let Some(request_id) = val.get("request_id").and_then(Value::as_str)
        {
            let tool_name = val
                .get("tool_name")
                .and_then(Value::as_str)
                .unwrap_or("tool")
                .to_owned();
            let tool_input = val
                .get("input")
                .cloned()
                .unwrap_or_else(|| serde_json::json!({}));
            let summary = summarize_approval(&tool_name, &tool_input);
            return ParsedOutput {
                approval_requests: vec![ApprovalRequest {
                    request_id: request_id.to_owned(),
                    tool_name,
                    tool_input,
                    summary,
                }],
                ..ParsedOutput::default()
            };
        }

        if let Some(raw) = line.strip_prefix("FLEET_TOOL=")
            && let Ok(val) = serde_json::from_str::<Value>(raw.trim())
        {
            let name = val
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or("tool")
                .to_owned();
            let id = val.get("id").and_then(Value::as_str).map(str::to_owned);
            let input = clip_tool_input(val.get("input"));
            return ParsedOutput {
                events: vec![SessionEventKind::Tool { id, name, input }],
                ..ParsedOutput::default()
            };
        }

        if line.trim() == "FLEET_COMPACT" {
            return ParsedOutput {
                events: vec![SessionEventKind::Compaction {
                    trigger: "auto".to_owned(),
                    pre_tokens: None,
                }],
                ..ParsedOutput::default()
            };
        }

        if let Some(sid) = line.strip_prefix("FLEET_SESSION_ID=") {
            let session_id = if self.captured_session_id {
                None
            } else {
                validate_native_session_id(sid.trim())
                    .ok()
                    .inspect(|_| self.captured_session_id = true)
            };
            return ParsedOutput {
                session_id,
                ..ParsedOutput::default()
            };
        }

        if let Some(summary) = line.strip_prefix("FLEET_SUMMARY=") {
            let trimmed = summary.trim().to_owned();
            let mut out = ParsedOutput {
                final_summary: Some(trimmed.clone()),
                events: vec![SessionEventKind::Result { text: trimmed }],
                turn_completed: true,
                ..ParsedOutput::default()
            };
            out.usage_delta.turns = 1;
            return out;
        }

        self.tail.push_raw(line);
        ParsedOutput {
            events: vec![SessionEventKind::Stdout {
                text: line.to_owned(),
            }],
            ..ParsedOutput::default()
        }
    }

    fn fallback_summary(&self) -> Option<String> {
        self.tail.join()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use fleet_core::agent::PermissionMode;
    use std::path::PathBuf;

    #[test]
    fn script_fresh_sets_briefing_not_resume_prompt() {
        let cmd = ScriptAdapter.build_headless(&RunSpec {
            instructions: "echo hi".to_owned(),
            prompt: "user hello".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: None,
            runtime_context: Some("briefing text".to_owned()),
            message: Some("user hello".to_owned()),
        });
        assert_eq!(cmd.args, vec!["-c", "echo hi"]);
        assert!(!cmd.interactive_stdin);
        assert_eq!(
            cmd.env.get("FLEET_BRIEFING").map(String::as_str),
            Some("briefing text")
        );
        assert_eq!(
            cmd.env.get("FLEET_PROMPT").map(String::as_str),
            Some("user hello")
        );
        assert!(!cmd.env.contains_key("FLEET_RESUME_PROMPT"));
        assert_eq!(
            cmd.env.get("FLEET_MESSAGE").map(String::as_str),
            Some("user hello")
        );
    }

    #[test]
    fn script_never_executes_prompt_when_instructions_empty() {
        let cmd = ScriptAdapter.build_headless(&RunSpec {
            instructions: "   ".to_owned(),
            prompt: "rm -rf /tmp/pwned".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: None,
            runtime_context: None,
            message: None,
        });
        assert!(!cmd.args[1].contains("rm -rf"));
        assert!(cmd.args[1].contains("exit 1"));
    }

    #[test]
    fn script_parses_approval_request_and_enables_interactive_stdin() {
        let cmd = ScriptAdapter.build_headless(&RunSpec {
            instructions: "echo 'FLEET_APPROVAL_REQUEST={\"request_id\":\"r1\",\"tool_name\":\"Bash\",\"input\":{\"command\":\"ls\"}}'\nread line".to_owned(),
            prompt: "go".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::WorkspaceWrite,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: None,
            runtime_context: None,
            message: None,
        });
        assert!(cmd.interactive_stdin);

        let mut parser = ScriptAdapter.new_parser(PriorUsage::default());
        let parsed = parser.parse_line(
            r#"FLEET_APPROVAL_REQUEST={"request_id":"r1","tool_name":"Bash","input":{"command":"ls"}}"#,
        );
        assert_eq!(parsed.approval_requests.len(), 1);
        let req = &parsed.approval_requests[0];
        let resp = ScriptAdapter
            .format_approval_response(req, &ApprovalDecision::Allow)
            .unwrap();
        assert!(resp.starts_with("FLEET_APPROVAL_RESPONSE="));
        assert!(resp.contains("\"allow\""));
    }
}
