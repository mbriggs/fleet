package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
)

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.CommandContext(context.Background(), "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Fleet Test",
		"GIT_AUTHOR_EMAIL=test@fleet.local",
		"GIT_COMMITTER_NAME=Fleet Test",
		"GIT_COMMITTER_EMAIL=test@fleet.local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func setupTestGitRepoWithWorktreeScript(t *testing.T) (primaryRepo, laneDir string) {
	t.Helper()
	tmp := t.TempDir()
	primaryRepo = filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(primaryRepo, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGitCmd(t, primaryRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(primaryRepo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitCmd(t, primaryRepo, "add", "README.md")
	runGitCmd(t, primaryRepo, "commit", "-m", "initial")

	laneDir = filepath.Join(tmp, "lanes", "lane-1")
	script := `#!/bin/sh
set -eu
cmd="${1:-}"
shift || true
case "$cmd" in
  next)
    branch="${1:-lane-1}"
    mkdir -p "` + filepath.Dir(laneDir) + `"
    git worktree add -b "$branch" "` + laneDir + `" main >/dev/null 2>&1
    gitdir="$(cat "` + laneDir + `/.git" | sed 's/^gitdir: //')"
    printf 'LANE_PORT=4001\n' > "` + laneDir + `/worktree.env"
    printf 'LANE_PORT=4001\n' > "$gitdir/worktree.env"
    printf '%s\n' "` + laneDir + `"
    ;;
  teardown)
    branch="${1:-}"
    if [ "$branch" = "--prune-merged" ]; then
      exit 0
    fi
    git worktree remove --force "` + laneDir + `" >/dev/null 2>&1 || true
    git branch -D "$branch" >/dev/null 2>&1 || true
    ;;
esac
`
	scriptPath := filepath.Join(primaryRepo, "bin", "worktree")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write worktree script: %v", err)
	}
	return primaryRepo, laneDir
}

func TestParseLaneDirAndGitLaneLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// parseLaneDir edge cases.
	if _, err := parseLaneDir("   \n\n"); err == nil {
		t.Fatal("expected error for empty stdout")
	}
	if _, err := parseLaneDir("relative/path"); err == nil {
		t.Fatal("expected error for relative path")
	}
	if _, err := parseLaneDir("/"); err == nil {
		t.Fatal("expected error for root path")
	}
	if _, err := parseLaneDir(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("expected error for missing directory")
	}
	notDir := filepath.Join(t.TempDir(), "file.txt")
	_ = os.WriteFile(notDir, []byte("x"), 0o600)
	if _, err := parseLaneDir(notDir); err == nil {
		t.Fatal("expected error for regular file path")
	}
	validDir := t.TempDir()
	if got, err := parseLaneDir("log line\n" + validDir + "\n"); err != nil || got != validDir {
		t.Fatalf("parseLaneDir valid = %q, %v", got, err)
	}

	// Real git repo + lane acquire + verified worktree.env + Resume + TeardownLaneIfUnchanged.
	primaryRepo, laneDir := setupTestGitRepoWithWorktreeScript(t)
	mgr := NewManager()

	lease, err := mgr.Acquire(ctx, AcquireRequest{
		Repo:            &primaryRepo,
		FallbackWorkdir: primaryRepo,
		Policy:          fleet.WorkspaceLane,
		Delivery:        fleet.DeliveryPR,
		BranchName:      "fleet-test-1",
		LaneWaitTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Acquire lane: %v", err)
	}
	if lease.Workdir != laneDir || lease.Env["LANE_PORT"] != "4001" {
		t.Fatalf("unexpected lane lease: workdir=%s env=%v", lease.Workdir, lease.Env)
	}
	lease.Release()

	// Resume existing lane preserves env; Resume main locks primary repo.
	branch := "fleet-test-1"
	resumed, err := mgr.Resume(ctx, ResumeRequest{
		Workdir:         laneDir,
		PrimaryRepo:     &primaryRepo,
		LaneBranch:      &branch,
		FallbackBranch:  "fallback",
		Mode:            fleet.ResolvedLane,
		LaneWaitTimeout: 5 * time.Second,
	})
	if err != nil || resumed.Env["LANE_PORT"] != "4001" || resumed.WorkdirRecreated {
		t.Fatalf("Resume existing lane: %+v err=%v", resumed, err)
	}
	resumed.Release()

	mainLease, err := mgr.Resume(ctx, ResumeRequest{
		Workdir:     primaryRepo,
		PrimaryRepo: &primaryRepo,
		Mode:        fleet.ResolvedMain,
	})
	if err != nil {
		t.Fatalf("Resume main: %v", err)
	}
	mainLease.Release()

	// Dirty lane is NOT torn down.
	dirtyFile := filepath.Join(laneDir, "dirty.txt")
	if err := os.WriteFile(dirtyFile, []byte("wip\n"), 0o600); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	removed, err := mgr.TeardownLaneIfUnchanged(ctx, primaryRepo, laneDir, branch, nil)
	if err != nil || removed {
		t.Fatalf("dirty lane must not be torn down: removed=%v err=%v", removed, err)
	}

	// Lane with a commit ahead of main is NOT torn down.
	runGitCmd(t, laneDir, "add", "dirty.txt")
	runGitCmd(t, laneDir, "commit", "-m", "work")
	ahead, ok := commitsAheadOfDefaultBranch(ctx, laneDir, nil)
	if !ok || ahead != 1 {
		t.Fatalf("expected 1 commit ahead of main, got ahead=%d ok=%v", ahead, ok)
	}
	removed, err = mgr.TeardownLaneIfUnchanged(ctx, primaryRepo, laneDir, branch, nil)
	if err != nil || removed {
		t.Fatalf("committed lane must not be torn down: removed=%v err=%v", removed, err)
	}

	// Reset lane back to main -> TeardownLaneIfUnchanged tears it down cleanly.
	runGitCmd(t, laneDir, "reset", "--hard", "main")
	removed, err = mgr.TeardownLaneIfUnchanged(ctx, primaryRepo, laneDir, branch, nil)
	if err != nil || !removed {
		t.Fatalf("clean unchanged lane should be torn down: removed=%v err=%v", removed, err)
	}
	// Calling teardown on already-removed lane returns (false, nil).
	if removed2, err := mgr.TeardownLaneIfUnchanged(ctx, primaryRepo, laneDir, branch, nil); err != nil || removed2 {
		t.Fatalf("absent lane teardown = %v, %v", removed2, err)
	}

	// Resume pruned lane recreates it automatically.
	recreated, err := mgr.Resume(ctx, ResumeRequest{
		Workdir:         laneDir,
		PrimaryRepo:     &primaryRepo,
		LaneBranch:      &branch,
		FallbackBranch:  "fallback",
		Mode:            fleet.ResolvedLane,
		LaneWaitTimeout: 5 * time.Second,
	})
	if err != nil || !recreated.WorkdirRecreated || !strings.HasSuffix(recreated.Workdir, "lane-1") {
		t.Fatalf("expected recreated lane on Resume, got %+v err=%v", recreated, err)
	}
	recreated.Release()

	// Resume missing non-lane workdir fails cleanly.
	if _, err := mgr.Resume(ctx, ResumeRequest{
		Workdir: filepath.Join(t.TempDir(), "gone"),
		Mode:    fleet.ResolvedReadonly,
	}); err == nil {
		t.Fatal("expected error resuming missing non-lane workdir")
	}
}
