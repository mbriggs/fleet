package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

type recordingOutbound struct {
	fail          atomic.Bool
	mu            sync.Mutex
	notifications []string
	questions     []fleet.QuestionID
	replies       []string
}

func (r *recordingOutbound) SendNotification(_ context.Context, _ *fleet.AgentID, body string) ([]string, error) {
	if r.fail.Load() {
		return nil, fleet.InternalErr("telegram unavailable", nil)
	}
	r.mu.Lock()
	r.notifications = append(r.notifications, body)
	r.mu.Unlock()
	return []string{"tg-n-1"}, nil
}

func (r *recordingOutbound) SendQuestion(_ context.Context, qid fleet.QuestionID, _ *fleet.AgentID, _ string, _ []string) ([]string, error) {
	if r.fail.Load() {
		return nil, fleet.InternalErr("telegram unavailable", nil)
	}
	r.mu.Lock()
	r.questions = append(r.questions, qid)
	r.mu.Unlock()
	return []string{"tg-q-1"}, nil
}

func (r *recordingOutbound) SendReply(_ context.Context, body string) ([]string, error) {
	if r.fail.Load() {
		return nil, fleet.InternalErr("telegram unavailable", nil)
	}
	r.mu.Lock()
	r.replies = append(r.replies, body)
	r.mu.Unlock()
	return []string{"tg-r-1"}, nil
}

func TestDaemonOutboxRetriesNotificationsQuestionsAndOpsReplies(t *testing.T) {
	t.Parallel()
	out := &recordingOutbound{}
	out.fail.Store(true)
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "ops", Template: fleet.TemplateOps, Harness: harnessPtr(fleet.HarnessScript),
	}); err != nil {
		t.Fatal(err)
	}
	opsMD := "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\nchannel: telegram_default\noverlap: queue\nnotify: always\n---\necho \"FLEET_SUMMARY=ops-reply-body\"\n"
	if _, err := d.UpdateAgentSource(op, "ops", opsMD, nil); err != nil {
		t.Fatal(err)
	}

	// 1. All three outbound types fail transiently on attempt 1 and schedule retries.
	aid := fleet.AgentID("ops")
	if _, err := d.Notify(ctx, op, &aid, "alert-body"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	askOut, err := d.Ask(ctx, op, "Deploy now?", []string{"Yes", "No"}, u64Ptr(0))
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	sess, err := d.SendTelegramMessage(ctx, op, "ops", "status?")
	if err != nil {
		t.Fatalf("SendTelegramMessage: %v", err)
	}
	if _, err := d.WaitForSession(ctx, sess.ID); err != nil {
		t.Fatalf("WaitForSession: %v", err)
	}

	healthBefore, err := d.HealthSummary(ctx, op)
	if err != nil || healthBefore.FailedNotifications != 1 || !healthBefore.Telegram.IsDegraded() {
		t.Fatalf("expected 1 failed notification and degraded telegram, got %+v err=%v", healthBefore, err)
	}
	qBefore, err := d.GetQuestion(ctx, op, askOut.QuestionID)
	if err != nil || qBefore == nil || qBefore.DeliveryStatus != fleet.DeliveryFailed || qBefore.NextDeliveryAt == nil {
		t.Fatalf("expected question scheduled for retry, got %+v err=%v", qBefore, err)
	}

	// Also verify answered question is skipped when flushing stale question retries.
	askAnswered, err := d.Ask(ctx, op, "Answered before retry?", []string{"Ok"}, u64Ptr(0))
	if err != nil {
		t.Fatalf("Ask 2: %v", err)
	}
	if _, _, err := d.AnswerQuestion(ctx, op, askAnswered.QuestionID, "Ok"); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// 2. Recover Telegram and advance clock past first 10s backoff -> FlushOutboxAt delivers all three.
	out.fail.Store(false)
	if err := d.FlushOutboxAt(ctx, time.Now().UTC().Add(15*time.Second)); err != nil {
		t.Fatalf("FlushOutboxAt: %v", err)
	}

	healthAfter, err := d.HealthSummary(ctx, op)
	if err != nil || healthAfter.FailedNotifications != 0 || healthAfter.Telegram.IsDegraded() {
		t.Fatalf("expected 0 failed notifications and healthy telegram after retry, got %+v err=%v", healthAfter, err)
	}
	qAfter, err := d.GetQuestion(ctx, op, askOut.QuestionID)
	if err != nil || qAfter == nil || qAfter.DeliveryStatus != fleet.DeliveryDelivered || qAfter.ExternalID == nil {
		t.Fatalf("expected delivered question after retry, got %+v err=%v", qAfter, err)
	}
	replies, err := d.db.ListOutboundRepliesForSession(ctx, sess.ID)
	if err != nil || len(replies) != 1 || replies[0].DeliveryStatus != fleet.DeliveryDelivered {
		t.Fatalf("expected delivered outbound reply after retry, got %+v err=%v", replies, err)
	}

	out.mu.Lock()
	gotNotifs := len(out.notifications)
	gotQuestions := len(out.questions)
	gotReplies := len(out.replies)
	out.mu.Unlock()
	if gotNotifs != 1 || gotQuestions != 1 || gotReplies != 1 {
		t.Fatalf("expected exactly 1 delivered notification/question/reply (answered question skipped), got n=%d q=%d r=%d", gotNotifs, gotQuestions, gotReplies)
	}

	// 3. Exhausting max attempts clears next_delivery_at so retries stop cleanly.
	out.fail.Store(true)
	if _, err := d.Notify(ctx, op, &aid, "permanent-fail"); err != nil {
		t.Fatalf("Notify permanent-fail: %v", err)
	}
	cur := time.Now().UTC()
	for range outboxMaxAttempts {
		cur = cur.Add(15 * time.Minute)
		if err := d.FlushOutboxAt(ctx, cur); err != nil {
			t.Fatalf("FlushOutboxAt exhaust: %v", err)
		}
	}
	dueAfter, err := d.db.ListDueNotificationDeliveries(ctx, fleet.NewTimestamp(cur.Add(time.Hour)), 20)
	if err != nil || len(dueAfter) != 0 {
		t.Fatalf("expected retries exhausted and cleared, got %+v err=%v", dueAfter, err)
	}
}

func TestDaemonOpsMessageCoalescingAndReplayQueued(t *testing.T) {
	t.Parallel()
	out := &recordingOutbound{}
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "ops", Template: fleet.TemplateOps, Harness: harnessPtr(fleet.HarnessScript),
	}); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "ops_turns.log")
	readyFile := filepath.Join(t.TempDir(), "turn1.started")
	releaseFile := filepath.Join(t.TempDir(), "turn1.release")
	script := `echo "FLEET_SESSION_ID=ops-thread-1"
printf '===TURN===\n%s\n' "$FLEET_MESSAGE" >> '` + logFile + `'
if [ -z "${FLEET_RESUME_SESSION_ID:-}" ]; then
  touch '` + readyFile + `'
  while [ ! -f '` + releaseFile + `' ]; do sleep 0.02; done
  echo "FLEET_SUMMARY=reply-1"
else
  echo "FLEET_SUMMARY=reply-2"
fi
`
	opsMD := "---\nname: ops\ndescription: Ops\nharness: script\nworkspace: readonly\ndelivery: report\nchannel: telegram_default\noverlap: queue\n---\n" + script
	if _, err := d.UpdateAgentSource(op, "ops", opsMD, nil); err != nil {
		t.Fatal(err)
	}

	// Send first Telegram message and wait until turn 1 is executing.
	s1, err := d.SendTelegramMessage(ctx, op, "ops", "first message")
	if err != nil {
		t.Fatalf("SendTelegramMessage 1: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for turn 1 to start")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// While turn 1 is still running, send two rapid follow-ups -> must NOT spawn competing sessions.
	s2, err := d.SendTelegramMessage(ctx, op, "ops", "second message")
	if err != nil {
		t.Fatalf("SendTelegramMessage 2: %v", err)
	}
	s3, err := d.SendMessage(ctx, op, "ops", "third message", nil)
	if err != nil {
		t.Fatalf("SendMessage 3: %v", err)
	}
	if s2.ID != s1.ID || s3.ID != s1.ID {
		t.Fatalf("expected busy ops to coalesce onto active session %s, got s2=%s s3=%s", s1.ID, s2.ID, s3.ID)
	}

	// Release turn 1 -> coalesced follow-ups ("second message\n\nthird message") run in one resumed turn!
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		out.mu.Lock()
		nReplies := len(out.replies)
		out.mu.Unlock()
		if nReplies >= 2 {
			break
		}
		if time.Now().After(waitDeadline) {
			out.mu.Lock()
			got := append([]string(nil), out.replies...)
			out.mu.Unlock()
			t.Fatalf("timed out waiting for 2 ops Telegram replies, got %v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}

	aid := fleet.AgentID("ops")
	sessions, err := d.ListSessions(ctx, op, &aid, 10)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected 1 coalesced session thread (no competing concurrent runs), got %d err=%v", len(sessions), err)
	}
	rawTurns, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read turns log: %v", err)
	}
	wantTurns := "===TURN===\nfirst message\n===TURN===\nsecond message\n\nthird message"
	if strings.TrimSpace(string(rawTurns)) != wantTurns {
		t.Fatalf("unexpected coalesced turns:\n got:\n%s\nwant:\n%s", string(rawTurns), wantTurns)
	}

	// Also verify ReplayQueuedSessions runs an unstarted persisted queued session cleanly.
	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "replayer", Template: fleet.TemplateWorkspace, Harness: harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly), Delivery: delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	repMD := "---\nname: replayer\ndescription: Replay\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho \"FLEET_SUMMARY=replayed-ok\"\n"
	if _, err := d.UpdateAgentSource(op, "replayer", repMD, nil); err != nil {
		t.Fatal(err)
	}
	repAgent, err := d.agents.Get("replayer")
	if err != nil {
		t.Fatal(err)
	}
	queuedID := fleet.NewSessionID()
	if _, err := d.db.InsertSession(ctx, store.NewSession{
		ID: queuedID, AgentID: "replayer", Trigger: fleet.TriggerManual,
		Snapshot: fleet.SnapshotFromAgent(repAgent, nil),
		Workdir:  d.Paths().Home, WorkspaceMode: fleet.ResolvedReadonly,
		Prompt: "replay me", LogPath: filepath.Join(d.Paths().RunsDir, string(queuedID), "raw.log"),
	}); err != nil {
		t.Fatalf("InsertSession queued: %v", err)
	}
	d.ReplayQueuedSessions(ctx)
	doneRep, err := d.WaitForSession(ctx, queuedID)
	if err != nil || doneRep.Status != fleet.StatusCompleted || doneRep.Summary == nil || *doneRep.Summary != "replayed-ok" {
		t.Fatalf("expected replayed queued session to complete, got %+v err=%v", doneRep, err)
	}
}

func TestDaemonDeferredToolApprovalParksAndResumesWithSingleUseGrant(t *testing.T) {
	t.Parallel()
	cfg := fleet.DefaultConfig()
	cfg.ApprovalInlineWaitSecs = 0 // Defer & park immediately when approval is escalated.
	d := bootTestDaemon(t, cfg, nil)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "deployer", Template: fleet.TemplateWorkspace, Harness: harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly), Delivery: delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}

	respLog := filepath.Join(t.TempDir(), "approvals.log")
	// Turn 1: emits approval request with keys {"b":2,"a":1}, receives deferral deny, exits so daemon parks cleanly.
	// Turn 2 (resumed after operator clicks Allow): emits same tool with reordered keys {"a":1,"b":2} -> auto-allowed once!
	// Then emits a second identical tool call -> grant is already consumed, so it defers & parks again!
	script := `echo "FLEET_SESSION_ID=ap-sess-1"
if [ -z "${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo 'FLEET_APPROVAL_REQUEST={"request_id":"r1","tool_name":"Bash","input":{"b":2,"a":1}}'
  IFS= read -r line
  echo "TURN1:$line" >> '` + respLog + `'
  exit 0
fi
if printf '%s' "$FLEET_RESUME_PROMPT" | grep -q "denied"; then
  echo "FLEET_SUMMARY=adapted-after-deny"
  exit 0
fi
echo 'FLEET_APPROVAL_REQUEST={"request_id":"r2","tool_name":"Bash","input":{"a":1,"b":2}}'
IFS= read -r line1
echo "TURN2_FIRST:$line1" >> '` + respLog + `'
echo 'FLEET_APPROVAL_REQUEST={"request_id":"r3","tool_name":"Bash","input":{"a":1,"b":2}}'
IFS= read -r line2
echo "TURN2_SECOND:$line2" >> '` + respLog + `'
exit 0
`
	md := "---\nname: deployer\ndescription: Deployer\nharness: script\nworkspace: readonly\ndelivery: report\n---\n" + script
	if _, err := d.UpdateAgentSource(op, "deployer", md, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Run turn 1 -> parks cleanly with a pending tool-approval question!
	sess, err := d.TriggerAgent(ctx, op, "deployer", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent: %v", err)
	}
	parked, err := d.WaitForSession(ctx, sess.ID)
	if err != nil || parked.Status != fleet.StatusParked {
		t.Fatalf("expected StatusParked after deferred tool approval, got %+v err=%v", parked, err)
	}
	pendingStatus := fleet.QuestionPending
	qs, err := d.ListQuestions(ctx, op, &pendingStatus, 10)
	if err != nil || len(qs) != 1 || qs[0].ToolApproval == nil || qs[0].ToolApproval.ToolName != "Bash" {
		t.Fatalf("expected 1 pending tool approval question, got %+v err=%v", qs, err)
	}

	// 2. Operator answers "Allow" -> auto-resumes -> r2 auto-allowed without prompting, r3 re-parks (proving single-use)!
	_, resumed, err := d.AnswerQuestion(ctx, op, qs[0].ID, "Allow")
	if err != nil || resumed == nil {
		t.Fatalf("AnswerQuestion Allow: resumed=%+v err=%v", resumed, err)
	}
	parked2, err := d.WaitForSession(ctx, sess.ID)
	if err != nil || parked2.Status != fleet.StatusParked {
		t.Fatalf("expected second unapproved call to park again (single-use grant), got %+v err=%v", parked2, err)
	}

	rawLog, err := os.ReadFile(respLog)
	if err != nil {
		t.Fatalf("read respLog: %v", err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, `TURN1:FLEET_APPROVAL_RESPONSE=`) || !strings.Contains(logStr, `Tool approval deferred`) {
		t.Fatalf("expected turn 1 deferral response, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, `TURN2_FIRST:FLEET_APPROVAL_RESPONSE={"decision":"allow","request_id":"r2"}`) {
		t.Fatalf("expected r2 auto-approved via canonical JSON single-use grant, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, `TURN2_SECOND:FLEET_APPROVAL_RESPONSE=`) || !strings.Contains(logStr, `"decision":"deny"`) {
		t.Fatalf("expected r3 deferred after single-use grant consumed, got:\n%s", logStr)
	}

	// 3. Operator answers "Deny" to the second pending question -> resumes without grant and finishes cleanly.
	qs2, err := d.ListQuestions(ctx, op, &pendingStatus, 10)
	if err != nil || len(qs2) != 1 {
		t.Fatalf("expected 1 pending question for r3, got %+v err=%v", qs2, err)
	}
	if _, resumed2, err := d.AnswerQuestion(ctx, op, qs2[0].ID, "Deny"); err != nil || resumed2 == nil {
		t.Fatalf("AnswerQuestion Deny: resumed=%+v err=%v", resumed2, err)
	}
	final, err := d.WaitForSession(ctx, sess.ID)
	if err != nil || final.Status != fleet.StatusCompleted || final.Summary == nil || *final.Summary != "adapted-after-deny" {
		t.Fatalf("expected clean completion after deny, got %+v err=%v", final, err)
	}
}

func TestDaemonCronCapacityConflictDoesNotAdvanceSchedule(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "cron-test", Template: fleet.TemplateWorkspace, Harness: harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly), Delivery: delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	sched := "* * * * *"
	instr := "echo ok\n"
	if _, err := d.CreateRoutine(op, "cron-test", CreateRoutineInput{
		Name: "tick", Template: fleet.RoutineTemplateDefault, Schedule: &sched, Instructions: &instr,
	}); err != nil {
		t.Fatal(err)
	}

	// Saturate all 16 global session slots.
	var held []fleet.SessionID
	for range maxConcurrentSessions {
		sid := fleet.NewSessionID()
		if err := d.reg.reserveSlot(sid, NewSessionController(ctx, fleet.StatusRunning)); err != nil {
			t.Fatalf("reserveSlot: %v", err)
		}
		held = append(held, sid)
	}
	defer func() {
		for _, sid := range held {
			d.reg.releaseSlot(sid)
		}
	}()

	agent, err := d.agents.Get("cron-test")
	if err != nil {
		t.Fatal(err)
	}
	routine := agent.Routine("tick")
	boot := time.Now().UTC().Add(-2 * time.Minute)
	if err := d.evaluateCronRoutine(ctx, agent, *routine, boot, time.Now().UTC()); err != nil {
		t.Fatalf("evaluateCronRoutine: %v", err)
	}

	rid := fleet.RoutineID("tick")
	rt, err := d.db.GetRuntime(ctx, "cron-test", &rid)
	if err != nil {
		t.Fatalf("GetRuntime: %v", err)
	}
	if rt.LastScheduledAt != nil {
		t.Fatalf("expected LastScheduledAt to remain nil when deferred by global capacity, got %v", *rt.LastScheduledAt)
	}
}

func TestDaemonAgentMemoryWriteBriefingIndexNotificationsAndReadOnlyRoutine(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx := context.Background()
	op := fleet.OperatorCaller()

	if _, err := d.CreateAgent(op, CreateAgentInput{
		Name: "worker", Template: fleet.TemplateWorkspace, Harness: harnessPtr(fleet.HarnessScript),
		Workspace: wsPtr(fleet.WorkspaceReadonly), Delivery: delivPtr(fleet.DeliveryReport),
	}); err != nil {
		t.Fatal(err)
	}
	briefingDump := filepath.Join(t.TempDir(), "briefing.txt")
	workerMD := "---\nname: worker\ndescription: Worker\nharness: script\nworkspace: readonly\ndelivery: report\n---\nprintf '%s' \"$FLEET_BRIEFING\" > '" + briefingDump + "'\necho \"FLEET_SUMMARY=ok\"\n"
	if _, err := d.UpdateAgentSource(op, "worker", workerMD, nil); err != nil {
		t.Fatal(err)
	}

	// Agent writes own topic/progress subfile and gets EventMemory recorded.
	sid := fleet.NewSessionID()
	if _, err := d.db.InsertSession(ctx, store.NewSession{
		ID: sid, AgentID: "worker", Trigger: fleet.TriggerManual,
		Snapshot: fleet.ExecutionSnapshot{Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly, Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly, Notify: fleet.NotifyQuiet, Guardrails: fleet.DefaultGuardrails()},
		Workdir:  d.Paths().Home, WorkspaceMode: fleet.ResolvedReadonly, Prompt: "p", LogPath: filepath.Join(d.Paths().RunsDir, "m.log"),
	}); err != nil {
		t.Fatal(err)
	}
	rwCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: sid, AgentID: "worker", MemoryAccess: fleet.MemoryReadWrite})
	subPath, _ := fleet.ParseRelMemoryPath("agents/worker/progress-v2.md")
	if err := d.WriteMemory(ctx, rwCaller, subPath, "# Progress\nStep 1 done\n", nil); err != nil {
		t.Fatalf("agent WriteMemory topic subfile: %v", err)
	}
	// Read-only routine caller cannot write or append.
	roCaller := fleet.AgentCaller(fleet.SessionAuth{SessionID: sid, AgentID: "worker", MemoryAccess: fleet.MemoryReadOnly})
	if err := d.WriteMemory(ctx, roCaller, subPath, "overwrite", nil); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only memory write, got %v", err)
	}
	if _, err := d.AppendMemory(ctx, roCaller, fleet.MemoryTarget{Target: "agent_self"}, "note"); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only memory append, got %v", err)
	}

	// Send a notification for worker so it shows up in the next session's briefing.
	aid := fleet.AgentID("worker")
	if _, err := d.Notify(ctx, op, &aid, "PR #99 already reported"); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	runSess, err := d.TriggerAgent(ctx, op, "worker", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatalf("TriggerAgent: %v", err)
	}
	if _, err := d.WaitForSession(ctx, runSess.ID); err != nil {
		t.Fatalf("WaitForSession: %v", err)
	}
	rawBriefing, err := os.ReadFile(briefingDump)
	if err != nil {
		t.Fatalf("read briefing dump: %v", err)
	}
	briefingText := string(rawBriefing)
	for _, want := range []string{
		"### Your topic & progress files",
		"`agents/worker/progress-v2.md`",
		"## Already reported to the user",
		"PR #99 already reported",
		"fleet memory list|show|append|write|search",
		"fleet schedule add",
	} {
		if !strings.Contains(briefingText, want) {
			t.Fatalf("runtime briefing missing %q:\n%s", want, briefingText)
		}
	}

	// Verify routine frontmatter `memory: read-only` flows into ExecutionSnapshot.
	roRoutineMD := "---\nname: triage\ndescription: Triage\nmemory: read-only\n---\necho ok\n"
	if _, err := d.CreateRoutine(op, "worker", CreateRoutineInput{Name: "triage"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.UpdateRoutineSource(op, "worker", "triage", roRoutineMD, nil); err != nil {
		t.Fatalf("UpdateRoutineSource memory: read-only: %v", err)
	}
	agentDef, _ := d.agents.Get("worker")
	snap := fleet.SnapshotFromRoutine(agentDef, *agentDef.Routine("triage"))
	if snap.MemoryAccess != fleet.MemoryReadOnly {
		t.Fatalf("expected MemoryReadOnly snapshot from routine, got %q", snap.MemoryAccess)
	}

	// Verify canonicalToolSignature normalizes JSON key order and invalid JSON fallback.
	if canonicalToolSignature("Bash", json.RawMessage(`{"b":2,"a":1}`)) != canonicalToolSignature("Bash", json.RawMessage(`{"a": 1, "b": 2}`)) {
		t.Fatal("canonicalToolSignature did not normalize JSON key ordering")
	}
	if canonicalToolSignature("Bash", nil) != "Bash:{}" {
		t.Fatalf("unexpected empty canonical signature: %q", canonicalToolSignature("Bash", nil))
	}
}

type slowTelegram struct {
	recordingOutbound
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (o *slowTelegram) SendNotification(ctx context.Context, aid *fleet.AgentID, body string) ([]string, error) {
	if o.calls.Add(1) == 1 {
		close(o.started)
		<-o.release
	}
	return o.recordingOutbound.SendNotification(ctx, aid, body)
}

func TestConcurrentTelegramDelivery(t *testing.T) {
	out := &slowTelegram{started: make(chan struct{}), release: make(chan struct{})}
	d := bootTestDaemon(t, fleet.DefaultConfig(), out)
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := d.Notify(ctx, fleet.OperatorCaller(), nil, "I paused the job.")
		done <- err
	}()
	select {
	case <-out.started:
	case err := <-done:
		t.Fatalf("notification never sent: %v", err)
	}
	now := time.Now().Add(time.Second)
	rows, err := d.db.ListDueNotificationDeliveries(ctx, fleet.NewTimestamp(now), 1)
	flushErr := d.FlushOutboxAt(ctx, now)
	close(out.release)
	if sendErr := <-done; sendErr != nil || err != nil || flushErr != nil || len(rows) != 1 {
		t.Fatalf("send=%v list=%v flush=%v rows=%d", sendErr, err, flushErr, len(rows))
	}
	// A flush that read before the send finished may also arrive late.
	d.attemptNotificationDelivery(ctx, rows[0], now)
	if n := out.calls.Load(); n != 1 {
		t.Fatalf("sent the same alert %d times", n)
	}
}

func TestPendingOutboundQueuesUntilConnected(t *testing.T) {
	t.Parallel()
	cfg := fleet.DefaultConfig()
	cfg.Telegram.Enabled = true
	d := bootTestDaemon(t, cfg, OutboundPending)
	ctx := t.Context()

	id, err := d.sendNotificationInternal(ctx, nil, nil, fleet.NotifySourceDaemon, "Disk is low")
	if err != nil {
		t.Fatal(err)
	}
	find := func() fleet.NotificationRecord {
		t.Helper()
		rows, err := d.db.ListNotifications(ctx, nil, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range rows {
			if n.ID == id {
				return n
			}
		}
		t.Fatalf("notification %s missing", id)
		return fleet.NotificationRecord{}
	}
	if err := d.FlushOutboxAt(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n := find(); n.DeliveryStatus != fleet.DeliveryPending || n.DeliveryAttempts != 0 {
		t.Fatalf("while connecting: %+v", n)
	}

	out := &recordingOutbound{}
	d.ConnectOutbound(out)
	if err := d.FlushOutboxAt(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n := find(); n.DeliveryStatus != fleet.DeliveryDelivered || len(out.notifications) != 1 {
		t.Fatalf("after connecting: %+v sent=%v", n, out.notifications)
	}
}
