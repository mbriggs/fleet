package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func opsCaller() fleet.Caller {
	return fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "ops", Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
}

func TestSummaryIsSentOnceAndOnlyIfUnread(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ctx := t.Context()
	at := func(after time.Duration) {
		t.Helper()
		if err := d.DeliverSummaryAt(ctx, time.Now().Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	at(3 * time.Hour) // Nothing written yet.
	if _, err := d.WriteSummary(ctx, opsCaller(), "A quiet day."); err != nil {
		t.Fatal(err)
	}
	at(time.Hour)
	if len(told(t, d)) != 0 {
		t.Fatalf("sent before the operator had time to read it: %v", told(t, d))
	}
	at(3 * time.Hour)
	at(4 * time.Hour)
	// Writing it again the same day mustn't send it again.
	s, err := d.WriteSummary(ctx, opsCaller(), "A quiet day, with one fix.")
	if err != nil {
		t.Fatal(err)
	}
	at(5 * time.Hour)
	if len(told(t, d)) != 1 {
		t.Fatalf("sent %v, want it once", told(t, d))
	}
	got, err := d.LatestSummary(ctx, fleet.OperatorCaller())
	if err != nil || got.Body != "A quiet day, with one fix." || got.QueuedAt == nil || got.Day != s.Day {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// Patrols run around the clock. One after midnight must not start a day of its own, or Fleet sends that in the
// night and the morning's real summary never goes out.
func TestPatrolUpdatesTheSummaryItFinds(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ctx, op := t.Context(), fleet.OperatorCaller()
	yesterday := func(age time.Duration) fleet.DailySummary {
		at := fleet.NewTimestamp(time.Now().Add(-age))
		return fleet.DailySummary{Day: time.Now().AddDate(0, 0, -1).Format(time.DateOnly), AgentID: "ops", SessionID: "s", Body: "Morning.", CreatedAt: at, UpdatedAt: at}
	}
	old := yesterday(17 * time.Hour)
	if err := d.db.SaveSummary(ctx, old); err != nil {
		t.Fatal(err)
	}
	update := func(body string) fleet.DailySummary {
		t.Helper()
		s, err := d.UpdateSummary(ctx, opsCaller(), body)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := update("Morning."); s.Day != old.Day || s.UpdatedAt.String() != old.UpdatedAt.String() {
		t.Fatalf("got %+v, want the same text to change nothing", s)
	}
	if _, err := d.db.MarkSummarySeen(ctx, old.Day, 0, fleet.NewTimestamp(time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if s := update("Night."); s.Day != old.Day || s.Body != "Night." || s.SeenAt == nil || !s.SeenAt.Time.Before(s.UpdatedAt.Time) {
		t.Fatalf("got %+v, want yesterday's with something new to read", s)
	}
	if err := d.MarkSummarySeen(ctx, op, old.Day, 0); err != nil {
		t.Fatal(err)
	}
	if s, err := d.LatestSummary(ctx, op); err != nil || s.SeenAt.Time.Before(s.UpdatedAt.Time) {
		t.Fatalf("got %+v, %v, want it read again", s, err)
	}
}

func TestPatrolStartsASummaryWhenTheMorningOneWasMissed(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	at := fleet.NewTimestamp(time.Now().Add(-30 * time.Hour))
	old := fleet.DailySummary{Day: time.Now().Add(-30 * time.Hour).Format(time.DateOnly), AgentID: "ops", SessionID: "s", Body: "Old.", CreatedAt: at, UpdatedAt: at}
	if err := d.db.SaveSummary(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if s, err := d.UpdateSummary(t.Context(), opsCaller(), "New."); err != nil || s.Day == old.Day || s.Body != "New." || s.SeenAt != nil {
		t.Fatalf("got %+v, %v, want a new day", s, err)
	}
}

func TestReadSummaryIsNeverSent(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ctx := t.Context()
	s, err := d.WriteSummary(ctx, opsCaller(), "Two fixes shipped.")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MarkSummarySeen(ctx, opsCaller(), s.Day, 0); err == nil {
		t.Fatal("an agent marked the summary as read")
	}
	if err := d.MarkSummarySeen(ctx, fleet.OperatorCaller(), s.Day, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.DeliverSummaryAt(ctx, time.Now().Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(told(t, d)) != 0 {
		t.Fatalf("sent one that was already read: %v", told(t, d))
	}
}

func TestSummaryIsForOpsAndNotSentLate(t *testing.T) {
	t.Parallel()
	d := bootTestDaemon(t, fleet.DefaultConfig())
	ctx := t.Context()
	worker := fleet.AgentCaller(fleet.SessionAuth{SessionID: fleet.NewSessionID(), AgentID: "gs"})
	if _, err := d.WriteSummary(ctx, worker, "Hello"); err == nil {
		t.Fatal("a workspace agent wrote the summary")
	}
	if _, err := d.WriteSummary(ctx, opsCaller(), "Yesterday's news."); err != nil {
		t.Fatal(err)
	}
	if err := d.DeliverSummaryAt(ctx, time.Now().Add(30*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(told(t, d)) != 0 {
		t.Fatalf("sent a stale summary: %v", told(t, d))
	}
}

// Ops could forget to mention what it closed, or not write at all, so Fleet adds it.
func TestTheSummaryNamesWhatOpsClosedAndHowToUndoIt(t *testing.T) {
	d, _, thr := opsFixture(t)
	ctx, op, h := t.Context(), fleet.OperatorCaller(), fleet.HarnessScript
	if _, err := d.CreateAgent(op, CreateAgentInput{Name: "ops", Harness: &h, Template: fleet.TemplateOps}); err != nil {
		t.Fatal(err)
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
	reviewer := fleet.AgentCaller(fleet.SessionAuth{AgentID: "ops", SessionID: run.ID, ReviewOnly: true, Capabilities: []fleet.AgentCapability{fleet.CapDispatchAgents}})
	a, err := d.ReviewThread(ctx, reviewer, thr.ID.String(), fleet.OpsReview{Revision: thr.Revision, Action: "dismiss", Reason: "The alarm\ncleared", Evidence: "p95 normal", Ground: fleet.GroundCleared, RuledOut: fleet.OpsRisks})
	if err != nil || a.Held != "" {
		t.Fatal(a, err)
	}
	if _, err := d.WriteSummary(ctx, opsCaller(), "A quiet day."); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	lately := func(day, want int) {
		t.Helper()
		if got, err := d.closedLately(ctx, now.AddDate(0, 0, day)); err != nil || len(got) != want {
			t.Fatalf("%d days later: %v, %v", day, got, err)
		}
	}
	next := func(day int) {
		t.Helper()
		at := fleet.NewTimestamp(now.AddDate(0, 0, day))
		s := fleet.DailySummary{Day: at.Time.Local().Format(time.DateOnly), AgentID: "ops", SessionID: "s", Body: "A day.", CreatedAt: at, UpdatedAt: at}
		if err := d.db.SaveSummary(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	// You read an earlier summary offline, and Fleet hears of it only now. That one didn't list this closure.
	next(-1)
	if err := d.MarkSummarySeen(ctx, op, now.AddDate(0, 0, -1).Format(time.DateOnly), a.ID-1); err != nil {
		t.Fatal(err)
	}
	lately(5, 1)
	if err := d.DeliverSummaryAt(ctx, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("A quiet day.\n\n## Closed by Ops\n\n- Latency (gs): The alarm cleared. Evidence: p95 normal. To undo: fleet ops undo %d", a.ID)
	if got := told(t, d); len(got) == 0 || got[len(got)-1] != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// The summary that named it lists it until there's another.
	lately(5, 1)
	next(5)
	lately(5, 0)
	lately(1, 1)
	// Its own page offers the undo however long ago that was.
	if detail, err := d.GetThreadDetail(ctx, op, thr.ID.String()); err != nil || detail.ClosedByOps == nil || detail.ClosedByOps.ID != a.ID {
		t.Fatal(detail.ClosedByOps, err)
	}
	if _, err := d.CorrectOps(ctx, op, a.ID, fleet.OpsCorrection{Reason: "Undone"}); err != nil {
		t.Fatal(err)
	}
	p, err := d.OpsPolicy(ctx, op)
	if err != nil || len(p.Recent) != 1 || !p.Recent[0].Corrected || !strings.HasSuffix(fleet.ClosedByOps(p.Recent), "You undid this.") {
		t.Fatal(p, err)
	}
	if detail, err := d.GetThreadDetail(ctx, op, thr.ID.String()); err != nil || detail.ClosedByOps != nil {
		t.Fatal(detail.ClosedByOps, err)
	}
}
