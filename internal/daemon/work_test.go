package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

func patrolSnapshot() fleet.ExecutionSnapshot {
	rid := fleet.RoutineID("patrol")
	return fleet.ExecutionSnapshot{
		Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly, Notify: fleet.NotifyQuiet,
		RoutineID: &rid, Guardrails: fleet.DefaultGuardrails(), Instructions: "exit 99",
	}
}

func workSession(t *testing.T, d *Daemon, agent fleet.AgentID, trigger fleet.TriggerKind) fleet.SessionRecord {
	t.Helper()
	ctx := t.Context()
	s, err := d.db.InsertSession(ctx, store.NewSession{ID: fleet.NewSessionID(), AgentID: agent, Snapshot: patrolSnapshot(), Trigger: trigger, WorkspaceMode: fleet.ResolvedReadonly})
	if err != nil {
		t.Fatal(err)
	}
	s, err = d.db.MarkSessionRunning(ctx, s.ID, t.TempDir(), nil, fleet.ResolvedReadonly)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWorkOwnershipAndResolution(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	op := fleet.OperatorCaller()
	gs := workSession(t, d, "gs", fleet.TriggerSchedule)
	other := workSession(t, d, "other", fleet.TriggerManual)
	caller := fleet.AgentCaller(fleet.SessionAuth{AgentID: "gs", SessionID: gs.ID})
	peer := fleet.AgentCaller(fleet.SessionAuth{AgentID: "other", SessionID: other.ID})
	dispatch := fleet.AgentCaller(fleet.SessionAuth{AgentID: "ops", SessionID: fleet.NewSessionID(), Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	r := fleet.Report{Kind: "work", Key: "565", State: "blocked", Detail: "waiting for review"}
	if err := d.Report(ctx, op, r); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("operator report: %v", err)
	}
	for range 100 {
		if err := d.Report(ctx, caller, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Report(ctx, caller, r); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("quota: %v", err)
	}
	if err := d.Report(ctx, peer, r); err != nil {
		t.Fatal(err)
	}
	if _, err := d.OpenWork(ctx, peer, &gs.AgentID); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("cross-agent filter: %v", err)
	}
	for _, c := range []fleet.Caller{caller, peer, dispatch, op} {
		rows, err := d.OpenWork(ctx, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		if auth, ok := c.AgentAuth(); ok && !auth.Has(fleet.CapDispatchAgents) {
			if len(rows) != 1 || rows[0].Agent != auth.AgentID {
				t.Fatalf("leaked work: %+v", rows)
			}
		} else if len(rows) != 2 {
			t.Fatalf("missing global work: %+v", rows)
		}
	}
	if _, err := d.db.FinishSession(ctx, gs.ID, store.FinishSessionUpdate{Status: fleet.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	r.State = "dismissed"
	if err := d.ResolveWork(ctx, dispatch, "gs", r, 0); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("agent operator access: %v", err)
	}
	if err := d.ResolveWork(ctx, op, "gs", r, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := d.OpenWork(ctx, op, nil)
	if err != nil || len(rows) != 1 || rows[0].Agent != "other" {
		t.Fatalf("wrong resolution: %+v %v", rows, err)
	}
	stats, err := d.db.ListAgentRosterStats(ctx, []fleet.AgentID{"gs"})
	if err != nil || stats["gs"].LatestSession.Outcome != "blocked" {
		t.Fatalf("lost history: %v %+v", err, stats)
	}
}

func TestCollectorHealth(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	op := fleet.OperatorCaller()
	rid := fleet.RoutineID("patrol")
	aid := fleet.AgentID("ops")
	run := func(cmd string, want fleet.SessionStatus) {
		t.Helper()
		snap := patrolSnapshot()
		snap.PreCheck = &cmd
		s, err := d.db.InsertSession(ctx, store.NewSession{ID: fleet.NewSessionID(), AgentID: aid, Snapshot: snap, Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
		if err != nil {
			t.Fatal(err)
		}
		status, err := d.runPipelineNew(s, sessionOpening{}, NewSessionController(ctx, fleet.StatusQueued))
		if err != nil {
			status = d.handlePipelineError(ctx, s.ID, aid, s.Snapshot, err)
		}
		if status != want {
			t.Fatalf("%q: %s %v", cmd, status, err)
		}
	}
	run("echo FLEET_CHECK=bad", fleet.StatusFailed)
	run("exit 1", fleet.StatusSkipped)
	rt, err := d.db.GetRuntime(ctx, aid, &rid)
	if err != nil || rt.ScheduleState.ConsecutiveFailures != 1 {
		t.Fatalf("plain skip reset: %+v %v", rt, err)
	}
	run(`echo warning >&2; echo 'FLEET_CHECK={"state":"healthy","coverage":["db","web"],"detail":"ready"}'`, fleet.StatusSkipped)
	rt, err = d.db.GetRuntime(ctx, aid, &rid)
	if err != nil || rt.ScheduleState.ConsecutiveFailures != 0 {
		t.Fatalf("collector failed to reset: %+v %v", rt, err)
	}
	counts, err := d.db.CollectHealthCounts(ctx, &aid)
	if err != nil || counts.LastOpsCompletedAt == nil {
		t.Fatalf("missing watchdog checkin: %v", err)
	}
	rows, err := d.OpenWork(ctx, op, nil)
	if err != nil || len(rows) != 2 || rows[0].Key != "db" || rows[1].Key != "web" {
		t.Fatalf("collector: %+v %v", rows, err)
	}
}

func TestExpiryOnlyAfterLastQuestionAndNeverAfterAnswer(t *testing.T) {
	cfg := fleet.DefaultConfig()
	cfg.QuestionTTLMinutes = map[string]uint32{" ops:patrol ": 1}
	d := bootTestDaemon(t, cfg, nil)
	ctx := context.Background()
	for _, trigger := range []fleet.TriggerKind{fleet.TriggerManual, fleet.TriggerMessage, fleet.TriggerOneShot, fleet.TriggerSchedule} {
		s := workSession(t, d, "ops", trigger)
		ask := func() fleet.QuestionRecord {
			q, err := d.db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &s.ID, AgentID: &s.AgentID, Body: "Alert?"})
			if err != nil {
				t.Fatal(err)
			}
			return q
		}
		first := ask()
		for _, st := range []fleet.SessionStatus{fleet.StatusParking, fleet.StatusParked} {
			if _, err := d.db.TransitionSession(ctx, s.ID, st, nil); err != nil {
				t.Fatal(err)
			}
		}
		second := ask()
		if trigger == fleet.TriggerSchedule {
			if _, err := d.db.AnswerQuestion(ctx, first.ID, "yes"); err != nil {
				t.Fatal(err)
			}
		}
		d.expireParkedQuestions(ctx, second.CreatedAt.Time.Add(time.Minute))
		if trigger == fleet.TriggerOneShot {
			if _, err := d.resumeSessionInternal(ctx, s.ID, "late answer", fleet.SessionEventKind{Kind: fleet.EventAnswer}, resumeOpts{fromAnswer: true}); !fleet.IsKind(err, fleet.ErrConflict) {
				t.Fatalf("late answer revived expired session: %v", err)
			}
		}
		got, _, err := d.db.GetSession(ctx, s.ID)
		want := fleet.StatusParked
		if trigger == fleet.TriggerOneShot {
			want = fleet.StatusCancelled
		}
		if err != nil || got.Status != want {
			t.Fatalf("trigger %s: %s %v", trigger, got.Status, err)
		}
	}
}

func TestDoctorRejectsNonExecutableWorktree(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "worktree"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	a := fleet.AgentDef{Meta: fleet.AgentMeta{Name: "gs", Repo: &dir, Workspace: fleet.WorkspaceLane}}
	checks := readinessChecks(fleet.DefaultConfig(), []fleet.AgentDef{a})
	if len(checks) != 1 || checks[0].OK || !strings.Contains(checks[0].Detail, "executable") {
		t.Fatalf("bad lane: %+v", checks)
	}
}

func TestExpiringLanePreservesUnfinishedChanges(t *testing.T) {
	cfg := fleet.DefaultConfig()
	cfg.QuestionTTLMinutes = map[string]uint32{"ops:patrol": 60}
	d := bootTestDaemon(t, cfg, nil)
	ctx := t.Context()
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "initial")
	if err := os.Mkdir(filepath.Join(repo, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "bin", "worktree"), []byte("#!/bin/sh\n[ \"$1\" = teardown ] && git worktree remove \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"clean", "dirty"} {
		lane := filepath.Join(repo, branch)
		git("worktree", "add", "-b", branch, lane, "main")
		if branch == "dirty" {
			if err := os.WriteFile(filepath.Join(lane, "fix"), []byte("unfinished"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		snap := patrolSnapshot()
		snap.Repo = &repo
		snap.WorkspacePolicy = fleet.WorkspaceLane
		s, err := d.db.InsertSession(ctx, store.NewSession{ID: fleet.NewSessionID(), AgentID: "ops", Snapshot: snap, Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedLane})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.db.MarkSessionRunning(ctx, s.ID, lane, &branch, fleet.ResolvedLane); err != nil {
			t.Fatal(err)
		}
		if _, err = d.db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &s.ID, AgentID: &s.AgentID, Body: "alert?"}); err != nil {
			t.Fatal(err)
		}
		for _, st := range []fleet.SessionStatus{fleet.StatusParking, fleet.StatusParked} {
			if _, err = d.db.TransitionSession(ctx, s.ID, st, nil); err != nil {
				t.Fatal(err)
			}
		}
		d.expireParkedQuestions(ctx, time.Now().Add(2*time.Hour))
		d.wg.Wait()
		if _, err := os.Stat(lane); branch == "clean" && !os.IsNotExist(err) || branch == "dirty" && err != nil {
			t.Fatalf("%s lane: %v", branch, err)
		}
	}
}

func TestBootValidatesPolicyTargets(t *testing.T) {
	cfg := fleet.DefaultConfig()
	cfg.CoverageMaxAgeMinutes = map[string]uint32{"gs-web": 10}
	if _, err := Boot(t.Context(), fleet.Paths{}, cfg, nil); err == nil || !strings.Contains(err.Error(), "coverage_max_age_minutes") {
		t.Fatalf("invalid target: %v", err)
	}
	cfg.CoverageMaxAgeMinutes = map[string]uint32{" gs:web ": 10}
	d := bootTestDaemon(t, cfg, nil)
	if d.Config().CoverageMaxAgeMinutes["gs:web"] != 10 || cfg.CoverageMaxAgeMinutes[" gs:web "] != 10 {
		t.Fatal("boot should canonicalize an independent config")
	}
}

func TestRetryParkedAnswerAfterCapacityReturns(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	s := workSession(t, d, "ops", fleet.TriggerSchedule)
	q, err := d.db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &s.ID, Body: "Proceed?"})
	if err != nil {
		t.Fatal(err)
	}
	// The answer lands after inline handoff, while SQLite still says running.
	if _, err := d.db.AnswerQuestion(ctx, q.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	if err := d.db.ParkForQuestion(ctx, s.ID, q.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.TransitionSession(ctx, s.ID, fleet.StatusParked, nil); err != nil {
		t.Fatal(err)
	}
	ids := make([]fleet.SessionID, maxConcurrentSessions)
	for i := range ids {
		ids[i] = fleet.NewSessionID()
		if err := d.reg.reserveSlot(ids[i], NewSessionController(ctx, fleet.StatusRunning)); err != nil {
			t.Fatal(err)
		}
	}
	d.retryParkedAnswers(ctx)
	for _, id := range ids {
		d.reg.releaseSlot(id)
	}
	pending, err := d.db.PendingAnswers(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != q.ID {
		t.Fatalf("lost answer %+v %v", pending, err)
	}
	d.retryParkedAnswers(ctx)
	pending, err = d.db.PendingAnswers(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("answer not consumed %+v %v", pending, err)
	}
}

func TestOverlappingWorkAndStandaloneOutcome(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	earlier := workSession(t, d, "gs", fleet.TriggerManual)
	latest := workSession(t, d, "gs", fleet.TriggerManual)
	r := fleet.Report{Kind: "work", Key: "issue-1", State: "in_progress", Detail: "started"}
	if err := d.db.Report(ctx, latest.ID, r); err != nil {
		t.Fatal(err)
	}
	if err := d.db.Report(ctx, latest.ID, fleet.Report{Kind: "outcome", State: "blocked", Detail: "quota"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.FinishSession(ctx, latest.ID, store.FinishSessionUpdate{Status: fleet.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	r.State = "verified"
	if err := d.db.Report(ctx, earlier.ID, r); err != nil {
		t.Fatal(err)
	}
	items, err := d.OpenWork(ctx, fleet.OperatorCaller(), nil)
	if err != nil || len(items) != 1 || items[0].Detail != "quota" || !items[0].Attention {
		t.Fatalf("independent block lost: %+v %v", items, err)
	}
	decision := fleet.Report{Kind: "outcome", Key: string(latest.ID), State: "acknowledged", Detail: "quota restored"}
	if err := d.ResolveWork(ctx, fleet.OperatorCaller(), "gs", decision, items[0].Revision+1); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("stale decision: %v", err)
	}
	if err := d.ResolveWork(ctx, fleet.OperatorCaller(), "gs", decision, items[0].Revision); err != nil {
		t.Fatal(err)
	}
	if items, err := d.OpenWork(ctx, fleet.OperatorCaller(), nil); err != nil || len(items) != 0 {
		t.Fatalf("remaining items: %+v %v", items, err)
	}
}

func TestRoutineAlertRecovery(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	run := func(outcome, coverage string) fleet.SessionID {
		t.Helper()
		s := workSession(t, d, "gs", fleet.TriggerSchedule)
		if coverage != "" {
			if err := d.db.Report(ctx, s.ID, fleet.Report{Kind: "coverage", Key: "web", State: fleet.ReportState(coverage), Detail: "inventory"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.db.Report(ctx, s.ID, fleet.Report{Kind: "outcome", State: fleet.ReportState(outcome), Detail: "routine result"}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.FinishSession(ctx, s.ID, store.FinishSessionUpdate{Status: fleet.StatusCompleted}); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	check := func(n int) []fleet.WorkItem {
		t.Helper()
		rows, err := d.OpenWork(ctx, fleet.OperatorCaller(), nil)
		if err != nil || len(rows) != n {
			t.Fatalf("expected %d open items, got %+v %v", n, rows, err)
		}
		return rows
	}
	for range 13 {
		run("partial", "partial")
	}
	check(1)
	run("healthy", "healthy")
	if check(1)[0].Attention {
		t.Fatal("recovered check still alerting")
	}
	first := run("blocked", "")
	last := run("blocked", "")
	if got := check(2)[0]; got.Session != last || got.Key != string(last) {
		t.Fatalf("stale session link: %+v", got)
	}
	if err := d.ResolveWork(ctx, fleet.OperatorCaller(), "gs", fleet.Report{Kind: "outcome", Key: string(first), State: "acknowledged", Detail: "old"}, 0); err == nil {
		t.Fatal("old acknowledgement cleared newer run")
	}
	run("no_work", "")
	check(1)
	run("failed", "")
	quiet := func(routine fleet.RoutineID) {
		t.Helper()
		snap := patrolSnapshot()
		snap.RoutineID = &routine
		s, err := d.db.InsertSession(ctx, store.NewSession{ID: fleet.NewSessionID(), AgentID: "gs", Snapshot: snap, Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.TransitionSession(ctx, s.ID, fleet.StatusPreparing, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.FinishSession(ctx, s.ID, store.FinishSessionUpdate{Status: fleet.StatusSkipped, Check: &fleet.CheckResult{State: fleet.OutcomeNoWork, Detail: "empty"}}); err != nil {
			t.Fatal(err)
		}
	}
	quiet("other")
	check(2)
	quiet("patrol")
	check(1)
}

func TestAnswerCommittedAtCapacity(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := t.Context()
	s := workSession(t, d, "gs", fleet.TriggerSchedule)
	q, err := d.db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &s.ID, Body: "Proceed?"})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []fleet.SessionStatus{fleet.StatusParking, fleet.StatusParked} {
		if _, err := d.db.TransitionSession(ctx, s.ID, st, nil); err != nil {
			t.Fatal(err)
		}
	}
	cleanup := fleet.NewSessionID()
	ctrl := NewSessionController(ctx, fleet.StatusCancelled)
	if !d.reg.reserveCleanup(cleanup, ctrl) {
		t.Fatal("could not reserve cleanup")
	}
	if err := d.reg.reserveSlot(cleanup, ctrl); err == nil || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("unclear conflict: %v", err)
	}
	d.reg.getController(cleanup).RequestCancel()
	if ctrl.Context().Err() == nil {
		t.Fatal("cleanup context not cancelled")
	}
	defer d.reg.releaseSlot(cleanup)
	for range maxConcurrentSessions {
		id := fleet.NewSessionID()
		if err := d.reg.reserveSlot(id, NewSessionController(ctx, fleet.StatusRunning)); err != nil {
			t.Fatal(err)
		}
		defer d.reg.releaseSlot(id)
	}
	got, resumed, err := d.AnswerQuestion(ctx, fleet.OperatorCaller(), q.ID, "yes")
	if err != nil || resumed != nil || got.Status != fleet.QuestionAnswered {
		t.Fatalf("answer: %+v %+v %v", got, resumed, err)
	}
	pending, err := d.db.PendingAnswers(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("missing durable retry %+v %v", pending, err)
	}
	if _, err := d.db.TransitionSession(ctx, s.ID, fleet.StatusQueued, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.RecoverInterruptedSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.db.PendingAnswers(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("manual resume replayed stale answer: %+v %v", rows, err)
	}
}

func TestScheduledModelPrompt(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	caller := fleet.OperatorCaller()
	h := fleet.HarnessCodex
	if _, err := d.CreateAgent(caller, CreateAgentInput{Name: "ops", Template: fleet.TemplateOps, Harness: &h}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.UpdateAgentSource(caller, "ops", "---\nname: ops\ndescription: test\nharness: codex\nworkspace: readonly\ndelivery: report\n---\nStanding rule", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRoutine(caller, "ops", CreateRoutineInput{Name: "patrol", Template: fleet.RoutineTemplatePatrol}); err != nil {
		t.Fatal(err)
	}
	// The collector exits before any external harness can start.
	if _, err := d.UpdateRoutineSource(caller, "ops", "patrol", "---\nname: patrol\ndescription: test\ndelivery: report\npre_check: 'exit 1'\n---\nScheduled action", nil); err != nil {
		t.Fatal(err)
	}
	for _, custom := range []bool{false, true} {
		var override *string
		task := "Preview only"
		if custom {
			override = &task
		}
		s, err := d.TriggerRoutine(t.Context(), caller, "ops", "patrol", fleet.TriggerSchedule, override)
		if err != nil {
			t.Fatal(err)
		}
		done, err := d.WaitForSession(t.Context(), s.ID)
		if err != nil || done.Status != fleet.StatusSkipped {
			t.Fatalf("precheck: %s %v", done.Status, err)
		}
		if strings.Count(s.Prompt, "Standing rule") != 1 || strings.Contains(s.Prompt, "Scheduled action") == custom || strings.Contains(s.Prompt, task) != custom {
			t.Errorf("custom %v, got %q", custom, s.Prompt)
		}
		if custom && strings.Contains(s.Snapshot.Instructions, "Scheduled action") {
			t.Error("resume could revive the replaced task")
		}
	}
}

func TestRoutineOverrideIsDataForScripts(t *testing.T) {
	agent := fleet.AgentDef{Meta: fleet.AgentMeta{Harness: fleet.HarnessScript}, Instructions: "agent script"}
	routine := fleet.RoutineDef{Meta: fleet.RoutineMeta{Name: "verify"}, Instructions: "saved script"}
	preview := "preview only"
	snap, prompt := runInput(agent, &routine, &preview)
	if prompt != preview || snap.Instructions != routine.Instructions {
		t.Fatalf("script changed: %q %q", prompt, snap.Instructions)
	}
	agent.Meta.Harness = fleet.HarnessCodex
	agent.Instructions = "Standing rule"
	snap, prompt = runInput(agent, nil, &preview)
	if snap.Instructions != agent.Instructions || !strings.Contains(prompt, "Standing rule") || !strings.HasSuffix(prompt, preview) {
		t.Fatalf("agent-only override lost context: %q %q", prompt, snap.Instructions)
	}
	agent.Instructions = ""
	snap, prompt = runInput(agent, &routine, &preview)
	if prompt != preview || snap.Instructions != "" {
		t.Fatalf("task leaked: %q %q", prompt, snap.Instructions)
	}
}
