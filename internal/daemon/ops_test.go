package daemon

import (
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

func opsFixture(t *testing.T) (*Daemon, fleet.Caller, fleet.ThreadRecord) {
	t.Helper()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ops := fleet.AgentCaller(fleet.SessionAuth{AgentID: "ops", SessionID: fleet.NewSessionID(), Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	thr, _, err := d.db.CreateThread(t.Context(), store.NewThread{AgentID: "gs", Title: "Latency", Disposition: fleet.ThreadOpen, InitialPost: &store.NewThreadPost{AuthorKind: fleet.AuthorMonitor, AuthorID: "gs:perf", Kind: fleet.PostUpdate, Body: "p95 +30ms"}})
	if err != nil {
		t.Fatal(err)
	}
	return d, ops, thr
}

func TestQuietReviewCorrectionAndStaleAcceptance(t *testing.T) {
	d, ops, thr := opsFixture(t)
	ctx := t.Context()
	op := fleet.OperatorCaller()
	ref := thr.ID.String()
	outsider := fleet.AgentCaller(fleet.SessionAuth{AgentID: "gs", SessionID: fleet.NewSessionID()})
	r := fleet.OpsReview{Revision: thr.Revision, Action: "recommend-dismiss", Reason: "Already tracked"}
	if _, err := d.ReviewThread(ctx, outsider, ref, r); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := d.OpsHistory(ctx, outsider, fleet.OpsFilter{}); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatal(err)
	}
	for _, bad := range []fleet.OpsReview{{}, {Action: "dispatch", Revision: 1, Reason: "why"}, {Action: "watching", Revision: 1, Reason: "why"}, {Action: "escalate", Revision: 1, Question: "why", Reason: "why"}, {Action: "recommend-verify", Revision: 1, Reason: "why"}, {Action: "close", Revision: 1, Reason: "why"}} {
		if _, err := d.ReviewThread(ctx, ops, ref, bad); !fleet.IsKind(err, fleet.ErrInvalidInput) {
			t.Fatal(bad, err)
		}
	}
	a, err := d.ReviewThread(ctx, ops, ref, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReviewThread(ctx, ops, ref, r); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := d.AcceptOps(ctx, ops, a.ID); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := d.CorrectOps(ctx, ops, a.ID, fleet.OpsCorrection{}); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatal(err)
	}
	detail, err := d.GetThreadDetail(ctx, op, ref)
	if err != nil || detail.Thread.Revision != r.Revision || len(detail.Posts) != 1 || len(detail.Sessions) != 0 || detail.Thread.Review.ID != a.ID {
		t.Fatal(detail, err)
	}
	if list, err := d.ListThreads(ctx, ops, fleet.ThreadFilter{NeedsReview: true}); err != nil || len(list) > 0 {
		t.Fatal(list, err)
	}
	next, _, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{ThreadID: thr.ID, AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Body: "p95 +60ms", Kind: fleet.PostMessage})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.AcceptOps(ctx, op, a.ID); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	if _, err = d.ReviewThread(ctx, ops, ref, r); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	r.Revision = next.Revision
	b, err := d.ReviewThread(ctx, ops, ref, r)
	if err != nil {
		t.Fatal(err)
	}
	c := fleet.OpsCorrection{Reason: "Regression matters", Scope: "ops", Preference: "Check p95"}
	correction, err := d.CorrectOps(ctx, op, b.ID, c)
	if err != nil || correction.Parent != b.ID {
		t.Fatal(err)
	}
	if _, err = d.CorrectOps(ctx, op, b.ID, c); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	if _, err = d.AcceptOps(ctx, op, b.ID); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	text, err := d.ReadMemory(op, fleet.MemoryPathForAgent("ops"))
	if err != nil || strings.Count(text, c.Preference) != 1 {
		t.Fatal(text, err)
	}
	records, err := d.OpsHistory(ctx, ops, fleet.OpsFilter{Corrected: true, Thread: ref, Agent: "gs", Action: r.Action, Day: a.At.String()[:10], Before: correction.ID})
	if err != nil || len(records) != 1 || records[0].ID != b.ID || records[0].Reason != r.Reason {
		t.Fatal(records, err)
	}
}

func TestReviewFollowUpBoundedAndReadOnly(t *testing.T) {
	d, ops, thr := opsFixture(t)
	ctx := t.Context()
	op := fleet.OperatorCaller()
	h := fleet.HarnessScript
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "gs", Harness: &h, Template: fleet.TemplateWorkspace}); err != nil {
		t.Fatal(err)
	}
	r := fleet.OpsReview{Revision: thr.Revision, Action: "dispatch", Question: "Check baseline", Reason: "Inconclusive"}
	ref := thr.ID.String()
	a, err := d.ReviewThread(ctx, ops, ref, r)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := fleet.ParseSessionID(strings.TrimPrefix(a.Result, "dispatched ask "))
	if err != nil {
		t.Fatal(a, err)
	}
	sess, err := d.WaitForSession(ctx, sid)
	if err != nil || sess.Snapshot.Permissions != fleet.PermissionReadOnly || *sess.HandoffMode != fleet.HandoffAsk {
		t.Fatal(sess, err)
	}
	next, _, err := d.db.AppendThreadPost(ctx, store.NewThreadPost{ThreadID: thr.ID, AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Body: "baseline unavailable", Kind: fleet.PostMessage})
	if err != nil {
		t.Fatal(err)
	}
	r.Revision = next.Revision
	if _, err = d.ReviewThread(ctx, ops, ref, r); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatal(err)
	}
	r.Action = "escalate"
	r.Question = ""
	if _, err = d.ReviewThread(ctx, ops, ref, r); err != nil {
		t.Fatal(err)
	}
	mode := fleet.HandoffAsk
	if _, err = d.db.EnqueueThreadPendingMessage(ctx, "gs", thr.ID, "read", &mode); err != nil {
		t.Fatal(err)
	}
	queued, err := d.db.ClaimThreadPendingMessages(ctx, thr.ID)
	send := fleet.HandoffSend
	if err != nil || *pendingMode(queued, &send) != mode {
		t.Fatal(queued, err)
	}
}

func TestEmptyReviewRoutineSkipsHarness(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig())
	h := fleet.HarnessScript
	op := fleet.OperatorCaller()
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "ops", Harness: &h, Template: fleet.TemplateOps}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRoutine(op, "ops", CreateRoutineInput{Name: "review", Template: fleet.RoutineTemplateReview}); err != nil {
		t.Fatal(err)
	}
	s, err := d.TriggerRoutine(t.Context(), op, "ops", "review", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err = d.WaitForSession(t.Context(), s.ID)
	if err != nil || s.Status != fleet.StatusSkipped || !s.Snapshot.ReviewOnly {
		t.Fatal(s.Status, s.Error, err)
	}
}

func TestReviewWithoutOutcomeFails(t *testing.T) {
	d, _, _ := opsFixture(t)
	h := fleet.HarnessScript
	op := fleet.OperatorCaller()
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "ops", Harness: &h, Template: fleet.TemplateOps}); err != nil {
		t.Fatal(err)
	}
	body := "echo done"
	if _, err := d.CreateRoutine(op, "ops", CreateRoutineInput{Name: "review", Template: fleet.RoutineTemplateReview, Instructions: &body}); err != nil {
		t.Fatal(err)
	}
	s, err := d.TriggerRoutine(t.Context(), op, "ops", "review", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s, err = d.WaitForSession(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	if s.Status != fleet.StatusFailed || s.Error == nil || !strings.Contains(*s.Error, "without reporting an outcome") {
		t.Fatalf("silent review: status=%s error=%v", s.Status, s.Error)
	}
}

func TestCorrectionCanReopenAndRedirectWithMemory(t *testing.T) {
	d, ops, thr := opsFixture(t)
	ctx := t.Context()
	op := fleet.OperatorCaller()
	h := fleet.HarnessScript
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "gs", Harness: &h, Template: fleet.TemplateWorkspace}); err != nil {
		t.Fatal(err)
	}
	a, err := d.ReviewThread(ctx, ops, thr.ID.String(), fleet.OpsReview{Revision: thr.Revision, Action: "recommend-dismiss", Reason: "Duplicate"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.AcceptOps(ctx, op, a.ID); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []fleet.OpsCorrection{{}, {Reason: "Check again", Preference: "two\nlines", Scope: "fleet"}, {Reason: "Check again", Preference: "foo", Scope: "unknown"}, {Reason: "Check again", Redirect: " "}, {Reason: "Check again", Redirect: "check"}} {
		if _, err := d.CorrectOps(ctx, op, a.ID, bad); !fleet.IsKind(err, fleet.ErrInvalidInput) {
			t.Fatalf("invalid correction %#v: %v", bad, err)
		}
	}
	current, err := d.GetThreadDetail(ctx, op, thr.ID.String())
	if err != nil || current.Thread.Disposition != fleet.ThreadDismissed {
		t.Fatal(err)
	}
	c := fleet.OpsCorrection{Reason: "Different issue", Preference: "Correlate by order ID", Scope: "fleet", Revision: current.Thread.Revision, Redirect: "Which order is affected?"}
	saved, err := d.CorrectOps(ctx, op, a.ID, c)
	if err != nil || saved.FollowUp == nil {
		t.Fatal(saved, err)
	}
	s, err := d.WaitForSession(ctx, *saved.FollowUp)
	if err != nil || *s.HandoffMode != fleet.HandoffAsk {
		t.Fatal(err)
	}
	latest, err := d.GetThreadDetail(ctx, op, thr.ID.String())
	if err != nil || latest.Thread.Disposition != fleet.ThreadOpen {
		t.Fatal(err)
	}
	memory, err := d.ReadMemory(op, fleet.LongTermMemoryPath())
	if err != nil || !strings.Contains(memory, c.Preference) {
		t.Fatal(memory, err)
	}
	rows, err := d.OpsHistory(ctx, op, fleet.OpsFilter{Thread: thr.ID.String()})
	if err != nil || len(rows) != 3 || rows[0].FollowUpStatus != string(s.Status) {
		t.Fatal(rows, err)
	}
}
