use std::collections::BTreeMap;
use std::path::Path;

use serde_json::Value;

use crate::domain::{HarnessKind, PermissionMode};

use super::{CommandSpec, ConversationItem, HarnessAdapter, ParsedLine, RunSpec, UsageAccounting};

const TOOL_RESULT_MAX_CHARS: usize = 2_000;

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

fn clip_chars(s: &str, max: usize) -> String {
    if s.chars().count() <= max {
        return s.to_owned();
    }
    let mut out: String = s.chars().take(max).collect();
    out.push('…');
    out
}

#[derive(Debug, Clone, Copy)]
pub struct ClaudeAdapter;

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

        if let Some(session_id) = &spec.resume_session_id {
            args.push("--resume".to_owned());
            args.push(session_id.clone());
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

        if let Some(budget) = spec.max_budget_usd {
            args.push("--max-budget-usd".to_owned());
            args.push(format!("{budget:.2}"));
        }

        match spec.permissions {
            PermissionMode::ReadOnly => {
                args.push("--tools".to_owned());
                args.push("Read,Glob,Grep,Bash".to_owned());
                args.push("--permission-mode".to_owned());
                args.push("plan".to_owned());
            }
            PermissionMode::WorkspaceWrite | PermissionMode::FullAccess => {
                args.push("--dangerously-skip-permissions".to_owned());
            }
        }

        args.extend(spec.extra_args.iter().cloned());
        args.push(spec.prompt.clone());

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
            args: vec!["--resume".to_owned(), session_id.to_owned()],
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
        if let Some(sid) = val.get("session_id").and_then(Value::as_str) {
            out.session_id = Some(sid.to_owned());
        }

        let msg_type = val.get("type").and_then(Value::as_str).unwrap_or("json");
        out.event_kind = Some(msg_type.to_owned());

        match msg_type {
            "assistant" => {
                if let Some(content) = val
                    .get("message")
                    .and_then(|m| m.get("content"))
                    .and_then(Value::as_array)
                {
                    let mut chunks = Vec::new();
                    for item in content {
                        match item.get("type").and_then(Value::as_str) {
                            Some("text") => {
                                if let Some(t) = item.get("text").and_then(Value::as_str)
                                    && !t.trim().is_empty()
                                {
                                    chunks.push(t.to_owned());
                                    out.items.push(ConversationItem {
                                        kind: "assistant".to_owned(),
                                        text: Some(t.to_owned()),
                                        payload: None,
                                    });
                                }
                            }
                            Some("tool_use") => {
                                let name = item.get("name").and_then(Value::as_str).unwrap_or("tool");
                                chunks.push(format!("[tool: {name}]"));
                                out.items.push(ConversationItem {
                                    kind: "tool".to_owned(),
                                    text: Some(name.to_owned()),
                                    payload: Some(serde_json::json!({
                                        "id": item.get("id"),
                                        "name": name,
                                        "input": item.get("input"),
                                    })),
                                });
                            }
                            _ => {}
                        }
                    }
                    if !chunks.is_empty() {
                        out.text = Some(chunks.join("\n"));
                    }
                }
            }
            "user" => {
                // Tool results come back as user-role messages; keep a bounded excerpt.
                if let Some(content) = val
                    .get("message")
                    .and_then(|m| m.get("content"))
                    .and_then(Value::as_array)
                {
                    for item in content {
                        if item.get("type").and_then(Value::as_str) != Some("tool_result") {
                            continue;
                        }
                        let body = tool_result_text(item.get("content"));
                        let excerpt = clip_chars(&body, TOOL_RESULT_MAX_CHARS);
                        out.items.push(ConversationItem {
                            kind: "tool_result".to_owned(),
                            text: Some(excerpt),
                            payload: Some(serde_json::json!({
                                "tool_use_id": item.get("tool_use_id"),
                                "is_error": item.get("is_error").and_then(Value::as_bool).unwrap_or(false),
                                "chars": body.chars().count(),
                            })),
                        });
                    }
                }
            }
            "system" => {
                if val.get("subtype").and_then(Value::as_str) == Some("compact_boundary") {
                    let meta = val
                        .get("compact_metadata")
                        .or_else(|| val.get("compactMetadata"));
                    let trigger = meta
                        .and_then(|m| m.get("trigger"))
                        .and_then(Value::as_str)
                        .unwrap_or("auto");
                    let pre_tokens = meta
                        .and_then(|m| m.get("pre_tokens").or_else(|| m.get("preTokens")))
                        .and_then(Value::as_i64);
                    out.items.push(ConversationItem {
                        kind: "compaction".to_owned(),
                        text: Some("Context compacted".to_owned()),
                        payload: Some(serde_json::json!({
                            "trigger": trigger,
                            "pre_tokens": pre_tokens,
                        })),
                    });
                }
            }
            "result" => {
                out.usage_accounting = UsageAccounting::Delta;
                if let Some(result) = val.get("result").and_then(Value::as_str) {
                    out.text = Some(result.to_owned());
                    out.final_summary = Some(result.to_owned());
                }
                // Prefer incremental cost since last result so resumed runs don't double-count.
                let delta_cost = val
                    .get("model_usage_since_last_result")
                    .and_then(Value::as_object)
                    .map(|models| {
                        models
                            .values()
                            .filter_map(|m| m.get("costUSD").and_then(Value::as_f64))
                            .sum::<f64>()
                    });
                if let Some(c) = delta_cost {
                    out.cost_usd = Some(c);
                } else if let Some(cost) = val.get("total_cost_usd").and_then(Value::as_f64) {
                    out.cost_usd = Some(cost);
                }
                if let Some(turns) = val.get("num_turns").and_then(Value::as_i64) {
                    out.turns = turns;
                }
                if let Some(usage) = val.get("usage") {
                    let base_in = usage
                        .get("input_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0);
                    let cache_create = usage
                        .get("cache_creation_input_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0);
                    let cache_read = usage
                        .get("cache_read_input_tokens")
                        .and_then(Value::as_i64)
                        .unwrap_or(0);
                    out.input_tokens = base_in + cache_create + cache_read;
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
    fn parses_real_claude_initial_and_resumed_result_events() {
        let adapter = ClaudeAdapter;
        let initial = r#"{"type":"result","session_id":"c4448713-9b27-4585-b109-50a88f150973","result":"PONG","total_cost_usd":0.218672,"num_turns":1,"usage":{"input_tokens":2,"cache_creation_input_tokens":27168,"cache_read_input_tokens":0,"output_tokens":66},"model_usage_since_last_result":{"claude-opus-5-5":{"costUSD":0.218672}}}"#;
        let p1 = adapter.parse_stdout_line(initial);
        assert_eq!(
            p1.session_id.as_deref(),
            Some("c4448713-9b27-4585-b109-50a88f150973")
        );
        assert_eq!(p1.final_summary.as_deref(), Some("PONG"));
        assert_eq!(p1.input_tokens, 27_170);
        assert_eq!(p1.output_tokens, 66);
        assert_eq!(p1.turns, 1);
        assert_eq!(p1.cost_usd, Some(0.218_672));

        // On resume, total_cost_usd is cumulative while model_usage_since_last_result holds the turn delta.
        let resumed = r#"{"type":"result","session_id":"c4448713-9b27-4585-b109-50a88f150973","result":"PONG","total_cost_usd":0.2249496,"num_turns":1,"usage":{"input_tokens":4,"cache_creation_input_tokens":91,"cache_read_input_tokens":27168,"output_tokens":5},"model_usage_since_last_result":{"claude-opus-5-5":{"costUSD":0.0062776}}}"#;
        let p2 = adapter.parse_stdout_line(resumed);
        assert_eq!(p2.input_tokens, 27_263);
        assert_eq!(p2.cost_usd, Some(0.006_277_6));
    }

    #[test]
    fn tool_calls_keep_their_parameters_and_results_pair_by_id() {
        let adapter = ClaudeAdapter;
        let call = r#"{"type":"assistant","message":{"content":[{"type":"text","text":"Saving that."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"fleet memory append \"Likes pizza\" --long-term"}}]},"session_id":"s1"}"#;
        let p = adapter.parse_stdout_line(call);
        assert_eq!(p.items.len(), 2);
        assert_eq!(p.items[0].kind, "assistant");
        assert_eq!(p.items[1].kind, "tool");
        let payload = p.items[1].payload.as_ref().unwrap();
        assert_eq!(payload["id"], "toolu_1");
        assert_eq!(
            payload["input"]["command"],
            "fleet memory append \"Likes pizza\" --long-term"
        );

        let result = r#"{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":"appended to MEMORY.md","is_error":false}]}}"#;
        let r = adapter.parse_stdout_line(result);
        assert_eq!(r.items.len(), 1);
        assert_eq!(r.items[0].kind, "tool_result");
        assert_eq!(r.items[0].text.as_deref(), Some("appended to MEMORY.md"));
        assert_eq!(r.items[0].payload.as_ref().unwrap()["tool_use_id"], "toolu_1");
    }

    #[test]
    fn compaction_boundary_becomes_a_marker() {
        let adapter = ClaudeAdapter;
        let line = r#"{"type":"system","subtype":"compact_boundary","session_id":"s1","compact_metadata":{"trigger":"auto","pre_tokens":155000}}"#;
        let p = adapter.parse_stdout_line(line);
        assert_eq!(p.items.len(), 1);
        assert_eq!(p.items[0].kind, "compaction");
        assert_eq!(p.items[0].payload.as_ref().unwrap()["pre_tokens"], 155_000);
    }
}
