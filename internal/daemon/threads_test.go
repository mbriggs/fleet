package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

func TestThreadScopedBriefingTurnPostsAndIsolation(t *testing.T) {
	ctx := t.Context()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	paths := d.paths

	repoDir := filepath.Join(t.TempDir(), "app-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeScriptAgent := func(name, repo, script string) {
		t.Helper()
		dir := filepath.Join(paths.AgentsDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		repoLine := ""
		if repo != "" {
			repoLine = "repo: " + repo + "\n"
		}
		md := "---\nname: " + name + "\ndescription: Test agent\nharness: script\n" + repoLine + "workspace: readonly\ndelivery: report\n---\n" + script
		if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte(md), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Agent echoes its prompt and emits a deterministic summary.
	writeScriptAgent("app", repoDir, "echo \"FLEET_SUMMARY=handled:$FLEET_PROMPT\"\n")
	writeScriptAgent("other", "", "echo \"FLEET_SUMMARY=other ok\"\n")

	// Start two independent threads on the same repo agent.
	modeAsk := fleet.HandoffAsk
	t1, s1, err := d.StartThread(ctx, fleet.OperatorCaller(), StartThreadReq{
		AgentID: "app",
		Title:   "Pagination work",
		Body:    "SECRET_ALPHA_TOPIC implement keyset pagination",
		Mode:    &modeAsk,
	})
	if err != nil {
		t.Fatalf("StartThread t1: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s1.ID); err != nil {
		t.Fatal(err)
	}

	t2, s2, err := d.StartThread(ctx, fleet.OperatorCaller(), StartThreadReq{
		AgentID: "app",
		Title:   "Billing bug",
		Body:    "SECRET_BETA_TOPIC fix invoice rounding",
		Mode:    &modeAsk,
	})
	if err != nil {
		t.Fatalf("StartThread t2: %v", err)
	}
	if _, err := d.WaitForSession(ctx, s2.ID); err != nil {
		t.Fatal(err)
	}

	// Reply on t1 -> must start a fresh SessionRecord on t1 and append both operator & agent posts.
	_, s3, err := d.ReplyThread(ctx, fleet.OperatorCaller(), ReplyThreadReq{
		Ref:  t1.ID.String(),
		Body: "Also add empty-page test",
		Mode: &modeAsk,
	})
	if err != nil {
		t.Fatalf("ReplyThread t1: %v", err)
	}
	if s3.ID == s1.ID {
		t.Fatalf("expected new SessionRecord per repo thread turn, reused %s", s1.ID)
	}
	if _, err := d.WaitForSession(ctx, s3.ID); err != nil {
		t.Fatal(err)
	}

	detail, err := d.GetThreadDetail(ctx, fleet.OperatorCaller(), t1.ID.String())
	if err != nil {
		t.Fatalf("GetThreadDetail: %v", err)
	}
	if len(detail.Posts) < 4 {
		t.Fatalf("expected >=4 posts (op1, agent1, op2, agent2), got %d: %+v", len(detail.Posts), detail.Posts)
	}
	if len(detail.Sessions) != 2 {
		t.Fatalf("expected 2 sessions on t1, got %d", len(detail.Sessions))
	}

	// Check that t1's briefing carried t1's messages and did NOT pull t2's body text.
	briefing := fleet.BuildBriefing(fleet.BriefingInput{
		AgentID:          "app",
		CurrentSessionID: s3.ID,
		CurrentThread:    &t1,
		ThreadPosts:      detail.Posts,
		OpenThreads:      []fleet.ThreadSummary{{ThreadRecord: t1}, {ThreadRecord: t2}},
	})
	if !strings.Contains(briefing.Text, "SECRET_ALPHA_TOPIC") {
		t.Fatalf("expected t1 briefing to include t1 history, got:\n%s", briefing.Text)
	}
	if strings.Contains(briefing.Text, "SECRET_BETA_TOPIC") {
		t.Fatalf("t1 briefing leaked unrelated thread body:\n%s", briefing.Text)
	}

	// Agent scope isolation: a non-dispatch worker on 'other' cannot read or reply to 'app' threads.
	otherCaller := fleet.AgentCaller(fleet.SessionAuth{
		SessionID: fleet.NewSessionID(),
		AgentID:   "other",
	})
	if _, err := d.GetThreadDetail(ctx, otherCaller, t1.ID.String()); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for cross-agent thread read, got %v", err)
	}
	list, err := d.ListThreads(ctx, otherCaller, store.ThreadFilter{})
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty scoped thread list for other agent, got %+v err=%v", list, err)
	}
}

func TestThreadReplyProtectsPendingToolApprovalAndCoalescesWhileBusy(t *testing.T) {
	ctx := t.Context()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	paths := d.paths

	gateFile := filepath.Join(t.TempDir(), "release")
	turnsFile := filepath.Join(t.TempDir(), "turns.log")
	dir := filepath.Join(paths.AgentsDir, "worker")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: worker\ndescription: Slow worker\nharness: script\nworkspace: readonly\ndelivery: report\n---\n" +
		"echo \"TURN:$FLEET_PROMPT\" >> " + turnsFile + "\n" +
		"while [ ! -f " + gateFile + " ]; do sleep 0.05; done\n" +
		"echo \"FLEET_SUMMARY=done\"\n"
	if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}

	thr, s1, err := d.StartThread(ctx, fleet.OperatorCaller(), StartThreadReq{
		AgentID: "worker",
		Title:   "Coalesce test",
		Body:    "first turn",
	})
	if err != nil {
		t.Fatalf("StartThread: %v", err)
	}

	// Wait briefly until s1 is executing, then send a reply while busy -> queues instead of starting parallel turn.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if active, _ := d.db.FindExecutingThreadSession(ctx, thr.ID); active != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, sameSess, err := d.ReplyThread(ctx, fleet.OperatorCaller(), ReplyThreadReq{
		Ref:  thr.ID.String(),
		Body: "follow-up while busy",
	})
	if err != nil {
		t.Fatalf("ReplyThread while busy: %v", err)
	}
	if sameSess.ID != s1.ID {
		t.Fatalf("expected busy thread reply to queue onto active session %s, got %s", s1.ID, sameSess.ID)
	}

	// Release gate -> turn 1 finishes and drains the queued follow-up turn automatically.
	if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.WaitForSession(ctx, s1.ID); err != nil {
		t.Fatal(err)
	}
	drainDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(drainDeadline) {
		data, _ := os.ReadFile(turnsFile)
		if strings.Contains(string(data), "follow-up while busy") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	data, _ := os.ReadFile(turnsFile)
	if !strings.Contains(string(data), "follow-up while busy") {
		t.Fatalf("queued thread reply never drained:\n%s", string(data))
	}

	// Pending tool approval gate must reject generic ReplyThread so replies never deny deferred tools.
	aid := fleet.AgentID("worker")
	if _, err := d.db.CreateQuestion(ctx, store.NewQuestion{
		ID:           fleet.NewQuestionID(),
		SessionID:    &s1.ID,
		AgentID:      &aid,
		Body:         "Allow bash migrate?",
		ToolApproval: &fleet.ToolApprovalMeta{ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"migrate"}`), Summary: "bash migrate"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ReplyThread(ctx, fleet.OperatorCaller(), ReplyThreadReq{
		Ref:  thr.ID.String(),
		Body: "Also check edge cases",
	}); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected ErrConflict when replying while tool approval pending, got %v", err)
	}
}

func TestMonitorReportSyncsKeyedThreadAndExplicitArtifactLink(t *testing.T) {
	ctx := t.Context()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	paths := d.paths

	dir := filepath.Join(paths.AgentsDir, "gs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: gs\ndescription: GS app\nharness: script\nworkspace: readonly\ndelivery: report\n---\necho ok\n"
	if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}

	agentDef, err := d.agents.Get("gs")
	if err != nil {
		t.Fatal(err)
	}
	sid := fleet.NewSessionID()
	if _, err := d.db.InsertSession(ctx, store.NewSession{
		ID: sid, AgentID: "gs", Trigger: fleet.TriggerSchedule,
		Snapshot: fleet.SnapshotFromAgent(agentDef, nil), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.MarkSessionRunning(ctx, sid, "/tmp", nil, fleet.ResolvedReadonly); err != nil {
		t.Fatal(err)
	}
	caller := fleet.AgentCaller(fleet.SessionAuth{SessionID: sid, AgentID: "gs"})

	if err := d.Report(ctx, caller, fleet.Report{
		Kind: fleet.ReportWork, Key: "issue-565", State: fleet.StateBlocked, Detail: "Waiting on CI fix",
	}); err != nil {
		t.Fatalf("Report work: %v", err)
	}
	if err := d.Report(ctx, caller, fleet.Report{
		Kind: fleet.ReportWork, Key: "issue-565", Title: "Fix artwork upload (#565)", State: fleet.StateBlocked, Detail: "Still waiting on CI fix",
	}); err != nil {
		t.Fatalf("Report work with title: %v", err)
	}
	ref := "issue-565"
	if _, err := d.AddArtifact(ctx, caller, "pr", "PR 612", "https://github.com/org/gs/pull/612", &ref); err != nil {
		t.Fatalf("AddArtifact --thread: %v", err)
	}

	detail, err := d.GetThreadDetail(ctx, fleet.OperatorCaller(), "gs:issue-565")
	if err != nil {
		t.Fatalf("GetThreadDetail: %v", err)
	}
	if detail.Thread.Title != "Fix artwork upload (#565)" || detail.Thread.Disposition != fleet.ThreadBlocked || len(detail.Artifacts) != 1 {
		t.Fatalf("unexpected synced thread detail: %+v", detail)
	}

	// ResolveThread updates thread and mirrors terminal state.
	resolved, _, err := d.ResolveThread(ctx, fleet.OperatorCaller(), "gs:issue-565", fleet.ThreadVerified, "Verified live", detail.Thread.Revision)
	if err != nil || resolved.Disposition != fleet.ThreadVerified {
		t.Fatalf("ResolveThread: %+v err=%v", resolved, err)
	}
}

func TestThreadReusesDirtyLaneAcrossReplies(t *testing.T) {
	ctx := t.Context()
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	primaryRepo, _ := setupLaneGitRepo(t)

	dir := filepath.Join(d.paths.AgentsDir, "laned")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: laned\ndescription: Lane agent\nharness: script\nrepo: " + primaryRepo + "\nworkspace: lane\ndelivery: pr\n---\n" +
		"echo \"turn\" >> thread-notes.txt\n" +
		"echo \"FLEET_SUMMARY=dir:$(pwd):lines:$(wc -l < thread-notes.txt | tr -d ' ')\"\n"
	if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}

	thr, s1, err := d.StartThread(ctx, fleet.OperatorCaller(), StartThreadReq{
		AgentID: "laned",
		Title:   "Sticky lane",
		Body:    "turn-one",
	})
	if err != nil {
		t.Fatalf("StartThread: %v", err)
	}
	r1, err := d.WaitForSession(ctx, s1.ID)
	if err != nil || r1.Status != fleet.StatusCompleted {
		t.Fatalf("turn 1 failed: %+v err=%v", r1, err)
	}

	_, s2, err := d.ReplyThread(ctx, fleet.OperatorCaller(), ReplyThreadReq{
		Ref:  thr.ID.String(),
		Body: "turn-two",
	})
	if err != nil {
		t.Fatalf("ReplyThread: %v", err)
	}
	r2, err := d.WaitForSession(ctx, s2.ID)
	if err != nil || r2.Status != fleet.StatusCompleted {
		t.Fatalf("turn 2 failed: %+v err=%v", r2, err)
	}
	if r2.Workdir != r1.Workdir {
		t.Fatalf("expected turn 2 to reuse dirty lane %q, got %q", r1.Workdir, r2.Workdir)
	}
	if r2.Summary == nil || !strings.Contains(*r2.Summary, ":lines:2") {
		got := "<nil>"
		if r2.Summary != nil {
			got = *r2.Summary
		}
		t.Fatalf("expected turn 2 to see turn 1 file state, got summary %q", got)
	}
}

// A routine's report opens most threads, and the thread has to say what the routine was told to do. A
// question the operator answered belongs in the conversation, but not in every thread its run reported on.
func TestThreadDetailSaysWhatStartedItAndWhatWasAnswered(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig(), nil)
	ctx, op := t.Context(), fleet.OperatorCaller()
	routine := fleet.RoutineID("patrol")
	snap := fleet.ExecutionSnapshot{RoutineID: &routine, Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly, Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly, Notify: fleet.NotifyQuiet, Guardrails: fleet.DefaultGuardrails()}
	insert := func(prompt string, thread *fleet.ThreadID) fleet.SessionRecord {
		t.Helper()
		s, err := d.db.InsertSession(ctx, store.NewSession{ID: fleet.NewSessionID(), AgentID: "gs", Trigger: fleet.TriggerSchedule, Snapshot: snap, Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: prompt, LogPath: "/tmp/log", ThreadID: thread})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ask := func(s fleet.SessionRecord, body string) {
		t.Helper()
		q, err := d.db.CreateQuestion(ctx, store.NewQuestion{ID: fleet.NewQuestionID(), SessionID: &s.ID, AgentID: &s.AgentID, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.AnswerQuestion(ctx, q.ID, "Yes"); err != nil {
			t.Fatal(err)
		}
	}
	patrol := insert("Check the disk.", nil)
	thr, _, err := d.db.CreateThread(ctx, store.NewThread{AgentID: "gs", Title: "Disk is full", Disposition: fleet.ThreadOpen, InitialPost: &store.NewThreadPost{AuthorKind: fleet.AuthorMonitor, AuthorID: "gs:patrol", SessionID: &patrol.ID, Kind: fleet.PostUpdate, Body: "3 GB left"}})
	if err != nil {
		t.Fatal(err)
	}
	ask(patrol, "Something else?")
	ask(insert("Clean up.", &thr.ID), "Delete the old logs?")

	got, err := d.GetThreadDetail(ctx, op, thr.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if got.Origin == nil || got.Origin.Prompt != "Check the disk." {
		t.Errorf("got origin %+v, want the patrol run", got.Origin)
	}
	if len(got.Settled) != 1 || got.Settled[0].Body != "Delete the old logs?" || got.Settled[0].Answer == nil {
		t.Errorf("got settled %+v, want only the thread's own question", got.Settled)
	}

	asked, _, err := d.db.CreateThread(ctx, store.NewThread{AgentID: "gs", Title: "Asked", Disposition: fleet.ThreadOpen, InitialPost: &store.NewThreadPost{AuthorKind: fleet.AuthorOperator, AuthorID: "operator", Kind: fleet.PostMessage, Body: "Please check"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.GetThreadDetail(ctx, op, asked.ID.String()); err != nil || got.Origin != nil {
		t.Errorf("got %+v, %v, want no origin when the first post already asks", got.Origin, err)
	}
}
