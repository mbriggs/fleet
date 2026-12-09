use std::collections::BTreeMap;

use fleet_core::agent::{HarnessKind, PermissionMode};
use fleet_core::ids::{clip_chars, validate_native_session_id};
use fleet_core::session::SessionEventKind;
use serde_json::Value;

use crate::{
    ApprovalDecision, ApprovalRequest, CommandSpec, HarnessAdapter, OutputParser, ParsedOutput,
    PriorUsage, RunSpec, TailBuffer, clip_tool_input, encode_stream_json_user_prompt,
    filter_extra_args, plain_stdout, summarize_approval,
};

const TOOL_RESULT_MAX_CHARS: usize = 2_000;
const FALLBACK_LINE_CAP: usize = 12;

#[derive(Debug, Clone, Copy)]
pub(crate) struct ClaudeAdapter;

impl HarnessAdapter for ClaudeAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Claude
    }

    fn binary_name(&self) -> &'static str {
        "claude"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        let mut args = vec![
            "-p".to_owned(),
            "--output-format".to_owned(),
            "stream-json".to_owned(),
            "--verbose".to_owned(),
        ];

        if let Some(session_id) = &spec.resume_session_id
            && let Ok(valid_id) = validate_native_session_id(session_id)
        {
            args.push("--resume".to_owned());
            args.push(valid_id);
        } else if let Some(ctx) = &spec.runtime_context
            && !ctx.trim().is_empty()
        {
            args.push("--append-system-prompt".to_owned());
            args.push(ctx.clone());
        }

        if let Some(model) = &spec.model {
            args.push("--model".to_owned());
            args.push(model.clone());
        }

        if let Some(effort) = &spec.effort {
            args.push("--effort".to_owned());
            args.push(effort.clone());
        }

        if let Some(budget) = spec.max_budget_usd
            && budget.is_finite()
            && budget > 0.0
        {
            args.push("--max-budget-usd".to_owned());
            args.push(format!("{budget:.2}"));
        }

        // Apply filtered extra_args BEFORE authoritative permission flags so extra_args
        // cannot override Fleet's permission mode.
        args.extend(filter_extra_args(&spec.extra_args, spec.permissions));

        let (stdin_payload, interactive_stdin) = match spec.permissions {
            PermissionMode::ReadOnly => {
                args.push("--tools".to_owned());
                args.push("Read,Glob,Grep".to_owned());
                args.push("--permission-mode".to_owned());
                args.push("plan".to_owned());
                (Some(spec.prompt.clone()), false)
            }
            PermissionMode::WorkspaceWrite => {
                // Auto mode with bidirectional stdio approval forwarding into Fleet's Decision Gate.
                args.push("--input-format".to_owned());
                args.push("stream-json".to_owned());
                args.push("--permission-mode".to_owned());
                args.push("auto".to_owned());
                args.push("--permission-prompt-tool".to_owned());
                args.push("stdio".to_owned());
                (Some(encode_stream_json_user_prompt(&spec.prompt)), true)
            }
            PermissionMode::FullAccess => {
                args.push("--dangerously-skip-permissions".to_owned());
                (Some(spec.prompt.clone()), false)
            }
        };

        // Claude-specific env stays inside the Claude adapter (never leaked to Runner).
        let mut env = BTreeMap::new();
        env.insert("CLAUDE_CODE_DISABLE_AUTO_MEMORY".to_owned(), "1".to_owned());

        // Pass prompt via stdin to avoid ARG_MAX limits, flag injection, and `ps` exposure.
        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload,
            env,
            interactive_stdin,
        }
    }

    fn build_interactive_attach(&self, session_id: &str) -> CommandSpec {
        let mut args = Vec::new();
        if let Ok(valid) = validate_native_session_id(session_id) {
            args.push("--resume".to_owned());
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
        Box::new(ClaudeParser {
            prior_cost_usd: prior.cost_usd,
            tail: TailBuffer::new(FALLBACK_LINE_CAP),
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

struct ClaudeParser {
    prior_cost_usd: f64,
    tail: TailBuffer,
    captured_session_id: bool,
}

impl OutputParser for ClaudeParser {
    fn parse_line(&mut self, line: &str) -> ParsedOutput {
        let Ok(val) = serde_json::from_str::<Value>(line) else {
            self.tail.push_trimmed(line);
            return plain_stdout(line);
        };

        let session_id = if self.captured_session_id {
            None
        } else {
            val.get("session_id")
                .and_then(Value::as_str)
                .and_then(|raw| validate_native_session_id(raw).ok())
                .inspect(|_| self.captured_session_id = true)
        };

        let mut out = ParsedOutput {
            session_id,
            ..ParsedOutput::default()
        };

        match val.get("type").and_then(Value::as_str).unwrap_or("") {
            "assistant" => self.parse_assistant(&val, &mut out),
            "user" => parse_user_tool_results(&val, &mut out),
            "system" => parse_system_event(&val, &mut out),
            "result" => self.parse_result(&val, &mut out),
            "control_request" => parse_control_request(&val, &mut out),
            _ => {}
        }

        out
    }

    fn fallback_summary(&self) -> Option<String> {
        self.tail.join()
    }
}

impl ClaudeParser {
    fn parse_assistant(&mut self, val: &Value, out: &mut ParsedOutput) {
        let Some(content) = val
            .get("message")
            .and_then(|m| m.get("content"))
            .and_then(Value::as_array)
        else {
            return;
        };

        for item in content {
            match item.get("type").and_then(Value::as_str) {
                Some("text") => {
                    if let Some(text) = item.get("text").and_then(Value::as_str)
                        && !text.trim().is_empty()
                    {
                        self.tail.push_trimmed(text);
                        out.events.push(SessionEventKind::Assistant {
                            text: text.to_owned(),
                        });
                    }
                }
                Some("tool_use") => {
                    let name = item
                        .get("name")
                        .and_then(Value::as_str)
                        .unwrap_or("tool")
                        .to_owned();
                    let id = item.get("id").and_then(Value::as_str).map(str::to_owned);
                    let input = clip_tool_input(item.get("input"));
                    out.events.push(SessionEventKind::Tool { id, name, input });
                }
                _ => {}
            }
        }
    }

    fn parse_result(&mut self, val: &Value, out: &mut ParsedOutput) {
        out.turn_completed = true;
        if let Some(result) = val.get("result").and_then(Value::as_str) {
            let trimmed = result.trim();
            if !trimmed.is_empty() {
                out.final_summary = Some(trimmed.to_owned());
                out.events.push(SessionEventKind::Result {
                    text: trimmed.to_owned(),
                });
            }
        }

        let delta_cost = val
            .get("model_usage_since_last_result")
            .and_then(Value::as_object)
            .map(|models| {
                models
                    .values()
                    .filter_map(|m| m.get("costUSD").and_then(Value::as_f64))
                    .filter(|c| c.is_finite() && *c >= 0.0)
                    .sum::<f64>()
            });

        if let Some(c) = delta_cost
            && c.is_finite()
            && c >= 0.0
        {
            out.usage_delta.cost_usd = Some(c);
            self.prior_cost_usd += c;
        } else if let Some(total) = val.get("total_cost_usd").and_then(Value::as_f64)
            && total.is_finite()
            && total >= 0.0
        {
            let delta = (total - self.prior_cost_usd).max(0.0);
            out.usage_delta.cost_usd = Some(delta);
            self.prior_cost_usd = self.prior_cost_usd.max(total);
        }

        if let Some(turns) = val.get("num_turns").and_then(Value::as_i64) {
            out.usage_delta.turns = turns.max(0);
        }

        if let Some(usage) = val.get("usage") {
            let base_in = usage
                .get("input_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0);
            let cache_create = usage
                .get("cache_creation_input_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0);
            let cache_read = usage
                .get("cache_read_input_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0);
            out.usage_delta.input_tokens = base_in
                .saturating_add(cache_create)
                .saturating_add(cache_read);
            out.usage_delta.output_tokens = usage
                .get("output_tokens")
                .and_then(Value::as_i64)
                .unwrap_or(0)
                .max(0);
        }
    }
}

fn parse_control_request(val: &Value, out: &mut ParsedOutput) {
    let Some(request_id) = val.get("request_id").and_then(Value::as_str) else {
        return;
    };
    let Some(req) = val.get("request") else {
        return;
    };
    if req.get("subtype").and_then(Value::as_str) != Some("can_use_tool") {
        return;
    }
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

fn parse_user_tool_results(val: &Value, out: &mut ParsedOutput) {
    let Some(content) = val
        .get("message")
        .and_then(|m| m.get("content"))
        .and_then(Value::as_array)
    else {
        return;
    };

    for item in content {
        if item.get("type").and_then(Value::as_str) != Some("tool_result") {
            continue;
        }
        let body = tool_result_text(item.get("content"));
        let chars = body.chars().count();
        let excerpt = clip_chars(&body, TOOL_RESULT_MAX_CHARS);
        out.events.push(SessionEventKind::ToolResult {
            tool_use_id: item
                .get("tool_use_id")
                .and_then(Value::as_str)
                .map(str::to_owned),
            text: excerpt,
            is_error: item
                .get("is_error")
                .and_then(Value::as_bool)
                .unwrap_or(false),
            chars,
        });
    }
}

fn parse_system_event(val: &Value, out: &mut ParsedOutput) {
    if val.get("subtype").and_then(Value::as_str) != Some("compact_boundary") {
        return;
    }
    let meta = val
        .get("compact_metadata")
        .or_else(|| val.get("compactMetadata"));
    let trigger = meta
        .and_then(|m| m.get("trigger"))
        .and_then(Value::as_str)
        .unwrap_or("auto")
        .to_owned();
    let pre_tokens = meta
        .and_then(|m| m.get("pre_tokens").or_else(|| m.get("preTokens")))
        .and_then(Value::as_i64);
    out.events.push(SessionEventKind::Compaction {
        trigger,
        pre_tokens,
    });
}

fn tool_result_text(content: Option<&Value>) -> String {
    match content {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Array(parts)) => parts
            .iter()
            .filter_map(|p| p.get("text").and_then(Value::as_str))
            .collect::<Vec<_>>()
            .join("\n"),
        _ => String::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn claude_passes_prompt_on_stdin_and_sets_auto_memory_env() {
        let cmd = ClaudeAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "-dangerous-leading-dash".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: Some("sonnet".to_owned()),
            effort: None,
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: Some(2.5),
            extra_args: vec![
                "--dangerously-skip-permissions".to_owned(),
                "--permission-mode".to_owned(),
                "bypassPermissions".to_owned(),
            ],
            resume_session_id: None,
            runtime_context: Some("briefing".to_owned()),
            message: None,
        });
        assert_eq!(
            cmd.stdin_payload.as_deref(),
            Some("-dangerous-leading-dash")
        );
        assert!(!cmd.interactive_stdin);
        assert!(!cmd.args.contains(&"-dangerous-leading-dash".to_owned()));
        assert!(
            !cmd.args
                .contains(&"--dangerously-skip-permissions".to_owned())
        );
        assert!(!cmd.args.contains(&"bypassPermissions".to_owned()));
        assert_eq!(
            cmd.env
                .get("CLAUDE_CODE_DISABLE_AUTO_MEMORY")
                .map(String::as_str),
            Some("1")
        );
        assert!(cmd.args.contains(&"Read,Glob,Grep".to_owned()));
    }

    #[test]
    fn claude_workspace_write_uses_auto_mode_and_stdio_approvals() {
        let cmd = ClaudeAdapter.build_headless(&RunSpec {
            instructions: String::new(),
            prompt: "fix tests".to_owned(),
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
        assert!(cmd.interactive_stdin);
        assert!(cmd.args.contains(&"--permission-mode".to_owned()));
        assert!(cmd.args.contains(&"auto".to_owned()));
        assert!(cmd.args.contains(&"--permission-prompt-tool".to_owned()));
        assert!(cmd.args.contains(&"stdio".to_owned()));
        assert!(
            !cmd.args
                .contains(&"--dangerously-skip-permissions".to_owned())
        );
        let stdin: Value = serde_json::from_str(cmd.stdin_payload.as_deref().unwrap()).unwrap();
        assert_eq!(stdin["type"], "user");
        assert_eq!(stdin["message"]["content"], "fix tests");
    }

    #[test]
    fn claude_parses_control_request_and_formats_control_response() {
        let mut parser = ClaudeAdapter.new_parser(PriorUsage::default());
        let line = r#"{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"git push"}}}"#;
        let parsed = parser.parse_line(line);
        assert_eq!(parsed.approval_requests.len(), 1);
        let req = &parsed.approval_requests[0];
        assert_eq!(req.request_id, "req-1");
        assert_eq!(req.tool_name, "Bash");
        assert!(req.summary.contains("git push"));

        let allow = ClaudeAdapter
            .format_approval_response(req, &ApprovalDecision::Allow)
            .unwrap();
        let allow_val: Value = serde_json::from_str(&allow).unwrap();
        assert_eq!(allow_val["type"], "control_response");
        assert_eq!(allow_val["response"]["request_id"], "req-1");
        assert_eq!(allow_val["response"]["response"]["behavior"], "allow");

        let deny = ClaudeAdapter
            .format_approval_response(
                req,
                &ApprovalDecision::Deny {
                    reason: "nope".to_owned(),
                },
            )
            .unwrap();
        let deny_val: Value = serde_json::from_str(&deny).unwrap();
        assert_eq!(deny_val["response"]["response"]["behavior"], "deny");
        assert_eq!(deny_val["response"]["response"]["message"], "nope");
    }

    #[test]
    fn claude_parser_avoids_double_counting_cumulative_total_cost() {
        let mut parser = ClaudeAdapter.new_parser(PriorUsage {
            cost_usd: 0.20,
            ..PriorUsage::default()
        });
        let line = r#"{"type":"result","session_id":"s1","result":"DONE","total_cost_usd":0.25,"num_turns":1,"usage":{"input_tokens":10,"output_tokens":5}}"#;
        let parsed = parser.parse_line(line);
        let cost = parsed.usage_delta.cost_usd.unwrap();
        assert!((cost - 0.05).abs() < 1e-9);
        assert_eq!(parsed.final_summary.as_deref(), Some("DONE"));
        assert!(parsed.turn_completed);
    }

    #[test]
    fn claude_parses_tools_results_and_compaction() {
        let mut parser = ClaudeAdapter.new_parser(PriorUsage::default());
        let call = r#"{"type":"assistant","message":{"content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]},"session_id":"s1"}"#;
        let p = parser.parse_line(call);
        assert_eq!(p.events.len(), 2);
        assert!(
            matches!(&p.events[0], SessionEventKind::Assistant { text } if text == "Checking.")
        );
        assert!(matches!(&p.events[1], SessionEventKind::Tool { name, .. } if name == "Bash"));

        let res = r#"{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok","is_error":false}]}}"#;
        let r = parser.parse_line(res);
        assert!(
            matches!(&r.events[0], SessionEventKind::ToolResult { text, is_error: false, .. } if text == "ok")
        );

        let compact = r#"{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":120000}}"#;
        let c = parser.parse_line(compact);
        assert!(matches!(
            &c.events[0],
            SessionEventKind::Compaction {
                pre_tokens: Some(120_000),
                ..
            }
        ));
    }
}
