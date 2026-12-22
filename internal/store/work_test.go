package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestWorkRecovery(t *testing.T) {
	ctx := context.Background()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	start := func(agent fleet.AgentID) fleet.SessionID {
		id := fleet.NewSessionID()
		rid := fleet.RoutineID("ops")
		_, err := db.InsertSessionIfIdle(ctx, NewSession{ID: id, AgentID: agent, Trigger: fleet.TriggerSchedule, Snapshot: testSnapshot(fleet.HarnessScript, &rid), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "check", LogPath: "/tmp/log"})
		check(err)
		_, err = db.TransitionSession(ctx, id, fleet.StatusPreparing, nil)
		check(err)
		_, err = db.MarkSessionRunning(ctx, id, "/tmp", nil, fleet.ResolvedReadonly)
		check(err)
		return id
	}
	id := start("gs")
	report := func(kind, key, state string) {
		check(db.Report(ctx, id, fleet.Report{Kind: fleet.ReportKind(kind), Key: key, State: fleet.ReportState(state), Detail: "inspect"}))
	}
	report("coverage", "db", "healthy")
	report("work", "565", "blocked")
	report("outcome", "", "partial")
	finish := func(want string) {
		_, err := db.TransitionSession(ctx, id, fleet.StatusFinalizing, nil)
		check(err)
		s, err := db.FinishSession(ctx, id, FinishSessionUpdate{Status: fleet.StatusCompleted})
		check(err)
		if string(s.Outcome) != want {
			t.Fatalf("got %q want %s", s.Outcome, want)
		}
	}
	finish("blocked")
	check(db.ResolveWork(ctx, "gs", fleet.Report{Kind: "work", Key: "565", State: "dismissed", Detail: "irrelevant"}, 0))
	rowsBefore, err := db.OpenWork(ctx, nil)
	check(err)
	if len(rowsBefore) != 2 || rowsBefore[0].Kind != "outcome" && rowsBefore[1].Kind != "outcome" {
		t.Fatalf("lost independent outcome: %+v", rowsBefore)
	}
	check(db.ResolveWork(ctx, "gs", fleet.Report{Kind: "outcome", Key: string(id), State: "acknowledged", Detail: "reviewed"}, 0))
	check(db.ResolveWork(ctx, "gs", fleet.Report{Kind: "coverage", Key: "db", State: "retired", Detail: "removed"}, 0))
	id = start("gs")
	report("coverage", "db", "partial")
	reopened, err := db.OpenWork(ctx, nil)
	check(err)
	if len(reopened) != 1 || reopened[0].LastHealthy != nil {
		t.Fatalf("old coverage inherited: %+v", reopened)
	}
	report("coverage", "db", "healthy")
	report("coverage", "db", "partial")
	report("coverage", "web", "healthy")
	report("work", "565", "verified")
	finish("partial")
	for _, state := range []string{"in_progress", "review"} {
		id = start("gs")
		report("work", "pending", state)
		report("outcome", "", "delivered")
		finish("partial")
	}
	id = start("gs")
	report("work", "pending", "dismissed")
	report("outcome", "", "no_work")
	finish("no_work")
	id = start("other")
	report("work", "565", "blocked")
	finish("blocked")
	a := fleet.AgentID("gs")
	rows, err := db.OpenWork(ctx, &a)
	check(err)
	if len(rows) != 2 || rows[0].State != "partial" || rows[0].LastHealthy == nil || rows[1].Key != "web" {
		t.Fatalf("coverage and resolution: %+v", rows)
	}
	if db.Report(ctx, id, fleet.Report{Kind: "work", Key: "565", State: "verified", Detail: "late"}) == nil {
		t.Fatal("accepted late report")
	}
}

func TestDeliveryNeedsFreshEvidence(t *testing.T) {
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	rid := fleet.RoutineID("issues")
	snap := testSnapshot(fleet.HarnessScript, &rid)
	snap.Delivery = fleet.DeliveryPR
	id := fleet.NewSessionID()
	_, err = db.InsertSession(ctx, NewSession{ID: id, AgentID: "gs", Snapshot: snap, Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ url, state, want string }{
		{"", "delivered", "partial"},
		{"https://github.com/org/repo/pull/123", "delivered", "delivered"},
		{"", "delivered", "partial"},
		{"", "healthy", "partial"},
		{"", "no_work", "no_work"},
		{"", "", "unreported"},
	} {
		if _, err = db.MarkSessionRunning(ctx, id, "/tmp", nil, fleet.ResolvedReadonly); err != nil {
			t.Fatal(err)
		}
		if step.url != "" {
			if _, err = db.AddArtifact(ctx, id, "gs", nil, "pr", "fix", step.url); err != nil {
				t.Fatal(err)
			}
			if _, err = db.AddArtifact(ctx, id, "gs", nil, "review", "files", step.url+"/files"); err != nil {
				t.Fatal(err)
			}
		}
		if step.state != "" {
			if err = db.Report(ctx, id, fleet.Report{Kind: "outcome", State: fleet.ReportState(step.state), Detail: "reviewed"}); err != nil {
				t.Fatal(err)
			}
		}
		if reported, err := db.HasReportedOutcome(ctx, id); err != nil || reported != (step.state != "") {
			t.Fatalf("step %+v: reported=%v err=%v", step, reported, err)
		}
		s, err := db.FinishSession(ctx, id, FinishSessionUpdate{Status: fleet.StatusCompleted})
		if step.state == "no_work" && (s.PRURL == nil || *s.PRURL != "https://github.com/org/repo/pull/123") {
			t.Error("lost PR on resume")
		}
		if step.state == "delivered" && step.want == "partial" && s.OutcomeDetail != "Missing GitHub PR artifact for this attempt." {
			t.Errorf("detail: %q", s.OutcomeDetail)
		}
		if err != nil || string(s.Outcome) != step.want {
			t.Fatalf("step %+v: %q %v", step, s.Outcome, err)
		}
	}
}

func TestInvalidReliabilityConfig(t *testing.T) {
	for _, raw := range []string{
		"[question_ttl_minutes]\nops=1",
		"[coverage_max_age_minutes]\ngs-web=3",
		"[readiness.gs]\nbinaries=['/wrong']",
		"provision_timeout_secs=-1",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestAllowedHostsAcceptsOnlyFullDNSNames(t *testing.T) {
	load := func(value string) (fleet.Config, error) {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("allowed_hosts = ['"+value+"']"), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	cfg, err := load("Mac.Example.ts.net")
	if err != nil || len(cfg.AllowedHosts) != 1 || cfg.AllowedHosts[0] != "mac.example.ts.net" {
		t.Fatalf("hosts=%q err=%v", cfg.AllowedHosts, err)
	}
	for _, value := range []string{
		"", "*", "*.ts.net", "a*b.ts.net", "mac", "mac.ts.net.", "-mac.ts.net", "mac.ts.net:443",
		"https://mac.ts.net", "mac.ts.net/path", "user@mac.ts.net", "100.64.0.1", "::1", "127.1", "0177.0.0.1",
	} {
		if _, err := load(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[watchdog]\nallowed_hosts = ['mac.ts.net']"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Error("ignored allowed_hosts inside a table")
	}
}

func TestCollectorAtomicityAndCurrentState(t *testing.T) {
	ctx := t.Context()
	d, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	id := fleet.NewSessionID()
	_, err = d.InsertSession(ctx, NewSession{ID: id, AgentID: "gs", Snapshot: testSnapshot(fleet.HarnessScript, nil), Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.TransitionSession(ctx, id, fleet.StatusPreparing, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.db.Exec(`CREATE TRIGGER refuse_web BEFORE INSERT ON reports WHEN NEW.key='web' BEGIN SELECT RAISE(ABORT,'web refused'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	check := fleet.CheckResult{State: "healthy", Detail: "ok", Coverage: []string{"db", "web"}}
	if _, err := d.FinishSession(ctx, id, FinishSessionUpdate{Status: fleet.StatusSkipped, Check: &check}); err == nil {
		t.Fatal("expected rollback")
	}
	if rows, err := d.OpenWork(ctx, nil); err != nil || len(rows) != 0 {
		t.Fatalf("partial commit: %+v %v", rows, err)
	}
	_, err = d.db.Exec(`DROP TRIGGER refuse_web;`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.FinishSession(ctx, id, FinishSessionUpdate{Status: fleet.StatusSkipped, Check: &check}); err != nil {
		t.Fatal(err)
	}
	_, err = d.db.Exec(`INSERT INTO reports(session_id,agent_id,kind,key,state,detail,created_at)
 VALUES(?,'gs','coverage','db','partial','denied',?),(?,'gs','coverage','web','retired','gone',?)`, id, fleet.Now(), id, fleet.Now())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.OpenWork(ctx, nil)
	if err != nil || len(rows) != 1 || rows[0].State != "partial" || rows[0].LastHealthy == nil {
		t.Fatalf("current state: %+v %v", rows, err)
	}
	if err := d.ResolveWork(ctx, "gs", fleet.Report{Kind: "coverage", Key: "db", State: "retired", Detail: "removed"}, 0); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.OpenWork(ctx, nil); err != nil || len(rows) != 0 {
		t.Fatalf("retired still active: %+v %v", rows, err)
	}
}

func TestNewerQuestionProtectsParkedSession(t *testing.T) {
	d, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	ctx := t.Context()
	rid := fleet.RoutineID("patrol")
	id := fleet.NewSessionID()
	_, err = d.InsertSession(ctx, NewSession{ID: id, AgentID: "ops", Snapshot: testSnapshot(fleet.HarnessScript, &rid), Trigger: fleet.TriggerSchedule, WorkspaceMode: fleet.ResolvedReadonly})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []fleet.SessionStatus{fleet.StatusRunning, fleet.StatusParking, fleet.StatusParked} {
		if _, err := d.TransitionSession(ctx, id, st, nil); err != nil {
			t.Fatal(err)
		}
	}
	var last fleet.QuestionID
	for _, when := range []string{"2026-01-01T01:00:00.000Z", "2026-01-01T02:00:00.000Z"} {
		q, err := d.CreateQuestion(ctx, NewQuestion{ID: fleet.NewQuestionID(), SessionID: &id, Body: "follow up?"})
		if err != nil {
			t.Fatal(err)
		}
		last = q.ID
		if _, err = d.db.Exec("UPDATE questions SET created_at=? WHERE id=?", when, q.ID); err != nil {
			t.Fatal(err)
		}
	}
	cutoff, err := fleet.ParseTimestamp("2026-01-01T01:30:00.000Z")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := d.ExpireParked(ctx, "ops", rid, cutoff)
	if err != nil || len(ids) != 0 {
		t.Fatalf("premature expiry: %v %v", ids, err)
	}
	if _, err := d.AnswerQuestion(ctx, last, "yes"); err != nil {
		t.Fatal(err)
	}
	s, ok, err := d.GetSession(ctx, id)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := d.ResumeAnswered(ctx, s, fleet.NewQuestionID(), fleet.StatusRunning); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("wrong answer: %v", err)
	}
	if _, err := d.ResumeAnswered(ctx, s, last, fleet.StatusQueued); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RecoverInterruptedSessions(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := d.PendingAnswers(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != last {
		t.Fatalf("lost queued answer after restart: %+v %v", pending, err)
	}
	if _, err := d.ResumeAnswered(ctx, s, last, fleet.StatusRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResumeAnswered(ctx, s, last, fleet.StatusRunning); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("duplicate answer: %v", err)
	}
}
