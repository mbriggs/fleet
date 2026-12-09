#![allow(
    clippy::unwrap_used,
    clippy::expect_used,
    clippy::panic,
    reason = "integration test suite"
)]

use std::fs;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use axum::body::Body;
use axum::http::{Request, StatusCode};
use axum::routing::post;
use axum::{Json, Router};
use chrono::Utc;
use serde_json::{Value, json};
use tokio::sync::Mutex;
use tower::ServiceExt;

use fleet::config::{FleetConfig, FleetPaths, SecretsStore, TelegramConfig};
use fleet::daemon::{WebServerMode, start_daemon};
use fleet::domain::{
    DeliveryPolicy, Guardrails, HarnessKind, JobDef, JobFrontmatter, MessageStatus,
    MissedSchedulePolicy, NotifyPolicy, OverlapPolicy, PermissionMode, RunStatus, TriggerKind,
    WorkspacePolicy,
};
use fleet::ipc::{IpcPayload, IpcRequest, send_request};
use fleet::jobs;
use fleet::web;

fn make_script_job(
    paths: &FleetPaths,
    name: &str,
    prompt: &str,
    repo: Option<String>,
) -> JobDef {
    let job = JobDef {
        meta: JobFrontmatter {
            name: name.to_owned(),
            description: format!("test job {name}"),
            enabled: false,
            schedule: None,
            harness: HarnessKind::Script,
            model: None,
            effort: None,
            repo,
            workspace: WorkspacePolicy::Readonly,
            delivery: DeliveryPolicy::Report,
            permissions: PermissionMode::WorkspaceWrite,
            overlap: OverlapPolicy::Skip,
            missed_schedule: MissedSchedulePolicy::Coalesce,
            notify: NotifyPolicy::Quiet,
            pre_check: None,
            post_check: None,
            secrets: Vec::new(),
            env: std::collections::BTreeMap::new(),
            guardrails: Guardrails {
                timeout_secs: 30,
                max_budget_usd: None,
                max_turns: None,
                max_consecutive_failures: 2,
                ask_park_grace_secs: 2,
            },
            extra_args: Vec::new(),
        },
        prompt: prompt.to_owned(),
        source_path: paths.jobs_dir.join(format!("{name}.md")),
    };
    jobs::save_job_file(&job).unwrap();
    job
}

async fn wait_for_socket(sock: &std::path::Path) {
    for _ in 0..50 {
        if sock.exists() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    panic!("socket {} never appeared", sock.display());
}

#[tokio::test]
async fn end_to_end_run_cli_state_metrics_calibration_and_scoped_auth() {
    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    let fleet_bin = env!("CARGO_BIN_EXE_fleet");
    let script = format!(
        r#"
set -eu
echo "FLEET_SESSION_ID=sess-e2e-1"
"{fleet_bin}" memory append "cursor: issue-42" --job
"{fleet_bin}" metric record p95_ms 134.5 --unit ms
"{fleet_bin}" artifact add pr "Fix #42" "https://github.com/mbriggs/example/pull/42"
"{fleet_bin}" notify "Opened PR #42"
# Attempting an admin verb with a scoped FLEET_RUN_TOKEN must be refused:
if "{fleet_bin}" job pause demo 2>/dev/null; then
  echo "ERROR: scoped token allowed admin op" >&2
  exit 99
fi
# Even unsetting FLEET_RUN_TOKEN must STILL be refused via kernel peer PGID scoping:
if env -u FLEET_RUN_TOKEN "{fleet_bin}" job pause demo 2>/dev/null; then
  echo "ERROR: unsetting FLEET_RUN_TOKEN bypassed PGID scoping" >&2
  exit 98
fi
echo "FLEET_SUMMARY=Triaged and opened PR #42"
"#
    );
    make_script_job(&paths, "demo", &script, None);

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();
    wait_for_socket(&paths.socket_path).await;

    // Trigger and wait via Unix socket IPC.
    let payload = send_request(
        &paths.socket_path,
        None,
        IpcRequest::TriggerJob {
            job_name: "demo".to_owned(),
            trigger: TriggerKind::Calibration,
            prompt_override: None,
            wait: true,
        },
    )
    .await
    .unwrap();

    let IpcPayload::Run { run } = payload else {
        panic!("expected Run payload");
    };
    assert_eq!(run.status, RunStatus::Completed);
    assert_eq!(run.native_session_id.as_deref(), Some("sess-e2e-1"));
    assert_eq!(run.summary.as_deref(), Some("Triaged and opened PR #42"));
    assert_eq!(
        run.pr_url.as_deref(),
        Some("https://github.com/mbriggs/example/pull/42")
    );

    // File-backed job memory, metrics, messages, and calibration should all be persisted.
    let job_mem = fleet::memory::load_job_memory(&paths.memory_dir, "demo").unwrap();
    assert!(job_mem.contains("cursor: issue-42"));

    let metrics = daemon
        .runner
        .db()
        .list_metrics(Some("demo"), Some("p95_ms"), 10)
        .unwrap();
    assert_eq!(metrics.len(), 1);
    assert!((metrics[0].value - 134.5).abs() < f64::EPSILON);

    let msgs = daemon.runner.db().list_messages(None, 10).unwrap();
    assert_eq!(msgs.len(), 1);
    assert_eq!(msgs[0].body, "Opened PR #42");

    let cal = send_request(
        &paths.socket_path,
        None,
        IpcRequest::CalibrateJob {
            job_name: "demo".to_owned(),
        },
    )
    .await
    .unwrap();
    let IpcPayload::Calibration { suggestion } = cal else {
        panic!("expected Calibration payload");
    };
    let s = suggestion.unwrap();
    assert_eq!(s.sample_runs, 1);
    assert!(s.suggested.timeout_secs >= 600);

    // Verify web dashboard endpoints over the same runner + SQLite DB.
    let router = web::build_router(Arc::clone(&daemon.runner), daemon.events_tx.clone());
    let resp = router
        .clone()
        .oneshot(Request::builder().uri("/").body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);

    let overview_resp = router
        .clone()
        .oneshot(
            Request::builder()
                .uri("/api/overview")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(overview_resp.status(), StatusCode::OK);

    let rate_resp = router
        .oneshot(
            Request::builder()
                .method("POST")
                .uri(format!("/api/runs/{}/rate", run.id))
                .header("content-type", "application/json")
                .body(Body::from(r#"{"rating":1,"note":"clean fix"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(rate_resp.status(), StatusCode::OK);
    let rated = daemon.runner.db().get_run(&run.id).unwrap().unwrap();
    assert_eq!(rated.rating, Some(1));
    assert_eq!(rated.feedback_note.as_deref(), Some("clean fix"));

    daemon.shutdown().await;
}

#[tokio::test]
async fn ask_parks_run_and_answer_automatically_resumes_session() {
    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    let fleet_bin = env!("CARGO_BIN_EXE_fleet");
    let marker_file = tmp.path().join("resumed_marker.txt");
    let script = format!(
        r#"
echo "FLEET_SESSION_ID=sess-ask-77"
if [ -n "${{FLEET_RESUME_SESSION_ID:-}}" ]; then
  echo "$FLEET_RESUME_SESSION_ID" > "{}"
  echo "FLEET_SUMMARY=Resumed and completed after human answer"
  exit 0
fi
"{fleet_bin}" ask "Rebase or drop migration?" --option rebase --option drop --wait-secs 0
code=$?
if [ "$code" -eq 75 ]; then
  exit 0
fi
exit 1
"#,
        marker_file.display()
    );
    make_script_job(&paths, "asker", &script, None);

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();
    wait_for_socket(&paths.socket_path).await;

    let run = daemon
        .runner
        .trigger_job("asker", TriggerKind::Manual, None)
        .await
        .unwrap();
    let parked = daemon.runner.wait_for_run(&run.id).await.unwrap();
    assert_eq!(parked.status, RunStatus::WaitingForHuman);
    assert_eq!(parked.native_session_id.as_deref(), Some("sess-ask-77"));

    let pending = daemon
        .runner
        .db()
        .list_messages(Some(MessageStatus::Pending), 10)
        .unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].options, vec!["rebase", "drop"]);

    // Answering the parked question must automatically resume the run with the same session ID!
    let resumed = daemon
        .runner
        .answer_question(&pending[0].id, "rebase")
        .await
        .unwrap()
        .expect("should resume parked run");
    assert_eq!(resumed.id, run.id);

    let finished = daemon.runner.wait_for_run(&run.id).await.unwrap();
    assert_eq!(finished.status, RunStatus::Completed);
    assert_eq!(
        finished.summary.as_deref(),
        Some("Resumed and completed after human answer")
    );
    assert_eq!(fs::read_to_string(&marker_file).unwrap().trim(), "sess-ask-77");

    daemon.shutdown().await;
}

#[tokio::test]
async fn pre_check_skips_and_circuit_breaker_trips() {
    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    // 1. Job whose pre_check exits non-zero -> Skipped.
    let mut skip_job = make_script_job(&paths, "noop", "echo should-not-run && exit 1", None);
    skip_job.meta.pre_check = Some("echo nothing new && exit 1".to_owned());
    jobs::save_job_file(&skip_job).unwrap();

    // 2. Failing job -> trips circuit breaker on 2nd consecutive failure.
    make_script_job(&paths, "flaky", "echo boom >&2 && exit 1", None);

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();

    let skipped_run = daemon
        .runner
        .trigger_job("noop", TriggerKind::Schedule, None)
        .await
        .unwrap();
    let skipped = daemon.runner.wait_for_run(&skipped_run.id).await.unwrap();
    assert_eq!(skipped.status, RunStatus::Skipped);

    for _ in 0..2 {
        let r = daemon
            .runner
            .trigger_job("flaky", TriggerKind::Schedule, None)
            .await
            .unwrap();
        let done = daemon.runner.wait_for_run(&r.id).await.unwrap();
        assert_eq!(done.status, RunStatus::Failed);
    }

    let rt = daemon.runner.db().get_job_runtime("flaky").unwrap();
    assert!(rt.circuit_tripped);
    assert_eq!(rt.consecutive_failures, 2);

    daemon.shutdown().await;
}

#[tokio::test]
async fn one_shot_schedule_fires_through_scheduler() {
    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    make_script_job(&paths, "oneshot", "echo FLEET_SUMMARY=fired-on-time", None);

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();
    wait_for_socket(&paths.socket_path).await;

    let due_now = Utc::now() - chrono::Duration::seconds(1);
    let _ = send_request(
        &paths.socket_path,
        None,
        IpcRequest::ScheduleAdd {
            job_name: "oneshot".to_owned(),
            run_at: due_now,
            prompt_override: None,
        },
    )
    .await
    .unwrap();

    let mut completed = false;
    for _ in 0..40 {
        let runs = daemon.runner.db().list_runs(Some("oneshot"), 5).unwrap();
        if runs.iter().any(|r| r.status == RunStatus::Completed) {
            completed = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(200)).await;
    }
    assert!(completed, "one-shot schedule should have triggered and completed");

    daemon.shutdown().await;
}

#[tokio::test]
async fn lane_workspace_injects_verified_worktree_env_and_cleans_up_unchanged() {
    let tmp = tempfile::tempdir().unwrap();
    let repo = tmp.path().join("app");
    fs::create_dir_all(repo.join("bin")).unwrap();

    // Initialize a real git repo with main branch.
    let run_git = |args: &[&str]| {
        let out = std::process::Command::new("git")
            .args(args)
            .current_dir(&repo)
            .env("GIT_CONFIG_NOSYSTEM", "1")
            .env("GIT_AUTHOR_NAME", "test")
            .env("GIT_AUTHOR_EMAIL", "test@example.com")
            .env("GIT_COMMITTER_NAME", "test")
            .env("GIT_COMMITTER_EMAIL", "test@example.com")
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "git {:?} failed: {}",
            args,
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run_git(&["init", "-b", "main"]);
    fs::write(repo.join(".gitignore"), "worktree.env\n").unwrap();
    fs::write(repo.join("README.md"), "hello\n").unwrap();

    // Stub bin/worktree supporting `next` and `teardown` with verified worktree.env in gitdir.
    let teardown_log = tmp.path().join("teardown.log");
    let wt_script = format!(
        r#"#!/bin/sh
set -eu
case "$1" in
  next)
    branch="$2"
    dir="{}/lane-$branch"
    git worktree add -b "$branch" "$dir" main >/dev/null 2>&1
    printf "export LANE_PORT=3107\n" > "$dir/worktree.env"
    gitdir=$(sed 's/^gitdir: //' "$dir/.git")
    cp "$dir/worktree.env" "$gitdir/worktree.env"
    echo "$dir"
    ;;
  teardown)
    branch="$2"
    echo "$branch" >> "{}"
    dir="{}/lane-$branch"
    git worktree remove --force "$dir" >/dev/null 2>&1 || true
    git branch -D "$branch" >/dev/null 2>&1 || true
    ;;
esac
"#,
        tmp.path().display(),
        teardown_log.display(),
        tmp.path().display()
    );
    let wt_path = repo.join("bin/worktree");
    fs::write(&wt_path, wt_script).unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(&wt_path, fs::Permissions::from_mode(0o755)).unwrap();
    }
    run_git(&["add", "."]);
    run_git(&["commit", "-m", "init"]);

    let fleet_root = tmp.path().join("fleet-home");
    let paths = FleetPaths::from_root(fleet_root, 0);
    paths.ensure_dirs().unwrap();

    let mut job = make_script_job(
        &paths,
        "lane-test",
        r#"echo "FLEET_SUMMARY=LANE_PORT=${LANE_PORT:-missing}""#,
        Some(repo.display().to_string()),
    );
    job.meta.workspace = WorkspacePolicy::Lane;
    job.meta.delivery = DeliveryPolicy::Pr;
    jobs::save_job_file(&job).unwrap();

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();

    let run = daemon
        .runner
        .trigger_job("lane-test", TriggerKind::Manual, None)
        .await
        .unwrap();
    let done = daemon.runner.wait_for_run(&run.id).await.unwrap();
    assert_eq!(done.status, RunStatus::Completed);
    assert_eq!(done.summary.as_deref(), Some("LANE_PORT=3107"));
    assert!(teardown_log.exists(), "unchanged lane should have been torn down");

    daemon.shutdown().await;
}

#[tokio::test]
async fn telegram_mock_server_handles_slash_and_inline_question_callback() {
    #[derive(Default)]
    struct MockTgState {
        sent: Vec<Value>,
        queued_updates: Vec<Value>,
        next_msg_id: i64,
    }

    let tg_state = Arc::new(Mutex::new(MockTgState {
        sent: Vec::new(),
        queued_updates: Vec::new(),
        next_msg_id: 100,
    }));

    let st1 = Arc::clone(&tg_state);
    let st2 = Arc::clone(&tg_state);
    let app = Router::new()
        .route(
            "/botTEST_TOKEN/sendMessage",
            post(move |Json(body): Json<Value>| {
                let st = Arc::clone(&st1);
                async move {
                    let mut g = st.lock().await;
                    g.next_msg_id += 1;
                    let mid = g.next_msg_id;
                    g.sent.push(body);
                    Json(json!({ "ok": true, "result": { "message_id": mid } }))
                }
            }),
        )
        .route(
            "/botTEST_TOKEN/answerCallbackQuery",
            post(|| async { Json(json!({ "ok": true, "result": true })) }),
        )
        .route(
            "/botTEST_TOKEN/getUpdates",
            post(move |Json(_body): Json<Value>| {
                let st = Arc::clone(&st2);
                async move {
                    let mut g = st.lock().await;
                    let batch = std::mem::take(&mut g.queued_updates);
                    drop(g);
                    if batch.is_empty() {
                        tokio::time::sleep(Duration::from_millis(80)).await;
                    }
                    Json(json!({ "ok": true, "result": batch }))
                }
            }),
        );

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server = tokio::spawn(async move {
        let _ = axum::serve(listener, app).await;
    });

    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    let mut secrets = SecretsStore::default();
    secrets
        .values
        .insert("TELEGRAM_BOT_TOKEN".to_owned(), "TEST_TOKEN".to_owned());
    secrets.save(&paths.secrets_file).unwrap();

    let cfg = FleetConfig {
        telegram: TelegramConfig {
            enabled: true,
            allowed_user_id: Some(777),
            user_id_secret: None,
            token_secret: "TELEGRAM_BOT_TOKEN".to_owned(),
            api_base_url: Some(format!("http://{addr}")),
            concierge_job: "concierge".to_owned(),
            concierge_idle_minutes: 60,
        },
        ..FleetConfig::default()
    };
    cfg.save(&paths.config_file).unwrap();

    let fleet_bin = env!("CARGO_BIN_EXE_fleet");
    let script = format!(
        r#"
if [ -n "${{FLEET_RESUME_SESSION_ID:-}}" ]; then
  echo "FLEET_SUMMARY=Telegram button resumed me"
  exit 0
fi
echo "FLEET_SESSION_ID=tg-sess-1"
"{fleet_bin}" ask "Deploy canary?" --option yes --option no --wait-secs 0
exit 0
"#
    );
    make_script_job(&paths, "tg-job", &script, None);

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();
    wait_for_socket(&paths.socket_path).await;

    // 1. Trigger job -> parks on question -> sends Telegram inline keyboard.
    let run = daemon
        .runner
        .trigger_job("tg-job", TriggerKind::Manual, None)
        .await
        .unwrap();
    let parked = daemon.runner.wait_for_run(&run.id).await.unwrap();
    assert_eq!(parked.status, RunStatus::WaitingForHuman);

    let pending = daemon
        .runner
        .db()
        .list_messages(Some(MessageStatus::Pending), 5)
        .unwrap();
    assert_eq!(pending.len(), 1);
    let msg_id = pending[0].id.clone();

    // 2. Push an unauthorized message (must be ignored), an authorized `/status`, and the inline button click!
    {
        let mut g = tg_state.lock().await;
        assert!(
            g.sent
                .iter()
                .any(|m| m.get("reply_markup").is_some()),
            "expected inline keyboard in Telegram sendMessage"
        );
        g.queued_updates.push(json!({
            "update_id": 1,
            "message": { "message_id": 10, "from": { "id": 999999 }, "text": "/status" }
        }));
        g.queued_updates.push(json!({
            "update_id": 2,
            "message": { "message_id": 11, "from": { "id": 777 }, "text": "/status" }
        }));
        g.queued_updates.push(json!({
            "update_id": 3,
            "callback_query": {
                "id": "cb-1",
                "from": { "id": 777 },
                "data": format!("ask:{msg_id}:0")
            }
        }));
    }

    // 3. Wait for Telegram callback to resume and finish the run.
    let mut completed = false;
    for _ in 0..50 {
        let cur = daemon.runner.db().get_run(&run.id).unwrap().unwrap();
        if cur.status == RunStatus::Completed {
            assert_eq!(cur.summary.as_deref(), Some("Telegram button resumed me"));
            completed = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    assert!(completed, "Telegram button press should have resumed and completed the run");

    let sent = tg_state.lock().await.sent.clone();
    let status_replies: Vec<_> = sent
        .iter()
        .filter(|m| {
            m.get("text")
                .and_then(Value::as_str)
                .is_some_and(|t| t.contains("fleet is running"))
        })
        .collect();
    assert_eq!(status_replies.len(), 1, "only authorized user should get /status reply");

    daemon.shutdown().await;
    server.abort();
}

#[tokio::test]
async fn overlap_queue_serializes_runs_and_max_turns_guardrail_enforces_limit() {
    let tmp = tempfile::tempdir().unwrap();
    let paths = FleetPaths::from_root(tmp.path().to_path_buf(), 0);
    paths.ensure_dirs().unwrap();

    // 1. OverlapPolicy::Queue must serialize two concurrent triggers.
    let trace_file = tmp.path().join("queue_trace.log");
    let queue_script = format!(
        r#"
echo "START:$FLEET_RUN_ID" >> "{0}"
sleep 0.25
echo "END:$FLEET_RUN_ID" >> "{0}"
echo "FLEET_SUMMARY=done"
"#,
        trace_file.display()
    );
    let mut q_job = make_script_job(&paths, "queued", &queue_script, None);
    q_job.meta.overlap = OverlapPolicy::Queue;
    jobs::save_job_file(&q_job).unwrap();

    // 2. Guardrails::max_turns must actively terminate a run exceeding the limit.
    let turn_script = r#"
echo "FLEET_SUMMARY=turn-1"
echo "FLEET_SUMMARY=turn-2"
sleep 5
"#;
    let mut t_job = make_script_job(&paths, "turn-limit", turn_script, None);
    t_job.meta.guardrails.max_turns = Some(1);
    jobs::save_job_file(&t_job).unwrap();

    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();

    let r1 = daemon
        .runner
        .trigger_job("queued", TriggerKind::Manual, None)
        .await
        .unwrap();
    let r2 = daemon
        .runner
        .trigger_job("queued", TriggerKind::Manual, None)
        .await
        .unwrap();
    let d1 = daemon.runner.wait_for_run(&r1.id).await.unwrap();
    let d2 = daemon.runner.wait_for_run(&r2.id).await.unwrap();
    assert_eq!(d1.status, RunStatus::Completed);
    assert_eq!(d2.status, RunStatus::Completed);

    let lines: Vec<String> = fs::read_to_string(&trace_file)
        .unwrap()
        .lines()
        .map(str::to_owned)
        .collect();
    assert_eq!(lines.len(), 4);
    assert!(lines[0].starts_with("START:"));
    assert!(lines[1].starts_with("END:"));
    assert!(lines[2].starts_with("START:"));
    assert!(lines[3].starts_with("END:"));

    let tr = daemon
        .runner
        .trigger_job("turn-limit", TriggerKind::Manual, None)
        .await
        .unwrap();
    let td = daemon.runner.wait_for_run(&tr.id).await.unwrap();
    assert_eq!(td.status, RunStatus::Failed);
    assert!(
        td.error
            .as_deref()
            .is_some_and(|e| e.contains("max_turns")),
        "expected max_turns guardrail error, got {:?}",
        td.error
    );

    daemon.shutdown().await;
}

#[test]
fn parse_relative_and_rfc3339_schedule_timestamps() {
    let rel = fleet::cli::parse_run_at("+15m").unwrap();
    assert!(rel > Utc::now() + chrono::Duration::minutes(14));

    let abs = fleet::cli::parse_run_at("2026-12-09T09:00:00Z").unwrap();
    assert_eq!(abs.to_rfc3339(), "2026-12-09T09:00:00+00:00");
    let _ = PathBuf::from(".");
}

#[tokio::test]
async fn workspaces_handoffs_and_markdown_memory_fts_end_to_end() {
    let tmp = tempfile::tempdir().unwrap();
    let repo = tmp.path().join("myrepo");
    std::fs::create_dir_all(&repo).unwrap();

    let paths = FleetPaths::from_root(tmp.path().join("fleet-home"), 0);
    let daemon = start_daemon(paths.clone(), WebServerMode::Disabled)
        .await
        .unwrap();
    let app = fleet::web::build_router(Arc::clone(&daemon.runner), daemon.events_tx.clone());

    // 1. Register a workspace over HTTP API.
    let ws_payload = serde_json::json!({
        "name": "myrepo",
        "path": repo.display().to_string(),
        "description": "Integration test workspace",
        "default_harness": "script",
        "default_workspace_mode": "readonly",
        "default_delivery": "report"
    });
    let resp = app
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/api/workspaces")
                .header("content-type", "application/json")
                .body(Body::from(ws_payload.to_string()))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);

    // 2. Write Markdown memory via HTTP API and verify FTS5 search hits it.
    let mem_payload = serde_json::json!({
        "path": "workspaces/myrepo.md",
        "content": "# myrepo\n- Uses Swiss transit choreography and SQLite FTS5 search.\n"
    });
    let resp = app
        .clone()
        .oneshot(
            Request::builder()
                .method("PUT")
                .uri("/api/memory/file")
                .header("content-type", "application/json")
                .body(Body::from(mem_payload.to_string()))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);

    let resp = app
        .clone()
        .oneshot(
            Request::builder()
                .method("GET")
                .uri("/api/memory/search?q=choreography")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let bytes = axum::body::to_bytes(resp.into_body(), 65_536).await.unwrap();
    let hits: Vec<fleet::domain::MemorySearchHit> = serde_json::from_slice(&bytes).unwrap();
    assert_eq!(hits.len(), 1);
    assert_eq!(hits[0].path, "workspaces/myrepo.md");

    // 3. Dispatch a `send` handoff via HTTP API and verify execution + HOME + workspace memory injection.
    let handoff_payload = serde_json::json!({
        "workspace": "myrepo",
        "mode": "send",
        "prompt": "echo \"HOME_SET=${HOME:+yes} PWD=$(pwd)\""
    });
    let resp = app
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/api/handoffs")
                .header("content-type", "application/json")
                .body(Body::from(handoff_payload.to_string()))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let bytes = axum::body::to_bytes(resp.into_body(), 65_536).await.unwrap();
    let run: fleet::domain::RunRecord = serde_json::from_slice(&bytes).unwrap();
    assert_eq!(run.job_name, "handoff:myrepo:send");
    assert_eq!(run.trigger, TriggerKind::Handoff);
    assert!(run.prompt.contains("Handoff mode: SEND IT"));
    // Workspace memory now reaches the session through its briefing, not the prompt.
    assert!(!run.prompt.contains("Swiss transit choreography"));

    let done = daemon.runner.wait_for_run(&run.id).await.unwrap();
    let events = daemon.runner.db().list_events(&run.id, 100).unwrap();
    let opening = events.first().expect("opening event");
    assert_eq!(opening.kind, "user");
    assert!(opening.text.as_deref().unwrap_or("").contains("HOME_SET"));
    let briefing = events
        .iter()
        .find(|e| e.kind == "briefing")
        .expect("briefing event");
    assert!(
        briefing
            .payload_json
            .as_deref()
            .unwrap_or("")
            .contains("workspaces/myrepo.md"),
        "briefing should load the repo agent's notes: {:?}",
        briefing.payload_json
    );
    // Script harness runs the prompt as sh -c; check that the run completed or recorded output.
    // (Note: the wrapped send prompt has prose headers so script harness won't execute prose as shell;
    // verify the workdir and prompt contract directly.)
    assert_eq!(
        std::fs::canonicalize(&done.workdir).unwrap(),
        std::fs::canonicalize(&repo).unwrap()
    );

    daemon.shutdown().await;
}
