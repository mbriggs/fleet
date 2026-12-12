package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func TestLoadVerifiedWorktreeEnvTamperRejection(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	primary := filepath.Join(tmp, "repo")
	gitdir := filepath.Join(primary, ".git", "worktrees", "lane-0")
	worktree := filepath.Join(tmp, "lane-0")
	if err := os.MkdirAll(gitdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing trusted gitdir copy fails closed.
	if err := os.WriteFile(filepath.Join(worktree, "worktree.env"), []byte("PORT=3101\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadVerifiedWorktreeEnv(worktree, &primary); err == nil {
		t.Fatalf("expected failure when trusted gitdir copy is missing")
	}

	// Matching trusted copy succeeds.
	if err := os.WriteFile(filepath.Join(gitdir, "worktree.env"), []byte("PORT=3101\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := LoadVerifiedWorktreeEnv(worktree, &primary)
	if err != nil || env["PORT"] != "3101" {
		t.Fatalf("expected PORT=3101, got %v err=%v", env, err)
	}

	// Tampered worktree copy fails closed.
	if err := os.WriteFile(filepath.Join(worktree, "worktree.env"), []byte("PORT=9999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadVerifiedWorktreeEnv(worktree, &primary); err == nil {
		t.Fatalf("expected failure on tampered worktree.env")
	}

	// Tampered .git pointing outside primary/.git/worktrees fails closed even when contents match.
	evilGitdir := filepath.Join(tmp, "evil-gitdir")
	if err := os.MkdirAll(evilGitdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilGitdir, "worktree.env"), []byte("PORT=9999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+evilGitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadVerifiedWorktreeEnv(worktree, &primary); err == nil {
		t.Fatalf("expected failure on escaped gitdir")
	}
}

func TestParseEnvFileAndDangerousKeyRejection(t *testing.T) {
	t.Parallel()
	env := ParseEnvFile(
		"# comment\n" +
			"export PORT='3101'\n" +
			"SINGLE='it'\\''s ok'\n" +
			"DOUBLE=\"a \\\"b\\\" \\\\c\"\n" +
			"PLAIN=value\n" +
			"BAD-KEY=ignored\n" +
			"LD_PRELOAD=/tmp/evil.so\n" +
			"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib\n" +
			"BASH_ENV=/tmp/evil.sh\n" +
			"NOEQUALS\n",
	)
	if env["PORT"] != "3101" || env["SINGLE"] != "it's ok" || env["DOUBLE"] != `a "b" \c` || env["PLAIN"] != "value" {
		t.Fatalf("unexpected parsed env: %+v", env)
	}
	for _, bad := range []string{"BAD-KEY", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "BASH_ENV"} {
		if _, exists := env[bad]; exists {
			t.Fatalf("dangerous or invalid key %q leaked into env", bad)
		}
	}
}

func TestMainRepoLockEvictionAndLaneCancel(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	mgr := NewManager()

	// Main lock blocks a second caller and unblocks cleanly on cancel; evicts entry when released.
	repo := tmp
	lease1, err := mgr.Acquire(context.Background(), AcquireRequest{
		Repo:            &repo,
		FallbackWorkdir: tmp,
		Policy:          fleet.WorkspaceMain,
		Delivery:        fleet.DeliveryMain,
	})
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	if _, err := mgr.Acquire(ctx2, AcquireRequest{
		Repo:            &repo,
		FallbackWorkdir: tmp,
		Policy:          fleet.WorkspaceMain,
		Delivery:        fleet.DeliveryMain,
	}); !fleet.IsKind(err, fleet.ErrCancelled) {
		t.Fatalf("expected cancelled waiting for repo lock, got %v", err)
	}
	lease1.Release()

	mgr.mu.Lock()
	remaining := len(mgr.repoLocks)
	mgr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected repoLocks map to evict released entry, still has %d", remaining)
	}

	// Lane retry on exit 75 exits promptly on context cancellation.
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(binDir, "worktree")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 75\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctxLane, cancelLane := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelLane()
	_, err = mgr.Acquire(ctxLane, AcquireRequest{
		Repo:            &repo,
		FallbackWorkdir: tmp,
		Policy:          fleet.WorkspaceLane,
		Delivery:        fleet.DeliveryPR,
		BranchName:      "test-lane",
		LaneWaitTimeout: 30 * time.Second,
	})
	if !fleet.IsKind(err, fleet.ErrCancelled) {
		t.Fatalf("expected cancelled on exit 75 lane wait, got %v", err)
	}
}
