use std::collections::BTreeMap;

use fleet_core::agent::{HarnessKind, PermissionMode};
use fleet_core::ids::validate_native_session_id;
use fleet_core::session::SessionEventKind;
use serde_json::Value;

use crate::{
    ApprovalDecision, ApprovalRequest, CommandSpec, HarnessAdapter, OutputParser, ParsedOutput,
    PriorUsage, RunSpec, clip_tool_input, combine_prompt, encode_stream_json_user_prompt,
    filter_extra_args, plain_stdout, summarize_approval,
};

const MAX_STREAMED_TEXT_BYTES: usize = 64 * 1024;

#[derive(Debug, Clone, Copy)]
pub(crate) struct AgyAdapter;

impl HarnessAdapter for AgyAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Agy
    }

    fn binary_name(&self) -> &'static str {
        "agy"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut args = vec![
            "--output-format".to_owned(),
            "stream-json".to_owned(),
            "--input-format".to_owned(),
            "stream-json".to_owned(),
        ];

        if let Some(session_id) = &spec.resume_session_id
            && let Ok(valid_id) = validate_native_session_id(session_id)
        {
            args.push("--conversation".to_owned());
            args.push(valid_id);
        }

        if let Some(model) = &spec.model {
            args.push("--model".to_owned());
            args.push(model.clone());
        }

        if let Some(effort) = &spec.effort {
            args.push("--effort".to_owned());
            args.push(effort.clone());
        }

        // Filtered extra_args go BEFORE authoritative permission flags.
        args.extend(filter_extra_args(&spec.extra_args, spec.permissions));

        let interactive_stdin = match spec.permissions {
            PermissionMode::ReadOnly => {
                args.push("--sandbox".to_owned());
                args.push("--mode".to_owned());
                args.push("plan".to_owned());
                false
            }
            PermissionMode::WorkspaceWrite => {
                // Auto mode without --dangerously-skip-permissions; interactive stdin remains
                // open for bidirectional approval forwarding when the harness prompts.
                args.push("--mode".to_owned());
                args.push("auto".to_owned());
                true
            }
            PermissionMode::FullAccess => {
                args.push("--mode".to_owned());
                args.push("auto".to_owned());
                args.push("--dangerously-skip-permissions".to_owned());
                false
            }
        };

        // Pass the prompt via NDJSON stdin rather than argv to avoid `ps` exposure,
        // `ARG_MAX` limits, and leading-dash option injection.
        let stdin_payload = Some(encode_stream_json_user_prompt(&combine_prompt(spec)));

        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload,
            env: BTreeMap::new(),
            interactive_stdin,
        }
    }

    fn build_interactive_attach(&self, session_id: &str) -> CommandSpec {
        let mut args = Vec::new();
        if let Ok(valid) = validate_native_session_id(session_id) {
            args.push("--conversation".to_owned());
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

    fn new_parser(&self, prior: PriorUsage) -> Box<dyn OutputParser> {
        Box::new(AgyParser {
            seen_input: prior.input_tokens,
            seen_output: prior.output_tokens,
            seen_turns: prior.turns,
            streamed_text: String::new(),
            captured_session_id: false,
        })
    }

    fn format_approval_response(
        &self,
        req: &ApprovalRequest,
        decision: &ApprovalDecision,
    ) -> Option<String> {
        let inner = match decision {
            ApprovalDecision::Allow => serde_json::json!({
                "behavior": "allow",
                "updatedInput": req.tool_input,
            }),
            ApprovalDecision::Deny { reason } => serde_json::json!({
                "behavior": "deny",
                "message": reason,
            }),
        };
        let payload = serde_json::json!({
            "type": "control_response",
            "response": {
                "subtype": "success",
                "request_id": req.request_id,
                "response": inner,
            }
        });
        Some(format!("{payload}\n"))
    }
}

/// Stateful Agy parser: normalizes cumulative `result` usage into deltas and buffers
/// streamed assistant text so parked/interrupted runs keep a summary.
struct AgyParser {
    seen_input: i64,
    seen_output: i64,
    seen_turns: i64,
    streamed_text: String,
    captured_session_id: bool,
}

impl OutputParser for AgyParser {
    fn parse_line(&mut self, line: &str) -> ParsedOutput {
        let Ok(val) = serde_json::from_str::<Value>(line) else {
            return plain_stdout(line);
        };

        let mut out = ParsedOutput::default();
        if let Some(cid) = val.get("conversation_id").and_then(Value::as_str) {
            self.capture_session_id(cid, &mut out);
        }

        let event = val
            .get("event")
            .or_else(|| val.get("type"))
            .and_then(Value::as_str)
            .unwrap_or("");

        match event {
            "step_update" => self.parse_step_update(&val, &mut out),
            "result" => self.parse_result(&val, &mut out),
            "control_request" | "permission_request" => parse_approval_request(&val, &mut out),
            _ => {}
        }

        out
    }

    fn fallback_summary(&self) -> Option<String> {
        let trimmed = self.streamed_text.trim();
        (!trimmed.is_empty()).then(|| trimmed.to_owned())
    }
}

impl AgyParser {
    fn capture_session_id(&mut self, raw: &str, out: &mut ParsedOutput) {
        if !self.captured_session_id
            && let Ok(valid) = validate_native_session_id(raw)
        {
            self.captured_session_id = true;
            out.session_id = Some(valid);
        }
    }

    fn parse_step_update(&mut self, val: &Value, out: &mut ParsedOutput) {
        let Some(step) = val.get("step_update") else {
            return;
        };
        if let Some(cid) = step.get("conversation_id").and_then(Value::as_str) {
            self.capture_session_id(cid, out);
        }
        let step_type = step.get("step_type").and_then(Value::as_str).unwrap_or("");
        let state = step.get("state").and_then(Value::as_str).unwrap_or("");

        if step_type == "tool"
            && state == "ACTIVE"
            && let Some(tool) = step.get("tool_name").and_then(Value::as_str)
        {
            out.events.push(SessionEventKind::Tool {
                id: step
                    .get("step_index")
                    .and_then(Value::as_i64)
                    .map(|n| n.to_string()),
                name: tool.to_owned(),
                input: clip_tool_input(step.get("input")),
            });
        } else if step_type == "agent_response"
            && let Some(delta) = step.get("text_delta").and_then(Value::as_str)
        {
            if self.streamed_text.len() < MAX_STREAMED_TEXT_BYTES {
                let remaining = MAX_STREAMED_TEXT_BYTES - self.streamed_text.len();
                let mut take_end = delta.len().min(remaining);
                while take_end > 0 && !delta.is_char_boundary(take_end) {
                    take_end -= 1;
                }
                self.streamed_text.push_str(&delta[..take_end]);
            }
            out.events.push(SessionEventKind::AssistantDelta {
                text: delta.to_owned(),
            });
        }
    }

    fn parse_result(&mut self, val: &Value, out: &mut ParsedOutput) {
        out.turn_completed = true;
        let Some(res) = val.get("result") else {
            return;
        };
        if let Some(cid) = res.get("conversation_id").and_then(Value::as_str) {
            self.capture_session_id(cid, out);
        }
        if let Some(resp) = res.get("response").and_then(Value::as_str) {
            let trimmed = resp.trim();
            if !trimmed.is_empty() {
                out.final_summary = Some(trimmed.to_owned());
                out.events.push(SessionEventKind::Result {
                    text: trimmed.to_owned(),
                });
            }
        }
        if let Some(cum_turns) = res.get("num_turns").and_then(Value::as_i64) {
            let cum_turns = cum_turns.max(0);
            let delta = (cum_turns - self.seen_turns).max(0);
            out.usage_delta.turns = delta;
            self.seen_turns = self.seen_turns.max(cum_turns);
        }
        if let Some(usage) = res.get("usage") {
            let cum_in = usage
                .get("input_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0);
            let cum_out = usage
                .get("output_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0)
                .saturating_add(
                    usage
                        .get("thinking_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0)
                        .max(0),
                );
            out.usage_delta.input_tokens = (cum_in - self.seen_input).max(0);
            out.usage_delta.output_tokens = (cum_out - self.seen_output).max(0);
            self.seen_input = self.seen_input.max(cum_in);
            self.seen_output = self.seen_output.max(cum_out);
        }
    }
}

fn parse_approval_request(val: &Value, out: &mut ParsedOutput) {
    let Some(request_id) = val
        .get("request_id")
        .or_else(|| val.get("id"))
        .and_then(Value::as_str)
    else {
        return;
    };
    let req = val.get("request").unwrap_or(val);
    let tool_name = req
        .get("tool_name")
        .or_else(|| req.get("toolName"))
        .and_then(Value::as_str)
        .unwrap_or("tool")
        .to_owned();
    let tool_input = req
        .get("input")
        .or_else(|| req.get("tool_input"))
        .cloned()
        .unwrap_or_else(|| serde_json::json!({}));
    let summary = summarize_approval(&tool_name, &tool_input);
    out.approval_requests.push(ApprovalRequest {
        request_id: request_id.to_owned(),
        tool_name,
        tool_input,
        summary,
    });
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;

    use super::*;

    #[test]
    fn agy_build_headless_enforces_sandbox_in_readonly_and_auto_in_workspace_write() {
        let ro = AgyAdapter.build_headless(&RunSpec {
            instructions: "be safe".to_owned(),
            prompt: "-leading-dash-prompt".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: Some("pro".to_owned()),
            effort: Some("high".to_owned()),
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: None,
            extra_args: vec![
                "--flag".to_owned(),
                "--dangerously-skip-permissions".to_owned(),
            ],
            resume_session_id: Some("conv-42".to_owned()),
            runtime_context: None,
            message: None,
        });
        assert!(ro.args.contains(&"--sandbox".to_owned()));
        assert!(ro.args.contains(&"plan".to_owned()));
        assert!(
            !ro.args
                .contains(&"--dangerously-skip-permissions".to_owned())
        );
        assert!(!ro.args.contains(&"-leading-dash-prompt".to_owned()));
        assert!(ro.args.contains(&"--conversation".to_owned()));
        assert!(ro.args.contains(&"conv-42".to_owned()));
        assert!(ro.stdin_payload.is_some());
        assert!(!ro.interactive_stdin);

        let ww = AgyAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "edit".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::WorkspaceWrite,
            max_budget_usd: None,
            extra_args: vec!["--dangerously-skip-permissions".to_owned()],
            resume_session_id: None,
            runtime_context: None,
            message: None,
        });
        assert!(ww.args.contains(&"auto".to_owned()));
        assert!(
            !ww.args
                .contains(&"--dangerously-skip-permissions".to_owned())
        );
        assert!(ww.interactive_stdin);

        let full = AgyAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "ship".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::FullAccess,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: None,
            runtime_context: None,
            message: None,
        });
        assert!(full.args.contains(&"auto".to_owned()));
        assert!(
            full.args
                .contains(&"--dangerously-skip-permissions".to_owned())
        );
    }

    #[test]
    fn agy_normalizes_cumulative_usage_to_deltas_and_preserves_streamed_fallback() {
        let mut parser = AgyAdapter.new_parser(PriorUsage {
            input_tokens: 10_000,
            output_tokens: 1_000,
            cost_usd: 0.0,
            turns: 1,
        });

        let delta = parser.parse_line(
            r#"{"event":"step_update","step_update":{"conversation_id":"c1","step_type":"agent_response","state":"ACTIVE","text_delta":"Working on it"}}"#,
        );
        assert!(
            matches!(&delta.events[0], SessionEventKind::AssistantDelta { text } if text == "Working on it")
        );
        assert_eq!(parser.fallback_summary().as_deref(), Some("Working on it"));

        let res = parser.parse_line(
            r#"{"event":"result","result":{"conversation_id":"c1","response":"Done","num_turns":2,"usage":{"input_tokens":15000,"output_tokens":1200,"thinking_tokens":300}}}"#,
        );
        assert_eq!(res.usage_delta.turns, 1);
        assert_eq!(res.usage_delta.input_tokens, 5_000);
        assert_eq!(res.usage_delta.output_tokens, 500);
        assert!(res.turn_completed);
    }
}
