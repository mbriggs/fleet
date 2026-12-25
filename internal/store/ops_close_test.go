package store

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

const startOfDay = "2026-01-01T00:00:00.000Z"

func midnight(t *testing.T) fleet.Timestamp {
	t.Helper()
	ts, err := fleet.ParseTimestamp(startOfDay)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// closable is a thread every rule lets Ops close: a routine's alarm, now clear, with its work still open.
func closable(t *testing.T) (opsStore, fleet.ThreadSummary) {
	t.Helper()
	s := openOpsStore(t)
	s.report(s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", ""), fleet.StateBlocked, "Queue is clear again")
	s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T09:05:00.000Z'")
	s.allow()
	return s, s.thread()
}

func (s opsStore) policy() fleet.OpsPolicy {
	s.Helper()
	p, err := s.OpsPolicy(s.Context(), midnight(s.T))
	if err != nil {
		s.Fatal(err)
	}
	return p
}

func (s opsStore) allow() {
	s.Helper()
	if err := s.SetOpsLevel(s.Context(), fleet.OpsLevelDismiss, s.policy().Revision); err != nil {
		s.Fatal(err)
	}
}

func (s opsStore) dismissal(thr fleet.ThreadSummary) fleet.OpsDecision {
	s.Helper()
	return fleet.OpsDecision{
		OpsReview: fleet.OpsReview{Action: "dismiss", Reason: "The queue drained", Evidence: "Depth 0", Revision: thr.Revision, Ground: fleet.GroundCleared, RuledOut: fleet.OpsRisks},
		Actor:     "ops", Session: s.session("completed", "review", "", "2026-12-24T09:10:00.000Z", "2026-12-24T09:11:00.000Z"), Agent: thr.AgentID, Thread: thr.ID, Target: thr.Title,
	}
}

func (s opsStore) byID(id fleet.ThreadID) fleet.ThreadSummary {
	s.Helper()
	list, err := s.ListThreads(s.Context(), fleet.ThreadFilter{IncludeClosed: true})
	if err != nil {
		s.Fatal(err)
	}
	for _, t := range list {
		if t.ID == id {
			return t
		}
	}
	s.Fatal("no such thread")
	return fleet.ThreadSummary{}
}

func TestOpsClosesAFinishedThreadAndUndoRestoresIt(t *testing.T) {
	s, thr := closable(t)
	before, err := s.OpenWork(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a := s.dismissal(thr)
	if err := s.CloseOps(t.Context(), &a, midnight(t)); err != nil {
		t.Fatal(err)
	}
	got := s.thread()
	if a.Held != "" || a.Action != "dismiss" || got.Disposition != fleet.ThreadDismissed || s.openWork() != 0 || s.policy().ClosedToday != 1 {
		t.Fatalf("not closed: %+v %+v", a, got)
	}
	posts, err := s.ListThreadPosts(t.Context(), thr.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if last := posts[len(posts)-1]; last.AuthorKind != fleet.AuthorAgent || last.AuthorID != "ops" {
		t.Fatalf("Ops isn't named as the one who closed it: %+v", last)
	}

	undo := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "correct", Reason: "It came back"}, Parent: a.ID, Actor: "operator", Agent: thr.AgentID, Thread: thr.ID}
	if _, err := s.UndoOps(t.Context(), &undo, "It came back"); err != nil {
		t.Fatal(err)
	}
	after, err := s.OpenWork(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.thread(); got.Disposition != fleet.ThreadBlocked || len(after) != 1 || after[0].Revision != before[0].Revision {
		t.Fatalf("not as it was: %+v %+v", got, after)
	}
	p := s.policy()
	if p.Level != fleet.OpsLevelOff || p.StoppedBy != a.ID || p.ClosedToday != 1 {
		t.Fatalf("undo left closing on, or gave back a closure: %+v", p)
	}
	if saved, err := s.OpsCorrection(t.Context(), a.ID); err != nil || !strings.HasPrefix(saved.Result, "reopened") {
		t.Fatalf("no receipt for the undo: %+v %v", saved, err)
	}
	if _, err := s.UndoOps(t.Context(), &undo, "Again"); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("undone twice: %v", err)
	}

	// Seen before the undo, so it can't turn closing back on.
	if err := s.SetOpsLevel(t.Context(), fleet.OpsLevelDismiss, p.Revision-1); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("a stale yes turned closing back on: %v", err)
	}
	s.allow()
	s.report(s.session("running", "ci", "", "2026-12-24T11:00:00.000Z", ""), fleet.StateBlocked, "Clear")
	s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T11:05:00.000Z'")
	again := s.dismissal(s.thread())
	if err := s.CloseOps(t.Context(), &again, midnight(t)); err != nil || !strings.Contains(again.Held, "reopened") {
		t.Fatalf("closed what you reopened: %+v %v", again, err)
	}
}

func TestUndoKeepsWhatWasReportedSince(t *testing.T) {
	s, thr := closable(t)
	a := s.dismissal(thr)
	if err := s.CloseOps(t.Context(), &a, midnight(t)); err != nil {
		t.Fatal(err)
	}
	s.report(s.session("running", "ci", "", "2026-12-24T12:00:00.000Z", ""), fleet.StateReview, "A fix is up")
	undo := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "correct", Reason: "Wrong"}, Parent: a.ID, Actor: "operator", Agent: thr.AgentID, Thread: thr.ID}
	if _, err := s.UndoOps(t.Context(), &undo, "Wrong"); err != nil {
		t.Fatal(err)
	}
	items, err := s.OpenWork(t.Context(), nil)
	if err != nil || len(items) != 1 || items[0].State != fleet.StateReview {
		t.Fatalf("lost the newer report: %+v %v", items, err)
	}
	if got := s.thread(); got.Disposition != fleet.ThreadOpen || s.policy().Level != fleet.OpsLevelOff {
		t.Fatalf("%+v", got)
	}
}

func TestEachRuleLeavesTheThreadForYou(t *testing.T) {
	post := func(s opsStore, thr fleet.ThreadSummary, kind fleet.ThreadAuthorKind) {
		s.Helper()
		if _, _, err := s.AppendThreadPost(s.Context(), NewThreadPost{ThreadID: thr.ID, AuthorKind: kind, AuthorID: "x", Kind: fleet.PostMessage, Body: "Hi"}); err != nil {
			s.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		change func(opsStore, fleet.ThreadSummary, *fleet.OpsDecision)
		want   string
	}{
		"closing is off": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.exec("UPDATE ops_policy SET level='off'")
		}, "haven't let Ops"},
		"a level this build doesn't know": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.exec("UPDATE ops_policy SET level='all'")
		}, "haven't let Ops"},
		"ten closed today": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10)
 INSERT INTO ops_actions(id,thread_id,revision,is_review,action,parent,agent_id,created_at,payload) SELECT 1000+i,'',0,0,'dismiss',0,'gs','2026-12-24T01:00:00.000Z','{}' FROM n`)
			s.exec(`INSERT INTO ops_closures(decision,closed_at,post_id,was,closing_report) SELECT id,created_at,0,'open',0 FROM ops_actions WHERE id>1000`)
			s.exec("UPDATE ops_policy SET level='off'") // the limit counts either way
		}, "limit"},
		"its own thread":  {func(_ opsStore, _ fleet.ThreadSummary, a *fleet.OpsDecision) { a.Actor = "gs" }, "own threads"},
		"an unknown risk": {func(_ opsStore, _ fleet.ThreadSummary, a *fleet.OpsDecision) { a.RuledOut = fleet.OpsRisks[1:] }, "did not rule out: deletion"},
		"human-only thread": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			if err := s.KeepForHuman(s.Context(), fleet.OpsHumanOnly{Thread: thr.ID}); err != nil {
				s.Fatal(err)
			}
		}, "human-only"},
		"human-only agent": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			if err := s.KeepForHuman(s.Context(), fleet.OpsHumanOnly{Agent: "gs"}); err != nil {
				s.Fatal(err)
			}
		}, "human-only"},
		"a run is going": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.session("running", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
		}, "still going"},
		"a run is parked": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.session("parked", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
		}, "still going"},
		"a question is waiting": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			id := s.session("completed", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "2026-12-24T10:01:00.000Z")
			if _, err := s.CreateQuestion(s.Context(), NewQuestion{ID: fleet.NewQuestionID(), SessionID: &id, Body: "Which?"}); err != nil {
				s.Fatal(err)
			}
		}, "question or approval"},
		"a message is queued": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			if _, err := s.EnqueueThreadPendingMessage(s.Context(), "gs", thr.ID, "Also check this", nil); err != nil {
				s.Fatal(err)
			}
		}, "message is waiting"},
		"nobody answered you": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			post(s, thr, fleet.AuthorOperator)
			post(s, thr, fleet.AuthorSystem)
			post(s, thr, fleet.AuthorMonitor)
		}, "answered your last message"},
		"the last run was cancelled": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.session("cancelled", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "2026-12-24T10:01:00.000Z")
		}, "failed or was blocked"},
		"its last run ended blocked": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.exec("UPDATE sessions SET outcome='blocked' WHERE routine_id='ci'")
		}, "failed or was blocked"},
		"work from it that was settled": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			id := s.session("running", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
			if err := s.Report(s.Context(), id, fleet.Report{Kind: fleet.ReportWork, Key: "pr-8", State: fleet.StateDelivered, Detail: "Merged"}); err != nil {
				s.Fatal(err)
			}
			if err := s.ResolveWork(s.Context(), "gs", fleet.Report{Kind: fleet.ReportWork, Key: "pr-8", State: fleet.StateVerified, Detail: "Works"}, 0); err != nil {
				s.Fatal(err)
			}
			s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T10:05:00.000Z' WHERE id=?", id)
		}, "other work came out"},
		"a check it left open": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			id := s.session("running", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
			if err := s.Report(s.Context(), id, fleet.Report{Kind: fleet.ReportCoverage, Key: "queue", State: fleet.StatePartial, Detail: "Half read"}); err != nil {
				s.Fatal(err)
			}
			s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T10:05:00.000Z' WHERE id=?", id)
		}, "check or result open"},
		"it started another thread": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			if _, _, err := s.CreateThread(s.Context(), NewThread{AgentID: "infra", Title: "Follow-up", Disposition: fleet.ThreadOpen, SourceThreadID: &thr.ID}); err != nil {
				s.Fatal(err)
			}
		}, "other work came out"},
		"other work from it is open": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) {
			id := s.session("running", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
			if err := s.Report(s.Context(), id, fleet.Report{Kind: fleet.ReportWork, Key: "pr-8", State: fleet.StateReady, Detail: "Next"}); err != nil {
				s.Fatal(err)
			}
			s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T10:05:00.000Z' WHERE id=?", id)
		}, "other work came out"},
		"the latest word isn't the monitor's": {func(s opsStore, thr fleet.ThreadSummary, _ *fleet.OpsDecision) { post(s, thr, fleet.AuthorAgent) }, "not from a monitor"},
		"delivered work": {func(s opsStore, _ fleet.ThreadSummary, _ *fleet.OpsDecision) {
			s.exec("UPDATE threads SET disposition='delivered'")
		}, "verified, not dismissed"},
		"a duplicate of it that was delivered": {func(s opsStore, _ fleet.ThreadSummary, a *fleet.OpsDecision) {
			other, _, err := s.CreateThread(s.Context(), NewThread{AgentID: "infra", Title: "Same", Disposition: fleet.ThreadOpen})
			if err != nil {
				s.Fatal(err)
			}
			s.exec("UPDATE threads SET disposition='delivered' WHERE id<>?", other.ID)
			a.Ground, a.DuplicateOf = fleet.GroundDuplicate, string(other.ID)
		}, "verified, not dismissed"},
		"an alarm someone answered": {func(s opsStore, thr fleet.ThreadSummary, a *fleet.OpsDecision) {
			post(s, thr, fleet.AuthorAgent)
			a.Ground = fleet.GroundAnswered
		}, "a monitor has to clear it"},
		"an alarm on a thread an agent started": {func(s opsStore, thr fleet.ThreadSummary, a *fleet.OpsDecision) {
			s.exec("UPDATE thread_posts SET author_kind='agent'")
			post(s, thr, fleet.AuthorMonitor)
			a.Ground = fleet.GroundAnswered
		}, "a monitor has to clear it"},
		"a failure before Ops asked": {func(s opsStore, thr fleet.ThreadSummary, a *fleet.OpsDecision) {
			s.session("failed", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "2026-12-24T10:01:00.000Z")
			// It asked about another thread, and the answer came here as well.
			other, _, err := s.CreateThread(s.Context(), NewThread{AgentID: "infra", Title: "Related", Disposition: fleet.ThreadOpen})
			if err != nil {
				s.Fatal(err)
			}
			post(s, s.byID(other.ID), fleet.AuthorAgent)
			ask := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "dispatch", Question: "Is it clear?", Revision: s.byID(other.ID).Revision}, Actor: "ops", Agent: "infra", Thread: other.ID}
			if err := s.RecordOps(s.Context(), &ask); err != nil {
				s.Fatal(err)
			}
			id := s.session("completed", "", string(thr.ID), "2026-12-24T10:02:00.000Z", "2026-12-24T10:03:00.000Z")
			ask.FollowUp, ask.Result = &id, "dispatched"
			if err := s.FinishOps(s.Context(), &ask); err != nil {
				s.Fatal(err)
			}
			post(s, thr, fleet.AuthorMonitor)
		}, "failed or was blocked"},
		"an unknown risk while closing is off": {func(s opsStore, _ fleet.ThreadSummary, a *fleet.OpsDecision) {
			s.exec("UPDATE ops_policy SET level='off'")
			a.RuledOut = fleet.OpsRisks[1:]
		}, "did not rule out: deletion"},
		"a duplicate of itself": {func(_ opsStore, thr fleet.ThreadSummary, a *fleet.OpsDecision) {
			a.Ground, a.DuplicateOf = fleet.GroundDuplicate, string(thr.ID)
		}, "not another open one"},
		"a duplicate of a closed thread": {func(s opsStore, _ fleet.ThreadSummary, a *fleet.OpsDecision) {
			other, _, err := s.CreateThread(s.Context(), NewThread{AgentID: "infra", Title: "Same", Disposition: fleet.ThreadOpen})
			if err != nil {
				s.Fatal(err)
			}
			s.exec("UPDATE threads SET disposition='dismissed',closed_at=updated_at WHERE id=?", other.ID)
			a.Ground, a.DuplicateOf = fleet.GroundDuplicate, string(other.ID)
		}, "not another open one"},
	} {
		t.Run(name, func(t *testing.T) {
			s, thr := closable(t)
			a := s.dismissal(thr)
			tc.change(s, thr, &a)
			a.Revision = s.byID(thr.ID).Revision
			if err := s.CloseOps(t.Context(), &a, midnight(t)); err != nil {
				t.Fatal(err)
			}
			got := s.byID(thr.ID)
			if !strings.Contains(a.Held, tc.want) || a.Action != "recommend-dismiss" || got.ClosedAt != nil {
				t.Fatalf("held %q, action %s, thread %+v", a.Held, a.Action, got)
			}
			if got.Review == nil || got.Review.Held != a.Held || got.Review.Result != "recorded" {
				t.Fatalf("you can't see why: %+v", got.Review)
			}
		})
	}
}

func TestAThreadOrItsWorkThatChangedSinceTheReviewStaysOpen(t *testing.T) {
	for name, change := range map[string]func(opsStore, fleet.ThreadSummary){
		"thread": func(s opsStore, thr fleet.ThreadSummary) {
			if _, _, err := s.AppendThreadPost(s.Context(), NewThreadPost{ThreadID: thr.ID, AuthorKind: fleet.AuthorMonitor, AuthorID: "gs:ci", Kind: fleet.PostMessage, Body: "Back again"}); err != nil {
				s.Fatal(err)
			}
		},
		"work": func(s opsStore, _ fleet.ThreadSummary) {
			id := s.session("running", "ci", "", "2026-12-24T10:00:00.000Z", "")
			s.report(id, fleet.StateBlocked, "Back again")
			s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T10:05:00.000Z'")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, thr := closable(t)
			a := s.dismissal(thr)
			change(s, thr)
			if err := s.CloseOps(t.Context(), &a, midnight(t)); !fleet.IsKind(err, fleet.ErrConflict) {
				t.Fatalf("got %v", err)
			}
			if got := s.thread(); got.ClosedAt != nil || got.Review != nil || s.openWork() != 1 {
				t.Fatalf("a stale review left a mark: %+v", got)
			}
		})
	}
}

func TestOnlyOneOfTwoClosuresGoesThrough(t *testing.T) {
	s, thr := closable(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		a := s.dismissal(thr)
		wg.Go(func() {
			errs[i] = s.CloseOps(t.Context(), &a, midnight(t))
		})
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || s.policy().ClosedToday != 1 {
		t.Fatalf("errors %v, closed %d", errs, s.policy().ClosedToday)
	}
}

func TestAClosureThatFailsPartwayChangesNothing(t *testing.T) {
	for _, table := range []string{"thread_posts", "reports", "ops_closures", "ops_results"} {
		t.Run(table, func(t *testing.T) {
			s, thr := closable(t)
			s.exec("CREATE TRIGGER full BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'disk full'); END")
			a := s.dismissal(thr)
			if err := s.CloseOps(t.Context(), &a, midnight(t)); err == nil {
				t.Fatal("closed without " + table)
			}
			history, err := s.OpsHistory(t.Context(), fleet.OpsFilter{})
			if got := s.thread(); err != nil || got.ClosedAt != nil || got.Revision != thr.Revision || s.openWork() != 1 || len(history) != 0 {
				t.Fatalf("half closed: %+v %v %v", got, history, err)
			}
		})
	}
}

func TestOnlyAScheduledRoutineClosesByReporting(t *testing.T) {
	for name, tc := range map[string]struct {
		routine, trigger string
		human            bool
		state            fleet.ReportState
		want             fleet.ThreadDisposition
	}{
		"scheduled routine":               {"ci", "schedule", false, fleet.StateVerified, fleet.ThreadVerified},
		"routine started by hand":         {"ci", "manual", false, fleet.StateVerified, fleet.ThreadDelivered},
		"its own verified":                {"", "handoff", false, fleet.StateVerified, fleet.ThreadDelivered},
		"its own dismissed":               {"", "handoff", false, fleet.StateDismissed, fleet.ThreadBlocked},
		"scheduled, then resumed by hand": {"ci", "schedule", false, fleet.StateVerified, fleet.ThreadDelivered},
		"human-only":                      {"ci", "schedule", true, fleet.StateDismissed, fleet.ThreadBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			s := openOpsStore(t)
			id := s.session("running", tc.routine, "", "2026-12-24T09:00:00.000Z", "")
			s.exec("UPDATE sessions SET trigger_kind=?", tc.trigger)
			if name == "scheduled, then resumed by hand" {
				if err := s.MarkResumedByHand(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			s.report(id, fleet.StateBlocked, "Stuck")
			if tc.human {
				if err := s.KeepForHuman(t.Context(), fleet.OpsHumanOnly{Agent: "gs"}); err != nil {
					t.Fatal(err)
				}
			}
			s.report(id, tc.state, "Done")
			if got := s.thread(); got.Disposition != tc.want || (s.openWork() == 1) != (got.ClosedAt == nil) {
				t.Fatalf("got %s with %d open work, want %s", got.Disposition, s.openWork(), tc.want)
			}
		})
	}
}

func TestUpgradeRemembersWhatYouReopened(t *testing.T) {
	s := openOpsStore(t)
	add := func(title string, posts ...[2]string) fleet.ThreadID {
		thr, _, err := s.CreateThread(t.Context(), NewThread{AgentID: "gs", Title: title, Disposition: fleet.ThreadOpen})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range posts {
			s.exec(`INSERT INTO thread_posts(thread_id,author_kind,author_id,post_kind,disposition,body,created_at) VALUES(?,?,'x','message',?,'hi','2026-12-20T00:00:00.000Z')`, thr.ID, p[0], p[1])
		}
		return thr.ID
	}
	reopened := add("closed, then you replied", [2]string{"agent", "dismissed"}, [2]string{"operator", "open"})
	replied := add("blocked, then you replied", [2]string{"agent", "blocked"}, [2]string{"operator", "open"})
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateOpsClosing(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[fleet.ThreadID]bool{reopened: true, replied: false} {
		var got bool
		if err := s.db.QueryRowContext(t.Context(), "SELECT reopened_at IS NOT NULL FROM threads WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %v, want %v (%v)", id, got, want, err)
		}
	}
	if p := s.policy(); p.Level != fleet.OpsLevelOff {
		t.Fatalf("starts at %s", p.Level)
	}
}

func (s opsStore) undo(a fleet.OpsDecision) error {
	_, err := s.UndoOps(s.Context(), &fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "correct", Reason: "Wrong"}, Parent: a.ID, Actor: "operator", Agent: a.Agent, Thread: a.Thread}, "Wrong")
	return err
}

func (s opsStore) closeNow(thr fleet.ThreadSummary) fleet.OpsDecision {
	s.Helper()
	a := s.dismissal(thr)
	if err := s.CloseOps(s.Context(), &a, midnight(s.T)); err != nil {
		s.Fatal(err)
	}
	return a
}

func TestUndoLeavesWhatYouSettledYourselfAlone(t *testing.T) {
	s, thr := closable(t)
	a := s.closeNow(thr)
	if _, _, err := s.ResolveThread(t.Context(), thr.ID, fleet.ThreadVerified, "I checked it", s.thread().Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.undo(a); err != nil {
		t.Fatal(err)
	}
	if got := s.thread(); got.Disposition != fleet.ThreadVerified || s.openWork() != 0 || s.policy().Level != fleet.OpsLevelOff {
		t.Fatalf("%+v, open work %d", got, s.openWork())
	}
}

func TestAnUndoThatFailsPartwayChangesNothing(t *testing.T) {
	for _, step := range []string{"INSERT ON thread_posts", "INSERT ON work_items", "UPDATE OF reopened_at ON threads", "UPDATE ON ops_policy", "INSERT ON ops_results"} {
		t.Run(step, func(t *testing.T) {
			s, thr := closable(t)
			a := s.closeNow(thr)
			before := s.thread()
			when := ""
			if strings.HasSuffix(step, "threads") {
				when = " WHEN NEW.reopened_at IS NOT NULL"
			}
			s.exec("CREATE TRIGGER full BEFORE " + step + when + " BEGIN SELECT RAISE(ABORT,'disk full'); END")
			if err := s.undo(a); err == nil {
				t.Fatal("undone without " + step)
			}
			if got := s.thread(); got.Revision != before.Revision || got.ClosedAt == nil || s.policy().Level != fleet.OpsLevelDismiss || s.openWork() != 0 {
				t.Fatalf("half undone: %+v", got)
			}
			s.exec("DROP TRIGGER full")
			if err := s.undo(a); err != nil {
				t.Fatalf("couldn't try again: %v", err)
			}
		})
	}
}

func TestTheLastClosureOfTheDayGoesToOneThread(t *testing.T) {
	s, first := closable(t)
	id := s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", "")
	if err := s.Report(t.Context(), id, fleet.Report{Kind: fleet.ReportWork, Key: "pr-9", State: fleet.StateBlocked, Detail: "Clear too"}); err != nil {
		t.Fatal(err)
	}
	s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T09:05:00.000Z'")
	list, err := s.ListThreads(t.Context(), fleet.ThreadFilter{})
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	other := list[0]
	if other.ID == first.ID {
		other = list[1]
	}
	s.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10)
 INSERT INTO ops_actions(id,thread_id,revision,is_review,action,parent,agent_id,created_at,payload) SELECT 1000+i,'',0,0,'dismiss',0,'gs','2026-12-24T01:00:00.000Z','{}' FROM n`)
	// Nine today, and one just before midnight, which doesn't count.
	s.exec(`INSERT INTO ops_closures(decision,closed_at,post_id,was,closing_report) SELECT id,CASE WHEN id=1001 THEN '2025-12-31T23:59:59.999Z' ELSE '` + startOfDay + `' END,0,'open',0 FROM ops_actions WHERE id>1000`)
	both := []fleet.OpsDecision{s.dismissal(first), s.dismissal(other)}
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() {
			if err := s.CloseOps(t.Context(), &both[i], midnight(t)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if (both[0].Held == "") == (both[1].Held == "") || s.policy().ClosedToday != fleet.OpsDailyLimit {
		t.Fatalf("held %q and %q, closed %d", both[0].Held, both[1].Held, s.policy().ClosedToday)
	}
}

func TestAReasonThatPassesPutsTheThreadBackInReview(t *testing.T) {
	s, thr := closable(t)
	s.exec("UPDATE ops_policy SET level='off'")
	if a := s.closeNow(thr); a.Held == "" || s.needsReview() {
		t.Fatalf("reviewed again and again while closing is off: %+v", a)
	}
	s.allow()
	if !s.needsReview() {
		t.Fatal("allowing it did not bring the thread back")
	}
	waiting, err := s.WaitingThreads(t.Context())
	if err != nil || len(waiting) != 1 || waiting[0].Since.Time.Before(s.policy().ChangedAt.Time) {
		t.Fatalf("counts as waiting since before you allowed it: %+v %v", waiting, err)
	}
	if a := s.closeNow(thr); a.Held != "" || s.thread().ClosedAt == nil {
		t.Fatalf("still held: %+v", a)
	}

	// Held by the daily limit, with closing off until long after that day.
	s, thr = closable(t)
	s.exec("UPDATE ops_policy SET level='off'")
	s.closeNow(thr)
	s.exec("UPDATE ops_actions SET payload=json_set(payload,'$.retry','2026-01-02T00:00:00.000Z')")
	s.exec("UPDATE threads SET updated_at='2026-01-01T09:00:00.000Z'")
	s.allow()
	waiting, err = s.WaitingThreads(t.Context())
	if err != nil || len(waiting) != 1 || waiting[0].Since.Time.Before(s.policy().ChangedAt.Time) {
		t.Fatalf("counts as waiting since before you allowed it: %+v %v", waiting, err)
	}

	// Unless you've told Ops it was wrong about this one.
	s, thr = closable(t)
	s.exec("UPDATE ops_policy SET level='off'")
	wrong := s.closeNow(thr)
	if err := s.RecordOps(t.Context(), &fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "correct", Reason: "Keep it"}, Actor: "operator", Agent: "gs", Thread: thr.ID, Parent: wrong.ID}); err != nil {
		t.Fatal(err)
	}
	s.allow()
	if s.needsReview() {
		t.Fatal("reviewed again after you corrected it")
	}

	s, thr = closable(t)
	busy := s.session("running", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "")
	s.closeNow(thr)
	if s.needsReview() {
		t.Fatal("reviewed while the run goes on")
	}
	s.exec("UPDATE sessions SET status='completed',finished_at='2026-12-24T10:05:00.000Z' WHERE id=?", busy)
	if !s.needsReview() {
		t.Fatal("not reviewed once the run ended")
	}

	s, thr = closable(t)
	s.exec("UPDATE threads SET disposition='delivered'")
	s.closeNow(thr)
	if s.needsReview() {
		t.Fatal("reviewed again though nothing changed")
	}
}

func TestARecommendationOpsReplacedCanNoLongerBeAccepted(t *testing.T) {
	s, thr := closable(t)
	s.exec("UPDATE ops_policy SET level='off'")
	old := s.closeNow(thr)
	s.allow()
	watch := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "watching", Reason: "Not sure any more", Revisit: "Tomorrow", Revision: thr.Revision}, Actor: "ops", Agent: "gs", Thread: thr.ID}
	if err := s.RecordOps(t.Context(), &watch); err != nil {
		t.Fatal(err)
	}
	accept := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "accept", Revision: thr.Revision}, Parent: old.ID, Actor: "operator", Agent: "gs", Thread: thr.ID}
	if err := s.AcceptOps(t.Context(), &accept, fleet.ThreadDismissed, "Accepted"); !fleet.IsKind(err, fleet.ErrConflict) || s.thread().ClosedAt != nil {
		t.Fatalf("closed on an old recommendation: %v", err)
	}
}

func TestTheWaitForAReviewStartsWhenTheRunThatHeldItEnds(t *testing.T) {
	s, thr := closable(t)
	s.exec("UPDATE sessions SET status='running',finished_at=NULL WHERE routine_id='ci'")
	first := s.closeNow(thr)
	if again := s.dismissal(thr); !fleet.IsKind(s.CloseOps(t.Context(), &again, midnight(t)), fleet.ErrConflict) {
		t.Fatalf("held again while the same run goes on, after #%d", first.ID)
	}
	s.exec("UPDATE sessions SET status='parked' WHERE routine_id='ci'")
	if s.needsReview() {
		t.Fatal("reviewed while the run is parked")
	}
	s.exec("UPDATE sessions SET status='completed',finished_at='2027-01-01T10:00:00.000Z' WHERE routine_id='ci'")
	waiting, err := s.WaitingThreads(t.Context())
	if err != nil || len(waiting) != 1 || waiting[0].IdleSince == nil || waiting[0].IdleSince.String() != "2027-01-01T10:00:00.000Z" || waiting[0].Since != *waiting[0].IdleSince {
		t.Fatalf("%+v %v", waiting, err)
	}
}

func TestTheDailyLimitEndsAtLocalMidnightWhenTheClocksChange(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for day, want := range map[string]string{"2027-03-14T05:00:00.000Z": "2027-03-15T04:00:00.000Z", "2027-11-07T04:00:00.000Z": "2027-11-08T05:00:00.000Z"} {
		start, err := fleet.ParseTimestamp(day)
		if err != nil {
			t.Fatal(err)
		}
		if got := nextMidnight(start, loc).String(); got != want {
			t.Fatalf("after %s: got %s, want %s", day, got, want)
		}
	}
}

func TestReplyingToAClosedThreadCountsAsReopening(t *testing.T) {
	s, thr := closable(t)
	s.exec("UPDATE threads SET disposition='dismissed',closed_at=updated_at")
	open := fleet.ThreadOpen
	if _, _, err := s.AppendThreadPost(t.Context(), NewThreadPost{ThreadID: thr.ID, AuthorKind: fleet.AuthorOperator, AuthorID: "operator", Kind: fleet.PostMessage, Disposition: &open, Body: "Look again"}); err != nil {
		t.Fatal(err)
	}
	if a := s.closeNow(s.thread()); !strings.Contains(a.Held, "reopened") {
		t.Fatalf("%+v", a)
	}
}

func TestAVersion13DatabaseUpgradesAndKeepsWhatYouChoose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.db")
	open := func() opsStore {
		t.Helper()
		db, err := OpenDB(path)
		if err != nil {
			t.Fatal(err)
		}
		return opsStore{t, db}
	}
	s := open()
	s.report(s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", ""), fleet.StateBlocked, "Stuck")
	s.exec(`DROP TABLE ops_policy; DROP TABLE ops_human_only; DROP TABLE ops_closures;
 ALTER TABLE threads DROP COLUMN reopened_at; ALTER TABLE sessions DROP COLUMN resumed_by_hand; PRAGMA user_version=13`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if p := s.policy(); p.Level != fleet.OpsLevelOff || len(p.HumanOnly) != 0 || s.thread().Disposition != fleet.ThreadBlocked {
		t.Fatalf("%+v", p)
	}
	s.allow()
	if err := s.KeepForHuman(t.Context(), fleet.OpsHumanOnly{Agent: "gs"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	if p := s.policy(); p.Level != fleet.OpsLevelDismiss || len(p.HumanOnly) != 1 {
		t.Fatalf("forgot across a restart: %+v", p)
	}
}
