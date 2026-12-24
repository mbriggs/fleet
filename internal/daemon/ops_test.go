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

func TestOnlyAnOpsReviewDismisses(t *testing.T) {
	d, _, thr := opsFixture(t)
	ctx, op, h := t.Context(), fleet.OperatorCaller(), fleet.HarnessScript
	for _, name := range []fleet.AgentID{"ops", "lead"} {
		if _, err := d.CreateAgent(op, CreateAgentInput{Name: name, Harness: &h, Template: fleet.TemplateOps}); err != nil {
			t.Fatal(err)
		}
	}
	run, err := d.TriggerAgent(ctx, op, "ops", fleet.TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.WaitForSession(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetOpsLevel(ctx, op, fleet.OpsLevelDismiss, 1); err != nil {
		t.Fatal(err)
	}
	as := func(agent fleet.AgentID, reviewOnly bool) fleet.Caller {
		return fleet.AgentCaller(fleet.SessionAuth{AgentID: agent, SessionID: run.ID, ReviewOnly: reviewOnly, Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	}
	good := fleet.OpsReview{Revision: thr.Revision, Action: "dismiss", Reason: "Clear", Evidence: "p95 normal", Ground: fleet.GroundCleared, RuledOut: fleet.OpsRisks}
	for name, tc := range map[string]struct {
		caller fleet.Caller
		change func(*fleet.OpsReview)
		want   fleet.ErrorKind
	}{
		"Ops outside a review":     {as("ops", false), func(*fleet.OpsReview) {}, fleet.ErrForbidden},
		"another coordinator":      {as("lead", true), func(*fleet.OpsReview) {}, fleet.ErrForbidden},
		"you, who has a command":   {op, func(*fleet.OpsReview) {}, fleet.ErrInvalidInput},
		"no evidence":              {as("ops", true), func(r *fleet.OpsReview) { r.Evidence = " " }, fleet.ErrInvalidInput},
		"no ground":                {as("ops", true), func(r *fleet.OpsReview) { r.Ground = "" }, fleet.ErrInvalidInput},
		"a duplicate of nothing":   {as("ops", true), func(r *fleet.OpsReview) { r.Ground = fleet.GroundDuplicate }, fleet.ErrInvalidInput},
		"a risk that isn't one":    {as("ops", true), func(r *fleet.OpsReview) { r.RuledOut = []string{"none"} }, fleet.ErrInvalidInput},
		"a thread that isn't real": {as("ops", true), func(r *fleet.OpsReview) { r.Ground, r.DuplicateOf = fleet.GroundDuplicate, "thr_none" }, fleet.ErrNotFound},
	} {
		r := good
		tc.change(&r)
		if _, err := d.ReviewThread(ctx, tc.caller, thr.ID.String(), r); !fleet.IsKind(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	a, err := d.ReviewThread(ctx, as("ops", true), thr.ID.String(), good)
	if err != nil || a.Held != "" {
		t.Fatal(a, err)
	}
	closed, err := d.GetThreadDetail(ctx, op, thr.ID.String())
	if err != nil || closed.Thread.Disposition != fleet.ThreadDismissed {
		t.Fatal(closed, err)
	}
	fix := fleet.OpsCorrection{Reason: "Still slow", Redirect: "Which request?", Revision: closed.Thread.Revision - 1}
	if _, err := d.CorrectOps(ctx, op, a.ID, fix); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("corrected a thread that had moved on: %v", err)
	}
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "gs", Harness: &h, Template: fleet.TemplateWorkspace}); err != nil {
		t.Fatal(err)
	}
	fix.Revision++
	saved, err := d.CorrectOps(ctx, op, a.ID, fix)
	if err != nil || saved.FollowUp == nil {
		t.Fatal(saved, err)
	}
	if _, err := d.WaitForSession(ctx, *saved.FollowUp); err != nil {
		t.Fatal(err)
	}
	if p, err := d.OpsPolicy(ctx, op); err != nil || p.Level != fleet.OpsLevelOff || p.StoppedBy != a.ID {
		t.Fatal(p, err)
	}
	if again, err := d.CorrectOps(ctx, op, a.ID, fix); err != nil || again.FollowUp == nil || *again.FollowUp != *saved.FollowUp {
		t.Fatalf("the same correction sent twice: %+v %v", again, err)
	}
	if _, err := d.CorrectOps(ctx, op, a.ID, fleet.OpsCorrection{Reason: "Another", Redirect: "Something else?", Revision: fix.Revision}); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("a second, different correction: %v", err)
	}
	again, err := d.CorrectOps(ctx, op, a.ID, fleet.OpsCorrection{Reason: "Still slow"})
	if err != nil || again.ID != saved.ID || !strings.HasPrefix(again.Result, "reopened") {
		t.Fatalf("asking again after a lost answer: %+v %v", again, err)
	}
}

func TestAScheduledRunYouResumeNoLongerClosesThreads(t *testing.T) {
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ctx, op := t.Context(), fleet.OperatorCaller()
	h := fleet.HarnessScript
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "gs", Harness: &h, Template: fleet.TemplateWorkspace}); err != nil {
		t.Fatal(err)
	}
	run := workSession(t, d, "gs", fleet.TriggerSchedule)
	if _, err := d.db.FinishSession(ctx, run.ID, store.FinishSessionUpdate{Status: fleet.StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResumeSession(ctx, op, string(run.ID), "Also check the exports"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.WaitForSession(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.MarkSessionRunning(ctx, run.ID, run.Workdir, nil, fleet.ResolvedReadonly); err != nil {
		t.Fatal(err)
	}
	if err := d.db.Report(ctx, run.ID, fleet.Report{Kind: fleet.ReportWork, Key: "exports", State: fleet.StateVerified, Detail: "Fine"}); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetThreadDetail(ctx, op, "gs:exports")
	if err != nil || got.Thread.Disposition != fleet.ThreadDelivered {
		t.Fatal(got.Thread, err)
	}
}
