#![expect(clippy::unwrap_used, clippy::panic, reason = "integration test suite")]

use std::sync::Arc;
use std::time::Duration;

use fleet_api::{AskResponse, HealthResponse, QuestionDto, SessionSummaryDto};
use fleet_cli::client::UdsClient;
use fleet_core::agent::{AgentTemplate, HarnessKind};
use fleet_core::caller::Caller;
use fleet_core::config::{FleetConfig, FleetPaths};
use fleet_core::ids::{AgentId, RelMemoryPath};
use fleet_core::message::AskOutcome;
use fleet_core::session::{SessionStatus, TriggerKind};
use fleet_runtime::{CreateAgentInput, FleetService};
use fleet_store::load_or_create_web_token_sync;
use fleet_web::{
    WebAuthConfig, build_admin_socket_router, build_agent_socket_router, serve_unix_socket,
    serve_web_tcp,
};

struct TestDaemon {
    _tmp: tempfile::TempDir,
    paths: FleetPaths,
    service: Arc<FleetService>,
    port: u16,
    web_token: String,
    tasks: Vec<tokio::task::JoinHandle<()>>,
}

impl TestDaemon {
    async fn start() -> Self {
        let tmp = tempfile::tempdir().unwrap();
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        drop(listener);

        let paths = FleetPaths::from_root(tmp.path().to_path_buf(), port);
        paths.ensure_dirs().unwrap();
        let web_token = load_or_create_web_token_sync(&paths.web_token_path).unwrap();
        let cfg = FleetConfig {
            ask_inline_wait_secs: 0,
            ..FleetConfig::default()
        };

        let service = FleetService::boot(paths.clone(), cfg, None).await.unwrap();
        let shutdown = service.shutdown_token();
        let mut tasks = Vec::new();

        {
            let sock = paths.admin_socket.clone();
            let router = build_admin_socket_router(Arc::clone(&service));
            let tok = shutdown.clone();
            tasks.push(tokio::spawn(async move {
                let _ = serve_unix_socket(&sock, router, tok).await;
            }));
        }
        {
            let sock = paths.agent_socket.clone();
            let router = build_agent_socket_router(Arc::clone(&service));
            let tok = shutdown.clone();
            tasks.push(tokio::spawn(async move {
                let _ = serve_unix_socket(&sock, router, tok).await;
            }));
        }
        {
            let svc = Arc::clone(&service);
            let tok = shutdown.clone();
            let auth = WebAuthConfig {
                token: Arc::new(web_token.clone()),
                cookie_secret: Arc::new("test-cookie-secret-distinct-from-token".to_owned()),
                bind_host: Arc::new("127.0.0.1".to_owned()),
            };
            tasks.push(tokio::spawn(async move {
                let _ = serve_web_tcp("127.0.0.1", port, svc, auth, tok).await;
            }));
        }

        // Wait until admin.sock responds.
        let client = UdsClient::for_admin(&paths);
        let mut ready = false;
        let mut last_err = String::new();
        for _ in 0..50 {
            match client.get::<HealthResponse>("/api/health").await {
                Ok(_) => {
                    ready = true;
                    break;
                }
                Err(e) => last_err = format!("{e:#}"),
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
        assert!(
            ready,
            "test daemon admin.sock never became ready at {} (last error: {last_err})",
            paths.admin_socket.display()
        );

        Self {
            _tmp: tmp,
            paths,
            service,
            port,
            web_token,
            tasks,
        }
    }

    async fn shutdown(self) {
        self.service.shutdown().await;
        for t in self.tasks {
            let _ = t.await;
        }
    }
}

#[tokio::test]
async fn uds_capability_isolation_and_real_agent_ask_park_resume() {
    let daemon = TestDaemon::start().await;
    let bin = env!("CARGO_BIN_EXE_fleet");

    // 1. Create a script agent that asks a question, parks (exit 75), writes own notes,
    //    and tries to escalate by curling unauthenticated localhost HTTP and writing another agent's notes.
    let agent_id = AgentId::new("triage").unwrap();
    let other_id = AgentId::new("other").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: other_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: Some("Other agent".to_owned()),
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

    let admin_sock_str = daemon.paths.admin_socket.display().to_string();
    let script = format!(
        r#"---
name: triage
description: Triage with ask park/resume
enabled: true
schedule: null
harness: script
workspace: readonly
delivery: report
permissions: workspace-write
guardrails:
  timeout_secs: 60
  max_consecutive_failures: 3
  ask_park_grace_secs: 5
---
echo "FLEET_SESSION_ID=sess-triage"
if [ -n "${{FLEET_RESUME_SESSION_ID:-}}" ]; then
  flat=$(printf '%s' "$FLEET_RESUME_PROMPT" | tr '\n' ' ')
  echo "FLEET_SUMMARY=Resumed with: $flat"
  exit 0
fi
# Writing and reading own notes (bare `--agent`) via agent.sock succeeds:
"{bin}" memory append "triaged PR 101" --agent >/dev/null
"{bin}" memory show --agent | grep -q "triaged PR 101"
# Emitting a notification via agent.sock succeeds and surfaces in conversation:
"{bin}" notify "triage update 101" >/dev/null
# Agent-scoped inspection routes (`sessions`, `questions`) work via agent.sock:
"{bin}" sessions >/dev/null
"{bin}" questions >/dev/null
# Writing another agent's notes MUST fail (403):
if "{bin}" memory append "poison" --agent other >/dev/null 2>&1; then
  echo "ERROR: cross-agent memory write succeeded!" >&2
  exit 99
fi
# Pausing an agent without capability MUST fail (403):
if "{bin}" agent pause other >/dev/null 2>&1; then
  echo "ERROR: operator pause succeeded from scoped agent!" >&2
  exit 98
fi
# Unsetting FLEET_RUN_TOKEN inside a session MUST still hit agent.sock and fail (401):
if env -u FLEET_RUN_TOKEN "{bin}" agent list >/dev/null 2>&1; then
  echo "ERROR: de-tokened agent CLI fell back to operator!" >&2
  exit 97
fi
# Even unsetting EVERY FLEET_* variable and pointing straight at real admin.sock MUST fail (403 via kernel PGID check):
if env -u FLEET_RUN_TOKEN -u FLEET_RUN_ID -u FLEET_AGENT_SOCKET FLEET_ADMIN_SOCKET="{admin_sock_str}" "{bin}" agent list >/dev/null 2>&1; then
  echo "ERROR: active agent session bypassed admin.sock peer-PGID check!" >&2
  exit 96
fi
# Ask and park cleanly:
"{bin}" ask "Ship now?" --option "Yes" --option "No" --wait-secs 0
rc=$?
[ "$rc" -eq 75 ] && exit 0
exit 1
"#
    );

    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: agent_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &agent_id, &script)
        .await
        .unwrap();

    // 2. Trigger via admin.sock UdsClient and wait until Parked.
    let admin = UdsClient::for_admin(&daemon.paths);
    let started: SessionSummaryDto = admin
        .post(
            "/api/agents/triage/run",
            &serde_json::json!({ "wait": true }),
        )
        .await
        .unwrap();
    assert_eq!(started.status, SessionStatus::Parked);

    // Verify own notes were written and other agent's notes were NOT.
    let own_notes = daemon
        .service
        .read_memory(&RelMemoryPath::for_agent(&agent_id))
        .await
        .unwrap();
    assert!(own_notes.contains("triaged PR 101"));
    assert!(
        daemon
            .service
            .read_memory(&RelMemoryPath::for_agent(&other_id))
            .await
            .is_err()
    );

    // 3. Answer the pending question via admin.sock and verify automatic resume to Completed.
    let pending: Vec<QuestionDto> = admin.get("/api/questions?pending=true").await.unwrap();
    assert_eq!(pending.len(), 1);
    let qid = &pending[0].id;
    let _: serde_json::Value = admin
        .post(
            &format!("/api/questions/{qid}/answer"),
            &serde_json::json!({ "answer": "Yes" }),
        )
        .await
        .unwrap();

    let resumed = daemon.service.wait_for_session(&started.id).await.unwrap();
    assert_eq!(resumed.status, SessionStatus::Completed);
    assert!(
        resumed
            .summary
            .as_deref()
            .unwrap_or("")
            .contains("Answer: Yes")
    );

    // 4. Verify unauthenticated TCP is blocked while web.token succeeds.
    let client = reqwest::Client::new();
    let unauth = client
        .get(format!("http://127.0.0.1:{}/api/agents", daemon.port))
        .send()
        .await
        .unwrap();
    assert_eq!(unauth.status(), 401);

    let authed = client
        .get(format!("http://127.0.0.1:{}/api/agents", daemon.port))
        .bearer_auth(&daemon.web_token)
        .send()
        .await
        .unwrap();
    assert_eq!(authed.status(), 200);

    // Unused imports sanity check: AskResponse/AskOutcome wire format roundtrip.
    let _ = serde_json::to_string(&AskResponse {
        outcome: AskOutcome::Parked {
            question_id: pending[0].id.clone(),
        },
    })
    .unwrap();

    daemon.shutdown().await;
}

#[tokio::test]
async fn answer_arriving_during_parking_grace_auto_resumes_without_stranding() {
    let daemon = TestDaemon::start().await;
    let bin = env!("CARGO_BIN_EXE_fleet");

    // This script calls `fleet ask`, gets exit 75, then sleeps 0.5s (simulating a harness
    // flushing its native session during the Parking grace window) before exiting 0.
    let agent_id = AgentId::new("slow-park").unwrap();
    let script = format!(
        r#"---
name: slow-park
description: Sleeps briefly after ask before exiting
enabled: true
harness: script
workspace: readonly
delivery: report
guardrails:
  timeout_secs: 60
  max_consecutive_failures: 3
  ask_park_grace_secs: 10
---
echo "FLEET_SESSION_ID=sess-slow"
if [ -n "${{FLEET_RESUME_SESSION_ID:-}}" ]; then
  echo "FLEET_SUMMARY=Resumed after grace: $FLEET_RESUME_PROMPT"
  exit 0
fi
"{bin}" ask "Continue?" --option "Go" --wait-secs 0
sleep 0.5
exit 0
"#
    );

    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: agent_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &agent_id, &script)
        .await
        .unwrap();

    let session = daemon
        .service
        .trigger_agent(
            &Caller::Operator,
            &agent_id,
            fleet_core::session::TriggerKind::Manual,
            None,
        )
        .await
        .unwrap();

    // Poll until the pending question appears while the script is still sleeping in `Parking`.
    let q_deadline = tokio::time::Instant::now() + Duration::from_secs(5);
    let qid = loop {
        let qs = daemon
            .service
            .list_questions(Some(fleet_core::message::QuestionStatus::Pending), 10)
            .await
            .unwrap();
        if let Some(q) = qs.into_iter().next() {
            break q.id;
        }
        assert!(
            tokio::time::Instant::now() < q_deadline,
            "timed out waiting for pending question from slow-park"
        );
        tokio::time::sleep(Duration::from_millis(25)).await;
    };

    // Answer immediately while the session is STILL in `Parking`!
    let (_q, immediate) = daemon
        .service
        .answer_question(&Caller::Operator, &qid, "Go")
        .await
        .unwrap();
    // Should NOT fail with "already executing" — queued cleanly on the actor!
    let _ = immediate;

    // Wait until the auto-resumed session finishes as Completed.
    let deadline = tokio::time::Instant::now() + Duration::from_secs(5);
    loop {
        let current = daemon
            .service
            .get_session_detail(session.id.as_str())
            .await
            .unwrap()
            .0;
        if current.status == SessionStatus::Completed {
            assert!(
                current
                    .summary
                    .as_deref()
                    .unwrap_or("")
                    .contains("Resumed after grace")
            );
            break;
        }
        assert!(
            tokio::time::Instant::now() < deadline,
            "session stranded in {:?}",
            current.status
        );
        tokio::time::sleep(Duration::from_millis(40)).await;
    }

    daemon.shutdown().await;
}

#[tokio::test]
async fn cli_execute_round_trips_commands_over_admin_socket() {
    use fleet_cli::args::{
        AgentCmd, Commands, MemoryCmd, MetricCmd, ScheduleCmd, SecretCmd, TelegramCmd,
    };
    use fleet_cli::{CliOutcome, execute};

    let daemon = TestDaemon::start().await;
    let paths = &daemon.paths;

    // Daemon handoff returns RunDaemon without hitting sockets.
    assert_eq!(
        execute(Commands::Daemon, paths).await.unwrap(),
        CliOutcome::RunDaemon
    );

    // Status, notifications, and doctor checks against live daemon.
    assert_eq!(
        execute(Commands::Status { json: true }, paths)
            .await
            .unwrap(),
        CliOutcome::Exit(0)
    );
    assert_eq!(
        execute(Commands::Status { json: false }, paths)
            .await
            .unwrap(),
        CliOutcome::Exit(0)
    );
    assert_eq!(
        execute(
            Commands::Notifications {
                agent: None,
                since: Some("24h".to_owned()),
                limit: 10,
                json: false,
            },
            paths,
        )
        .await
        .unwrap(),
        CliOutcome::Exit(0)
    );
    let _ = execute(
        Commands::Doctor {
            verbose: false,
            json: true,
        },
        paths,
    )
    .await
    .unwrap();

    // Agent lifecycle via CLI execute.
    assert_eq!(
        execute(
            Commands::Agent {
                cmd: AgentCmd::Init {
                    name: "cli-demo".to_owned(),
                    template: "workspace".to_owned(),
                    harness: Some("script".to_owned()),
                    repo: None,
                    description: Some("CLI smoke".to_owned()),
                    workspace: Some("readonly".to_owned()),
                    delivery: Some("report".to_owned()),
                },
            },
            paths,
        )
        .await
        .unwrap(),
        CliOutcome::Exit(0)
    );
    let routine_edit_file = paths.home.join("edited-routine.md");
    std::fs::write(
        &routine_edit_file,
        "---\nname: daily-check\ndescription: Edited via CLI\nschedule: \"0 8 * * *\"\n---\necho routine-edited\n",
    )
    .unwrap();
    for cmd in [
        Commands::Agent {
            cmd: AgentCmd::List { json: true },
        },
        Commands::Agent {
            cmd: AgentCmd::Show {
                name: "cli-demo".to_owned(),
            },
        },
        Commands::Pause {
            target: "cli-demo".to_owned(),
        },
        Commands::Unpause {
            target: "cli-demo".to_owned(),
        },
        Commands::Run {
            target: "cli-demo".to_owned(),
            prompt: None,
            calibrate: false,
            wait: true,
            json: true,
        },
        Commands::Message {
            agent: "cli-demo".to_owned(),
            text: "ping".to_owned(),
            mode: None,
            wait: true,
            json: true,
        },
        Commands::Sessions {
            agent: Some("cli-demo".to_owned()),
            limit: 10,
            json: true,
        },
        Commands::Notify {
            body: "cli-note".to_owned(),
            agent: Some("cli-demo".to_owned()),
        },
        Commands::Questions {
            pending: true,
            limit: 10,
            json: true,
        },
        Commands::Memory {
            cmd: MemoryCmd::Append {
                note: "cli memory note".to_owned(),
                long_term: true,
                daily: None,
                agent: None,
            },
        },
        Commands::Memory {
            cmd: MemoryCmd::List { json: true },
        },
        Commands::Memory {
            cmd: MemoryCmd::Show {
                path: Some("MEMORY.md".to_owned()),
                long_term: false,
                daily: false,
                agent: None,
            },
        },
        Commands::Memory {
            cmd: MemoryCmd::Search {
                query: "memory".to_owned(),
                limit: 5,
                json: true,
            },
        },
        Commands::Metric {
            cmd: MetricCmd::Record {
                name: "cli_ms".to_owned(),
                value: 3.5,
                unit: Some("ms".to_owned()),
                agent: Some("cli-demo".to_owned()),
            },
        },
        Commands::Metric {
            cmd: MetricCmd::List {
                agent: Some("cli-demo".to_owned()),
                name: None,
                limit: 10,
                json: true,
            },
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::Init {
                target: "cli-demo:daily-check".to_owned(),
                template: "default".to_owned(),
                schedule: Some("0 7 * * *".to_owned()),
                description: Some("CLI routine test".to_owned()),
                instructions: Some("echo routine-ok\n".to_owned()),
                instructions_stdin: false,
            },
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::List {
                agent: Some("cli-demo".to_owned()),
                all: false,
                json: true,
            },
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::List {
                agent: None,
                all: true,
                json: false,
            },
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::Show {
                target: "cli-demo:daily-check".to_owned(),
            },
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::Edit {
                target: "cli-demo:daily-check".to_owned(),
                stdin: false,
                file: Some(routine_edit_file.display().to_string()),
            },
        },
        Commands::Run {
            target: "cli-demo:daily-check".to_owned(),
            prompt: None,
            calibrate: false,
            wait: true,
            json: true,
        },
        Commands::Pause {
            target: "cli-demo:daily-check".to_owned(),
        },
        Commands::Unpause {
            target: "cli-demo:daily-check".to_owned(),
        },
        Commands::Routine {
            cmd: fleet_cli::args::RoutineCmd::Delete {
                target: "cli-demo:daily-check".to_owned(),
            },
        },
        Commands::Schedule {
            cmd: ScheduleCmd::Add {
                target: "cli-demo".to_owned(),
                at: "+1h".to_owned(),
                prompt: None,
            },
        },
        Commands::Schedule {
            cmd: ScheduleCmd::List {
                all: false,
                json: true,
            },
        },
        Commands::Secret {
            cmd: SecretCmd::Set {
                key: "DEMO_SECRET".to_owned(),
                value: Some("shh".to_owned()),
                stdin: false,
            },
        },
        Commands::Secret {
            cmd: SecretCmd::List,
        },
        Commands::Secret {
            cmd: SecretCmd::Delete {
                key: "DEMO_SECRET".to_owned(),
            },
        },
        Commands::Telegram {
            cmd: TelegramCmd::Disable,
        },
    ] {
        assert_eq!(execute(cmd, paths).await.unwrap(), CliOutcome::Exit(0));
    }

    // Exercise Logs, Rate, Cancel, and Ask/Answer through CLI execute too.
    let sessions = daemon.service.list_sessions(None, 5).await.unwrap();
    let sid = sessions[0].id.as_str().to_owned();
    for cmd in [
        Commands::Logs {
            session_id: sid.clone(),
            raw: false,
            json: true,
        },
        Commands::Logs {
            session_id: sid.clone(),
            raw: true,
            json: false,
        },
        Commands::Rate {
            session_id: sid.clone(),
            rating: 5,
            note: Some("great".to_owned()),
        },
        Commands::Cancel { session_id: sid },
    ] {
        assert_eq!(execute(cmd, paths).await.unwrap(), CliOutcome::Exit(0));
    }

    // Operator `fleet ask --wait-secs 0` returns exit code 75, then `fleet answer` answers it.
    assert_eq!(
        execute(
            Commands::Ask {
                question: "proceed?".to_owned(),
                options: vec!["yes".to_owned()],
                wait_secs: Some(0),
                json: true,
            },
            paths,
        )
        .await
        .unwrap(),
        CliOutcome::Exit(75)
    );
    let pending = daemon
        .service
        .list_questions(Some(fleet_core::message::QuestionStatus::Pending), 10)
        .await
        .unwrap();
    assert_eq!(
        execute(
            Commands::Answer {
                question_id: pending[0].id.as_str().to_owned(),
                answer: "yes".to_owned(),
            },
            paths,
        )
        .await
        .unwrap(),
        CliOutcome::Exit(0)
    );

    daemon.shutdown().await;
}

#[tokio::test]
async fn pre_check_skips_and_circuit_breaker_trips() {
    use fleet_core::agent::ScheduleState;

    let daemon = TestDaemon::start().await;

    // 1. pre_check exiting non-zero skips cleanly and does not increment consecutive failures.
    let skip_id = AgentId::new("precheck-skip").unwrap();
    let skip_md = r#"---
name: precheck-skip
description: Skipped by pre_check
enabled: true
harness: script
workspace: readonly
delivery: report
pre_check: "exit 1"
guardrails:
  max_consecutive_failures: 2
---
echo "SHOULD_NOT_RUN"
"#;
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: skip_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &skip_id, skip_md)
        .await
        .unwrap();

    let s = daemon
        .service
        .trigger_agent(&Caller::Operator, &skip_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let done = daemon.service.wait_for_session(&s.id).await.unwrap();
    assert_eq!(done.status, SessionStatus::Skipped);
    let detail = daemon.service.get_agent_detail(&skip_id).await.unwrap();
    assert!(matches!(
        detail.summary.runtime.schedule_state,
        ScheduleState::Active {
            consecutive_failures: 0
        }
    ));

    // 2. Two real failures trip the circuit breaker (max_consecutive_failures: 2).
    let fail_id = AgentId::new("flaky-breaker").unwrap();
    let fail_md = r#"---
name: flaky-breaker
description: Always fails
enabled: true
harness: script
workspace: readonly
delivery: report
guardrails:
  max_consecutive_failures: 2
---
echo "boom" >&2
exit 1
"#;
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: fail_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &fail_id, fail_md)
        .await
        .unwrap();

    for _ in 0..2 {
        let s = daemon
            .service
            .trigger_agent(&Caller::Operator, &fail_id, TriggerKind::Manual, None)
            .await
            .unwrap();
        let done = daemon.service.wait_for_session(&s.id).await.unwrap();
        assert_eq!(done.status, SessionStatus::Failed);
    }

    let detail = daemon.service.get_agent_detail(&fail_id).await.unwrap();
    assert!(
        matches!(
            detail.summary.runtime.schedule_state,
            ScheduleState::CircuitTripped {
                consecutive_failures: 2,
                ..
            }
        ),
        "expected CircuitTripped after 2 failures, got {:?}",
        detail.summary.runtime.schedule_state
    );

    daemon.shutdown().await;
}

#[tokio::test]
async fn overlap_queue_serializes_runs_and_enforces_max_turns_guardrail() {
    let daemon = TestDaemon::start().await;
    let marker_file = daemon.paths.home.join("overlap.log");

    // 1. overlap: queue serializes two concurrent runs of the same agent.
    let queue_id = AgentId::new("queued-worker").unwrap();
    let queue_md = format!(
        r#"---
name: queued-worker
description: Serialized queue worker
enabled: true
harness: script
workspace: readonly
delivery: report
overlap: queue
---
echo "START:$FLEET_RUN_ID" >> "{marker}"
sleep 0.25
echo "END:$FLEET_RUN_ID" >> "{marker}"
echo "FLEET_SUMMARY=ok"
"#,
        marker = marker_file.display()
    );
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: queue_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &queue_id, &queue_md)
        .await
        .unwrap();

    let s1 = daemon
        .service
        .trigger_agent(&Caller::Operator, &queue_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let s2 = daemon
        .service
        .trigger_agent(&Caller::Operator, &queue_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let r1 = daemon.service.wait_for_session(&s1.id).await.unwrap();
    let r2 = daemon.service.wait_for_session(&s2.id).await.unwrap();
    assert_eq!(r1.status, SessionStatus::Completed);
    assert_eq!(r2.status, SessionStatus::Completed);

    let lines: Vec<String> = std::fs::read_to_string(&marker_file)
        .unwrap()
        .lines()
        .map(str::to_owned)
        .collect();
    assert_eq!(lines.len(), 4);
    // First run must END before second run STARTs (no interleaving).
    assert!(lines[0].starts_with("START:"));
    assert!(lines[1].starts_with("END:"));
    assert_eq!(&lines[0][6..], &lines[1][4..]);
    assert!(lines[2].starts_with("START:"));
    assert!(lines[3].starts_with("END:"));
    assert_eq!(&lines[2][6..], &lines[3][4..]);

    // 2. max_turns: 1 fails a session that emits 2 turns.
    let turns_id = AgentId::new("too-many-turns").unwrap();
    let turns_md = r#"---
name: too-many-turns
description: Exceeds max_turns
enabled: true
harness: script
workspace: readonly
delivery: report
guardrails:
  max_turns: 1
---
echo "FLEET_SUMMARY=turn 1"
echo "FLEET_SUMMARY=turn 2"
"#;
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: turns_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &turns_id, turns_md)
        .await
        .unwrap();

    let s = daemon
        .service
        .trigger_agent(&Caller::Operator, &turns_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let done = daemon.service.wait_for_session(&s.id).await.unwrap();
    assert_eq!(done.status, SessionStatus::Failed);
    assert!(done.error.as_deref().unwrap_or("").contains("max_turns"));

    daemon.shutdown().await;
}

#[tokio::test]
async fn lane_workspace_injects_verified_worktree_env_and_tears_down_unchanged() {
    use std::os::unix::fs::PermissionsExt;
    use std::process::Command as StdCommand;

    let daemon = TestDaemon::start().await;
    let repo_dir = daemon.paths.home.join("sample-repo");
    let lane_dir = daemon.paths.home.join("sample-repo-lane-0");
    let teardown_marker = daemon.paths.home.join("teardown.called");
    std::fs::create_dir_all(&repo_dir).unwrap();

    // Initialize a real git repo with a `main` branch so `git status` and `rev-list main..HEAD` work.
    let run_git = |dir: &std::path::Path, args: &[&str]| {
        let out = StdCommand::new("git")
            .args(args)
            .current_dir(dir)
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "git {:?} failed: {}",
            args,
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run_git(&repo_dir, &["init", "-b", "main"]);
    run_git(&repo_dir, &["config", "user.email", "test@fleet.local"]);
    run_git(&repo_dir, &["config", "user.name", "Fleet Test"]);
    std::fs::write(repo_dir.join("README.md"), "hello\n").unwrap();
    run_git(&repo_dir, &["add", "README.md"]);
    run_git(&repo_dir, &["commit", "-m", "initial"]);

    // Provision a bin/worktree script that creates a real git worktree + verified worktree.env,
    // and records `teardown` invocations to `teardown_marker`.
    std::fs::create_dir_all(repo_dir.join("bin")).unwrap();
    let wt_script = repo_dir.join("bin/worktree");
    let script_body = format!(
        r#"#!/bin/sh
set -eu
cmd="$1"
branch="${{2:-}}"
if [ "$cmd" = "next" ]; then
  git branch -D "$branch" >/dev/null 2>&1 || true
  git worktree add -b "$branch" "{lane}" HEAD >/dev/null 2>&1
  gitdir=$(sed 's/^gitdir: //' "{lane}/.git")
  printf 'LANE_PORT=4107\nFLEET_ADMIN_SOCKET=/tmp/leaked-admin.sock\nFLEET_HOME=/tmp/leaked-home\n' > "{lane}/worktree.env"
  cp "{lane}/worktree.env" "$gitdir/worktree.env"
  echo "{lane}"
elif [ "$cmd" = "teardown" ]; then
  echo "$branch" > "{marker}"
  git worktree remove --force "{lane}" >/dev/null 2>&1 || true
fi
"#,
        lane = lane_dir.display(),
        marker = teardown_marker.display()
    );
    std::fs::write(&wt_script, script_body).unwrap();
    std::fs::set_permissions(&wt_script, std::fs::Permissions::from_mode(0o755)).unwrap();

    let agent_id = AgentId::new("lane-checker").unwrap();
    let agent_md = format!(
        r#"---
name: lane-checker
description: Verifies injected worktree.env and scrubbed operator vars
enabled: true
harness: script
repo: "{repo}"
workspace: lane
delivery: pr
---
if [ -n "${{FLEET_ADMIN_SOCKET:-}}" ] || [ -n "${{FLEET_HOME:-}}" ]; then
  echo "ERROR: leaked operator env from worktree.env" >&2
  exit 91
fi
echo "FLEET_SUMMARY=port=$LANE_PORT"
"#,
        repo = repo_dir.display()
    );
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: agent_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: Some(repo_dir.display().to_string()),
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(&Caller::Operator, &agent_id, &agent_md)
        .await
        .unwrap();

    let s = daemon
        .service
        .trigger_agent(&Caller::Operator, &agent_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let done = daemon.service.wait_for_session(&s.id).await.unwrap();
    assert_eq!(done.status, SessionStatus::Completed);
    assert_eq!(done.summary.as_deref(), Some("port=4107"));
    assert!(
        teardown_marker.is_file(),
        "unchanged lane should have triggered `bin/worktree teardown`"
    );

    // Resuming after clean-completion lane teardown re-provisions a fresh lane cleanly.
    let resumed = daemon
        .service
        .resume_session(&Caller::Operator, s.id.as_str(), "check again")
        .await
        .unwrap();
    let resumed_done = daemon.service.wait_for_session(&resumed.id).await.unwrap();
    assert_eq!(resumed_done.status, SessionStatus::Completed);
    assert_eq!(resumed_done.summary.as_deref(), Some("port=4107"));

    daemon.shutdown().await;
}

#[tokio::test]
async fn telegram_mock_server_handles_slash_and_inline_question_callback() {
    use std::sync::{Arc, Mutex};

    use axum::routing::{get, post};
    use axum::{Json, Router};
    use fleet_telegram::{InboundEvent, TelegramClient};

    #[derive(Default)]
    struct MockTgState {
        sent_messages: Vec<serde_json::Value>,
        answered_callbacks: Vec<serde_json::Value>,
        updates_served: bool,
    }

    let state = Arc::new(Mutex::new(MockTgState::default()));
    let st_get = Arc::clone(&state);
    let st_send = Arc::clone(&state);
    let st_cb = Arc::clone(&state);

    let app = Router::new()
        .route(
            "/botTEST_TOKEN/getUpdates",
            get(move || {
                let st = Arc::clone(&st_get);
                async move {
                    let mut guard = st.lock().unwrap();
                    if guard.updates_served {
                        return Json(serde_json::json!({ "ok": true, "result": [] }));
                    }
                    guard.updates_served = true;
                    Json(serde_json::json!({
                        "ok": true,
                        "result": [
                            {
                                "update_id": 100,
                                "message": {
                                    "from": { "id": 4242, "username": "operator" },
                                    "chat": { "id": 4242 },
                                    "text": "/status"
                                }
                            },
                            {
                                "update_id": 101,
                                "message": {
                                    "from": { "id": 9999, "username": "intruder" },
                                    "chat": { "id": 9999 },
                                    "text": "/run triage"
                                }
                            },
                            {
                                "update_id": 102,
                                "callback_query": {
                                    "id": "cb-77",
                                    "from": { "id": 4242, "username": "operator" },
                                    "message": { "chat": { "id": 4242 } },
                                    "data": "ask:q-mock-1:0"
                                }
                            }
                        ]
                    }))
                }
            }),
        )
        .route(
            "/botTEST_TOKEN/sendMessage",
            post(move |Json(body): Json<serde_json::Value>| {
                let st = Arc::clone(&st_send);
                async move {
                    st.lock().unwrap().sent_messages.push(body);
                    Json(serde_json::json!({ "ok": true, "result": { "message_id": 501 } }))
                }
            }),
        )
        .route(
            "/botTEST_TOKEN/answerCallbackQuery",
            post(move |Json(body): Json<serde_json::Value>| {
                let st = Arc::clone(&st_cb);
                async move {
                    st.lock().unwrap().answered_callbacks.push(body);
                    Json(serde_json::json!({ "ok": true, "result": true }))
                }
            }),
        );

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server = tokio::spawn(async move {
        let _ = axum::serve(listener, app).await;
    });

    let base = format!("http://{addr}");
    let client = TelegramClient::new("TEST_TOKEN", 4242, Some(base.as_str())).unwrap();

    // 1. poll_updates keeps only authorized DM slash command & callback (drops intruder update 101)
    //    and reports next_offset = max_raw_id + 1.
    let batch = client.poll_updates(0, 1).await.unwrap();
    assert_eq!(batch.next_offset, Some(103));
    assert_eq!(batch.updates.len(), 2);
    assert_eq!(batch.updates[0].update_id, 100);
    assert!(matches!(
        &batch.updates[0].event,
        InboundEvent::SlashCommand { command, .. } if command == "status"
    ));
    assert_eq!(batch.updates[1].update_id, 102);
    assert!(matches!(
        &batch.updates[1].event,
        InboundEvent::CallbackAnswer { callback_id, question_id, option_index }
        if callback_id == "cb-77" && question_id.as_str() == "q-mock-1" && *option_index == 0
    ));

    // 2. send_question + answer_callback hit the real HTTP endpoints and return message_id.
    let qid = fleet_core::ids::QuestionId::parse("q-mock-1").unwrap();
    let msg_id = client
        .send_question(
            &qid,
            None,
            "Ship release?",
            &["Yes".to_owned(), "No".to_owned()],
        )
        .await
        .unwrap();
    assert_eq!(msg_id, "501");
    client
        .answer_callback("cb-77", "Answered: Yes")
        .await
        .unwrap();

    let guard = state.lock().unwrap();
    assert_eq!(guard.sent_messages.len(), 1);
    assert_eq!(guard.sent_messages[0]["parse_mode"], "HTML");
    assert_eq!(
        guard.sent_messages[0]["text"],
        "<b>Question (q-mock-1):</b>\nShip release?"
    );
    assert_eq!(guard.answered_callbacks.len(), 1);
    assert_eq!(guard.answered_callbacks[0]["callback_query_id"], "cb-77");

    server.abort();
}

#[tokio::test]
async fn telegram_sends_formatted_html_and_falls_back_only_on_entity_parse_errors() {
    use std::sync::{Arc, Mutex};

    use axum::routing::post;
    use axum::{Json, Router};
    use fleet_telegram::TelegramClient;

    #[derive(Default)]
    struct MockState {
        requests: Vec<serde_json::Value>,
        reject_next_html_with: Option<(i64, String)>,
    }

    let state = Arc::new(Mutex::new(MockState::default()));
    let st_send = Arc::clone(&state);

    let app = Router::new().route(
        "/botTEST_TOKEN/sendMessage",
        post(move |Json(body): Json<serde_json::Value>| {
            let st = Arc::clone(&st_send);
            async move {
                let mut guard = st.lock().unwrap();
                guard.requests.push(body.clone());
                if body.get("parse_mode").is_some()
                    && let Some((code, desc)) = guard.reject_next_html_with.take()
                {
                    return Json(serde_json::json!({
                        "ok": false,
                        "error_code": code,
                        "description": desc
                    }));
                }
                let next_id = 600 + guard.requests.len();
                Json(serde_json::json!({
                    "ok": true,
                    "result": { "message_id": next_id }
                }))
            }
        }),
    );

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server = tokio::spawn(async move {
        let _ = axum::serve(listener, app).await;
    });

    let base = format!("http://{addr}");
    let client = TelegramClient::new("TEST_TOKEN", 4242, Some(base.as_str())).unwrap();

    // 1. Rich ops-style Markdown renders to valid Telegram HTML without illegal bold/code nesting.
    let report = "\
Two are running right now: `infra-review` (started 18:02Z) and `issues` (started 18:10Z).

**Production (`infra`, last run 18:02Z):** no problems.
- All 35 prod alarms are OK.
- **#530:** artwork files have no copy outside us-east-1.
- **Access gap:** the `gs-agent-diagnostics` role can't read S3 inventory.";

    let msg_id = client.send_message(report).await.unwrap();
    assert_eq!(msg_id, "601");

    {
        let guard = state.lock().unwrap();
        assert_eq!(guard.requests.len(), 1);
        assert_eq!(guard.requests[0]["parse_mode"], "HTML");
        let sent = guard.requests[0]["text"].as_str().unwrap();
        assert!(
            sent.contains(
                "<b>Production (</b><code>infra</code><b>, last run 18:02Z):</b> no problems."
            ),
            "expected valid split bold/code tags, got:\n{sent}"
        );
        assert!(sent.contains("• All 35 prod alarms are OK."));
        assert!(sent.contains("• <b>#530:</b> artwork files have no copy outside us-east-1."));
        assert!(sent.contains("<code>gs-agent-diagnostics</code>"));
        assert!(!sent.contains("**"));
        assert!(!sent.contains('`'));
    }

    // 2. Entity-parse rejection triggers one plain-text fallback retry without parse_mode.
    state.lock().unwrap().reject_next_html_with = Some((
        400,
        "Bad Request: can't parse entities: unsupported start tag".to_owned(),
    ));
    let fallback_id = client
        .send_message("**Fallback:** use `<agent>` & retry")
        .await
        .unwrap();
    assert_eq!(fallback_id, "603");
    {
        let guard = state.lock().unwrap();
        assert_eq!(guard.requests.len(), 3);
        assert_eq!(guard.requests[1]["parse_mode"], "HTML");
        assert!(guard.requests[2].get("parse_mode").is_none());
        assert_eq!(guard.requests[2]["text"], "Fallback: use <agent> & retry");
    }

    // 3. Non-parse API error (403 Forbidden) surfaces immediately without retrying.
    state.lock().unwrap().reject_next_html_with =
        Some((403, "Forbidden: bot was blocked by the user".to_owned()));
    let err = client.send_message("hello").await.unwrap_err();
    assert!(err.to_string().contains("bot was blocked"));
    assert_eq!(state.lock().unwrap().requests.len(), 4);

    // 4. send_notification preserves block Markdown after an agent prefix.
    let gs = fleet_core::ids::AgentId::new("gs").unwrap();
    let notif_id = client
        .send_notification(Some(&gs), "# Weekly Report\n- All `prod` checks green")
        .await
        .unwrap();
    assert_eq!(notif_id, "605");
    {
        let guard = state.lock().unwrap();
        assert_eq!(guard.requests.len(), 5);
        assert_eq!(guard.requests[4]["parse_mode"], "HTML");
        assert_eq!(
            guard.requests[4]["text"],
            "<b>[gs]</b>\n<b>Weekly Report</b>\n• All <code>prod</code> checks green"
        );
    }

    server.abort();
}

#[tokio::test]
async fn instance_lock_post_check_question_expiry_notify_and_repo_handoff() {
    let daemon = TestDaemon::start().await;
    let bin = env!("CARGO_BIN_EXE_fleet");

    // 1. Exclusive instance lock prevents a second daemon from opening the same FLEET_HOME.
    let second_boot = FleetService::boot(daemon.paths.clone(), FleetConfig::default(), None).await;
    assert!(
        matches!(second_boot, Err(fleet_core::error::FleetError::Conflict(_))),
        "second daemon boot on same FLEET_HOME must fail with Conflict"
    );

    // 2. post_check pass + fail transitions.
    let pass_id = AgentId::new("post-pass").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: pass_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: Some("echo post-ok".to_owned()),
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(
            &Caller::Operator,
            &pass_id,
            "---\nname: post-pass\ndescription: Post check pass\nenabled: true\nharness: script\nworkspace: readonly\ndelivery: report\npost_check: \"echo post-ok\"\n---\necho \"FLEET_SUMMARY=body-ok\"\n",
        )
        .await
        .unwrap();
    let s_pass = daemon
        .service
        .trigger_agent(&Caller::Operator, &pass_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let done_pass = daemon.service.wait_for_session(&s_pass.id).await.unwrap();
    assert_eq!(done_pass.status, SessionStatus::Completed);
    assert_eq!(done_pass.post_check_passed, Some(true));

    let fail_id = AgentId::new("post-fail").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: fail_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: Some("echo bad-check >&2; exit 3".to_owned()),
            },
        )
        .await
        .unwrap();
    daemon
        .service
        .update_agent_source(
            &Caller::Operator,
            &fail_id,
            "---\nname: post-fail\ndescription: Post check fail\nenabled: true\nharness: script\nworkspace: readonly\ndelivery: report\npost_check: \"echo bad-check >&2; exit 3\"\n---\necho \"FLEET_SUMMARY=body-ok\"\n",
        )
        .await
        .unwrap();
    let s_fail = daemon
        .service
        .trigger_agent(&Caller::Operator, &fail_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let done_fail = daemon.service.wait_for_session(&s_fail.id).await.unwrap();
    assert_eq!(done_fail.status, SessionStatus::Failed);
    assert_eq!(done_fail.post_check_passed, Some(false));

    // 3. Cancelling a parked session expires its pending question, and notifications surface in conversation.
    let park_id = AgentId::new("park-cancel").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: park_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();
    let park_md = format!(
        "---\nname: park-cancel\ndescription: Parks then gets cancelled\nenabled: true\nharness: script\nworkspace: readonly\ndelivery: report\n---\n\"{bin}\" notify \"heads up from park-cancel\" >/dev/null\n\"{bin}\" ask \"Continue?\" --wait-secs 0\n[ \"$?\" -eq 75 ] && exit 0\nexit 1\n"
    );
    daemon
        .service
        .update_agent_source(&Caller::Operator, &park_id, &park_md)
        .await
        .unwrap();
    let s_park = daemon
        .service
        .trigger_agent(&Caller::Operator, &park_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let parked = daemon.service.wait_for_session(&s_park.id).await.unwrap();
    assert_eq!(parked.status, SessionStatus::Parked);

    let conv = daemon.service.get_conversation(&park_id, 5).await.unwrap();
    assert_eq!(conv.len(), 1);
    assert!(
        conv[0]
            .notifications
            .iter()
            .any(|n| n.body.contains("heads up from park-cancel")),
        "notifications from `fleet notify` must surface in conversation"
    );

    let pending_before = daemon
        .service
        .list_questions(Some(fleet_core::message::QuestionStatus::Pending), 50)
        .await
        .unwrap();
    assert_eq!(pending_before.len(), 1);

    daemon
        .service
        .cancel_session(&Caller::Operator, s_park.id.as_str())
        .await
        .unwrap();
    let pending_after = daemon
        .service
        .list_questions(Some(fleet_core::message::QuestionStatus::Pending), 50)
        .await
        .unwrap();
    assert!(
        pending_after.is_empty(),
        "cancelling a parked session must expire its pending question"
    );

    // 4. Repo agent handoff injects standing Markdown instructions into runtime context.
    let repo_dir = tempfile::tempdir().unwrap();
    let repo_id = AgentId::new("repo-handoff").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: repo_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: Some(repo_dir.path().display().to_string()),
                description: None,
                workspace: Some(fleet_core::agent::WorkspacePolicy::Readonly),
                delivery: Some(fleet_core::agent::DeliveryPolicy::Report),
                post_check: None,
            },
        )
        .await
        .unwrap();
    let repo_md = format!(
        "---\nname: repo-handoff\ndescription: Repo handoff instructions check\nenabled: true\nharness: script\nrepo: \"{}\"\nworkspace: readonly\ndelivery: report\nhandoff_default: ask\n---\n# UNIQUE_STANDING_RULE_42\nprintf 'FLEET_SUMMARY=briefing_has_rule=%s\\n' \"$(printf '%s' \"$FLEET_BRIEFING\" | grep -c '^# UNIQUE_STANDING_RULE_42$' || true)\"\n",
        repo_dir.path().display()
    );
    daemon
        .service
        .update_agent_source(&Caller::Operator, &repo_id, &repo_md)
        .await
        .unwrap();
    let s_repo = daemon
        .service
        .send_message(
            &Caller::Operator,
            &repo_id,
            "explain architecture",
            Some(fleet_core::agent::HandoffMode::Ask),
        )
        .await
        .unwrap();
    let done_repo = daemon.service.wait_for_session(&s_repo.id).await.unwrap();
    assert_eq!(done_repo.status, SessionStatus::Completed);
    assert_eq!(done_repo.summary.as_deref(), Some("briefing_has_rule=1"));

    daemon.shutdown().await;
}

#[tokio::test]
async fn e2e_tool_approval_forwarding_allow_deny_and_fleet_home_policy_autodenies() {
    let daemon = TestDaemon::start().await;
    let id = AgentId::new("approval-agent").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: Some("Tests bidirectional tool approval forwarding".to_owned()),
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

    // Script requests 3 approvals in sequence:
    // 1. Safe bash command -> forwarded to Decision Gate -> operator clicks Allow.
    // 2. Protected $FLEET_HOME/web.token -> auto-denied immediately by policy filter.
    // 3. Risky git push -> forwarded to Decision Gate -> operator clicks Deny.
    let md = "---\n\
name: approval-agent\n\
description: Tests bidirectional tool approval forwarding\n\
enabled: true\n\
harness: script\n\
workspace: readonly\n\
delivery: report\n\
---\n\
printf 'FLEET_APPROVAL_REQUEST={\"request_id\":\"req-1\",\"tool_name\":\"Bash\",\"input\":{\"command\":\"echo approved\"}}\\n'\n\
read -r r1\n\
printf 'FLEET_APPROVAL_REQUEST={\"request_id\":\"req-2\",\"tool_name\":\"Read\",\"input\":{\"file_path\":\"/Users/me/.local/share/fleet/web.token\"}}\\n'\n\
read -r r2\n\
printf 'FLEET_APPROVAL_REQUEST={\"request_id\":\"req-3\",\"tool_name\":\"Bash\",\"input\":{\"command\":\"git push --force\"}}\\n'\n\
read -r r3\n\
printf 'FLEET_SUMMARY=%s|%s|%s\\n' \"$r1\" \"$r2\" \"$r3\"\n";

    daemon
        .service
        .update_agent_source(&Caller::Operator, &id, md)
        .await
        .unwrap();

    let session = daemon
        .service
        .trigger_agent(&Caller::Operator, &id, TriggerKind::Manual, None)
        .await
        .unwrap();

    let http = reqwest::Client::new();
    let bearer = format!("Bearer {}", daemon.web_token);
    let base_url = format!("http://127.0.0.1:{}", daemon.port);

    // Wait for Question 1 ("echo approved") to appear in pending Decision Gates.
    let q1 = wait_for_pending_question(&daemon, "echo approved").await;
    assert_eq!(q1.options, vec!["Allow".to_owned(), "Deny".to_owned()]);
    let resp1 = http
        .post(format!("{base_url}/api/questions/{}/answer", q1.id))
        .header("authorization", &bearer)
        .json(&serde_json::json!({ "answer": "Allow" }))
        .send()
        .await
        .unwrap();
    assert_eq!(resp1.status(), reqwest::StatusCode::OK);

    // Request 2 (web.token) must be auto-denied without creating any Question, so next pending
    // question must be Request 3 ("git push --force").
    let q3 = wait_for_pending_question(&daemon, "git push --force").await;
    assert_eq!(q3.options, vec!["Allow".to_owned(), "Deny".to_owned()]);
    let resp3 = http
        .post(format!("{base_url}/api/questions/{}/answer", q3.id))
        .header("authorization", &bearer)
        .json(&serde_json::json!({ "answer": "Deny" }))
        .send()
        .await
        .unwrap();
    assert_eq!(resp3.status(), reqwest::StatusCode::OK);

    let done = daemon.service.wait_for_session(&session.id).await.unwrap();
    assert_eq!(done.status, SessionStatus::Completed);
    let summary = done.summary.as_deref().unwrap_or("");
    let parts: Vec<&str> = summary.split('|').collect();
    assert_eq!(parts.len(), 3, "unexpected summary: {summary}");
    assert!(
        parts[0].contains("\"req-1\"") && parts[0].contains("\"allow\""),
        "req-1 should be allowed: {}",
        parts[0]
    );
    assert!(
        parts[1].contains("\"req-2\"") && parts[1].contains("\"deny\""),
        "req-2 (web.token) should be auto-denied: {}",
        parts[1]
    );
    assert!(
        parts[2].contains("\"req-3\"") && parts[2].contains("\"deny\""),
        "req-3 should be denied: {}",
        parts[2]
    );

    // Confirm no pending questions remain and a policy Warning event was persisted.
    let (_, events, _) = daemon
        .service
        .get_session_detail(session.id.as_str())
        .await
        .unwrap();
    assert!(
        events.iter().any(|e| matches!(
            &e.event,
            fleet_core::session::SessionEventKind::Warning { text } if text.contains("web.token")
        )),
        "expected policy auto-deny Warning event for web.token"
    );

    daemon.shutdown().await;
}

async fn wait_for_pending_question(
    daemon: &TestDaemon,
    needle: &str,
) -> fleet_core::message::QuestionRecord {
    for _ in 0..100 {
        let pending = daemon
            .service
            .list_questions(Some(fleet_core::message::QuestionStatus::Pending), 20)
            .await
            .unwrap();
        if let Some(q) = pending.into_iter().find(|q| q.body.contains(needle)) {
            return q;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    panic!("timed out waiting for pending approval question containing '{needle}'");
}

#[tokio::test]
async fn e2e_security_invariants_daily_memory_nonce_exchange_and_headers() {
    let daemon = TestDaemon::start().await;

    // 1. Seed a peer agent's notes so we can verify cross-agent reads remain allowed.
    let peer_id = AgentId::new("peer-agent").unwrap();
    daemon
        .service
        .write_memory(
            &Caller::Operator,
            &fleet_core::ids::RelMemoryPath::for_agent(&peer_id),
            "# Peer Notes\nreadable by other agents\n",
        )
        .await
        .unwrap();

    // 2. Unprivileged agent: cannot write daily log or MEMORY.md, CAN read peer notes, CAN write own notes.
    let reader_id = AgentId::new("scoped-reader").unwrap();
    let reader_sid = fleet_core::ids::SessionId::generate();
    let unpriv_caller = Caller::Agent(fleet_core::caller::SessionAuth {
        session_id: reader_sid,
        agent_id: reader_id.clone(),
        capabilities: Vec::new(),
    });
    assert!(
        daemon
            .service
            .append_memory(
                &unpriv_caller,
                &fleet_core::message::MemoryTarget::Daily { date: None },
                "should fail without WriteSharedMemory",
            )
            .await
            .is_err()
    );
    assert!(
        daemon
            .service
            .append_memory(
                &unpriv_caller,
                &fleet_core::message::MemoryTarget::AgentSelf,
                "own agent note succeeds",
            )
            .await
            .is_ok()
    );
    let peer_text = daemon
        .service
        .read_memory(&fleet_core::ids::RelMemoryPath::for_agent(&peer_id))
        .await
        .unwrap();
    assert!(peer_text.contains("readable by other agents"));

    // 3. Agent WITH WriteSharedMemory CAN write today's daily log.
    let writer_caller = Caller::Agent(fleet_core::caller::SessionAuth {
        session_id: fleet_core::ids::SessionId::generate(),
        agent_id: reader_id,
        capabilities: vec![fleet_core::agent::AgentCapability::WriteSharedMemory],
    });
    assert!(
        daemon
            .service
            .append_memory(
                &writer_caller,
                &fleet_core::message::MemoryTarget::Daily { date: None },
                "allowed with WriteSharedMemory",
            )
            .await
            .is_ok()
    );

    // 4. Single-use `/api/auth/nonce` exchanges once at `/auth?nonce=...` and rejects replay,
    //    plus defensive security headers are attached to dashboard responses.
    let http = reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .unwrap();
    let base_url = format!("http://127.0.0.1:{}", daemon.port);
    let nonce_resp = http
        .post(format!("{base_url}/api/auth/nonce"))
        .header("authorization", format!("Bearer {}", daemon.web_token))
        .send()
        .await
        .unwrap();
    assert_eq!(nonce_resp.status(), reqwest::StatusCode::OK);
    let nonce_body: fleet_api::AuthNonceResponse = nonce_resp.json().await.unwrap();

    let first_use = http
        .get(format!("{base_url}/auth?nonce={}", nonce_body.nonce))
        .send()
        .await
        .unwrap();
    assert_eq!(first_use.status(), reqwest::StatusCode::SEE_OTHER);
    assert!(first_use.headers().contains_key("set-cookie"));
    assert!(first_use.headers().contains_key("content-security-policy"));
    assert_eq!(
        first_use
            .headers()
            .get("x-frame-options")
            .and_then(|v| v.to_str().ok()),
        Some("DENY")
    );
    assert_eq!(
        first_use
            .headers()
            .get("x-content-type-options")
            .and_then(|v| v.to_str().ok()),
        Some("nosniff")
    );

    // Replaying the same single-use nonce must fail with 401 Unauthorized.
    let replay = http
        .get(format!("{base_url}/auth?nonce={}", nonce_body.nonce))
        .send()
        .await
        .unwrap();
    assert_eq!(replay.status(), reqwest::StatusCode::UNAUTHORIZED);

    daemon.shutdown().await;
}

#[tokio::test]
async fn ops_session_and_cli_self_observability_end_to_end() {
    let daemon = TestDaemon::start().await;
    let bin = env!("CARGO_BIN_EXE_fleet");

    let ops_id = AgentId::new("ops").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: ops_id.clone(),
                template: AgentTemplate::Ops,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

    let worker_id = AgentId::new("worker").unwrap();
    daemon
        .service
        .create_agent(
            &Caller::Operator,
            CreateAgentInput {
                name: worker_id.clone(),
                template: AgentTemplate::Workspace,
                harness: Some(HarnessKind::Script),
                repo: None,
                description: None,
                workspace: None,
                delivery: None,
                post_check: None,
            },
        )
        .await
        .unwrap();

    daemon
        .service
        .create_routine(
            &Caller::Operator,
            &worker_id,
            fleet_runtime::CreateRoutineInput {
                name: fleet_core::ids::RoutineId::new("check").unwrap(),
                template: fleet_core::routine::RoutineTemplate::Default,
                schedule: Some("0 */4 * * *".to_owned()),
                description: None,
                instructions: Some("echo check\n".to_owned()),
            },
        )
        .await
        .unwrap();

    // Regular workspace agent MUST be forbidden from fleet-wide status/doctor endpoints.
    let worker_md = format!(
        r#"---
name: worker
description: Worker scope test
harness: script
workspace: readonly
delivery: report
---
set -eu
if "{bin}" status --json >/dev/null 2>&1; then exit 11; fi
echo "FLEET_SUMMARY=worker-scoped-ok"
"#
    );
    daemon
        .service
        .update_agent_source(&Caller::Operator, &worker_id, &worker_md)
        .await
        .unwrap();
    let ws = daemon
        .service
        .trigger_agent(&Caller::Operator, &worker_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let wd = daemon.service.wait_for_session(&ws.id).await.unwrap();
    assert_eq!(wd.status, SessionStatus::Completed);
    assert_eq!(wd.summary.as_deref(), Some("worker-scoped-ok"));

    // Trigger a deterministic daemon failure alert, then verify `ops` can read status, doctor,
    // and the deterministic notification over `agent.sock`.
    let fail_md = r"---
name: worker
description: Worker failure test
harness: script
workspace: readonly
delivery: report
notify: quiet
---
exit 2
";
    daemon
        .service
        .update_agent_source(&Caller::Operator, &worker_id, fail_md)
        .await
        .unwrap();
    let fail_s = daemon
        .service
        .trigger_agent(&Caller::Operator, &worker_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    assert_eq!(
        daemon
            .service
            .wait_for_session(&fail_s.id)
            .await
            .unwrap()
            .status,
        SessionStatus::Failed
    );

    let ops_md = format!(
        r#"---
name: ops
description: Ops observability test
harness: script
workspace: readonly
delivery: report
channel: telegram_default
capabilities:
  - dispatch_agents
  - manage_schedules
  - write_shared_memory
---
set -eu
"{bin}" status --json >/dev/null
"{bin}" routine list --all --json | grep -q '"agent_id": "worker"'
doctor_out=$("{bin}" doctor --json || true)
printf '%s' "$doctor_out" | tr -d '\n ' | grep -q '"name":"daemon","ok":true'
printf '%s' "$doctor_out" | tr -d '\n ' | grep -q '"name":"daemon:PATH"'
"{bin}" notifications --since 24h --json | grep -q '"source": "daemon"'
echo "FLEET_SUMMARY=ops-observed-all"
"#
    );
    daemon
        .service
        .update_agent_source(&Caller::Operator, &ops_id, &ops_md)
        .await
        .unwrap();
    let os = daemon
        .service
        .trigger_agent(&Caller::Operator, &ops_id, TriggerKind::Manual, None)
        .await
        .unwrap();
    let od = daemon.service.wait_for_session(&os.id).await.unwrap();
    assert_eq!(
        od.status,
        SessionStatus::Completed,
        "ops failed: {:?}",
        od.error
    );
    assert_eq!(od.summary.as_deref(), Some("ops-observed-all"));

    daemon.shutdown().await;
}
