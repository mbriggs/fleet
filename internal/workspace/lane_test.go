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

func setupWorktreeLifecycleRepo(t *testing.T, scriptBody string) string {
	t.Helper()
	tmp := t.TempDir()
	primaryRepo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(primaryRepo, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGitCmd(t, primaryRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(primaryRepo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitCmd(t, primaryRepo, "add", "README.md")
	runGitCmd(t, primaryRepo, "commit", "-m", "initial")

	scriptPath := filepath.Join(primaryRepo, "bin", "worktree")
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write worktree script: %v", err)
	}
	return primaryRepo
}

func TestFailedProvisionCleansUpPartialLaneAndPreservesPreexisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Simulates real bin/worktree: next creates .claude/worktrees/<branch> and registers lane 0
	// before failing in lane_provision; teardown requires --discard when untracked files exist.
	script := `#!/bin/sh
set -eu
top=$(cd "$(dirname "$0")/.." && pwd -P)
cmd="${1:-}"
shift || true
case "$cmd" in
  next)
    branch="${1:?}"
    wt="$top/.claude/worktrees/$branch"
    if git -C "$top" show-ref -q --verify "refs/heads/$branch"; then
      echo "bin/worktree: a branch $branch exists already" >&2
      exit 1
    fi
    if [ -e "$wt" ]; then
      echo "bin/worktree: $wt exists already" >&2
      exit 1
    fi
    mkdir -p "$top/.claude/worktrees" "$top/tmp/worktrees"
    git -C "$top" worktree add -q -b "$branch" "$wt" main
    printf '%s\n' "$wt" > "$top/tmp/worktrees/0"
    printf 'secret\n' > "$wt/untracked-provision-artifact"
    if [ "$branch" = "fleet-gs-busy" ] && [ ! -f "$top/tmp/busy-once" ]; then
      : > "$top/tmp/busy-once"
      echo "bin/worktree: $wt exists, but setting up its lane failed (exit 75; above). Fix the cause, then run bin/worktree setup there." >&2
      exit 1
    fi
    if [ "$branch" = "fleet-gs-busy" ]; then
      gitdir=$(sed 's/^gitdir: //' "$wt/.git")
      printf 'PORT=3100\n' > "$wt/worktree.env"
      printf 'PORT=3100\n' > "$gitdir/worktree.env"
      printf '%s\n' "$wt"
      exit 0
    fi
    echo "LLVM ERROR: IO failure on output stream: No space left on device" >&2
    echo "bin/worktree: lane_provision 0 failed (exit 1); worktree.env not written" >&2
    echo "bin/worktree: $wt exists, but setting up its lane failed (exit 1; above)." >&2
    exit 1
    ;;
  teardown)
    branch="${1:?}"
    discard="${2:-}"
    wt="$top/.claude/worktrees/$branch"
    if [ "$discard" != "--discard" ] && [ -n "$(git -C "$wt" status --porcelain)" ]; then
      echo "bin/worktree: $wt has uncommitted changes" >&2
      exit 1
    fi
    git -C "$top" worktree remove --force "$wt"
    git -C "$top" branch -q -D "$branch"
    rm -f "$top/tmp/worktrees/0"
    ;;
esac
`
	primaryRepo := setupWorktreeLifecycleRepo(t, script)
	mgr := NewManager()
	mgr.retryInterval = 20 * time.Millisecond

	// 1. Failed lane_provision returns the original error and removes the leaked worktree, branch, and lane slot.
	_, err := mgr.Acquire(ctx, AcquireRequest{
		Repo:            &primaryRepo,
		FallbackWorkdir: primaryRepo,
		Policy:          fleet.WorkspaceLane,
		Delivery:        fleet.DeliveryPR,
		BranchName:      "fleet-gs-failed",
		LaneWaitTimeout: 2 * time.Second,
	})
	if err == nil || !fleet.IsKind(err, fleet.ErrWorkspace) || !strings.Contains(err.Error(), "No space left on device") {
		t.Fatalf("expected original workspace error, got %v", err)
	}
	leakedDir := filepath.Join(primaryRepo, ".claude", "worktrees", "fleet-gs-failed")
	if _, statErr := os.Stat(leakedDir); !os.IsNotExist(statErr) {
		t.Fatalf("partial worktree %s was not cleaned up (statErr=%v)", leakedDir, statErr)
	}
	if _, ok, _ := runGit(ctx, primaryRepo, nil, "show-ref", "--verify", "--quiet", "refs/heads/fleet-gs-failed"); ok {
		t.Fatal("partial branch fleet-gs-failed was not deleted")
	}
	if _, statErr := os.Stat(filepath.Join(primaryRepo, "tmp", "worktrees", "0")); !os.IsNotExist(statErr) {
		t.Fatalf("lane registry entry 0 was not dropped (statErr=%v)", statErr)
	}

	// 2. Pre-existing worktree/branch collision must NEVER be torn down.
	existingDir := filepath.Join(primaryRepo, ".claude", "worktrees", "existing-lane")
	if err := os.MkdirAll(filepath.Dir(existingDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, primaryRepo, "worktree", "add", "-q", "-b", "existing-lane", existingDir, "main")
	sentinel := filepath.Join(existingDir, "keep-me.txt")
	if err := os.WriteFile(sentinel, []byte("user work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{
		Repo:            &primaryRepo,
		FallbackWorkdir: primaryRepo,
		Policy:          fleet.WorkspaceLane,
		Delivery:        fleet.DeliveryPR,
		BranchName:      "existing-lane",
		LaneWaitTimeout: 2 * time.Second,
	}); !fleet.IsKind(err, fleet.ErrWorkspace) {
		t.Fatalf("expected workspace error on existing branch collision, got %v", err)
	}
	if data, readErr := os.ReadFile(sentinel); readErr != nil || string(data) != "user work\n" {
		t.Fatalf("pre-existing worktree was damaged or removed: data=%q err=%v", string(data), readErr)
	}

	// 3. Wrapped exit 75 (all lanes busy) cleans up the attempt-1 worktree and succeeds on retry.
	lease, err := mgr.Acquire(ctx, AcquireRequest{
		Repo:            &primaryRepo,
		FallbackWorkdir: primaryRepo,
		Policy:          fleet.WorkspaceLane,
		Delivery:        fleet.DeliveryPR,
		BranchName:      "fleet-gs-busy",
		LaneWaitTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected retry after wrapped exit 75 to succeed, got %v", err)
	}
	defer lease.Release()
	if lease.Env["PORT"] != "3100" {
		t.Fatalf("unexpected retry lane env: %+v", lease.Env)
	}
}

func TestProvisionTimeoutReportsStageAndStopsDescendants(t *testing.T) {
	repo := setupWorktreeLifecycleRepo(t, `#!/bin/sh
[ "$1" = next ] || exit 0
echo "building image engine" >&2
sleep 6 &
wait
`)
	start := time.Now()
	_, err := NewManager().Acquire(context.Background(), AcquireRequest{Repo: &repo, Policy: fleet.WorkspaceLane, Delivery: fleet.DeliveryPR, BranchName: "slow", ProvisionTimeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "building image engine") || !strings.Contains(err.Error(), "300ms") || time.Since(start) > 4*time.Second {
		t.Fatalf("provision after %s: %v", time.Since(start), err)
	}
}

func TestProvisionDiagnosticsBoundMemory(t *testing.T) {
	var tail diagnosticTail
	for _, msg := range []string{strings.Repeat("old", 10000), strings.Repeat("x", 4094), "done"} {
		n, err := tail.Write([]byte(msg))
		if n != len(msg) || err != nil {
			t.Fatalf("write: %d %v", n, err)
		}
	}
	if tail.String() != strings.Repeat("x", 4092)+"done" || cap(tail.buf) > 8192 {
		t.Fatalf("incorrect bounded tail len=%d cap=%d", len(tail.buf), cap(tail.buf))
	}
}

func TestConcurrentDiagnosticSnapshots(t *testing.T) {
	var tail diagnosticTail
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 256 {
			_, _ = tail.Write([]byte("diagnostic line"))
		}
	}()
	for range 256 {
		_ = tail.String()
	}
	<-done
	if !strings.HasSuffix(tail.String(), "diagnostic line") {
		t.Fatal("missing diagnostic")
	}
}
