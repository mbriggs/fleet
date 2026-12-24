package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func strPtr(s string) *string { return &s }

func testSnapshot(harness fleet.HarnessKind, rid *fleet.RoutineID) fleet.ExecutionSnapshot {
	return fleet.ExecutionSnapshot{
		Harness:         harness,
		WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery:        fleet.DeliveryReport,
		Permissions:     fleet.PermissionReadOnly,
		Notify:          fleet.NotifyQuiet,
		Secrets:         []fleet.SecretKey{},
		Env:             map[string]string{},
		Guardrails:      fleet.DefaultGuardrails(),
		ExtraArgs:       []string{},
		RoutineID:       rid,
		Capabilities:    []fleet.AgentCapability{},
		Instructions:    "test instructions",
	}
}

func TestOpenDBPermissionsAndSymlinkRefusal(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "fleet dir")
	dbPath := filepath.Join(dir, "fleet.db")

	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatalf("OpenDB failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	info, err := os.Lstat(dbPath)
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected db mode 0600, got %04o", perm)
	}

	// Refuse symlinked database path.
	linkPath := filepath.Join(dir, "link.db")
	if err := os.Symlink(dbPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := OpenDB(linkPath); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden for symlinked db, got %v", err)
	}
}

func TestV3ToV6MigrationIncludesPGIDStartedAt(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	// Create a v3 schema (without routine_id, pgid_started_at, schedule_runtime, notifications.delivery_status, ops_watchdog_state).
	_, err = rawDB.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			trigger_kind TEXT NOT NULL,
			handoff_mode TEXT,
			status TEXT NOT NULL,
			snapshot_json TEXT NOT NULL,
			harness TEXT NOT NULL,
			model TEXT,
			native_session_id TEXT,
			workdir TEXT NOT NULL,
			lane_branch TEXT,
			workspace_mode TEXT NOT NULL,
			pgid INTEGER,
			prompt TEXT NOT NULL,
			summary TEXT,
			error TEXT,
			exit_code INTEGER,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL,
			turns INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER,
			post_check_passed INTEGER,
			pr_url TEXT,
			rating INTEGER,
			feedback_note TEXT,
			log_path TEXT NOT NULL,
			created_at TEXT NOT NULL,
			started_at TEXT,
			finished_at TEXT
		);
		CREATE TABLE questions (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			agent_id TEXT,
			status TEXT NOT NULL,
			body TEXT NOT NULL,
			options_json TEXT NOT NULL DEFAULT '[]',
			answer TEXT,
			external_id TEXT,
			created_at TEXT NOT NULL,
			answered_at TEXT
		);
		CREATE TABLE notifications (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			agent_id TEXT,
			body TEXT NOT NULL,
			external_id TEXT,
			created_at TEXT NOT NULL
		);
		CREATE TABLE one_shots (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			prompt_override TEXT,
			run_at TEXT NOT NULL,
			status TEXT NOT NULL,
			session_id TEXT,
			created_at TEXT NOT NULL
		);
		CREATE TABLE agent_runtime (
			agent_id TEXT PRIMARY KEY,
			schedule_state TEXT NOT NULL DEFAULT 'active',
			consecutive_failures INTEGER NOT NULL DEFAULT 0,
			tripped_error TEXT,
			last_scheduled_at TEXT,
			updated_at TEXT NOT NULL
		);
		INSERT INTO agent_runtime (agent_id, schedule_state, consecutive_failures, updated_at)
		VALUES ('ops', 'paused', 2, '2026-12-01T00:00:00.000Z');
		INSERT INTO notifications (id, agent_id, body, external_id, created_at)
		VALUES ('n1', 'ops', 'hello', 'tg-42', '2026-12-01T00:00:00.000Z');
		PRAGMA user_version = 3;
	`)
	if err != nil {
		t.Fatalf("seed v3 db: %v", err)
	}
	_ = rawDB.Close()

	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatalf("OpenDB migration failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	// Verify migrated paused state reads back as SchedulePaused (mapping SQLite "paused" -> JSON "paused_by_operator").
	rt, err := db.GetRuntime(ctx, "ops", nil)
	if err != nil {
		t.Fatalf("GetRuntime: %v", err)
	}
	if !rt.ScheduleState.IsPaused() || rt.ScheduleState.ConsecutiveFailures != 2 {
		t.Fatalf("unexpected migrated runtime: %+v", rt)
	}

	// A notification from before delivery was tracked still lists.
	notifs, err := db.ListNotifications(ctx, nil, nil, 10)
	if err != nil || len(notifs) != 1 || notifs[0].Body != "hello" {
		t.Fatalf("expected the old notification, got %+v err=%v", notifs, err)
	}

	// Verify pgid_started_at column exists and RecoverInterruptedSessions succeeds.
	if _, err := db.RecoverInterruptedSessions(ctx); err != nil {
		t.Fatalf("RecoverInterruptedSessions after v3 migration failed: %v", err)
	}
}

func TestSessionLifecycleCASOverlapAndRecovery(t *testing.T) {
	t.Parallel()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatalf("OpenInMemoryDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	oid := fleet.NewOneShotID()
	_, err = db.AddOneShot(ctx, oid, "ops", nil, strPtr("run now"), fleet.Now())
	if err != nil {
		t.Fatalf("AddOneShot: %v", err)
	}

	sid := fleet.NewSessionID()
	rec, err := db.InsertSessionIfIdle(ctx, NewSession{
		ID:            sid,
		AgentID:       "ops",
		Trigger:       fleet.TriggerOneShot,
		Snapshot:      testSnapshot(fleet.HarnessScript, nil),
		Workdir:       "/tmp",
		WorkspaceMode: fleet.ResolvedReadonly,
		Prompt:        "check health",
		LogPath:       "/tmp/raw.log",
		OneShotID:     &oid,
	})
	if err != nil {
		t.Fatalf("InsertSessionIfIdle: %v", err)
	}
	if rec.Status != fleet.StatusQueued {
		t.Fatalf("expected queued, got %s", rec.Status)
	}

	// Second InsertSessionIfIdle for same agent must conflict.
	if _, err := db.InsertSessionIfIdle(ctx, NewSession{
		ID:            fleet.NewSessionID(),
		AgentID:       "ops",
		Trigger:       fleet.TriggerManual,
		Snapshot:      testSnapshot(fleet.HarnessScript, nil),
		Workdir:       "/tmp",
		WorkspaceMode: fleet.ResolvedReadonly,
		Prompt:        "dup",
		LogPath:       "/tmp/raw2.log",
	}); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected overlap conflict, got %v", err)
	}

	// Prefix resolution works.
	resolved, err := db.ResolveSession(ctx, sid.Short())
	if err != nil || resolved.ID != sid {
		t.Fatalf("ResolveSession prefix failed: %+v err=%v", resolved, err)
	}

	// Transition Queued -> Preparing -> Running.
	if _, err := db.TransitionSession(ctx, sid, fleet.StatusPreparing, nil); err != nil {
		t.Fatalf("TransitionSession preparing: %v", err)
	}
	running, err := db.MarkSessionRunning(ctx, sid, "/tmp/lane", strPtr("lane-1"), fleet.ResolvedLane)
	if err != nil || running.Status != fleet.StatusRunning || running.StartedAt == nil {
		t.Fatalf("MarkSessionRunning: %+v err=%v", running, err)
	}

	// Record PGID + question, then verify PR artifact mirrors onto sessions.pr_url.
	pgid := int32(4242)
	started := int64(1700000000)
	if err := db.UpdateSessionPGID(ctx, sid, &pgid, &started); err != nil {
		t.Fatalf("UpdateSessionPGID: %v", err)
	}
	qid := fleet.NewQuestionID()
	aid := fleet.AgentID("ops")
	if _, err := db.CreateQuestion(ctx, NewQuestion{
		ID:        qid,
		SessionID: &sid,
		AgentID:   &aid,
		Body:      "proceed?",
		Options:   []string{"yes", "no"},
	}); err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if _, err := db.AddArtifact(ctx, sid, "ops", nil, "pr", "PR #1", "https://github.com/mbriggs/fleet/pull/1"); err != nil {
		t.Fatalf("AddArtifact: %v", err)
	}

	// FinishSession accumulates usage and expires pending questions.
	cost := 0.25
	code := int32(0)
	done, err := db.FinishSession(ctx, sid, FinishSessionUpdate{
		Status:   fleet.StatusCompleted,
		Summary:  strPtr("all green"),
		ExitCode: &code,
		UsageDelta: fleet.UsageDelta{
			InputTokens:  100,
			OutputTokens: 50,
			CostUSD:      &cost,
			Turns:        2,
		},
		DurationMS: 1200,
	})
	if err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	if done.PRURL == nil || *done.PRURL != "https://github.com/mbriggs/fleet/pull/1" {
		t.Fatalf("expected mirrored pr_url, got %v", done.PRURL)
	}
	if done.InputTokens != 100 || done.OutputTokens != 50 || done.CostUSD == nil || *done.CostUSD != 0.25 {
		t.Fatalf("unexpected usage: %+v", done)
	}

	// Idempotent second FinishSession must NOT double count.
	done2, err := db.FinishSession(ctx, sid, FinishSessionUpdate{
		Status: fleet.StatusCompleted,
		UsageDelta: fleet.UsageDelta{
			InputTokens: 999,
			CostUSD:     &cost,
		},
	})
	if err != nil || done2.InputTokens != 100 {
		t.Fatalf("idempotent FinishSession double counted: %+v err=%v", done2, err)
	}

	// Pending question should now be expired.
	q, found, err := db.GetQuestion(ctx, qid)
	if err != nil || !found || q.Status != fleet.QuestionExpired {
		t.Fatalf("expected expired question, got %+v found=%v err=%v", q, found, err)
	}

	// RecoverInterruptedSessions finds active sessions and returns saved pgid_started_at.
	sid2 := fleet.NewSessionID()
	if _, err := db.InsertSession(ctx, NewSession{
		ID:            sid2,
		AgentID:       "ops",
		Trigger:       fleet.TriggerManual,
		Snapshot:      testSnapshot(fleet.HarnessScript, nil),
		Workdir:       "/tmp",
		WorkspaceMode: fleet.ResolvedReadonly,
		Prompt:        "crash test",
		LogPath:       "/tmp/raw3.log",
	}); err != nil {
		t.Fatalf("InsertSession 2: %v", err)
	}
	if err := db.UpdateSessionPGID(ctx, sid2, &pgid, &started); err != nil {
		t.Fatalf("UpdateSessionPGID 2: %v", err)
	}
	recovered, err := db.RecoverInterruptedSessions(ctx)
	if err != nil || len(recovered) != 1 || recovered[0].SessionID != sid2 ||
		recovered[0].PGID == nil || *recovered[0].PGID != pgid ||
		recovered[0].PGIDStartedAt == nil || *recovered[0].PGIDStartedAt != started {
		t.Fatalf("unexpected recovered sessions: %+v err=%v", recovered, err)
	}
}

func TestCircuitBreakerAndQuestionReplay(t *testing.T) {
	t.Parallel()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatalf("OpenInMemoryDB: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	// 2 failures trip circuit when max_consecutive_failures = 2.
	r1, err := db.RecordCircuitOutcome(ctx, "ops", nil, fleet.StatusFailed, 2, strPtr("err 1"))
	if err != nil || r1.NewlyTripped || r1.Runtime.ScheduleState.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}
	r2, err := db.RecordCircuitOutcome(ctx, "ops", nil, fleet.StatusTimedOut, 2, strPtr("err 2"))
	if err != nil || !r2.NewlyTripped || !r2.Runtime.ScheduleState.IsCircuitTripped() {
		t.Fatalf("expected circuit trip on r2: %+v err=%v", r2, err)
	}
	r3, err := db.RecordCircuitOutcome(ctx, "ops", nil, fleet.StatusCompleted, 2, nil)
	if err != nil || r3.Runtime.ScheduleState.IsCircuitTripped() || r3.Runtime.ScheduleState.ConsecutiveFailures != 0 {
		t.Fatalf("expected circuit reset on completion: %+v err=%v", r3, err)
	}

	// AnswerQuestion rejects replays.
	qid := fleet.NewQuestionID()
	if _, err := db.CreateQuestion(ctx, NewQuestion{ID: qid, Body: "which?", Options: []string{"A", "B"}}); err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	ans, err := db.AnswerQuestion(ctx, qid, "A")
	if err != nil || ans.Status != fleet.QuestionAnswered || ans.Answer == nil || *ans.Answer != "A" {
		t.Fatalf("AnswerQuestion: %+v err=%v", ans, err)
	}
	if _, err := db.AnswerQuestion(ctx, qid, "B"); !fleet.IsKind(err, fleet.ErrInvalidTransition) {
		t.Fatalf("expected invalid transition on replay, got %v", err)
	}
}

func TestAgentStoreLifecycleAvatarAndSymlinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewAgentStore(dir)

	// Missing agent -> NotFound; corrupt frontmatter -> ConfigErr.
	if _, err := store.Get("broken"); !fleet.IsKind(err, fleet.ErrNotFound) {
		t.Fatalf("expected NotFound, got %v", err)
	}
	brokenDir := filepath.Join(dir, "broken")
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "agent.md"), []byte("not frontmatter"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("broken"); !fleet.IsKind(err, fleet.ErrConfig) {
		t.Fatalf("expected ConfigErr for corrupt agent.md, got %v", err)
	}

	// Create agent + routine + avatar.
	draft := fleet.BuildTemplateAgent("gs", fleet.TemplateWorkspace, fleet.HarnessScript, strPtr("~/src/gs"), nil, dir)
	created, err := store.Create(draft)
	if err != nil || created.Meta.Name != "gs" {
		t.Fatalf("Create: %+v err=%v", created, err)
	}
	if _, err := store.Create(draft); !fleet.IsKind(err, fleet.ErrConflict) {
		t.Fatalf("expected conflict on duplicate create, got %v", err)
	}

	// Avatar roundtrip.
	pixels := bytes.Repeat([]byte{128}, AvatarBytes)
	if err := store.SetAvatar("gs", pixels); err != nil {
		t.Fatalf("SetAvatar: %v", err)
	}
	pngData, err := store.Avatar("gs")
	if err != nil {
		t.Fatalf("Avatar: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil || img.Bounds().Dx() != AvatarSize || img.Bounds().Dy() != AvatarSize {
		t.Fatalf("decoded png invalid: %v bounds=%v", err, img.Bounds())
	}

	// Symlinked avatar refused.
	if err := store.SetAvatar("gs", nil); err != nil {
		t.Fatalf("clear avatar: %v", err)
	}
	if err := os.Symlink("agent.md", store.AvatarPathFor("gs")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Avatar("gs"); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden for symlink avatar read, got %v", err)
	}
	if err := store.SetAvatar("gs", pixels); !fleet.IsKind(err, fleet.ErrForbidden) {
		t.Fatalf("expected forbidden for symlink avatar write, got %v", err)
	}
	if err := os.Remove(store.AvatarPathFor("gs")); err != nil {
		t.Fatal(err)
	}

	// Routine CRUD.
	rdraft := fleet.BuildTemplateRoutine("perf", fleet.RoutineTemplatePerfMonitor, nil, nil, store.RoutinesDirFor("gs"))
	rCreated, err := store.CreateRoutine("gs", rdraft)
	if err != nil || rCreated.Meta.Name != "perf" {
		t.Fatalf("CreateRoutine: %+v err=%v", rCreated, err)
	}
	loaded, err := store.Get("gs")
	if err != nil || len(loaded.Routines) != 1 {
		t.Fatalf("expected 1 routine, got %+v err=%v", loaded.Routines, err)
	}
	if err := store.DeleteRoutine("gs", "perf"); err != nil {
		t.Fatalf("DeleteRoutine: %v", err)
	}
	if err := store.Delete("gs"); err != nil {
		t.Fatalf("Delete agent: %v", err)
	}
}

func TestMemoryStoreSyncFTSAndCharts(t *testing.T) {
	t.Parallel()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	root := t.TempDir()
	ms := NewMemoryStore(root, db)
	ctx := context.Background()

	// External edit -> SyncFTS indexes it.
	memFile := filepath.Join(root, "MEMORY.md")
	if err := os.WriteFile(memFile, []byte("Fleet uses WAL SQLite for state.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	updated, err := ms.SyncFTS(ctx)
	if err != nil || updated != 1 {
		t.Fatalf("SyncFTS: updated=%d err=%v", updated, err)
	}
	hits, err := ms.Search(ctx, "SQLite", 5)
	if err != nil || len(hits) != 1 || hits[0].Path != "MEMORY.md" {
		t.Fatalf("Search: %+v err=%v", hits, err)
	}
	// Second sync without changes is a no-op.
	if n, err := ms.SyncFTS(ctx); err != nil || n != 0 {
		t.Fatalf("expected 0 updates on clean sync, got %d err=%v", n, err)
	}

	// Delete file -> SyncFTS prunes it (including across restart).
	if err := os.Remove(memFile); err != nil {
		t.Fatal(err)
	}
	restarted := NewMemoryStore(root, db)
	if n, err := restarted.SyncFTS(ctx); err != nil || n != 1 {
		t.Fatalf("expected 1 pruned doc after restart, got %d err=%v", n, err)
	}
	hits, err = restarted.Search(ctx, "SQLite", 5)
	if err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits after delete, got %+v err=%v", hits, err)
	}

	// Metric fence chart parsing.
	chartPath := filepath.Join(root, "metrics", "perf-latency.md")
	if err := os.MkdirAll(filepath.Dir(chartPath), 0o700); err != nil {
		t.Fatal(err)
	}
	chartMD := "# Latency\n\n```metric title=\"perf · p95\" unit=\"ms\" target=100\n# comment\n2026-12-08, 84.5, cold start\n2026-12-09, 72.0\n```\n"
	if err := os.WriteFile(chartPath, []byte(chartMD), 0o600); err != nil {
		t.Fatal(err)
	}
	charts := restarted.ListCharts()
	if len(charts) != 1 || charts[0].Title != "perf · p95" || charts[0].Unit == nil || *charts[0].Unit != "ms" ||
		charts[0].Target == nil || *charts[0].Target != 100 || len(charts[0].Points) != 2 ||
		charts[0].Points[0].Note == nil || *charts[0].Points[0].Note != "cold start" ||
		charts[0].Points[1].Note != nil {
		t.Fatalf("unexpected charts: %+v", charts)
	}
}

func TestSecretsRedactionWebTokenAndOpCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Redacted TOML parse errors must never echo secret values.
	secPath := filepath.Join(dir, "secrets.toml")
	if err := os.WriteFile(secPath, []byte("API_KEY = \"top-secret-999\"\nBROKEN = [unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadSecrets(secPath)
	if err == nil || strings.Contains(err.Error(), "top-secret-999") {
		t.Fatalf("expected redacted error without secret value, got %v", err)
	}

	// Web token creation and reuse.
	tokPath := filepath.Join(dir, "web.token")
	t1, err := LoadOrCreateWebToken(tokPath)
	if err != nil || len(t1) < 64 {
		t.Fatalf("LoadOrCreateWebToken 1: %q err=%v", t1, err)
	}
	t2, err := LoadOrCreateWebToken(tokPath)
	if err != nil || t1 != t2 {
		t.Fatalf("LoadOrCreateWebToken 2 mismatch: %q vs %q err=%v", t1, t2, err)
	}

	// Fake `op` script tests both single `op read` and batched `op inject`.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeOp := filepath.Join(binDir, "op")
	script := "#!/bin/sh\nif [ \"$1\" = \"read\" ]; then\n  printf 'single-val'\nelse\n  sed 's/{{ op:\\/\\/v\\/a }}/valA/; s/{{ op:\\/\\/v\\/b }}/valB/'\nfi\n"
	if err := os.WriteFile(fakeOp, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	pathEnv := binDir + ":/usr/bin:/bin"
	st := NewSecretsStore()
	st.Values["ONE"] = "op://v/a"
	st.Values["TWO"] = "op://v/b"
	st.Values["PLAIN"] = "literal"

	ctx := context.Background()
	one, err := st.ResolveNames(ctx, []string{"ONE", "PLAIN", "MISSING"}, &pathEnv)
	if err != nil || one["ONE"] != "single-val" || one["PLAIN"] != "literal" {
		t.Fatalf("ResolveNames single failed: %+v err=%v", one, err)
	}
	if _, exists := one["MISSING"]; exists {
		t.Fatalf("unexpected MISSING key in resolved map")
	}

	both, err := st.ResolveNames(ctx, []string{"ONE", "TWO"}, &pathEnv)
	if err != nil || both["ONE"] != "valA" || both["TWO"] != "valB" {
		t.Fatalf("ResolveNames batch failed: %+v err=%v", both, err)
	}

	// SanitizeSearchPath drops relative and world-writable dirs.
	sanitized := SanitizeSearchPath("relative/dir:/tmp:/usr/bin")
	if strings.Contains(sanitized, "relative") || strings.Contains(sanitized, "/tmp") || !strings.Contains(sanitized, "/usr/bin") {
		t.Fatalf("unexpected sanitized PATH: %q", sanitized)
	}

	// ValidateOpReference rejects template injection.
	if err := ValidateOpReference("op://Vault/bad}}inject"); err == nil {
		t.Fatalf("expected rejection of template injection")
	}

	// RecordMetric JSON roundtrip with nil tags vs populated tags.
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	m1, err := db.RecordMetric(ctx, "ops", nil, "latency", 42.5, strPtr("ms"), nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m1)
	if !strings.Contains(string(raw), `"tags":null`) {
		t.Fatalf("expected tags:null in metric JSON, got %s", raw)
	}
	_ = time.Now()
}

func FuzzSanitizeFTSQuery(f *testing.F) {
	f.Add("SQLite WAL")
	f.Add(`"quoted" OR NOT * (bad:syntax)`)
	f.Add("a b c d e f g h i j k l m n o p q r s t")
	f.Add("")
	f.Add("日本語_test-123")

	db, err := OpenInMemoryDB()
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	_ = db.UpsertMemoryDoc(ctx, "MEMORY.md", "long_term", "SQLite WAL memory test 123")

	f.Fuzz(func(t *testing.T, query string) {
		_, err := db.SearchMemory(ctx, query, 5)
		if err != nil {
			t.Fatalf("SearchMemory failed for query %q (sanitized %q): %v", query, SanitizeFTSQuery(query), err)
		}
	})
}

func TestOpsChecksMigrateAndPersist(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fleet.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("DROP TABLE ops_checks; PRAGMA user_version = 10"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenDB(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := fleet.Now()
	want := fleet.OpsCheck{Key: "empty-reviews", Detail: "nothing decided", OpenedAt: now}
	if err := db.SaveOpsCheck(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	want.OpsToldAt = &now
	if err := db.SaveOpsCheck(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	got, err := db.OpsChecks(t.Context())
	if err != nil || len(got) != 1 || got[0].Key != want.Key || got[0].OpsToldAt == nil || got[0].OperatorToldAt != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestFleetAccessIgnoresRunsFromBeforeTracking(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fleet.db")
	db, err := OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	routine := fleet.RoutineID("review")
	run := func(created string) fleet.SessionID {
		id := fleet.NewSessionID()
		snap := fleet.ExecutionSnapshot{Harness: fleet.HarnessClaude, Permissions: fleet.PermissionReadOnly, RoutineID: &routine}
		if _, err := db.InsertSession(t.Context(), NewSession{ID: id, AgentID: "ops", Trigger: fleet.TriggerSchedule, Snapshot: snap, Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "x", LogPath: "/tmp/x"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec("UPDATE sessions SET status='completed',turns=3,created_at=? WHERE id=?", created, string(id)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	access := func(want ...bool) {
		t.Helper()
		got, err := db.FleetAccess(t.Context(), fleet.HarnessClaude, fleet.PermissionReadOnly, 5)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v (%v)", got, want, err)
		}
	}
	run("2026-01-01T00:00:00Z")
	access(false)
	if _, err := db.db.Exec("ALTER TABLE sessions DROP COLUMN reached_fleet_at; PRAGMA user_version = 11"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenDB(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	access()
	run("2026-01-02T00:00:00Z")
	id := run("2026-01-03T00:00:00Z")
	if err := db.MarkReachedFleet(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	access(true, false)
}

func TestParkedThreadsAreReviewedOrOperatorHeldWork(t *testing.T) {
	t.Parallel()
	db, err := OpenDB(filepath.Join(t.TempDir(), "fleet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	thread := func(disp fleet.ThreadDisposition, verdict string) fleet.ThreadID {
		thr, _, err := db.CreateThread(t.Context(), NewThread{AgentID: "gs", Title: "Work", Disposition: disp,
			InitialPost: &NewThreadPost{AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Kind: fleet.PostUpdate, Body: "done"}})
		if err != nil {
			t.Fatal(err)
		}
		if verdict != "" {
			if err := db.RecordOps(t.Context(), &fleet.OpsDecision{OpsReview: fleet.OpsReview{Revision: thr.Revision, Action: verdict, Reason: "why"}, Thread: thr.ID, Agent: "gs"}); err != nil {
				t.Fatal(err)
			}
		}
		return thr.ID
	}
	thread(fleet.ThreadDelivered, "") // still waiting for its first review
	thread(fleet.ThreadOpen, "escalate")
	want := map[fleet.ThreadID]string{
		thread(fleet.ThreadDelivered, "escalate"): "escalate",
		thread(fleet.ThreadOpen, "dispatch"):      "dispatch",
		thread(fleet.ThreadOpen, "watching"):      "watching",
	}
	moved := thread(fleet.ThreadOpen, "watching")
	if _, _, err := db.AppendThreadPost(t.Context(), NewThreadPost{ThreadID: moved, AuthorKind: fleet.AuthorAgent, AuthorID: "gs", Kind: fleet.PostUpdate, Body: "new"}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ParkedThreads(t.Context())
	if err != nil || len(got) != len(want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, p := range got {
		if want[p.ID] != p.Verdict || p.Decision == 0 {
			t.Errorf("unexpected %+v", p)
		}
	}
}

// Files written while Fleet had a Telegram bot must keep loading, and saving drops what's left of it.
func TestTelegramSettingsAreIgnored(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	old := "macos_notifications = true\n[telegram]\n  enabled = true\n  user_id_secret = \"TG_UID\"\n  token_secret = \"TG_TOKEN\"\n[watchdog]\n  max_silence_secs = 1234\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil || !cfg.MacOSNotifications || cfg.Watchdog.MaxSilenceSecs != 1234 {
		t.Fatalf("got %+v, %v", cfg, err)
	}
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "telegram") {
		t.Fatalf("saved %s, %v", raw, err)
	}
	agent, err := fleet.ParseAgentMarkdown("---\nname: ops\nchannel: telegram_default\ncapabilities:\n- dispatch_agents\n---\nCoordinate.\n", "/agents/ops/agent.md")
	if err != nil || agent.Meta.Kind() != fleet.AgentKindOps {
		t.Fatalf("got %+v, %v", agent, err)
	}
}
