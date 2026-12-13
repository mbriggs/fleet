package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if err := mem.Write(ctx, rel, "# Notes\nHello\n"); err != nil {
		t.Fatalf("MemoryStore.Write: %v", err)
	}
	got, err := mem.Read(rel)
	if err != nil || !strings.Contains(got, "Hello") {
		t.Fatalf("MemoryStore.Read = %q, %v", got, err)
	}
	if err := mem.Write(ctx, rel, strings.Repeat("x", MaxMemoryFileBytes+1)); err == nil {
		t.Fatal("expected error for oversized memory write")
	}

	// AgentStore.SaveRoutineSource validates agent existence, frontmatter, and name match.
	agentsDir := filepath.Join(tmp, "agents")
	agents := NewAgentStore(agentsDir)
	aid, _ := fleet.ParseAgentID("ops")
	rid, _ := fleet.ParseRoutineID("patrol")
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: patrol\n---\nhi\n"); err == nil {
		t.Fatal("expected error saving routine for missing agent")
	}
	agentDef := fleet.BuildTemplateAgent(aid, fleet.TemplateOps, fleet.HarnessScript, nil, nil, agentsDir)
	if _, err := agents.Create(agentDef); err != nil {
		t.Fatalf("Create agent: %v", err)
	}
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: other\n---\nhi\n"); err == nil {
		t.Fatal("expected error on mismatched routine frontmatter name")
	}
	if _, err := agents.SaveRoutineSource(aid, rid, "---\nname: patrol\ndescription: Check\n---\nRun check\n"); err != nil {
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
	if _, err := db.AddArtifact(ctx, sid, aid, "pr", "PR #1", "https://example.com/1"); err != nil {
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
	_ = raw.Close()
}
