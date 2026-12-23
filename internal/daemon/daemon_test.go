package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/store"
)

func strPtr(s string) *string                               { return &s }
func harnessPtr(h fleet.HarnessKind) *fleet.HarnessKind     { return &h }
func wsPtr(w fleet.WorkspacePolicy) *fleet.WorkspacePolicy  { return &w }
func delivPtr(d fleet.DeliveryPolicy) *fleet.DeliveryPolicy { return &d }
func u64Ptr(v uint64) *uint64                               { return &v }

type mockOutbound struct {
	fail atomic.Bool
}

func (m *mockOutbound) SendNotification(_ context.Context, _ *fleet.AgentID, _ string) ([]string, error) {
	if m.fail.Load() {
		return nil, fleet.InternalErr("simulated telegram 502", nil)
	}
	return []string{"tg-msg-1"}, nil
}

func (m *mockOutbound) SendQuestion(_ context.Context, _ fleet.QuestionID, _ *fleet.AgentID, _ string, _ []string) ([]string, error) {
	if m.fail.Load() {
		return nil, fleet.InternalErr("simulated telegram 502", nil)
	}
	return []string{"tg-q-1"}, nil
}

func (m *mockOutbound) SendReply(_ context.Context, _ string) ([]string, error) {
	if m.fail.Load() {
		return nil, fleet.InternalErr("simulated telegram 502", nil)
	}
	return []string{"tg-r-1"}, nil
}

func bootTestDaemon(t *testing.T, cfg fleet.Config, out Outbound) *Daemon {
	t.Helper()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := Boot(context.Background(), paths, cfg, out)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	t.Cleanup(func() { d.Shutdown() })
	return d
}

func TestSessionControllerPriorityLatch(t *testing.T) {
	t.Parallel()
	ctrl := NewSessionController(context.Background(), fleet.StatusRunning)
	if !ctrl.RequestPark(60) || ctrl.Signal().Kind != ControlParkForHuman {
		t.Fatalf("expected park signal")
	}
	if !ctrl.RequestGuardrail("budget") || ctrl.Signal().Kind != ControlGuardrailExceeded {
		t.Fatalf("expected guardrail to override park")
	}
	if ctrl.RequestPark(30) {
		t.Fatalf("park must never downgrade guardrail")
	}
	if !ctrl.RequestCancel() || ctrl.Signal().Kind != ControlCancel {
		t.Fatalf("expected cancel to override guardrail")
	}
	if ctrl.RequestGuardrail("later") || ctrl.RequestPark(10) {
		t.Fatalf("lower priority signal must never downgrade cancel")
	}
	if ctrl.Context().Err() == nil {
		t.Fatalf("expected controller context to be cancelled")
	}
}

func TestRunSupervisedCancelOverridesParkAndReapsGrandchildren(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	env := map[string]string{"PATH": "/usr/bin:/bin"}

	// Cancel overrides park grace immediately.
	ctrl := NewSessionController(context.Background(), fleet.StatusRunning)
	lineCh := make(chan OutputLine, 16)
	go func() {
		for range lineCh {
		}
	}()
	go func() {
		time.Sleep(60 * time.Millisecond)
		ctrl.RequestPark(120)
		time.Sleep(40 * time.Millisecond)
		ctrl.RequestCancel()
	}()
	out, err := RunSupervised(ProcessSpec{
		Program: "/bin/sh",
		Args:    []string{"-c", "sleep 60"},
		Workdir: tmp,
		Env:     env,
		Timeout: 60 * time.Second,
	}, filepath.Join(tmp, "raw.log"), lineCh, ctrl, nil, nil)
	close(lineCh)
	if err != nil || out.StopReason.Kind != StopCancelled {
		t.Fatalf("expected StopCancelled, got %+v err=%v", out, err)
	}

	// Background grandchild holding inherited pipe does not hang RunSupervised or RunShellCheck.
	ctrl2 := NewSessionController(context.Background(), fleet.StatusRunning)
	lineCh2 := make(chan OutputLine, 16)
	var gotDone atomic.Bool
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for l := range lineCh2 {
			if !l.IsStderr && l.Text == "done" {
				gotDone.Store(true)
			}
		}
	}()
	start := time.Now()
	out2, err := RunSupervised(ProcessSpec{
		Program: "/bin/sh",
		Args:    []string{"-c", "sleep 30 & echo done"},
		Workdir: tmp,
		Env:     env,
		Timeout: 15 * time.Second,
	}, filepath.Join(tmp, "inherited.log"), lineCh2, ctrl2, nil, nil)
	close(lineCh2)
	<-drained
	if err != nil || out2.StopReason.Kind != StopExited || out2.StopReason.ExitCode != 0 || !gotDone.Load() {
		t.Fatalf("unexpected grandchild outcome: %+v err=%v gotDone=%v", out2, err, gotDone.Load())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("RunSupervised hung on inherited pipe (%v)", time.Since(start))
	}

	// RunShellCheck: normal, timeout, cancel.
	sc1, err := RunShellCheck("echo ok; echo err >&2", tmp, env, 5*time.Second, NewSessionController(context.Background(), fleet.StatusRunning), nil)
	if err != nil || sc1.ExitCode != 0 || sc1.Output != "ok\nerr" || sc1.Stdout != "ok" || sc1.Stderr != "err" {
		t.Fatalf("unexpected shell check 1: %+v err=%v", sc1, err)
	}
	sc2, err := RunShellCheck("sleep 5", tmp, env, 80*time.Millisecond, NewSessionController(context.Background(), fleet.StatusRunning), nil)
	if err != nil || !sc2.TimedOut || sc2.ExitCode != 124 {
		t.Fatalf("unexpected shell check timeout: %+v err=%v", sc2, err)
	}
	ctrl3 := NewSessionController(context.Background(), fleet.StatusRunning)
	go func() {
		time.Sleep(50 * time.Millisecond)
		ctrl3.RequestCancel()
	}()
	if _, err := RunShellCheck("sleep 10", tmp, env, 10*time.Second, ctrl3, nil); !fleet.IsKind(err, fleet.ErrCancelled) {
		t.Fatalf("expected cancelled shell check, got %v", err)
	}
}

func TestDaemonInstanceLockAndAuthScoping(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)

	// Second boot against same home fails with Conflict on daemon.lock.
	if _, err := Boot(context.Background(), d.Paths(), fleet.DefaultConfig(), nil); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected conflict on second Boot, got %v", err)
	}

	// Zero-value Caller{} is rejected everywhere.
	ctx := context.Background()
	if _, err := d.ListAgentSummaries(ctx, fleet.Caller{}); !fleet.IsKind(err, fleet.ErrUnauthorized) {
		t.Fatalf("expected unauthorized for zero Caller, got %v", err)
	}

	// Create two agents: alpha & beta.
	op := fleet.OperatorCaller()
	for _, name := range []fleet.AgentID{"alpha", "beta"} {
		if _, err := d.CreateAgent(op, CreateAgentInput{
			Name:      name,
			Template:  fleet.TemplateWorkspace,
			Harness:   harnessPtr(fleet.HarnessScript),
			Workspace: wsPtr(fleet.WorkspaceReadonly),
			Delivery:  delivPtr(fleet.DeliveryReport),
		}); err != nil {
			t.Fatalf("CreateAgent %s: %v", name, err)
		}
	}

	// Create a question & one-shot owned by beta.
	if _, err := d.AddOneShot(ctx, op, "beta", nil, fleet.NewTimestamp(time.Now().Add(time.Hour)), nil); err != nil {
		t.Fatal(err)
	}
	betaSess, err := d.TriggerAgent(ctx, op, "beta", fleet.TriggerManual, strPtr("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.WaitForSession(ctx, betaSess.ID); err != nil {
		t.Fatal(err)
	}

	alphaCaller := fleet.AgentCaller(fleet.SessionAuth{
		SessionID: fleet.NewSessionID(),
		AgentID:   "alpha",
	})
	betaCaller := fleet.AgentCaller(fleet.SessionAuth{
		SessionID: betaSess.ID,
		AgentID:   "beta",
	})
	if _, err := d.Ask(ctx, betaCaller, "beta secret question?", nil, u64Ptr(0)); err != nil {
		t.Fatal(err)
	}

	// Verify all 4 previously bypassed read surfaces are scoped strictly to alpha.
	summaries, err := d.ListAgentSummaries(ctx, alphaCaller)
	if err != nil || len(summaries) != 1 || summaries[0].Agent.Meta.Name != "alpha" {
		t.Fatalf("alpha should only see alpha in ListAgentSummaries, got %d err=%v", len(summaries), err)
	}
	qs, err := d.ListQuestions(ctx, alphaCaller, nil, 20)
	if err != nil || len(qs) != 0 {
		t.Fatalf("alpha should not see beta's questions, got %d err=%v", len(qs), err)
	}
	oneShots, err := d.ListOneShots(ctx, alphaCaller, nil)
	if err != nil || len(oneShots) != 0 {
		t.Fatalf("alpha should not see beta's one-shots, got %d err=%v", len(oneShots), err)
	}
	if _, err := d.ListArtifacts(ctx, alphaCaller, string(betaSess.ID)); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("alpha should be forbidden from listing beta's artifacts, got %v", err)
	}
}

func TestDaemonScriptApprovalAndAskParkAutoResume(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	// 1. Auto-denied approval policy check.
	if _, blocked := checkApprovalPolicy(d.Paths().Home, harness.ApprovalRequest{
		RequestID: "r1",
		ToolName:  "Bash",
		ToolInput: []byte(`{"command":"cat secrets.toml"}`),
		Summary:   "Bash: cat secrets.toml",
	}); !blocked {
		t.Fatalf("expected secrets.toml approval request to be auto-denied")
	}

	// 2. Interactive script approval flow: agent requests approval, operator approves, script completes.
	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name:      "approver",
		Template:  fleet.TemplateWorkspace,
		Harness:   harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly),
		Delivery:  delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: approver\ndescription: approval test\nharness: script\nworkspace: readonly\ndelivery: report\n---\n" +
		"echo 'FLEET_APPROVAL_REQUEST={\"request_id\":\"req-9\",\"tool_name\":\"Bash\",\"input\":{\"command\":\"echo safe\"}}'\n" +
		"read resp\n" +
		"echo \"FLEET_SUMMARY=got:$resp\"\n"
	if _, err := d.UpdateAgentSource(op, "approver", md, nil); err != nil {
		t.Fatal(err)
	}

	evCh, unsub := d.SubscribeEvents()
	defer unsub()

	sess, err := d.TriggerAgent(ctx, op, "approver", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the approval QuestionCreated event and answer "Allow".
	var approvalQID fleet.QuestionID
	deadline := time.After(5 * time.Second)
	for approvalQID == "" {
		select {
		case ev := <-evCh:
			if ev.Type == fleet.DomainQuestionCreated && ev.Question != nil && ev.Question.SessionID != nil && *ev.Question.SessionID == sess.ID {
				approvalQID = ev.Question.ID
			}
		case <-deadline:
			t.Fatal("timed out waiting for tool approval question")
		}
	}
	if _, _, err := d.AnswerQuestion(ctx, op, approvalQID, "Allow"); err != nil {
		t.Fatalf("AnswerQuestion Allow: %v", err)
	}

	done, err := d.WaitForSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != fleet.StatusCompleted || done.Summary == nil || !strings.Contains(*done.Summary, `"allow"`) {
		t.Fatalf("expected completed session with allow response, got status=%s summary=%v err=%v", done.Status, done.Summary, done.Error)
	}

	// 3. Ask -> Park -> AnswerQuestion auto-resumes session cleanly.
	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name:      "parker",
		Template:  fleet.TemplateWorkspace,
		Harness:   harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly),
		Delivery:  delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	parkMD := "---\nname: parker\ndescription: park test\nharness: script\nworkspace: readonly\ndelivery: report\n---\n" +
		"echo 'FLEET_SESSION_ID=park-native-1'\n" +
		"if [ -n \"$FLEET_RESUME_PROMPT\" ]; then\n" +
		"  one=$(printf '%s' \"$FLEET_RESUME_PROMPT\" | tr '\\n' ' ')\n" +
		"  echo \"FLEET_SUMMARY=resumed:$one\"\n" +
		"else\n" +
		"  sleep 0.25\n" +
		"  echo \"FLEET_SUMMARY=parked-first\"\n" +
		"fi\n"
	if _, err := d.UpdateAgentSource(op, "parker", parkMD, nil); err != nil {
		t.Fatal(err)
	}
	pSess, err := d.TriggerAgent(ctx, op, "parker", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Wait briefly for Running state, then call Ask with wait=0 so it transitions to Parking and child exits into Parked.
	time.Sleep(60 * time.Millisecond)
	pCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: pSess.ID, AgentID: "parker"})
	askRes, err := d.Ask(ctx, pCaller, "Pick option?", []string{"A", "B"}, u64Ptr(0))
	if err != nil || askRes.Outcome != "parked" {
		t.Fatalf("expected parked ask outcome, got %+v err=%v", askRes, err)
	}
	parkedRec, err := d.WaitForSession(ctx, pSess.ID)
	if err != nil || parkedRec.Status != fleet.StatusParked {
		t.Fatalf("expected Parked status, got %+v err=%v", parkedRec, err)
	}

	// Answering the parked question auto-resumes the session to completion.
	_, resumed, err := d.AnswerQuestion(ctx, op, askRes.QuestionID, "A")
	if err != nil || resumed == nil {
		t.Fatalf("expected AnswerQuestion to auto-resume, got resumed=%v err=%v", resumed, err)
	}
	finalRec, err := d.WaitForSession(ctx, pSess.ID)
	sumStr := "<nil>"
	if finalRec.Summary != nil {
		sumStr = *finalRec.Summary
	}
	if err != nil || finalRec.Status != fleet.StatusCompleted || !strings.Contains(sumStr, "Answer: A") {
		t.Fatalf("expected resumed session completed with Answer: A, got status=%s summary=%q err=%v", finalRec.Status, sumStr, finalRec.Error)
	}
}

func TestDaemonConcurrentSessionCap(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name:      "sleeper",
		Template:  fleet.TemplateWorkspace,
		Harness:   harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly),
		Delivery:  delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: sleeper\ndescription: cap test\nharness: script\nworkspace: readonly\ndelivery: report\noverlap: allow\n---\nsleep 5\n"
	if _, err := d.UpdateAgentSource(op, "sleeper", md, nil); err != nil {
		t.Fatal(err)
	}

	var okCount, conflictCount atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.TriggerAgent(ctx, op, "sleeper", fleet.TriggerManual, nil)
			if err == nil {
				okCount.Add(1)
			} else if fleet.IsKind(err, fleet.ErrConflict) {
				conflictCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != maxConcurrentSessions || conflictCount.Load() != 4 {
		t.Fatalf("expected exactly %d admitted and 4 conflicts, got ok=%d conflict=%d", maxConcurrentSessions, okCount.Load(), conflictCount.Load())
	}
}

func TestDaemonWatchdogBackoffAndSchedulerMasterPause(t *testing.T) {
	t.Parallel()
	cfg := fleet.DefaultConfig()
	cfg.Watchdog.MaxSilenceSecs = 3600
	cfg.Watchdog.BaseBackoffSecs = 1800
	cfg.Watchdog.MaxBackoffSecs = 7200
	out := &mockOutbound{}
	d := bootTestDaemon(t, cfg, out)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name:     "ops",
		Template: fleet.TemplateOps,
		Harness:  harnessPtr(fleet.HarnessScript),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRoutine(op, "ops", CreateRoutineInput{
		Name:         "patrol",
		Template:     fleet.RoutineTemplatePatrol,
		Schedule:     strPtr("* * * * *"),
		Instructions: strPtr("echo patrol-ok\n"),
	}); err != nil {
		t.Fatal(err)
	}

	// Past 1h silence -> fires alert #1 with simulated Telegram failure marking health degraded.
	out.fail.Store(true)
	t1 := time.Now().UTC().Add(65 * time.Minute)
	fired, err := d.EvaluateOpsWatchdogAt(ctx, t1)
	if err != nil || !fired {
		t.Fatalf("expected watchdog alert #1, fired=%v err=%v", fired, err)
	}
	health, err := d.HealthSummary(ctx, op)
	if err != nil || !health.Telegram.IsDegraded() || health.FailedNotifications != 1 {
		t.Fatalf("expected degraded telegram + 1 failed notification, got %+v err=%v", health, err)
	}

	// Within 30m backoff -> suppressed.
	if fired2, err := d.EvaluateOpsWatchdogAt(ctx, t1.Add(10*time.Minute)); err != nil || fired2 {
		t.Fatalf("expected backoff suppression, fired=%v err=%v", fired2, err)
	}

	// Master agent pause blocks scheduled cron tick; unpause lets it fire.
	if _, err := d.SetPaused(ctx, op, "ops", nil, fleet.ActionPause); err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-2 * time.Minute)
	if err := d.tickOnce(ctx, past, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	aid := fleet.AgentID("ops")
	if sessions, _ := d.ListSessions(ctx, op, &aid, 10); len(sessions) != 0 {
		t.Fatalf("paused agent must not fire cron routines, got %d", len(sessions))
	}

	if _, err := d.SetPaused(ctx, op, "ops", nil, fleet.ActionUnpause); err != nil {
		t.Fatal(err)
	}
	if err := d.tickOnce(ctx, past, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	sessions, err := d.ListSessions(ctx, op, &aid, 10)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected 1 routine session after unpause, got %d err=%v", len(sessions), err)
	}
	if _, err := d.WaitForSession(ctx, sessions[0].ID); err != nil {
		t.Fatal(err)
	}

	// After ops completes check-in, watchdog recovers and clears alerts.
	out.fail.Store(false)
	recovered, err := d.EvaluateOpsWatchdogAt(ctx, time.Now().UTC().Add(1*time.Second))
	if err != nil || !recovered {
		t.Fatalf("expected watchdog recovery notification, recovered=%v err=%v", recovered, err)
	}
	health2, err := d.HealthSummary(ctx, op)
	if err != nil || health2.Telegram.IsDegraded() {
		t.Fatalf("expected telegram health recovered after delivery ok, got %+v err=%v", health2.Telegram, err)
	}
}

func TestReadRawLogTailTruncatesCleanlyOnUTF8(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "big.log")
	chunk := "ééé-payload-line\n"
	repeats := int(maxRawLogTailBytes)/len(chunk) + 50
	if err := os.WriteFile(path, []byte(strings.Repeat(chunk, repeats)), 0o600); err != nil {
		t.Fatal(err)
	}
	slice, err := readRawLogTailFile(path)
	if err != nil || !slice.Truncated || !strings.HasPrefix(slice.Raw, "ééé-payload-line\n") || int64(len(slice.Raw)) > maxRawLogTailBytes {
		t.Fatalf("unexpected raw log tail: truncated=%v len=%d err=%v", slice.Truncated, len(slice.Raw), err)
	}
}

func TestFailurePatrolCoalescesAndDoesNotRecurse(t *testing.T) {
	cfg := fleet.DefaultConfig()
	cfg.PatrolOnFailure = true
	d := bootTestDaemon(t, cfg, &mockOutbound{})
	ctx := context.Background()
	op := fleet.OperatorCaller()
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "ops", Template: fleet.TemplateOps, Harness: harnessPtr(fleet.HarnessScript)}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRoutine(op, "ops", CreateRoutineInput{Name: "patrol", Template: fleet.RoutineTemplatePatrol, Schedule: strPtr("0 * * * *"), Instructions: strPtr("echo check")}); err != nil {
		t.Fatal(err)
	}
	running := workSession(t, d, "ops", fleet.TriggerSchedule)
	if err := d.queueFailurePatrol(ctx, "gs"); err != nil {
		t.Fatal(err)
	}
	if shots, err := d.db.ListOneShots(ctx, nil); err != nil || len(shots) != 0 {
		t.Fatalf("duplicate active patrol: %v %v", shots, err)
	}
	if _, err := d.db.FinishSession(ctx, running.ID, store.FinishSessionUpdate{Status: fleet.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []fleet.AgentID{"ops", "gs", "gs"} {
		if err := d.queueFailurePatrol(ctx, agent); err != nil {
			t.Fatal(err)
		}
		shots, err := d.db.ListOneShots(ctx, nil)
		if err != nil || agent == "ops" && len(shots) != 0 || agent == "gs" && (len(shots) != 1 || shots[0].AgentID != "ops" || *shots[0].RoutineID != "patrol") {
			t.Fatalf("after %s: %+v %v", agent, shots, err)
		}
	}
}

func TestLaneReadinessUsesDaemonPath(t *testing.T) {
	repo := t.TempDir()
	cfg := fleet.DefaultConfig()
	cfg.DaemonPath = strPtr("/usr/bin:/bin")
	cfg.Readiness = map[string]fleet.Readiness{"gs": {Binaries: []string{"sh", "missing-fleet-tool"}}}
	if err := laneReadiness(cfg, "gs", repo); err == nil || !strings.Contains(err.Error(), "missing-fleet-tool") {
		t.Fatalf("missing prerequisite: %v", err)
	}
	cfg.Readiness["gs"] = fleet.Readiness{Binaries: []string{"sh"}, MinFreeGiB: ^uint32(0)}
	if err := laneReadiness(cfg, "gs", repo); err == nil || !strings.Contains(err.Error(), "GiB free") {
		t.Fatalf("disk guard: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sh"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := findInPath("sh", dir+":/bin"); got != "/bin/sh" {
		t.Fatalf("shadowed shell: %q", got)
	}
}

func TestExpiredPatrolRejectsLateAnswers(t *testing.T) {
	cfg := fleet.DefaultConfig()
	cfg.QuestionTTLMinutes = map[string]uint32{"ops:patrol": 60}
	d := bootTestDaemon(t, cfg, nil)
	db := d.db
	ctx := context.Background()
	rid := fleet.RoutineID("patrol")
	agent := fleet.AgentID("ops")
	id := fleet.NewSessionID()
	_, err := db.InsertSession(ctx, store.NewSession{ID: id, AgentID: agent, Snapshot: fleet.ExecutionSnapshot{Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly, Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly, Notify: fleet.NotifyQuiet, RoutineID: &rid}, Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.MarkSessionRunning(ctx, id, "/tmp", nil, fleet.ResolvedReadonly); err != nil {
		t.Fatal(err)
	}
	q, err := db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &id, AgentID: &agent, Body: "Alert?"})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []fleet.SessionStatus{fleet.StatusParking, fleet.StatusParked} {
		if _, err = db.TransitionSession(ctx, id, status, nil); err != nil {
			t.Fatal(err)
		}
	}
	d.expireParkedQuestions(ctx, q.CreatedAt.Time.Add(59*time.Minute))
	if s, _, err := db.GetSession(ctx, id); err != nil || s.Status != fleet.StatusParked {
		t.Fatalf("expired early: %s %v", s.Status, err)
	}
	d.expireParkedQuestions(ctx, q.CreatedAt.Time.Add(time.Hour))
	if _, err = db.AnswerQuestion(ctx, q.ID, "yes"); err == nil {
		t.Fatal("accepted expired answer")
	}
	s, _, err := db.GetSession(ctx, id)
	if err != nil || s.Status != fleet.StatusCancelled {
		t.Fatalf("parked session: %s %v", s.Status, err)
	}
}

func TestCoverageDeadlineDoesNotEraseLastSuccess(t *testing.T) {
	now := time.Now().UTC()
	ts := fleet.NewTimestamp(now.Add(-2 * time.Hour))
	rows := []fleet.WorkItem{
		{Agent: "gs", Report: fleet.Report{Kind: "work", Key: "priority", State: "ready"}},
		{Agent: "gs", Report: fleet.Report{Kind: "coverage", Key: "db", State: "healthy"}, Updated: ts, LastHealthy: &ts},
		{Agent: "gs", Report: fleet.Report{Kind: "coverage", Key: "backup", State: "healthy"}, Updated: ts, LastHealthy: &ts},
		{Agent: "gs", Attention: true, Report: fleet.Report{Kind: "work", Key: "unfinished", State: "review"}},
	}
	applyCoverageDeadlines(rows, map[string]uint32{"gs:db": 60, "gs:backup": 1440}, now)
	if rows[0].State != "stale" || rows[0].LastHealthy != &ts || rows[1].State != "review" || rows[2].State != "ready" || rows[3].State != "healthy" {
		t.Fatalf("independent deadlines: %+v", rows)
	}
}
