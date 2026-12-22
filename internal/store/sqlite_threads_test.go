package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestMigrateV8ToV9BackfillsWorkThreadsWithoutTouchingMonitors(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v8.db")

	// Construct a realistic v8 database with open work, closed work, and coverage/outcome rows.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := rawDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		t.Fatal(err)
	}
	if err := migrateReports(ctx, tx); err != nil {
		t.Fatal(err)
	}
	sid := fleet.NewSessionID()
	snapBytes, _ := json.Marshal(testSnapshot(fleet.HarnessScript, nil))
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (id, agent_id, trigger_kind, status, snapshot_json, harness, workdir, workspace_mode, prompt, log_path, created_at)
		VALUES (?, 'gs', 'schedule', 'completed', ?, 'script', '/tmp', 'readonly', 'check', '/tmp/log', '2026-12-10T01:00:00.000Z')
	`, string(sid), string(snapBytes)); err != nil {
		t.Fatal(err)
	}
	// Open work item with 2 chronological monitor reports.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reports (session_id, agent_id, kind, key, state, detail, created_at) VALUES
			(?, 'gs', 'work', 'issue-565', 'finding', 'Found upload bug', '2026-12-10T01:01:00.000Z'),
			(?, 'gs', 'work', 'issue-565', 'blocked', 'Needs landing check', '2026-12-10T01:05:00.000Z'),
			(?, 'gs', 'work', 'issue-500', 'delivered', 'PR 500 merged', '2026-12-10T01:02:00.000Z'),
			(NULL, 'gs', 'work', 'issue-500', 'verified', 'Confirmed in prod', '2026-12-10T02:00:00.000Z'),
			(?, 'gs', 'coverage', 'web', 'healthy', 'Probe ok', '2026-12-10T01:06:00.000Z')
	`, string(sid), string(sid), string(sid), string(sid)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 8"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Opening via OpenDB runs v8 -> v9 migration atomically.
	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatalf("OpenDB v8->v9: %v", err)
	}
	defer func() { _ = db.Close() }()

	open565, found, err := db.GetThreadByKey(ctx, "gs", "issue-565")
	if err != nil || !found {
		t.Fatalf("expected backfilled issue-565, found=%v err=%v", found, err)
	}
	if open565.Disposition != fleet.ThreadBlocked || open565.Revision != 2 || open565.ClosedAt != nil {
		t.Fatalf("unexpected open thread state: %+v", open565)
	}
	posts565, err := db.ListThreadPosts(ctx, open565.ID, 50)
	if err != nil || len(posts565) != 2 || posts565[0].Body != "Found upload bug" || posts565[1].AuthorKind != fleet.AuthorMonitor {
		t.Fatalf("unexpected backfilled posts for 565: %+v err=%v", posts565, err)
	}

	closed500, found, err := db.GetThreadByKey(ctx, "gs", "issue-500")
	if err != nil || !found {
		t.Fatalf("expected backfilled closed issue-500, found=%v err=%v", found, err)
	}
	if closed500.Disposition != fleet.ThreadVerified || closed500.ClosedAt == nil || closed500.Revision != 2 {
		t.Fatalf("unexpected closed thread state: %+v", closed500)
	}
	posts500, err := db.ListThreadPosts(ctx, closed500.ID, 50)
	if err != nil || len(posts500) != 2 || posts500[1].AuthorKind != fleet.AuthorOperator || posts500[1].Kind != fleet.PostResolution {
		t.Fatalf("expected operator resolution post on 500: %+v err=%v", posts500, err)
	}

	// Coverage monitor rows must remain intact in OpenWork and never appear as threads.
	if _, found, err := db.GetThreadByKey(ctx, "gs", "web"); err != nil || found {
		t.Fatalf("coverage key 'web' should not be backfilled as thread: found=%v err=%v", found, err)
	}
	work, err := db.OpenWork(ctx, nil)
	if err != nil || len(work) == 0 {
		t.Fatalf("expected coverage row preserved in OpenWork: %+v err=%v", work, err)
	}
}

func TestThreadLifecycleCASUpsertAndDerivedSummary(t *testing.T) {
	ctx := t.Context()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Create keyed thread with opening operator post; duplicate key must conflict.
	key := "issue-565"
	thr, opening, err := db.CreateThread(ctx, NewThread{
		AgentID: "gs",
		Key:     &key,
		InitialPost: &NewThreadPost{
			AuthorKind: fleet.AuthorOperator,
			AuthorID:   "matt",
			Kind:       fleet.PostMessage,
			Body:       "Fix upload timeout\nInclude regression test",
		},
	})
	if err != nil || opening == nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thr.Title != "Fix upload timeout" || thr.Disposition != fleet.ThreadOpen || thr.Revision != 1 {
		t.Fatalf("unexpected created thread: %+v", thr)
	}
	if _, _, err := db.CreateThread(ctx, NewThread{AgentID: "gs", Key: &key, Title: "dup"}); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected duplicate key conflict, got %v", err)
	}

	// ResolveThreadRef by exact ID, unique prefix, and agent:key.
	for _, ref := range []string{thr.ID.String(), thr.ID.String()[:12], "gs:issue-565"} {
		got, err := db.ResolveThreadRef(ctx, ref)
		if err != nil || got.ID != thr.ID {
			t.Fatalf("ResolveThreadRef(%q) = %+v, %v", ref, got, err)
		}
	}
	// Ambiguous prefix detection.
	thr2, _, err := db.CreateThread(ctx, NewThread{AgentID: "gs", Title: "Second thread"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveThreadRef(ctx, "thr_"); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected ambiguous prefix conflict for 'thr_', got %v", err)
	}

	// Monitor session (thread_id IS NULL) posts an update to keyed thread + attaches explicit artifact.
	rid := fleet.RoutineID("issue-triage")
	monSessID := fleet.NewSessionID()
	if _, err := db.InsertSession(ctx, NewSession{
		ID: monSessID, AgentID: "gs", Trigger: fleet.TriggerSchedule,
		Snapshot: testSnapshot(fleet.HarnessScript, &rid), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly,
	}); err != nil {
		t.Fatal(err)
	}
	thr, _, err = db.UpsertKeyedThread(ctx, UpsertKeyedThreadPost{
		AgentID:     "gs",
		Key:         key,
		SessionID:   &monSessID,
		AuthorKind:  fleet.AuthorMonitor,
		AuthorID:    "gs:issue-triage",
		Kind:        fleet.PostUpdate,
		Disposition: fleet.ThreadDelivered,
		Body:        "Opened PR 612",
		Payload:     json.RawMessage(`{"pr":612}`),
	})
	if err != nil || thr.Disposition != fleet.ThreadDelivered || thr.Revision != 2 {
		t.Fatalf("UpsertKeyedThread update: %+v err=%v", thr, err)
	}
	if _, err := db.AddArtifact(ctx, monSessID, "gs", &thr.ID, "pr", "PR 612", "https://github.com/org/gs/pull/612"); err != nil {
		t.Fatal(err)
	}

	// Thread-scoped session running + 1 question + 1 tool approval -> derived summary fields.
	threadSessID := fleet.NewSessionID()
	if _, err := db.InsertSession(ctx, NewSession{
		ID: threadSessID, AgentID: "gs", ThreadID: &thr.ID, Trigger: fleet.TriggerHandoff,
		Snapshot: testSnapshot(fleet.HarnessClaude, nil), Workdir: "/tmp", WorkspaceMode: fleet.ResolvedLane,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MarkSessionRunning(ctx, threadSessID, "/tmp/lane-1", nil, fleet.ResolvedLane); err != nil {
		t.Fatal(err)
	}
	if active, err := db.FindExecutingThreadSession(ctx, thr.ID); err != nil || active == nil || active.ID != threadSessID {
		t.Fatalf("FindExecutingThreadSession = %+v, %v", active, err)
	}
	// Artifact without explicit threadID inherits sessions.thread_id automatically.
	art, err := db.AddArtifact(ctx, threadSessID, "gs", nil, "report", "Benchmark", "https://example.com/bench")
	if err != nil || art.ThreadID == nil || *art.ThreadID != thr.ID {
		t.Fatalf("expected artifact to inherit session thread_id, got %+v err=%v", art, err)
	}

	aid := fleet.AgentID("gs")
	if _, err := db.CreateQuestion(ctx, NewQuestion{
		ID: fleet.NewQuestionID(), SessionID: &threadSessID, AgentID: &aid, Body: "Use cursor?",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateQuestion(ctx, NewQuestion{
		ID: fleet.NewQuestionID(), SessionID: &threadSessID, AgentID: &aid, Body: "Run migration?",
		ToolApproval: &fleet.ToolApprovalMeta{ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"migrate"}`), Summary: "bash migrate"},
	}); err != nil {
		t.Fatal(err)
	}

	all, err := db.ListThreadPosts(ctx, thr.ID, 50)
	if err != nil || len(all) < 2 {
		t.Fatalf("ListThreadPosts = %+v, %v", all, err)
	}
	if latest, err := db.ListThreadPosts(ctx, thr.ID, 1); err != nil || len(latest) != 1 || latest[0].ID != all[len(all)-1].ID {
		t.Fatalf("a limited list must keep the newest post, got %+v err=%v", latest, err)
	}

	summaries, err := db.ListThreads(ctx, ThreadFilter{AgentID: &aid})
	if err != nil || len(summaries) != 2 {
		t.Fatalf("ListThreads = %+v, %v", summaries, err)
	}
	var gotSum fleet.ThreadSummary
	for _, s := range summaries {
		if s.ID == thr.ID {
			gotSum = s
		}
	}
	if !gotSum.Working || !gotSum.NeedsYou || gotSum.PendingQuestions != 1 || gotSum.PendingApprovals != 1 || gotSum.PostCount != 2 || gotSum.OpenedByKind != fleet.AuthorOperator {
		t.Fatalf("unexpected derived summary: %+v", gotSum)
	}
	if gotSum.PRURL == nil || *gotSum.PRURL != "https://github.com/org/gs/pull/612" {
		t.Fatalf("expected PRURL on summary, got %+v", gotSum.PRURL)
	}

	// ListThreadSessions includes BOTH the monitor session (via post) and the direct thread session.
	sessions, err := db.ListThreadSessions(ctx, thr.ID, 20)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("ListThreadSessions = %d, %v", len(sessions), err)
	}
	arts, err := db.ListThreadArtifacts(ctx, thr.ID)
	if err != nil || len(arts) != 2 {
		t.Fatalf("ListThreadArtifacts = %d, %v", len(arts), err)
	}

	// Stale revision CAS check on ResolveThread must fail; current revision commits and hides from open list.
	if _, _, err := db.ResolveThread(ctx, thr.ID, fleet.ThreadVerified, "Confirmed", "matt", thr.Revision-1); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected stale revision conflict, got %v", err)
	}
	resolved, _, err := db.ResolveThread(ctx, thr.ID, fleet.ThreadVerified, "Confirmed in prod", "matt", thr.Revision)
	if err != nil || resolved.Disposition != fleet.ThreadVerified || resolved.ClosedAt == nil || resolved.Revision != 3 {
		t.Fatalf("ResolveThread = %+v, %v", resolved, err)
	}
	openOnly, err := db.ListThreads(ctx, ThreadFilter{AgentID: &aid})
	if err != nil || len(openOnly) != 1 || openOnly[0].ID != thr2.ID {
		t.Fatalf("expected closed thread excluded by default: %+v err=%v", openOnly, err)
	}
	// UpsertKeyedThread on a closed key reopens it and clears closed_at.
	reopened, _, err := db.UpsertKeyedThread(ctx, UpsertKeyedThreadPost{
		AgentID:     "gs",
		Key:         key,
		AuthorKind:  fleet.AuthorMonitor,
		AuthorID:    "gs:issue-triage",
		Kind:        fleet.PostUpdate,
		Disposition: fleet.ThreadBlocked,
		Body:        "Regression detected",
	})
	if err != nil || reopened.Disposition != fleet.ThreadBlocked || reopened.ClosedAt != nil || reopened.Revision != 4 {
		t.Fatalf("reopen keyed thread = %+v, %v", reopened, err)
	}

	// SetThreadLane updates lane hint.
	br, wd := "fleet-gs-565", "/tmp/lanes/565"
	if err := db.SetThreadLane(ctx, thr.ID, &br, &wd); err != nil {
		t.Fatal(err)
	}
	reloaded, ok, err := db.GetThread(ctx, thr.ID)
	if err != nil || !ok || reloaded.LaneBranch == nil || *reloaded.LaneBranch != br {
		t.Fatalf("GetThread after SetThreadLane = %+v ok=%v err=%v", reloaded, ok, err)
	}
}

func TestThreadPendingMessagesAndTelegramChunkRouting(t *testing.T) {
	ctx := t.Context()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	thr, _, err := db.CreateThread(ctx, NewThread{AgentID: "gs", Title: "Pagination"})
	if err != nil {
		t.Fatal(err)
	}
	ch := "telegram"
	if _, err := db.EnqueueThreadPendingMessage(ctx, "gs", thr.ID, "first follow-up", &ch, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueThreadPendingMessage(ctx, "gs", thr.ID, "second follow-up", nil, nil); err != nil {
		t.Fatal(err)
	}
	waiting, err := db.ListThreadsWithPendingMessages(ctx)
	if err != nil || len(waiting) != 1 || waiting[0] != thr.ID {
		t.Fatalf("ListThreadsWithPendingMessages = %+v, %v", waiting, err)
	}
	claimed, err := db.ClaimThreadPendingMessages(ctx, thr.ID)
	if err != nil || len(claimed) != 2 || claimed[0].Body != "first follow-up" || claimed[1].Body != "second follow-up" {
		t.Fatalf("ClaimThreadPendingMessages = %+v, %v", claimed, err)
	}
	if again, err := db.ClaimThreadPendingMessages(ctx, thr.ID); err != nil || len(again) != 0 {
		t.Fatalf("expected empty claim after drain: %+v %v", again, err)
	}

	// Multi-chunk Telegram messages must all resolve back to the same thread/question, tolerating retry duplicates.
	qid := fleet.NewQuestionID()
	if _, err := db.CreateQuestion(ctx, NewQuestion{ID: qid, Body: "Choose strategy?"}); err != nil {
		t.Fatal(err)
	}
	chunks := []fleet.TelegramMessageRecord{
		{MessageID: "tg-101", ThreadID: &thr.ID, QuestionID: &qid, Kind: fleet.TelegramMsgQuestion},
		{MessageID: "tg-102", ThreadID: &thr.ID, QuestionID: &qid, Kind: fleet.TelegramMsgQuestion},
	}
	if err := db.RecordTelegramMessages(ctx, chunks); err != nil {
		t.Fatal(err)
	}
	// Idempotent duplicate retry must succeed without error.
	if err := db.RecordTelegramMessages(ctx, chunks); err != nil {
		t.Fatalf("duplicate RecordTelegramMessages should be idempotent: %v", err)
	}
	for _, msgID := range []string{"tg-101", "tg-102"} {
		rec, err := db.LookupTelegramMessage(ctx, msgID)
		if err != nil || rec == nil || rec.ThreadID == nil || *rec.ThreadID != thr.ID || rec.QuestionID == nil || *rec.QuestionID != qid {
			t.Fatalf("LookupTelegramMessage(%q) = %+v, %v", msgID, rec, err)
		}
	}
	if missing, err := db.LookupTelegramMessage(ctx, "tg-999"); err != nil || missing != nil {
		t.Fatalf("expected nil for missing telegram message, got %+v, %v", missing, err)
	}
}
