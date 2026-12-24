package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

type opsStore struct {
	*testing.T
	*Database
}

func openOpsStore(t *testing.T) opsStore {
	t.Helper()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return opsStore{t, db}
}

func (s opsStore) exec(query string, args ...any) {
	s.Helper()
	if _, err := s.db.ExecContext(s.Context(), query, args...); err != nil {
		s.Fatal(err)
	}
}

func (s opsStore) session(status, routine, thread, started, finished string) fleet.SessionID {
	s.Helper()
	id := fleet.NewSessionID()
	snap, err := json.Marshal(testSnapshot(fleet.HarnessScript, nil))
	if err != nil {
		s.Fatal(err)
	}
	s.exec(`INSERT INTO sessions(id,agent_id,trigger_kind,status,snapshot_json,harness,workdir,workspace_mode,prompt,log_path,routine_id,thread_id,created_at,started_at,finished_at)
 VALUES(?,'gs','schedule',?,?,'script','/tmp','readonly','check','/tmp/log',nullif(?,''),nullif(?,''),?,?,nullif(?,''))`, id, status, string(snap), routine, thread, started, started, finished)
	return id
}

func (s opsStore) report(id fleet.SessionID, state fleet.ReportState, detail string) {
	s.Helper()
	if err := s.Report(s.Context(), id, fleet.Report{Kind: fleet.ReportWork, Key: "pr-7", State: state, Detail: detail}); err != nil {
		s.Fatal(err)
	}
}

func (s opsStore) thread() fleet.ThreadSummary {
	s.Helper()
	list, err := s.ListThreads(s.Context(), fleet.ThreadFilter{IncludeClosed: true})
	if err != nil || len(list) != 1 {
		s.Fatal(list, err)
	}
	return list[0]
}

func (s opsStore) needsReview() bool {
	s.Helper()
	list, err := s.ListThreads(s.Context(), fleet.ThreadFilter{NeedsReview: true})
	if err != nil {
		s.Fatal(err)
	}
	return len(list) == 1
}

func (s opsStore) openWork() int {
	s.Helper()
	items, err := s.OpenWork(s.Context(), nil)
	if err != nil {
		s.Fatal(err)
	}
	return len(items)
}

func TestAcceptingARecommendationClosesTheThreadAndItsWorkOrNeither(t *testing.T) {
	s := openOpsStore(t)
	id := s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", "")
	s.report(id, fleet.StateDelivered, "Merged")
	thr := s.thread()
	review := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "recommend-verify", Reason: "Healthy after the deploy", Revision: thr.Revision}, Actor: "ops", Agent: "gs", Thread: thr.ID, Target: "gs:pr-7", Result: "recorded"}
	s.exec("UPDATE sessions SET status='completed'")
	if err := s.RecordOps(t.Context(), &review); err != nil {
		t.Fatal(err)
	}
	accept := func() error {
		a := fleet.OpsDecision{OpsReview: fleet.OpsReview{Action: "accept", Reason: review.Reason, Revision: thr.Revision}, Parent: review.ID, Actor: "operator", Agent: "gs", Thread: thr.ID, Target: "gs:pr-7"}
		return s.AcceptOps(t.Context(), &a, fleet.ThreadVerified, "Accepted: looks\nhealthy")
	}

	// The receipt is the last thing written.
	s.exec("CREATE TRIGGER full BEFORE INSERT ON ops_results BEGIN SELECT RAISE(ABORT,'disk full'); END")
	if err := accept(); err == nil {
		t.Fatal("accepted without a receipt")
	}
	if got := s.thread(); got.Disposition != fleet.ThreadDelivered || got.Revision != thr.Revision || s.openWork() != 1 {
		t.Fatalf("half closed: %+v, open work %d", got, s.openWork())
	}
	s.exec("DROP TRIGGER full")

	if err := accept(); err != nil {
		t.Fatal(err)
	}
	if got := s.thread(); got.Disposition != fleet.ThreadVerified || s.openWork() != 0 {
		t.Fatalf("still open: %+v, open work %d", got, s.openWork())
	}
	if err := accept(); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("accepted twice: %v", err)
	}
}

func TestClosingAThreadOrItsWorkClosesBothOrNeither(t *testing.T) {
	long := strings.Repeat("é", 300) + "\x01\nchecked"
	for name, step := range map[string]struct {
		table string
		close func(opsStore, fleet.ThreadSummary) error
	}{
		"thread": {"reports", func(s opsStore, thr fleet.ThreadSummary) error {
			_, _, err := s.ResolveThread(s.Context(), thr.ID, fleet.ThreadDismissed, long, "operator", thr.Revision)
			return err
		}},
		"work": {"thread_posts", func(s opsStore, _ fleet.ThreadSummary) error {
			return s.ResolveWork(s.Context(), "gs", fleet.Report{Kind: fleet.ReportWork, Key: "pr-7", State: fleet.StateDismissed, Detail: "Not needed"}, 0)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := openOpsStore(t)
			s.report(s.session("running", "", "", "2026-12-24T09:00:00.000Z", ""), fleet.StateBlocked, "Stuck")
			thr := s.thread()
			s.exec("CREATE TRIGGER full BEFORE INSERT ON " + step.table + " BEGIN SELECT RAISE(ABORT,'disk full'); END")
			if err := step.close(s, thr); err == nil {
				t.Fatal("closed half of it")
			}
			if got := s.thread(); got.Disposition != fleet.ThreadBlocked || got.Revision != thr.Revision || s.openWork() != 1 {
				t.Fatalf("half closed: %+v, open work %d", got, s.openWork())
			}
			s.exec("DROP TRIGGER full")
			if err := step.close(s, thr); err != nil {
				t.Fatal(err)
			}
			if got := s.thread(); got.Disposition != fleet.ThreadDismissed || s.openWork() != 0 {
				t.Fatalf("still open: %+v, open work %d", got, s.openWork())
			}
			var last fleet.Report
			if err := s.db.QueryRowContext(t.Context(), "SELECT kind,key,state,detail FROM reports ORDER BY id DESC LIMIT 1").Scan(&last.Kind, &last.Key, &last.State, &last.Detail); err != nil {
				t.Fatal(err)
			}
			if err := last.Validate(); err != nil {
				t.Fatalf("%v: %q", err, last.Detail)
			}
		})
	}
}

func TestAReportThatCannotReachItsThreadIsNotRecorded(t *testing.T) {
	s := openOpsStore(t)
	id := s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", "")
	s.exec("CREATE TRIGGER full BEFORE INSERT ON thread_posts BEGIN SELECT RAISE(ABORT,'disk full'); END")
	if err := s.Report(t.Context(), id, fleet.Report{Kind: fleet.ReportWork, Key: "pr-7", State: fleet.StateBlocked, Detail: "Stuck"}); err == nil {
		t.Fatal("reported without a thread")
	}
	if n := s.openWork(); n != 0 {
		t.Fatalf("%d work items moved ahead of their thread", n)
	}
}

func TestOpsLeavesAThreadAloneWhileARunCanStillMoveIt(t *testing.T) {
	s := openOpsStore(t)
	id := s.session("running", "ci", "", "2026-12-24T09:00:00.000Z", "")
	s.report(id, fleet.StateBlocked, "Which region?")
	if s.needsReview() {
		t.Fatal("reviewed while the routine that reported it still runs")
	}
	s.exec("UPDATE sessions SET status='parked'")
	q, err := s.CreateQuestion(t.Context(), NewQuestion{ID: fleet.NewQuestionID(), SessionID: &id, Body: "Which region?"})
	if err != nil {
		t.Fatal(err)
	}
	if s.needsReview() {
		t.Fatal("reviewed with a question waiting")
	}
	if _, err := s.AnswerQuestion(t.Context(), q.ID, "Europe"); err != nil {
		t.Fatal(err)
	}
	if s.needsReview() {
		t.Fatal("reviewed before the answered run went on")
	}
	s.exec("UPDATE sessions SET status='completed', pending_answer_id=NULL")
	if !s.needsReview() {
		t.Fatal("not reviewed once the run ended")
	}
}

func TestAnOlderRunResumedLastDecidesWhetherTheThreadFailed(t *testing.T) {
	s := openOpsStore(t)
	thr, _, err := s.CreateThread(t.Context(), NewThread{AgentID: "gs", Title: "Upload", Disposition: fleet.ThreadOpen})
	if err != nil {
		t.Fatal(err)
	}
	s.session("failed", "", string(thr.ID), "2026-12-24T09:00:00.000Z", "2026-12-24T10:35:00.000Z")
	s.session("completed", "", string(thr.ID), "2026-12-24T10:00:00.000Z", "2026-12-24T10:05:00.000Z")
	if !s.thread().LastFailed {
		t.Fatal("the run that ended last failed")
	}
	s.session("queued", "", string(thr.ID), "2026-12-24T10:20:00.000Z", "")
	if got := s.thread(); got.LastFailed || !got.Working {
		t.Fatalf("a new attempt replaces the failure: %+v", got)
	}
}
