use std::collections::BTreeMap;
use std::path::Path;

use serde_json::Value;

use crate::domain::{HarnessKind, PermissionMode};

use super::{CommandSpec, HarnessAdapter, ParsedLine, RunSpec, UsageAccounting, combine_prompt};

#[derive(Debug, Clone, Copy)]
pub struct AgyAdapter;

impl HarnessAdapter for AgyAdapter {
    fn kind(&self) -> HarnessKind {
        HarnessKind::Agy
    }

    fn binary_name(&self) -> &'static str {
        "agy"
    }

    fn build_headless(&self, spec: &RunSpec) -> CommandSpec {
        // In agy, `--print` takes the prompt as its own flag value (`--print <prompt>`).
        let mut args = vec!["--output-format".to_owned(), "stream-json".to_owned()];

        if let Some(session_id) = &spec.resume_session_id {
            args.push("--conversation".to_owned());
            args.push(session_id.clone());
        }

        if let Some(model) = &spec.model {
            args.push("--model".to_owned());
            args.push(model.clone());
        }

        if let Some(effort) = &spec.effort {
            args.push("--effort".to_owned());
            args.push(effort.clone());
        }

        match spec.permissions {
            PermissionMode::ReadOnly => {
                // Note: `--mode plan` triggers the /plan artifact workflow, so use `--sandbox` alone.
                args.push("--sandbox".to_owned());
            }
            PermissionMode::WorkspaceWrite => {
                args.push("--mode".to_owned());
                args.push("accept-edits".to_owned());
                args.push("--dangerously-skip-permissions".to_owned());
            }
            PermissionMode::FullAccess => {
                args.push("--mode".to_owned());
                args.push("auto".to_owned());
                args.push("--dangerously-skip-permissions".to_owned());
            }
        }

        args.extend(spec.extra_args.iter().cloned());
        args.push("--print".to_owned());
        args.push(combine_prompt(spec));

        CommandSpec {
            program: self.binary_name().to_owned(),
            args,
            stdin_payload: None,
            env: BTreeMap::new(),
        }
    }

    fn build_interactive_attach(&self, session_id: &str, _workdir: &Path) -> CommandSpec {
        CommandSpec {
            program: self.binary_name().to_owned(),
            args: vec!["--conversation".to_owned(), session_id.to_owned()],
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
        let event = val
            .get("event")
            .or_else(|| val.get("type"))
            .and_then(Value::as_str)
            .unwrap_or("json");
        out.event_kind = Some(event.to_owned());

        if let Some(cid) = val.get("conversation_id").and_then(Value::as_str) {
            out.session_id = Some(cid.to_owned());
        }

        match event {
            "init" => {}
            "step_update" => {
                if let Some(step) = val.get("step_update") {
                    if let Some(cid) = step.get("conversation_id").and_then(Value::as_str) {
                        out.session_id = Some(cid.to_owned());
                    }
                    let step_type = step.get("step_type").and_then(Value::as_str).unwrap_or("");
                    let state = step.get("state").and_then(Value::as_str).unwrap_or("");
                    if step_type == "tool"
                        && state == "ACTIVE"
                        && let Some(tool) = step.get("tool_name").and_then(Value::as_str)
                    {
                        out.event_kind = Some("tool".to_owned());
                        out.text = Some(format!("[tool: {tool}]"));
                    } else if step_type == "agent_response"
                        && let Some(delta) = step.get("text_delta").and_then(Value::as_str)
                    {
                        out.event_kind = Some("assistant_delta".to_owned());
                        out.text = Some(delta.to_owned());
                        out.is_stream_delta = true;
                    }
                }
            }
            "result" => {
                // agy reports cumulative conversation usage & num_turns in `result`.
                out.usage_accounting = UsageAccounting::Cumulative;
                if let Some(res) = val.get("result") {
                    if let Some(cid) = res.get("conversation_id").and_then(Value::as_str) {
                        out.session_id = Some(cid.to_owned());
                    }
                    if let Some(resp) = res.get("response").and_then(Value::as_str) {
                        let trimmed = resp.trim();
                        out.text = Some(trimmed.to_owned());
                        out.final_summary = Some(trimmed.to_owned());
                    }
                    if let Some(turns) = res.get("num_turns").and_then(Value::as_i64) {
                        out.turns = turns;
                    }
                    if let Some(usage) = res.get("usage") {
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
            }
            _ => {}
        }

        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;

    #[test]
    fn builds_valid_agy_print_flag_order() {
        let adapter = AgyAdapter;
        let spec = RunSpec {
            prompt: "hello".to_owned(),
            workdir: PathBuf::from("/tmp"),
            model: None,
            effort: None,
            permissions: PermissionMode::ReadOnly,
            max_budget_usd: None,
            extra_args: Vec::new(),
            resume_session_id: Some("conv-1".to_owned()),
            runtime_context: None,
            message: None,
        };
        let cmd = adapter.build_headless(&spec);
        let print_pos = cmd.args.iter().position(|a| a == "--print").unwrap();
        assert_eq!(cmd.args.get(print_pos + 1).map(String::as_str), Some("hello"));
        assert!(!cmd.args.contains(&"plan".to_owned()));
        assert!(cmd.args.contains(&"--sandbox".to_owned()));
    }

    #[test]
    fn parses_real_agy_stream_json_events() {
        let adapter = AgyAdapter;
        let init = r#"{"event":"init","conversation_id":"a45e82a3-f27c-4461-813f-64158cc27b1f","init":{"cwd":"/tmp"}}"#;
        let p_init = adapter.parse_stdout_line(init);
        assert_eq!(
            p_init.session_id.as_deref(),
            Some("a45e82a3-f27c-4461-813f-64158cc27b1f")
        );

        let tool = r#"{"event":"step_update","step_update":{"conversation_id":"a45e82a3-f27c-4461-813f-64158cc27b1f","step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"write_file"}}"#;
        let p_tool = adapter.parse_stdout_line(tool);
        assert_eq!(p_tool.text.as_deref(), Some("[tool: write_file]"));
        assert!(!p_tool.is_stream_delta);

        let delta = r#"{"event":"step_update","step_update":{"conversation_id":"a45e82a3-f27c-4461-813f-64158cc27b1f","step_index":7,"state":"ACTIVE","step_type":"agent_response","text_delta":"RESUMED"}}"#;
        let p_delta = adapter.parse_stdout_line(delta);
        assert!(p_delta.is_stream_delta);
        assert_eq!(p_delta.text.as_deref(), Some("RESUMED"));

        let res = r#"{"event":"result","result":{"conversation_id":"a45e82a3-f27c-4461-813f-64158cc27b1f","status":"SUCCESS","response":"RESUMED\n","duration_seconds":53.91146,"num_turns":2,"usage":{"input_tokens":28897,"output_tokens":2765,"thinking_tokens":2479,"cache_read_tokens":11284,"total_tokens":31662}}}"#;
        let p_res = adapter.parse_stdout_line(res);
        assert_eq!(p_res.final_summary.as_deref(), Some("RESUMED"));
        assert_eq!(p_res.turns, 2);
        assert_eq!(p_res.input_tokens, 28_897);
        assert_eq!(p_res.output_tokens, 2_765);
        assert_eq!(p_res.usage_accounting, UsageAccounting::Cumulative);
    }
}
