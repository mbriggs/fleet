package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestStoreMemoryWriteRoutineSourceArtifactsAndTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()

	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatalf("OpenInMemoryDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	// MemoryStore.Write creates files atomically and rejects oversize writes and symlinks.
	mem := NewMemoryStore(filepath.Join(tmp, "memory"), db)
	rel, err := fleet.ParseRelMemoryPath("notes/today.md")
	if err != nil {
		t.Fatalf("ParseRelMemoryPath: %v", err)
	}
	if err := mem.Write(ctx, rel, "# Notes\nHello\n", nil); err != nil {
		t.Fatalf("MemoryStore.Write: %v", err)
	}
	got, err := mem.Read(rel)
	if err != nil || !strings.Contains(got, "Hello") {
		t.Fatalf("MemoryStore.Read = %q, %v", got, err)
	}
	if err := mem.Write(ctx, rel, strings.Repeat("x", MaxMemoryFileBytes+1), nil); err == nil {
		t.Fatal("expected error for oversized memory write")
	}

	// AgentStore.SaveRoutineSource validates agent existence, frontmatter, and name match.
	agentsDir := filepath.Join(tmp, "agents")
	agents := NewAgentStore(agentsDir)
	aid, _ := fleet.ParseAgentID("ops")
	rid, _ := fleet.ParseRoutineID("patrol")
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: patrol\n---\nhi\n", nil); err == nil {
		t.Fatal("expected error saving routine for missing agent")
	}
	agentDef := fleet.BuildTemplateAgent(aid, fleet.TemplateOps, fleet.HarnessScript, nil, nil, agentsDir)
	if _, err := agents.Create(agentDef); err != nil {
		t.Fatalf("Create agent: %v", err)
	}
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: other\n---\nhi\n", nil); err == nil {
		t.Fatal("expected error on mismatched routine frontmatter name")
	}
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: patrol\ndescription: Check\n---\nRun check\n", nil); err != nil {
		t.Fatalf("SaveRoutineSource valid: %v", err)
	}

	// Database artifacts round-trip.
	sid := fleet.NewSessionID()
	snap := fleet.ExecutionSnapshot{
		Harness:         fleet.HarnessScript,
		WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery:        fleet.DeliveryReport,
		Permissions:     fleet.PermissionReadOnly,
		Notify:          fleet.NotifyQuiet,
		Guardrails:      fleet.DefaultGuardrails(),
	}
	if _, err := db.InsertSession(ctx, NewSession{
		ID: sid, AgentID: aid, Trigger: fleet.TriggerManual, Snapshot: snap,
		Workdir: tmp, WorkspaceMode: fleet.ResolvedReadonly, Prompt: "p", LogPath: filepath.Join(tmp, "raw.log"),
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
	if _, err := db.AddArtifact(ctx, sid, aid, nil, "pr", "PR #1", "https://example.com/1"); err != nil {
		t.Fatalf("AddArtifact: %v", err)
	}
	arts, err := db.ListArtifacts(ctx, sid)
	if err != nil || len(arts) != 1 || arts[0].Kind != "pr" || arts[0].Label != "PR #1" {
		t.Fatalf("ListArtifacts = %+v, %v", arts, err)
	}

	// LoadOrCreateWebToken: fresh creation, reload, short-token regeneration, symlink rejection.
	tokPath := filepath.Join(tmp, "web.token")
	tok1, err := LoadOrCreateWebToken(tokPath)
	if err != nil || len(tok1) < 32 {
		t.Fatalf("LoadOrCreateWebToken create: %q %v", tok1, err)
	}
	tok2, err := LoadOrCreateWebToken(tokPath)
	if err != nil || tok2 != tok1 {
		t.Fatalf("LoadOrCreateWebToken reload: %q != %q (%v)", tok2, tok1, err)
	}
	if err := os.WriteFile(tokPath, []byte("short\n"), 0o600); err != nil {
		t.Fatalf("write short token: %v", err)
	}
	tok3, err := LoadOrCreateWebToken(tokPath)
	if err != nil || len(tok3) < 32 || tok3 == "short" {
		t.Fatalf("expected regenerated token for short file, got %q %v", tok3, err)
	}
	symTok := filepath.Join(tmp, "sym.token")
	_ = os.Symlink(tokPath, symTok)
	if _, err := LoadOrCreateWebToken(symTok); err == nil {
		t.Fatal("expected symlink rejection in LoadOrCreateWebToken")
	}

	// prepareTempFile symlink & parent-symlink rejections.
	if _, err := prepareTempFile(symTok, []byte("x")); err == nil {
		t.Fatal("expected prepareTempFile to reject symlink target")
	}
	symDir := filepath.Join(tmp, "symdir")
	_ = os.Symlink(tmp, symDir)
	if _, err := prepareTempFile(filepath.Join(symDir, "f"), []byte("x")); err == nil {
		t.Fatal("expected prepareTempFile to reject symlinked parent")
	}
}

func TestSecretsOpValidationAndSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Empty op refs succeeds without invoking resolver.
	s := &SecretsStore{Values: map[string]string{"PLAIN": "val"}, namespace: "ns"}
	synced, err := s.syncOpToKeychainWith(ctx, nil,
		func(context.Context, []opRefEntry, *string) (map[string]string, error) {
			t.Fatal("resolver must not be called when there are no op:// refs")
			return nil, nil
		},
		func(string, string, []byte) error { return nil },
	)
	if err != nil || len(synced) != 0 {
		t.Fatalf("empty sync: %v %v", synced, err)
	}

	// Valid op:// refs resolved and stored under namespaced keychain accounts.
	s2 := &SecretsStore{
		Values: map[string]string{
			"API_KEY": "op://Vault/Item/field",
			"PLAIN":   "raw",
		},
		namespace: "testns",
	}
	stored := map[string]string{}
	synced, err = s2.syncOpToKeychainWith(ctx, nil,
		func(_ context.Context, refs []opRefEntry, _ *string) (map[string]string, error) {
			if len(refs) != 1 || refs[0].key != "API_KEY" {
				t.Fatalf("unexpected refs: %+v", refs)
			}
			return map[string]string{"API_KEY": "resolved-secret"}, nil
		},
		func(_ string, account string, secret []byte) error {
			stored[account] = string(secret)
			return nil
		},
	)
	if err != nil || len(synced) != 1 || synced[0] != "API_KEY" || len(stored) != 1 {
		t.Fatalf("valid sync: synced=%v stored=%v err=%v", synced, stored, err)
	}

	// Propagates resolver and keychain errors.
	if _, err := s2.syncOpToKeychainWith(ctx, nil,
		func(context.Context, []opRefEntry, *string) (map[string]string, error) {
			return nil, errors.New("op failed")
		},
		func(string, string, []byte) error { return nil },
	); err == nil {
		t.Fatal("expected resolver error")
	}
	if _, err := s2.syncOpToKeychainWith(ctx, nil,
		func(context.Context, []opRefEntry, *string) (map[string]string, error) {
			return map[string]string{"API_KEY": "v"}, nil
		},
		func(string, string, []byte) error { return errors.New("keychain locked") },
	); err == nil {
		t.Fatal("expected keychain store error")
	}

	// Invalid key name or invalid op:// reference rejected.
	badKey := &SecretsStore{Values: map[string]string{"bad-key": "op://Vault/Item/field"}}
	if _, err := badKey.validatedOpRefs(); err == nil {
		t.Fatal("expected error for invalid secret key name")
	}
	badRef := &SecretsStore{Values: map[string]string{"API_KEY": "op://"}}
	if _, err := badRef.validatedOpRefs(); err == nil {
		t.Fatal("expected error for malformed op:// ref")
	}
}

func TestApplyMigrationStepFromV3ToV6(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v3.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// Seed a minimal v3 schema including legacy agent_runtime and pre-v6 notifications.
	seedSQL := `
		PRAGMA user_version = 3;
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		CREATE TABLE one_shots (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL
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
			agent_id TEXT,
			external_id TEXT,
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
		VALUES ('ops', 'paused', 0, '2026-01-01T00:00:00Z');
		INSERT INTO questions (id, status, body, external_id, created_at)
		VALUES ('q1', 'pending', 'ship?', 'ext-q1', '2026-01-01T00:00:00Z');
		INSERT INTO notifications (id, agent_id, external_id, created_at)
		VALUES ('n1', 'ops', 'ext-1', '2026-01-01T00:00:00Z');
	`
	if _, err := raw.ExecContext(ctx, seedSQL); err != nil {
		t.Fatalf("seed v3 schema: %v", err)
	}
	for ver := int64(3); ver < schemaVersion; ver++ {
		if err := applyMigrationStep(ctx, raw, ver); err != nil {
			t.Fatalf("applyMigrationStep(%d): %v", ver, err)
		}
	}
	var state string
	if err := raw.QueryRowContext(ctx, "SELECT schedule_state FROM schedule_runtime WHERE agent_id = 'ops' AND routine_id = ''").Scan(&state); err != nil || state != "paused" {
		t.Fatalf("expected migrated agent_runtime row in schedule_runtime, got %q err=%v", state, err)
	}
	var delivery string
	if err := raw.QueryRowContext(ctx, "SELECT delivery_status FROM notifications WHERE id = 'n1'").Scan(&delivery); err != nil || delivery != "delivered" {
		t.Fatalf("expected backfilled delivered status for notification with external_id, got %q err=%v", delivery, err)
	}
	var qDelivery string
	if err := raw.QueryRowContext(ctx, "SELECT delivery_status FROM questions WHERE id = 'q1'").Scan(&qDelivery); err != nil || qDelivery != "delivered" {
		t.Fatalf("expected backfilled delivered status for question with external_id, got %q err=%v", qDelivery, err)
	}
	_ = raw.Close()
}

func TestNormalizeDaemonSearchPathMiseShims(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// resolveMiseDataDir precedence: MISE_DATA_DIR > XDG_DATA_HOME/mise > home/.local/share/mise.
	if got := resolveMiseDataDir("/h", func(k string) (string, bool) {
		if k == "MISE_DATA_DIR" {
			return "/custom/mise", true
		}
		return "", false
	}); got != "/custom/mise" {
		t.Fatalf("MISE_DATA_DIR = %q", got)
	}
	if got := resolveMiseDataDir("/h", func(k string) (string, bool) {
		if k == "XDG_DATA_HOME" {
			return "/xdg/data", true
		}
		return "", false
	}); got != "/xdg/data/mise" {
		t.Fatalf("XDG_DATA_HOME = %q", got)
	}
	if got := resolveMiseDataDir("/h", func(string) (string, bool) { return "", false }); got != "/h/.local/share/mise" {
		t.Fatalf("default mise data dir = %q", got)
	}
	if got := resolveMiseDataDir("", func(string) (string, bool) { return "", false }); got != "" {
		t.Fatalf("empty home mise data dir = %q", got)
	}

	miseData := filepath.Join(tmp, "mise")
	shims := filepath.Join(miseData, "shims")
	nodeInst := filepath.Join(miseData, "installs", "node", "24.15.0", "bin")
	goInst := filepath.Join(miseData, "installs", "go", "1.27.3", "bin")
	kache := filepath.Join(tmp, "kache")
	localBin := filepath.Join(tmp, "local-bin")
	for _, d := range []string{shims, nodeInst, goInst, kache, localBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// 1. Activated interactive shell: multiple mise/installs/* collapsed to single mise/shims at first mise position.
	rawActivated := strings.Join([]string{kache, nodeInst, goInst, localBin, "/usr/bin", "/bin", localBin}, ":")
	gotActivated := normalizeDaemonSearchPathWith(rawActivated, miseData)
	wantActivated := strings.Join([]string{kache, shims, localBin, "/usr/bin", "/bin"}, ":")
	if gotActivated != wantActivated {
		t.Fatalf("activated PATH:\n got  %s\n want %s", gotActivated, wantActivated)
	}

	// 2. Shell already containing shims keeps its slot and drops stray installs.
	rawShimmed := strings.Join([]string{kache, shims, goInst, "/usr/bin"}, ":")
	gotShimmed := normalizeDaemonSearchPathWith(rawShimmed, miseData)
	wantShimmed := strings.Join([]string{kache, shims, "/usr/bin"}, ":")
	if gotShimmed != wantShimmed {
		t.Fatalf("already-shimmed PATH:\n got  %s\n want %s", gotShimmed, wantShimmed)
	}

	// 3. Minimal PATH without mise entries inserts shims ahead of system bins while preserving custom overrides before it.
	rawMinimal := strings.Join([]string{kache, "/usr/bin", "/bin"}, ":")
	gotMinimal := normalizeDaemonSearchPathWith(rawMinimal, miseData)
	wantMinimal := strings.Join([]string{kache, shims, "/usr/bin", "/bin"}, ":")
	if gotMinimal != wantMinimal {
		t.Fatalf("minimal PATH:\n got  %s\n want %s", gotMinimal, wantMinimal)
	}

	// 4. Custom-only PATH without system bins appends shims after custom dir so custom tools are not shadowed.
	gotCustom := normalizeDaemonSearchPathWith(kache, miseData)
	wantCustom := strings.Join([]string{kache, shims}, ":")
	if gotCustom != wantCustom {
		t.Fatalf("custom-only PATH:\n got  %s\n want %s", gotCustom, wantCustom)
	}

	// 5. Absent mise shims directory leaves PATH unchanged (deduplicated).
	gotNoMise := normalizeDaemonSearchPathWith(rawActivated, filepath.Join(tmp, "no-mise"))
	if strings.Contains(gotNoMise, "no-mise") || !strings.Contains(gotNoMise, nodeInst) {
		t.Fatalf("absent mise should preserve entries, got %s", gotNoMise)
	}
	if gotEmptyData := normalizeDaemonSearchPathWith(kache, ""); gotEmptyData != kache {
		t.Fatalf("empty miseDataDir = %q, want %q", gotEmptyData, kache)
	}

	// 6. World-writable shims directory is rejected.
	unsafeMise := filepath.Join(tmp, "unsafe-mise")
	unsafeShims := filepath.Join(unsafeMise, "shims")
	if err := os.MkdirAll(unsafeShims, 0o755); err != nil {
		t.Fatalf("mkdir unsafe shims: %v", err)
	}
	if err := os.Chmod(unsafeShims, 0o777); err != nil {
		t.Fatalf("chmod unsafe shims: %v", err)
	}
	if gotUnsafe := normalizeDaemonSearchPathWith("/usr/bin", unsafeMise); strings.Contains(gotUnsafe, unsafeShims) {
		t.Fatalf("world-writable shims must not be injected: %s", gotUnsafe)
	}
}

func TestMemoryLoadSharedContextPreservesRecentEntries(t *testing.T) {
	t.Parallel()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatalf("OpenInMemoryDB: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	ms := NewMemoryStore(t.TempDir(), db)

	var bigLT strings.Builder
	bigLT.WriteString("# Long-term Memory\nCurated rule: always run tests.\n\n")
	for range 90 {
		bigLT.WriteString("- 2026-10-01 00:00 UTC — historical padding line for shared memory truncation test\n")
	}
	bigLT.WriteString("- 2026-12-13 21:00 UTC — LATEST_SHARED_FACT\n")
	if err := ms.Write(ctx, fleet.LongTermMemoryPath(), bigLT.String(), nil); err != nil {
		t.Fatalf("Write big MEMORY.md: %v", err)
	}
	todayRel, err := fleet.DailyMemoryPath(time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		t.Fatalf("DailyMemoryPath: %v", err)
	}
	bigDaily := strings.Repeat("- 2026-12-13 01:00 UTC — early daily padding entry\n", 90) + "- 2026-12-13 23:59 UTC — LATEST_DAILY_FACT\n"
	if err := ms.Write(ctx, todayRel, bigDaily, nil); err != nil {
		t.Fatalf("Write big daily: %v", err)
	}
	sharedCtx, err := ms.LoadSharedContext()
	if err != nil {
		t.Fatalf("LoadSharedContext: %v", err)
	}
	for _, want := range []string{"Curated rule: always run tests.", "LATEST_SHARED_FACT", "LATEST_DAILY_FACT"} {
		if !strings.Contains(sharedCtx, want) {
			t.Fatalf("LoadSharedContext missing %q:\n%s", want, sharedCtx)
		}
	}
}

func TestOutboxPendingMessagesAndUnstartedQueuedRecovery(t *testing.T) {
	t.Parallel()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatalf("OpenInMemoryDB: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	// Unstarted queued session (pgid=NULL, started_at=NULL) survives RecoverInterruptedSessions for replay.
	queuedID := fleet.NewSessionID()
	snap := fleet.ExecutionSnapshot{
		Harness: fleet.HarnessScript, WorkspacePolicy: fleet.WorkspaceReadonly,
		Delivery: fleet.DeliveryReport, Permissions: fleet.PermissionReadOnly,
		Notify: fleet.NotifyQuiet, Guardrails: fleet.DefaultGuardrails(),
	}
	if _, err := db.InsertSession(ctx, NewSession{
		ID: queuedID, AgentID: "ops", Trigger: fleet.TriggerManual,
		Snapshot: snap, Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "queued work", LogPath: "/tmp/q.log",
	}); err != nil {
		t.Fatalf("InsertSession queued: %v", err)
	}
	startedID := fleet.NewSessionID()
	if _, err := db.InsertSession(ctx, NewSession{
		ID: startedID, AgentID: "ops", Trigger: fleet.TriggerManual,
		Snapshot: snap, Workdir: "/tmp", WorkspaceMode: fleet.ResolvedReadonly, Prompt: "running work", LogPath: "/tmp/r.log",
	}); err != nil {
		t.Fatalf("InsertSession running: %v", err)
	}
	if _, err := db.MarkSessionRunning(ctx, startedID, "/tmp", nil, fleet.ResolvedReadonly); err != nil {
		t.Fatalf("MarkSessionRunning: %v", err)
	}

	recovered, err := db.RecoverInterruptedSessions(ctx)
	if err != nil || len(recovered) != 1 || recovered[0].SessionID != startedID {
		t.Fatalf("expected only started session interrupted, got %+v err=%v", recovered, err)
	}
	unstarted, err := db.ListUnstartedQueuedSessions(ctx)
	if err != nil || len(unstarted) != 1 || unstarted[0].ID != queuedID {
		t.Fatalf("expected unstarted queued session preserved, got %+v err=%v", unstarted, err)
	}

	// EnqueueSessionReply atomically clears reply_channel and avoids duplicates.
	ch := "telegram"
	if err := db.SetSessionReplyChannel(ctx, startedID, &ch); err != nil {
		t.Fatalf("SetSessionReplyChannel: %v", err)
	}
	nowTS := fleet.Now()
	reply, ok, err := db.EnqueueSessionReply(ctx, startedID, "ops", "telegram", "all green", fleet.DeliveryPending, &nowTS)
	if err != nil || !ok || reply.Body != "all green" {
		t.Fatalf("EnqueueSessionReply 1 = %+v ok=%v err=%v", reply, ok, err)
	}
	if _, ok2, err := db.EnqueueSessionReply(ctx, startedID, "ops", "telegram", "dup", fleet.DeliveryPending, &nowTS); err != nil || ok2 {
		t.Fatalf("expected second EnqueueSessionReply to be a no-op, ok=%v err=%v", ok2, err)
	}
	dueReplies, err := db.ListDueOutboundReplies(ctx, fleet.NewTimestamp(time.Now().UTC().Add(time.Second)), 10)
	if err != nil || len(dueReplies) != 1 || dueReplies[0].ID != reply.ID {
		t.Fatalf("ListDueOutboundReplies = %+v err=%v", dueReplies, err)
	}
	if listed, err := db.ListOutboundRepliesForSession(ctx, startedID); err != nil || len(listed) != 1 {
		t.Fatalf("ListOutboundRepliesForSession = %+v err=%v", listed, err)
	}

	// Pending inbound messages claim in FIFO order and clear atomically.
	if _, err := db.EnqueuePendingMessage(ctx, "ops", "first", &ch); err != nil {
		t.Fatalf("EnqueuePendingMessage 1: %v", err)
	}
	if _, err := db.EnqueuePendingMessage(ctx, "ops", "second", nil); err != nil {
		t.Fatalf("EnqueuePendingMessage 2: %v", err)
	}
	agents, err := db.ListAgentsWithPendingMessages(ctx)
	if err != nil || len(agents) != 1 || agents[0] != "ops" {
		t.Fatalf("ListAgentsWithPendingMessages = %+v err=%v", agents, err)
	}
	claimed, err := db.ClaimPendingMessages(ctx, "ops")
	if err != nil || len(claimed) != 2 || claimed[0].Body != "first" || claimed[1].Body != "second" {
		t.Fatalf("ClaimPendingMessages = %+v err=%v", claimed, err)
	}
	if again, err := db.ClaimPendingMessages(ctx, "ops"); err != nil || len(again) != 0 {
		t.Fatalf("expected empty second claim, got %+v err=%v", again, err)
	}
}
