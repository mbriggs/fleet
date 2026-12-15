package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/harness"
	"github.com/mbriggs/fleet/internal/store"
)

type stubOutbound struct {
	mu       sync.Mutex
	failNext bool
	sentQIDs []fleet.QuestionID
	extID    string
}

func (s *stubOutbound) SendNotification(_ context.Context, _ *fleet.AgentID, _ string) (*string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext {
		return nil, errors.New("outbound send failed")
	}
	id := s.extID
	return &id, nil
}

func (s *stubOutbound) SendQuestion(_ context.Context, qid fleet.QuestionID, _ *fleet.AgentID, _ string, _ []string) (*string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentQIDs = append(s.sentQIDs, qid)
	if s.failNext {
		return nil, errors.New("outbound question failed")
	}
	id := s.extID
	return &id, nil
}

func (s *stubOutbound) SendReply(_ context.Context, _ string) (*string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext {
		return nil, errors.New("outbound reply failed")
	}
	id := s.extID
	return &id, nil
}

func TestDaemonConversationArtifactsQuestionsAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	out := &stubOutbound{extID: "tg-42"}
	d, err := Boot(ctx, paths, fleet.DefaultConfig(), out)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	workerID, _ := fleet.ParseAgentID("worker")
	otherID, _ := fleet.ParseAgentID("other")
	scriptH := fleet.HarnessScript
	for _, aid := range []fleet.AgentID{workerID, otherID} {
		if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
			Name:     aid,
			Template: fleet.TemplateOps,
			Harness:  &scriptH,
		}); err != nil {
			t.Fatalf("CreateAgent %s: %v", aid, err)
		}
	}
	fastMD := "---\nname: worker\ndescription: Worker\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SUMMARY=hello world\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), workerID, fastMD); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}

	s1, err := d.SendMessage(ctx, fleet.OperatorCaller(), workerID, "ping", nil)
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s1.ID); err != nil {
		t.Fatalf("WaitForSession: %v", err)
	}

	// Detached notification + session-attached notification + question -> GetConversation merges them cleanly.
	if _, err := d.Notify(ctx, fleet.OperatorCaller(), &workerID, "detached notice"); err != nil {
		t.Fatalf("Notify detached: %v", err)
	}
	workerCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: s1.ID, AgentID: workerID})
	otherCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: otherID})
	if _, err := d.Notify(ctx, workerCaller, nil, "session notice"); err != nil {
		t.Fatalf("Notify session: %v", err)
	}
	zeroWait := uint64(0)
	askOut, err := d.Ask(ctx, workerCaller, "Ready?", []string{"Yes"}, &zeroWait)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}

	// Question scoping: operator + owning agent allowed; other agent forbidden.
	if q, err := d.GetQuestion(ctx, fleet.OperatorCaller(), askOut.QuestionID); err != nil || q == nil || q.ExternalID == nil || *q.ExternalID != "tg-42" {
		t.Fatalf("GetQuestion operator: q=%+v err=%v", q, err)
	}
	if q, err := d.GetQuestion(ctx, workerCaller, askOut.QuestionID); err != nil || q == nil {
		t.Fatalf("GetQuestion owner: q=%+v err=%v", q, err)
	}
	if _, err := d.GetQuestion(ctx, otherCaller, askOut.QuestionID); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden for other agent GetQuestion, got %v", err)
	}

	// Outbound delivery error path records failure cleanly.
	out.mu.Lock()
	out.failNext = true
	out.mu.Unlock()
	if _, err := d.Ask(ctx, fleet.OperatorCaller(), "Fail delivery?", nil, &zeroWait); err != nil {
		t.Fatalf("Ask with failed outbound: %v", err)
	}

	// GetConversation authorization and full merge.
	if _, err := d.GetConversation(ctx, otherCaller, workerID, 10); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden on cross-agent GetConversation, got %v", err)
	}
	conv, err := d.GetConversation(ctx, fleet.OperatorCaller(), workerID, 10)
	if err != nil || len(conv) != 1 {
		t.Fatalf("GetConversation = len %d err=%v", len(conv), err)
	}
	if len(conv[0].Questions) == 0 || len(conv[0].Notifications) < 2 {
		t.Fatalf("expected merged questions & notifications in conversation, got qs=%d ns=%d", len(conv[0].Questions), len(conv[0].Notifications))
	}

	// AddArtifact validation + happy path.
	if _, err := d.AddArtifact(ctx, fleet.OperatorCaller(), "pr", "PR", "https://example.com"); err == nil {
		t.Fatal("expected error when operator calls AddArtifact without agent session")
	}
	if _, err := d.AddArtifact(ctx, workerCaller, "", "PR", "https://example.com"); err == nil {
		t.Fatal("expected error for empty artifact kind")
	}
	if _, err := d.AddArtifact(ctx, workerCaller, "pr", "", "https://example.com"); err == nil {
		t.Fatal("expected error for empty artifact label")
	}
	if _, err := d.AddArtifact(ctx, workerCaller, "pr", "PR", "javascript:alert(1)"); err == nil {
		t.Fatal("expected error for unsafe artifact location")
	}
	if _, err := d.AddArtifact(ctx, workerCaller, "pr", "PR #9", "https://example.com/pr/9"); err != nil {
		t.Fatalf("AddArtifact valid: %v", err)
	}

	// CancelSession: running session cancelled via controller; already-terminal cancel is idempotent.
	slowMD := "---\nname: worker\ndescription: Worker\nharness: script\nworkspace: readonly\ndelivery: report\n---\nsleep 30\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), workerID, slowMD); err != nil {
		t.Fatalf("UpdateAgentSource slow: %v", err)
	}
	sRun, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), workerID, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent slow: %v", err)
	}
	if _, err := d.CancelSession(ctx, fleet.OperatorCaller(), sRun.ID.String()); err != nil {
		t.Fatalf("CancelSession running: %v", err)
	}
	doneCancel, err := d.WaitForSession(ctx, sRun.ID)
	if err != nil || doneCancel.Status != fleet.StatusCancelled {
		t.Fatalf("expected cancelled status, got %+v err=%v", doneCancel.Status, err)
	}
	// Terminal session cancel returns cleanly without error.
	if _, err := d.CancelSession(ctx, fleet.OperatorCaller(), doneCancel.ID.String()); err != nil {
		t.Fatalf("CancelSession terminal: %v", err)
	}
	// Non-controller parked session cancelled directly in DB.
	parkedID := fleet.NewSessionID()
	snap := fleet.ExecutionSnapshot{
		Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly,
		Notify: fleet.NotifyQuiet, Guardrails: fleet.DefaultGuardrails(),
	}
	if _, err := d.db.InsertSession(ctx, store.NewSession{
		ID: parkedID, AgentID: workerID, Trigger: fleet.TriggerManual, Snapshot: snap,
		Workdir: paths.Home, WorkspaceMode: fleet.ResolvedReadonly, Prompt: "p", LogPath: filepath.Join(paths.RunsDir, "p.log"),
	}); err != nil {
		t.Fatalf("InsertSession parked: %v", err)
	}
	if rec, err := d.CancelSession(ctx, fleet.OperatorCaller(), parkedID.String()); err != nil || rec.Status != fleet.StatusCancelled {
		t.Fatalf("CancelSession DB-only queued: status=%v err=%v", rec.Status, err)
	}
}

func TestDaemonPauseCircuitCalibrateAndRoutineSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := Boot(ctx, paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	aid, _ := fleet.ParseAgentID("ops")
	rid, _ := fleet.ParseRoutineID("patrol")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
		Name: aid, Template: fleet.TemplateOps, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	desc := "Patrol"
	instr := "echo \"FLEET_SUMMARY=ok\"\n"
	if _, err := d.CreateRoutine(fleet.OperatorCaller(), aid, CreateRoutineInput{
		Name: rid, Template: fleet.RoutineTemplateDefault, Description: &desc, Instructions: &instr,
	}); err != nil {
		t.Fatalf("CreateRoutine: %v", err)
	}

	// UpdateRoutineSource: valid update + mismatched name rejection.
	if _, err := d.UpdateRoutineSource(fleet.OperatorCaller(), aid, rid, "---\nname: wrong\n---\nhi\n"); err == nil {
		t.Fatal("expected error for mismatched routine name")
	}
	if _, err := d.UpdateRoutineSource(fleet.OperatorCaller(), aid, rid, "---\nname: patrol\ndescription: Updated\n---\necho \"FLEET_SUMMARY=ok\"\n"); err != nil {
		t.Fatalf("UpdateRoutineSource valid: %v", err)
	}

	// SetPaused: agent & routine pause/unpause, and circuit-tripped unpause blocked for agents.
	if st, err := d.SetPaused(ctx, fleet.OperatorCaller(), aid, &rid, fleet.ActionPause); err != nil || !st.ScheduleState.IsPaused() {
		t.Fatalf("pause routine: %+v err=%v", st, err)
	}
	if st, err := d.SetPaused(ctx, fleet.OperatorCaller(), aid, &rid, fleet.ActionUnpause); err != nil || st.ScheduleState.IsPaused() {
		t.Fatalf("unpause routine: %+v err=%v", st, err)
	}
	if st, err := d.SetPaused(ctx, fleet.OperatorCaller(), aid, nil, fleet.ActionPause); err != nil || !st.ScheduleState.IsPaused() {
		t.Fatalf("pause agent: %+v err=%v", st, err)
	}
	if _, err := d.SetPaused(ctx, fleet.OperatorCaller(), aid, nil, fleet.ActionUnpause); err != nil {
		t.Fatalf("unpause agent: %v", err)
	}
	// Trip circuit breaker on routine, verify agent caller cannot clear it while operator can.
	errMsg := "boom"
	if _, err := d.db.RecordCircuitOutcome(ctx, aid, &rid, fleet.StatusFailed, 1, &errMsg); err != nil {
		t.Fatalf("RecordCircuitOutcome: %v", err)
	}
	agentCaller := fleet.AgentCaller(fleet.SessionAuth{
		SessionID:    fleet.NewSessionID(),
		AgentID:      aid,
		Capabilities: []fleet.AgentCapability{fleet.CapManageSchedules},
	})
	if _, err := d.SetPaused(ctx, agentCaller, aid, &rid, fleet.ActionUnpause); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden when agent tries to unpause tripped circuit, got %v", err)
	}
	if st, err := d.SetPaused(ctx, fleet.OperatorCaller(), aid, &rid, fleet.ActionUnpause); err != nil || st.ScheduleState.IsCircuitTripped() {
		t.Fatalf("operator should clear tripped circuit: %+v err=%v", st, err)
	}

	// Run one completed session then calibrate dry-run and apply.
	opsMD := "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SUMMARY=done\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, opsMD); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}
	s, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), aid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s.ID); err != nil {
		t.Fatalf("WaitForSession: %v", err)
	}
	dry, err := d.CalibrateAgent(ctx, fleet.OperatorCaller(), aid, CalibrationDryRun)
	if err != nil || dry.SampleSessions != 1 {
		t.Fatalf("CalibrateAgent dry: %+v err=%v", dry, err)
	}
	applied, err := d.CalibrateAgent(ctx, fleet.OperatorCaller(), aid, CalibrationApply)
	if err != nil || applied.Suggested.TimeoutSecs != 180 {
		t.Fatalf("CalibrateAgent apply: %+v err=%v", applied, err)
	}
}

func TestDaemonOverlapQueueApprovalsAndGuardrails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	paths := fleet.PathsFromRoot(t.TempDir(), 0)
	d, err := Boot(ctx, paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	aid, _ := fleet.ParseAgentID("queued")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
		Name: aid, Template: fleet.TemplateOps, Harness: &scriptH,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// 1. overlap: queue serializes concurrent runs for the same target.
	marker := filepath.Join(t.TempDir(), "queue.log")
	queueMD := "---\nname: queued\ndescription: Queued\nharness: script\nworkspace: readonly\ndelivery: report\noverlap: queue\n---\n" +
		"echo start >> '" + marker + "'\nsleep 0.15\necho end >> '" + marker + "'\necho \"FLEET_SUMMARY=ok\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, queueMD); err != nil {
		t.Fatalf("UpdateAgentSource queue: %v", err)
	}
	s1, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), aid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("Trigger 1: %v", err)
	}
	s2, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), aid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("Trigger 2: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s1.ID); err != nil {
		t.Fatalf("Wait 1: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s2.ID); err != nil {
		t.Fatalf("Wait 2: %v", err)
	}
	rawLog, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if strings.TrimSpace(string(rawLog)) != "start\nend\nstart\nend" {
		t.Fatalf("overlap=queue did not serialize runs; log=\n%s", string(rawLog))
	}

	// 2. Interactive tool approval: $FLEET_HOME auto-deny AND human-approved allow via runOutputParser!
	sid := fleet.NewSessionID()
	ctrl := NewSessionController(ctx, fleet.StatusRunning)
	snap := fleet.ExecutionSnapshot{
		Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly,
		Notify: fleet.NotifyQuiet, Guardrails: fleet.DefaultGuardrails(),
	}
	if _, err := d.db.InsertSession(ctx, store.NewSession{
		ID: sid, AgentID: aid, Trigger: fleet.TriggerManual, Snapshot: snap,
		Workdir: paths.Home, WorkspaceMode: fleet.ResolvedReadonly, Prompt: "p", LogPath: filepath.Join(paths.RunsDir, "ap.log"),
	}); err != nil {
		t.Fatalf("InsertSession approval: %v", err)
	}

	lineCh := make(chan OutputLine, 8)
	stdinCh := make(chan string, 8)
	events, unsub := d.SubscribeEvents()
	defer unsub()

	maxTurns := int64(2)
	maxBudget := 1.0
	aggCh := make(chan parsedAggregate, 1)
	go func() {
		aggCh <- d.runOutputParser(sid, aid, fleet.HarnessScript, &maxTurns, &maxBudget, harness.PriorUsage{}, nil, ctrl, lineCh, stdinCh)
	}()

	// First request targets $FLEET_HOME -> auto-denied without creating a human question.
	lineCh <- OutputLine{Text: `FLEET_APPROVAL_REQUEST={"request_id":"r-deny","tool_name":"Bash","input":{"command":"rm -rf ` + paths.Home + `/secrets.toml"}}`}
	// Second request is normal -> creates a pending question; answer "yes" to allow it.
	lineCh <- OutputLine{Text: `FLEET_APPROVAL_REQUEST={"request_id":"r-allow","tool_name":"Bash","input":{"command":"echo ok"}}`}

	// Wait for the forwarded approval question and answer "yes".
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == fleet.DomainQuestionCreated && ev.Question != nil {
				if _, _, err := d.AnswerQuestion(ctx, fleet.OperatorCaller(), ev.Question.ID, "yes"); err != nil {
					t.Fatalf("AnswerQuestion approval: %v", err)
				}
				goto answered
			}
		case <-deadline:
			t.Fatal("timed out waiting for forwarded tool approval question")
		}
	}
answered:
	// Read both approval responses (auto-deny and human-allow) before completing the turn,
	// matching how a real harness blocks on stdin for tool approval before continuing.
	var stdinResponses []string
	for len(stdinResponses) < 2 {
		select {
		case resp := <-stdinCh:
			stdinResponses = append(stdinResponses, resp)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 2 approval responses, got %v", stdinResponses)
		}
	}

	lineCh <- OutputLine{IsStderr: true, Text: "stderr note"}
	lineCh <- OutputLine{Text: "FLEET_SUMMARY=turn1"}
	lineCh <- OutputLine{Text: "FLEET_SUMMARY=turn2"}
	lineCh <- OutputLine{Text: "FLEET_SUMMARY=turn3"} // exceeds maxTurns=2 -> requests guardrail
	close(lineCh)

	agg := <-aggCh
	if agg.Summary == nil || *agg.Summary != "turn3" {
		t.Fatalf("unexpected aggregate summary: %+v", agg)
	}
	if ctrl.Signal().Kind != ControlGuardrailExceeded {
		t.Fatalf("expected guardrail exceeded on max_turns, got %+v", ctrl.Signal())
	}
	joinedStdin := strings.Join(stdinResponses, "\n")
	if !strings.Contains(joinedStdin, "r-deny") || !strings.Contains(joinedStdin, "r-allow") {
		t.Fatalf("expected both auto-deny and human-allow approval responses on stdin, got:\n%s", joinedStdin)
	}
}

func TestDaemonOneShotsDoctorPruneEnvAndReapOrphan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	paths := fleet.PathsFromRoot(filepath.Join(tmp, "home"), 0)

	cfg := fleet.DefaultConfig()
	cfg.Telegram.Enabled = true
	d, err := Boot(ctx, paths, cfg, nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	// Create agent with a valid repo, declared secrets, and a missing-repo agent for doctor & pruneKnownLaneRepos.
	validRepo := filepath.Join(tmp, "repo-ok")
	_ = os.MkdirAll(validRepo, 0o755)
	missingRepo := filepath.Join(tmp, "repo-missing")

	aid, _ := fleet.ParseAgentID("ops")
	aid2, _ := fleet.ParseAgentID("missing-repo-agent")
	scriptH := fleet.HarnessScript
	for _, id := range []fleet.AgentID{aid, aid2} {
		if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
			Name: id, Template: fleet.TemplateOps, Harness: &scriptH,
		}); err != nil {
			t.Fatalf("CreateAgent %s: %v", id, err)
		}
	}
	opsMD := "---\nname: ops\ndescription: Ops\nharness: script\nrepo: " + validRepo + "\nworkspace: auto\ndelivery: pr\nsecrets:\n  - PRESENT_KEY\n  - MISSING_KEY\n---\necho \"FLEET_SUMMARY=ran\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, opsMD); err != nil {
		t.Fatalf("UpdateAgentSource ops: %v", err)
	}
	missMD := "---\nname: missing-repo-agent\ndescription: Miss\nharness: script\nrepo: " + missingRepo + "\nworkspace: readonly\ndelivery: report\n---\necho ok\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid2, missMD); err != nil {
		t.Fatalf("UpdateAgentSource miss: %v", err)
	}
	_ = os.WriteFile(paths.SecretsFile, []byte("PRESENT_KEY = \"val\"\n"), 0o600)

	// Doctor checks cover telegram degraded/connected/inactive, repo ok/missing, secrets missing/present.
	d.ReportTelegramPollError("network down")
	_, checks, err := d.RunDoctorChecks(ctx, fleet.OperatorCaller())
	if err != nil || len(checks) == 0 {
		t.Fatalf("RunDoctorChecks: len=%d err=%v", len(checks), err)
	}
	d.ReportTelegramPollOK()
	_, checksOK, err := d.RunDoctorChecks(ctx, fleet.OperatorCaller())
	if err != nil {
		t.Fatalf("RunDoctorChecks ok: %v", err)
	}
	foundSecretsFail := false
	for _, c := range checksOK {
		if c.Name == "secrets" && !c.OK && strings.Contains(c.Detail, "MISSING_KEY") {
			foundSecretsFail = true
		}
	}
	if !foundSecretsFail {
		t.Fatalf("expected missing secret check in %+v", checksOK)
	}

	// pruneKnownLaneRepos exercises repo filtering & sorting cleanly.
	d.pruneKnownLaneRepos(ctx)

	// One-shots: schedule due one-shot, fireDueOneShots fires it; paused target deferred; agent CancelOneShot scoping.
	past := fleet.NewTimestamp(time.Now().Add(-5 * time.Second))
	future := fleet.NewTimestamp(time.Now().Add(1 * time.Hour))
	if _, err := d.AddOneShot(ctx, fleet.OperatorCaller(), aid, nil, past, nil); err != nil {
		t.Fatalf("AddOneShot due: %v", err)
	}
	osFuture, err := d.AddOneShot(ctx, fleet.OperatorCaller(), aid, nil, future, nil)
	if err != nil {
		t.Fatalf("AddOneShot future: %v", err)
	}
	if err := d.fireDueOneShots(ctx, time.Now()); err != nil {
		t.Fatalf("fireDueOneShots: %v", err)
	}

	otherCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: aid2})
	if _, err := d.CancelOneShot(ctx, otherCaller, osFuture.ID); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden cancelling another agent's one-shot, got %v", err)
	}
	ownCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: aid})
	if ok, err := d.CancelOneShot(ctx, ownCaller, osFuture.ID); err != nil || !ok {
		t.Fatalf("CancelOneShot own: ok=%v err=%v", ok, err)
	}
	if ok, err := d.CancelOneShot(ctx, ownCaller, osFuture.ID); err != nil || ok {
		t.Fatalf("CancelOneShot already cancelled: ok=%v err=%v", ok, err)
	}

	// resolveProgramInEnv finds executables on custom PATH.
	binDir := filepath.Join(tmp, "bin")
	_ = os.MkdirAll(binDir, 0o755)
	fakeBin := filepath.Join(binDir, "my-custom-tool")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o700)
	if got := resolveProgramInEnv("my-custom-tool", map[string]string{"PATH": binDir}); got != fakeBin {
		t.Fatalf("resolveProgramInEnv = %q, want %q", got, fakeBin)
	}
	if got := resolveProgramInEnv("/abs/bin", nil); got != "/abs/bin" {
		t.Fatalf("resolveProgramInEnv abs = %q", got)
	}

	// ReapOrphanedPGID safety: refuses nil timestamp and mismatched timestamp, reaps verified orphan.
	ReapOrphanedPGID(0, nil)
	cmd := exec.CommandContext(ctx, "/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := clampInt32(cmd.Process.Pid)
	defer func() {
		_ = unix.Kill(-int(pid), syscall.SIGKILL)
		_ = cmd.Wait()
	}()

	ReapOrphanedPGID(pid, nil)
	wrongStart := int64(1)
	ReapOrphanedPGID(pid, &wrongStart)
	if unix.Kill(-int(pid), 0) != nil {
		t.Fatal("ReapOrphanedPGID must NOT kill process with nil or mismatched start timestamp")
	}
	realStart := processStartEpochSecs(pid)
	if realStart == nil {
		t.Fatal("processStartEpochSecs returned nil for live child")
	}
	ReapOrphanedPGID(pid, realStart)
	_ = cmd.Wait()
	if unix.Kill(-int(pid), 0) == nil {
		t.Fatal("ReapOrphanedPGID did not terminate verified orphan PGID")
	}
}

func TestDaemonNotificationFormatters(t *testing.T) {
	t.Parallel()
	gs, _ := fleet.ParseAgentID("gs")
	infra, _ := fleet.ParseRoutineID("infra")

	if got := formatNotificationTarget(gs, nil); got != "gs" {
		t.Fatalf("target without routine = %q", got)
	}
	if got := formatNotificationTarget(gs, &infra); got != "gs:infra" {
		t.Fatalf("target with routine = %q", got)
	}

	if got := failureStatusVerb(fleet.StatusTimedOut); got != "timed out" {
		t.Fatalf("timed out verb = %q", got)
	}
	if got := failureStatusVerb(fleet.StatusInterrupted); got != "interrupted" {
		t.Fatalf("interrupted verb = %q", got)
	}
	if got := failureStatusVerb(fleet.StatusCancelled); got != "cancelled" {
		t.Fatalf("cancelled verb = %q", got)
	}
	if got := failureStatusVerb(fleet.StatusFailed); got != "failed" {
		t.Fatalf("failed verb = %q", got)
	}

	// Workspace failure with multiline stderr separates headline and fenced stderr block.
	worktreeErr := "workspace error: bin/worktree next fleet-gs-0bfed3d1 failed (exit 1): " +
		"/Users/matt/src/gs/.claude/worktrees/fleet-gs-0bfed3d1/bin/worktree.lane: line 103: pnpm: command not found\n" +
		"bin/worktree: lane_provision 0 failed (exit 127); worktree.env not written"
	gotFail := formatFailureNotification("gs:infra", fleet.StatusFailed, &worktreeErr)
	wantFail := "**gs:infra failed**\n\n" +
		"workspace error: bin/worktree next fleet-gs-0bfed3d1 failed (exit 1)\n\n" +
		"```\n/Users/matt/src/gs/.claude/worktrees/fleet-gs-0bfed3d1/bin/worktree.lane: line 103: pnpm: command not found\n" +
		"bin/worktree: lane_provision 0 failed (exit 127); worktree.env not written\n```"
	if gotFail != wantFail {
		t.Fatalf("formatFailureNotification mismatch:\ngot:\n%s\n\nwant:\n%s", gotFail, wantFail)
	}

	// Single-line guardrail error stays concise with no code fence.
	guardrailErr := "session exceeded max_turns guardrail (31 > 30)"
	if got := formatFailureNotification("gs:infra", fleet.StatusFailed, &guardrailErr); got != "**gs:infra failed**\n\nsession exceeded max_turns guardrail (31 > 30)" {
		t.Fatalf("guardrail failure = %q", got)
	}
	if got := formatFailureNotification("gs", fleet.StatusTimedOut, nil); got != "**gs timed out**\n\nunknown failure" {
		t.Fatalf("nil err failure = %q", got)
	}

	// Edge cases in splitErrorSummaryAndOutput and formatCodeFence.
	if s, raw := splitErrorSummaryAndOutput("post_check failed (exit 2):   "); s != "post_check failed (exit 2)" || raw != "" {
		t.Fatalf("empty exit tail = %q, %q", s, raw)
	}
	if s, raw := splitErrorSummaryAndOutput("first line\n   "); s != "first line" || raw != "" {
		t.Fatalf("blank second line = %q, %q", s, raw)
	}
	if s, raw := splitErrorSummaryAndOutput("short summary\nline 2\nline 3"); s != "short summary" || raw != "line 2\nline 3" {
		t.Fatalf("short multiline = %q, %q", s, raw)
	}
	longFirst := strings.Repeat("x", 150) + "\nsecond line"
	if s, raw := splitErrorSummaryAndOutput(longFirst); s != "" || raw != longFirst {
		t.Fatalf("long first line = %q, %q", s, raw)
	}
	if fenced := formatCodeFence("contains ``` triple"); !strings.HasPrefix(fenced, "````\n") || !strings.HasSuffix(fenced, "\n````") {
		t.Fatalf("backtick collision fence = %q", fenced)
	}

	// Completion notifications (success with summary, success without summary, failure delegation).
	sum := "All 35 prod alarms OK."
	if got := formatCompletionNotification("gs:infra", fleet.StatusCompleted, &sum, nil); got != "**gs:infra completed**\n\nAll 35 prod alarms OK." {
		t.Fatalf("completed with summary = %q", got)
	}
	if got := formatCompletionNotification("gs:infra", fleet.StatusCompleted, nil, nil); got != "**gs:infra completed**" {
		t.Fatalf("completed without summary = %q", got)
	}
	if got := formatCompletionNotification("gs:infra", fleet.StatusFailed, nil, &guardrailErr); !strings.HasPrefix(got, "**gs:infra failed**") {
		t.Fatalf("completed failure delegation = %q", got)
	}

	// Circuit breaker notification keeps cause readable and fences raw stderr.
	gotTrip := formatCircuitTrippedNotification("gs:infra", "Routine", 3, &worktreeErr)
	if !strings.Contains(gotTrip, "**gs:infra paused (circuit breaker)**") ||
		!strings.Contains(gotTrip, "Routine auto-paused after 3 consecutive failures.") ||
		!strings.Contains(gotTrip, "Latest error: workspace error: bin/worktree next fleet-gs-0bfed3d1 failed (exit 1)") ||
		!strings.Contains(gotTrip, "```\n/Users/matt/src/gs/") {
		t.Fatalf("unexpected circuit breaker notification:\n%s", gotTrip)
	}
}

func TestReportRoutineOnLaneAgentSkipsWorktreeProvision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	paths := fleet.PathsFromRoot(filepath.Join(tmp, "home"), 0)

	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	markerPath := filepath.Join(tmp, "worktree-called")
	wtScript := "#!/bin/sh\n: > " + markerPath + "\necho 'should not provision lane for report routine' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(repoDir, "bin", "worktree"), []byte(wtScript), 0o700); err != nil {
		t.Fatalf("write bin/worktree: %v", err)
	}

	d, err := Boot(ctx, paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	aid, _ := fleet.ParseAgentID("gs")
	rid, _ := fleet.ParseRoutineID("infra")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
		Name: aid, Template: fleet.TemplateWorkspace, Harness: &scriptH, Repo: &repoDir,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	agentMD := "---\nname: gs\ndescription: GS\nharness: script\nrepo: " + repoDir + "\nworkspace: lane\ndelivery: pr\n---\necho \"FLEET_SUMMARY=agent\"\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, agentMD); err != nil {
		t.Fatalf("UpdateAgentSource: %v", err)
	}
	if _, err := d.CreateRoutine(fleet.OperatorCaller(), aid, CreateRoutineInput{
		Name:     rid,
		Template: fleet.RoutineTemplateInfraMonitor,
	}); err != nil {
		t.Fatalf("CreateRoutine: %v", err)
	}
	routineMD := "---\nname: infra\ndescription: Check AWS\ndelivery: report\noverlap: skip\nmissed_schedule: coalesce\nnotify: quiet\n---\necho \"FLEET_SUMMARY=infra ok\"\n"
	if _, err := d.UpdateRoutineSource(fleet.OperatorCaller(), aid, rid, routineMD); err != nil {
		t.Fatalf("UpdateRoutineSource: %v", err)
	}

	sess, err := d.TriggerRoutine(ctx, fleet.OperatorCaller(), aid, rid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerRoutine: %v", err)
	}
	done, err := d.WaitForSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("WaitForSession: %v", err)
	}
	if done.Status != fleet.StatusCompleted {
		t.Fatalf("report routine status = %s, err = %v", done.Status, done.Error)
	}
	if done.WorkspaceMode != fleet.ResolvedReadonly || done.Workdir != repoDir || done.LaneBranch != nil {
		t.Fatalf("unexpected workspace state: mode=%s workdir=%s branch=%v", done.WorkspaceMode, done.Workdir, done.LaneBranch)
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("bin/worktree was invoked for a delivery:report routine")
	}
}

func setupLaneGitRepo(t *testing.T) (primaryRepo, lanesRoot string) {
	t.Helper()
	tmp := t.TempDir()
	primaryRepo = filepath.Join(tmp, "repo")
	lanesRoot = filepath.Join(tmp, "lanes")
	if err := os.MkdirAll(filepath.Join(primaryRepo, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = primaryRepo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Fleet Test",
			"GIT_AUTHOR_EMAIL=test@fleet.local",
			"GIT_COMMITTER_NAME=Fleet Test",
			"GIT_COMMITTER_EMAIL=test@fleet.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(primaryRepo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")

	script := `#!/bin/sh
set -eu
cmd="${1:-}"
shift || true
case "$cmd" in
  next)
    branch="${1:?}"
    dir="` + lanesRoot + `/$branch"
    mkdir -p "` + lanesRoot + `"
    git worktree add -b "$branch" "$dir" main >/dev/null 2>&1
    gitdir="$(sed 's/^gitdir: //' "$dir/.git")"
    printf 'LANE_PORT=4001\n' > "$dir/worktree.env"
    printf 'LANE_PORT=4001\n' > "$gitdir/worktree.env"
    printf '%s\n' "$dir"
    ;;
  teardown)
    branch="${1:-}"
    if [ "$branch" = "--prune-merged" ]; then
      exit 0
    fi
    dir="` + lanesRoot + `/$branch"
    git worktree remove --force "$dir" >/dev/null 2>&1 || true
    git branch -D "$branch" >/dev/null 2>&1 || true
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(primaryRepo, "bin", "worktree"), []byte(script), 0o700); err != nil {
		t.Fatalf("write bin/worktree: %v", err)
	}
	return primaryRepo, lanesRoot
}

func TestFailedSessionSurfacesHarnessErrorAndTearsDownCleanLane(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	paths := fleet.PathsFromRoot(filepath.Join(tmp, "home"), 0)
	primaryRepo, _ := setupLaneGitRepo(t)

	d, err := Boot(ctx, paths, fleet.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	defer d.Shutdown()

	aid, _ := fleet.ParseAgentID("gs")
	scriptH := fleet.HarnessScript
	if _, err := d.CreateAgent(fleet.OperatorCaller(), CreateAgentInput{
		Name: aid, Template: fleet.TemplateWorkspace, Harness: &scriptH, Repo: &primaryRepo,
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// 1. Clean lane that fails on stderr: error is surfaced in session + notification, clean lane is torn down.
	cleanFailMD := "---\nname: gs\ndescription: GS\nharness: script\nrepo: " + primaryRepo + "\nworkspace: lane\ndelivery: pr\nnotify: quiet\n---\necho 'billing payment past due' >&2\nexit 1\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, cleanFailMD); err != nil {
		t.Fatalf("UpdateAgentSource clean fail: %v", err)
	}
	s1, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), aid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent clean fail: %v", err)
	}
	done1, err := d.WaitForSession(ctx, s1.ID)
	if err != nil {
		t.Fatalf("WaitForSession clean fail: %v", err)
	}
	if done1.Status != fleet.StatusFailed || done1.Error == nil {
		t.Fatalf("expected failed session with error, got status=%s err=%v", done1.Status, done1.Error)
	}
	if !strings.Contains(*done1.Error, "harness exited with status 1") || !strings.Contains(*done1.Error, "billing payment past due") {
		t.Fatalf("expected harness error detail in session.Error, got %q", *done1.Error)
	}
	if _, statErr := os.Stat(done1.Workdir); !os.IsNotExist(statErr) {
		t.Fatalf("expected clean unchanged lane %s to be torn down after failure, stat err=%v", done1.Workdir, statErr)
	}
	notifs, err := d.ListNotifications(ctx, fleet.OperatorCaller(), &aid, nil, 10)
	if err != nil || len(notifs) == 0 {
		t.Fatalf("expected failure notification, got %d err=%v", len(notifs), err)
	}
	if !strings.Contains(notifs[0].Body, "billing payment past due") {
		t.Fatalf("expected failure notification body to include harness error, got:\n%s", notifs[0].Body)
	}

	// 2. Dirty lane that fails after editing a file: worktree must be preserved.
	dirtyFailMD := "---\nname: gs\ndescription: GS\nharness: script\nrepo: " + primaryRepo + "\nworkspace: lane\ndelivery: pr\nnotify: quiet\n---\necho 'wip' > dirty.txt\necho 'failed mid-task' >&2\nexit 1\n"
	if _, err := d.UpdateAgentSource(fleet.OperatorCaller(), aid, dirtyFailMD); err != nil {
		t.Fatalf("UpdateAgentSource dirty fail: %v", err)
	}
	s2, err := d.TriggerAgent(ctx, fleet.OperatorCaller(), aid, fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent dirty fail: %v", err)
	}
	done2, err := d.WaitForSession(ctx, s2.ID)
	if err != nil {
		t.Fatalf("WaitForSession dirty fail: %v", err)
	}
	if done2.Status != fleet.StatusFailed || done2.Error == nil || !strings.Contains(*done2.Error, "failed mid-task") {
		t.Fatalf("expected dirty fail error detail, got status=%s err=%v", done2.Status, done2.Error)
	}
	if _, statErr := os.Stat(filepath.Join(done2.Workdir, "dirty.txt")); statErr != nil {
		t.Fatalf("expected dirty lane %s to be preserved after failure, stat err=%v", done2.Workdir, statErr)
	}
}

func TestFormatHarnessExitErrorAndStderrTail(t *testing.T) {
	t.Parallel()
	strPtr := func(s string) *string { return &s }

	// Priority: ErrorMessage > StderrTail > Summary > bare exit status.
	if got := formatHarnessExitError(1, parsedAggregate{
		ErrorMessage: strPtr("oauth_not_allowed"),
		StderrTail:   strPtr("stderr noise"),
		Summary:      strPtr("earlier assistant text"),
	}); got != "harness exited with status 1\noauth_not_allowed" {
		t.Fatalf("ErrorMessage priority mismatch: %q", got)
	}
	if got := formatHarnessExitError(2, parsedAggregate{
		StderrTail: strPtr("fatal: panic"),
		Summary:    strPtr("earlier assistant text"),
	}); got != "harness exited with status 2\nfatal: panic" {
		t.Fatalf("StderrTail priority mismatch: %q", got)
	}
	if got := formatHarnessExitError(1, parsedAggregate{
		Summary: strPtr("Not logged in · Please run /login"),
	}); got != "harness exited with status 1\nNot logged in · Please run /login" {
		t.Fatalf("Summary fallback mismatch: %q", got)
	}
	if got := formatHarnessExitError(1, parsedAggregate{}); got != "harness exited with status 1" {
		t.Fatalf("empty detail mismatch: %q", got)
	}

	// Notification formatter turns multiline harness exit error into headline + fenced block.
	errMsg := formatHarnessExitError(1, parsedAggregate{ErrorMessage: strPtr("payment past due")})
	wantNotif := "**gs:issues failed**\n\nharness exited with status 1\n\n```\npayment past due\n```"
	if got := formatFailureNotification("gs:issues", fleet.StatusFailed, &errMsg); got != wantNotif {
		t.Fatalf("notification format mismatch:\ngot:\n%s\n\nwant:\n%s", got, wantNotif)
	}

	// Stderr tail buffer trims blanks and evicts oldest lines past cap.
	var r outputParserRunner
	r.appendStderrTail("   ")
	for i := 0; i < stderrTailLineCap+3; i++ {
		r.appendStderrTail("line-" + string(rune('a'+i)))
	}
	if len(r.stderrLines) != stderrTailLineCap || r.stderrLines[0] != "line-d" {
		t.Fatalf("unexpected stderr tail eviction: len=%d first=%q", len(r.stderrLines), r.stderrLines[0])
	}
}
