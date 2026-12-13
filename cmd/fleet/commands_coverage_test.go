package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

func TestBuildTelegramClientAndInstallFileOps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	secPath := filepath.Join(tmp, "secrets.toml")

	// Disabled returns nil immediately.
	cfg := fleet.DefaultConfig()
	if got := buildTelegramClient(ctx, cfg, secPath); got != nil {
		t.Fatal("expected nil client when telegram disabled")
	}

	// Enabled without secrets returns nil.
	cfg.Telegram.Enabled = true
	if got := buildTelegramClient(ctx, cfg, secPath); got != nil {
		t.Fatal("expected nil client when token secret missing")
	}

	// Enabled with valid token + AllowedUserID returns client.
	_ = os.WriteFile(secPath, []byte("TELEGRAM_BOT_TOKEN = \"123456:ABCDEF_valid_token\"\nTG_UID = \"42\"\nBAD_UID = \"nope\"\n"), 0o600)
	uid := int64(42)
	cfg.Telegram.AllowedUserID = &uid
	if got := buildTelegramClient(ctx, cfg, secPath); got == nil {
		t.Fatal("expected valid Telegram client with AllowedUserID")
	}

	// UserIDSecret path: valid numeric ID succeeds, non-numeric fails, missing both fails.
	cfg.Telegram.AllowedUserID = nil
	uidKey := "TG_UID"
	cfg.Telegram.UserIDSecret = &uidKey
	if got := buildTelegramClient(ctx, cfg, secPath); got == nil {
		t.Fatal("expected valid Telegram client via UserIDSecret")
	}
	badKey := "BAD_UID"
	cfg.Telegram.UserIDSecret = &badKey
	if got := buildTelegramClient(ctx, cfg, secPath); got != nil {
		t.Fatal("expected nil client on non-numeric UserIDSecret")
	}
	cfg.Telegram.UserIDSecret = nil
	if got := buildTelegramClient(ctx, cfg, secPath); got != nil {
		t.Fatal("expected nil client when neither AllowedUserID nor UserIDSecret is set")
	}

	// Invalid API base URL fails client initialization cleanly.
	cfg.Telegram.AllowedUserID = &uid
	badURL := "http://insecure.example.com"
	cfg.Telegram.APIBaseURL = &badURL
	if got := buildTelegramClient(ctx, cfg, secPath); got != nil {
		t.Fatal("expected nil client for non-HTTPS non-loopback APIBaseURL")
	}

	// installBinary and removeBinaryAndData (keep + purge) inside isolated fake home.
	fakeHome := filepath.Join(tmp, "home")
	fleetHome := filepath.Join(fakeHome, ".local", "share", "fleet")
	_ = os.MkdirAll(fleetHome, 0o700)
	_ = os.WriteFile(filepath.Join(fleetHome, "config.toml"), []byte(""), 0o600)
	paths := fleet.PathsFromRoot(fleetHome, 7420)

	binDest, err := installBinary(fakeHome)
	if err != nil {
		t.Fatalf("installBinary: %v", err)
	}
	if _, err := os.Stat(binDest); err != nil {
		t.Fatalf("expected installed binary at %s: %v", binDest, err)
	}
	if err := removeBinaryAndData(fakeHome, paths, uninstallKeepData); err != nil {
		t.Fatalf("removeBinaryAndData keep: %v", err)
	}
	if _, err := os.Stat(fleetHome); err != nil {
		t.Fatalf("expected fleetHome preserved when keep: %v", err)
	}
	if err := removeBinaryAndData(fakeHome, paths, uninstallPurgeData); err != nil {
		t.Fatalf("removeBinaryAndData purge: %v", err)
	}
	if _, err := os.Stat(fleetHome); !os.IsNotExist(err) {
		t.Fatalf("expected fleetHome deleted on purge, stat err=%v", err)
	}

	// formatTelegramHealth states.
	for _, st := range []fleet.TelegramHealthState{
		{State: fleet.TelegramDisabled},
		{State: fleet.TelegramConnected, FailedDeliveries: 0},
		{State: fleet.TelegramConnected, FailedDeliveries: 2},
		{State: fleet.TelegramDegraded, FailedDeliveries: 1, LastError: "502"},
		{State: fleet.TelegramHealthKind("other")},
	} {
		if formatTelegramHealth(st) == "" {
			t.Fatalf("empty formatTelegramHealth for %+v", st)
		}
	}
}

func TestE2ECLIStatusDoctorRoutinesSecretsAndAttachErrors(t *testing.T) {
	h := startLiveTestHarness(t)

	runOK := func(args ...string) {
		t.Helper()
		code, err := executeArgs(args, h.paths)
		if err != nil || code != 0 {
			t.Fatalf("fleet %v failed: code=%d err=%v", args, code, err)
		}
	}

	// Status human & JSON, doctor human/verbose/json.
	runOK("status")
	runOK("status", "--json")
	runOK("doctor", "--json")
	runOK("doctor", "--verbose")

	// Disconnected daemon reported as failing check item in runDoctor (no error returned).
	deadPaths := fleet.PathsFromRoot(t.TempDir(), 0)
	items, err := runDoctor(context.Background(), deadPaths, doctorSummary)
	if err != nil {
		t.Fatalf("runDoctor disconnected: %v", err)
	}
	foundDown := false
	for _, it := range items {
		if it.Name == "daemon" && !it.OK {
			foundDown = true
		}
	}
	if !foundDown {
		t.Fatalf("expected failing daemon check in %+v", items)
	}

	// Secrets CLI set/list/delete (present & absent).
	runOK("secret", "set", "MY_TEST_KEY", "secret-val")
	runOK("secret", "list")
	runOK("secret", "delete", "MY_TEST_KEY")
	runOK("secret", "delete", "NON_EXISTENT_KEY")
	if code, err := executeArgs([]string{"secret", "set", "MY_TEST_KEY"}, h.paths); err == nil || code == 0 {
		t.Fatal("expected error when secret set omits value without --stdin")
	}

	// Routine list across agents, filtered, and JSON.
	runOK("agent", "init", "ops", "--template", "ops", "--harness", "script")
	runOK("routine", "init", "ops:patrol", "--template", "patrol")
	runOK("routine", "list", "ops")
	runOK("routine", "list", "ops", "--json")
	runOK("routine", "list", "--all")
	runOK("routine", "list", "--all", "--json")

	// Attach invocation builder validates native session ID, workdir, direct & --rex modes.
	workDir := t.TempDir()
	validNative := "sess-abc-123"
	badNative := "bad id\n"
	if _, _, _, err := buildAttachInvocation(api.SessionDetailResponse{}, attachDirect); err == nil {
		t.Fatal("expected error for missing native session ID")
	}
	if _, _, _, err := buildAttachInvocation(api.SessionDetailResponse{
		Session: api.SessionSummaryDTO{NativeSessionID: &badNative, Workdir: workDir, Harness: fleet.HarnessClaude},
	}, attachDirect); err == nil {
		t.Fatal("expected error for invalid native session ID")
	}
	if _, _, _, err := buildAttachInvocation(api.SessionDetailResponse{
		Session: api.SessionSummaryDTO{NativeSessionID: &validNative, Workdir: filepath.Join(workDir, "missing"), Harness: fleet.HarnessClaude},
	}, attachDirect); err == nil {
		t.Fatal("expected error for missing workdir")
	}
	if prog, _, dir, err := buildAttachInvocation(api.SessionDetailResponse{
		Session: api.SessionSummaryDTO{NativeSessionID: &validNative, Workdir: workDir, Harness: fleet.HarnessClaude},
	}, attachDirect); err != nil || prog != "claude" || dir == "" {
		t.Fatalf("direct attach = %q %q %v", prog, dir, err)
	}
	if prog, args, _, err := buildAttachInvocation(api.SessionDetailResponse{
		Session: api.SessionSummaryDTO{NativeSessionID: &validNative, Workdir: workDir, Harness: fleet.HarnessClaude},
	}, attachInRex); err != nil || prog != "rex" || len(args) < 4 {
		t.Fatalf("rex attach = %q %v %v", prog, args, err)
	}

	// Attach CLI fails cleanly when a session has no native session ID.
	runOK("run", "ops", "--wait")
	sessList, err := h.daemon.ListSessions(context.Background(), fleet.OperatorCaller(), nil, 5)
	if err != nil || len(sessList) == 0 {
		t.Fatalf("ListSessions: %v %v", len(sessList), err)
	}
	if code, err := executeArgs([]string{"attach", sessList[0].ID.String()}, h.paths); err == nil || code == 0 || !strings.Contains(err.Error(), "native") {
		t.Fatalf("expected missing native session ID error from attach, got code=%d err=%v", code, err)
	}
}
