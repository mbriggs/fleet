package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
	"golang.org/x/sys/unix"
)

const (
	maxWorktreeEnvBytes      = 64 * 1024
	gitTimeout               = 30 * time.Second
	worktreeScriptTimeout    = 120 * time.Second
	failedLaneCleanupTimeout = 30 * time.Second
	laneRetryInterval        = 5 * time.Second
)

type teardownMode uint8

const (
	teardownSafe teardownMode = iota
	teardownDiscard
)

// Lease is an active workspace lease held by a running session.
// Always call Release() when the session finishes to drop any Main repo lock.
type Lease struct {
	Workdir          string
	PrimaryRepo      *string
	LaneBranch       *string
	EffectiveMode    fleet.ResolvedWorkspaceMode
	Env              map[string]string
	WorkdirRecreated bool

	release func()
}

// Release releases any per-repo Main lock held by this lease (idempotent).
func (l *Lease) Release() {
	if l != nil && l.release != nil {
		fn := l.release
		l.release = nil
		fn()
	}
}

// AcquireRequest configures workspace acquisition for a new session.
type AcquireRequest struct {
	BeforeProvision  func(string) error
	Repo             *string
	FallbackWorkdir  string
	Policy           fleet.WorkspacePolicy
	Delivery         fleet.DeliveryPolicy
	BranchName       string
	DaemonPath       *string
	LaneWaitTimeout  time.Duration
	ProvisionTimeout time.Duration
}

// ResumeRequest configures workspace re-acquisition when resuming a session.
type ResumeRequest struct {
	BeforeProvision  func(string) error
	Workdir          string
	PrimaryRepo      *string
	LaneBranch       *string
	FallbackBranch   string
	Mode             fleet.ResolvedWorkspaceMode
	DaemonPath       *string
	LaneWaitTimeout  time.Duration
	ProvisionTimeout time.Duration
}

type repoLockEntry struct {
	sem     chan struct{} // buffered(1): acquired by sending struct{}{}
	waiters int
}

// Manager manages per-repo Main locks (with automatic eviction) and bin/worktree lanes.
type Manager struct {
	mu            sync.Mutex
	repoLocks     map[string]*repoLockEntry
	retryInterval time.Duration
}

func NewManager() *Manager {
	return &Manager{repoLocks: map[string]*repoLockEntry{}}
}

func (m *Manager) laneRetryInterval() time.Duration {
	if m.retryInterval > 0 {
		return m.retryInterval
	}
	return laneRetryInterval
}

func (m *Manager) lockRepo(ctx context.Context, repo string) (func(), error) {
	canonical := repo
	if resolved, err := filepath.EvalSymlinks(repo); err == nil {
		canonical = resolved
	}
	m.mu.Lock()
	entry, ok := m.repoLocks[canonical]
	if !ok {
		entry = &repoLockEntry{sem: make(chan struct{}, 1)}
		m.repoLocks[canonical] = entry
	}
	entry.waiters++
	m.mu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.sem
				m.mu.Lock()
				entry.waiters--
				if entry.waiters == 0 {
					delete(m.repoLocks, canonical)
				}
				m.mu.Unlock()
			})
		}, nil
	case <-ctx.Done():
		m.mu.Lock()
		entry.waiters--
		if entry.waiters == 0 {
			delete(m.repoLocks, canonical)
		}
		m.mu.Unlock()
		return nil, fleet.Cancelled("cancelled while waiting for repository lock")
	}
}

// Acquire resolves the effective workspace mode and acquires a lease for a new session.
func (m *Manager) Acquire(ctx context.Context, req AcquireRequest) (*Lease, error) {
	if req.Repo == nil || strings.TrimSpace(*req.Repo) == "" {
		return &Lease{
			Workdir:       req.FallbackWorkdir,
			EffectiveMode: fleet.ResolvedReadonly,
			Env:           map[string]string{},
		}, nil
	}
	repoPath := *req.Repo
	worktreeSupport := fleet.WorktreeUnavailable
	if isRegularFile(filepath.Join(repoPath, "bin", "worktree")) {
		worktreeSupport = fleet.WorktreeAvailable
	}
	effective := fleet.ResolveWorkspaceMode(req.Policy, req.Delivery, worktreeSupport)

	primary := repoPath
	switch effective {
	case fleet.ResolvedReadonly:
		return &Lease{
			Workdir:       repoPath,
			PrimaryRepo:   &primary,
			EffectiveMode: fleet.ResolvedReadonly,
			Env:           map[string]string{},
		}, nil
	case fleet.ResolvedMain:
		release, err := m.lockRepo(ctx, repoPath)
		if err != nil {
			return nil, err
		}
		return &Lease{
			Workdir:       repoPath,
			PrimaryRepo:   &primary,
			EffectiveMode: fleet.ResolvedMain,
			Env:           map[string]string{},
			release:       release,
		}, nil
	case fleet.ResolvedLane:
		if worktreeSupport != fleet.WorktreeAvailable {
			return nil, fleet.WorkspaceErr(fmt.Sprintf("agent requests workspace=lane but %s/bin/worktree does not exist", repoPath))
		}
		laneDir, laneEnv, err := m.provisionLaneWithWait(ctx, repoPath, req.BranchName, req.DaemonPath, req.LaneWaitTimeout, req.ProvisionTimeout, req.BeforeProvision)
		if err != nil {
			return nil, err
		}
		branch := req.BranchName
		return &Lease{
			Workdir:       laneDir,
			PrimaryRepo:   &primary,
			LaneBranch:    &branch,
			EffectiveMode: fleet.ResolvedLane,
			Env:           laneEnv,
		}, nil
	default:
		return nil, fleet.WorkspaceErr(fmt.Sprintf("unsupported workspace mode '%s'", effective))
	}
}

// Resume re-acquires worktree env (or recreates a pruned lane) and repo lock for a resumed session.
func (m *Manager) Resume(ctx context.Context, req ResumeRequest) (*Lease, error) {
	if _, err := os.Stat(req.Workdir); err != nil {
		if req.Mode == fleet.ResolvedLane && req.PrimaryRepo != nil && isRegularFile(filepath.Join(*req.PrimaryRepo, "bin", "worktree")) {
			branch := req.FallbackBranch
			if req.LaneBranch != nil && strings.TrimSpace(*req.LaneBranch) != "" {
				branch = *req.LaneBranch
			}
			laneDir, laneEnv, err := m.provisionLaneWithWait(ctx, *req.PrimaryRepo, branch, req.DaemonPath, req.LaneWaitTimeout, req.ProvisionTimeout, req.BeforeProvision)
			if err != nil {
				return nil, err
			}
			primary := *req.PrimaryRepo
			return &Lease{
				Workdir:          laneDir,
				PrimaryRepo:      &primary,
				LaneBranch:       &branch,
				EffectiveMode:    fleet.ResolvedLane,
				Env:              laneEnv,
				WorkdirRecreated: true,
			}, nil
		}
		return nil, fleet.WorkspaceErr(fmt.Sprintf("session workdir '%s' no longer exists; cannot resume", req.Workdir))
	}

	env := map[string]string{}
	if req.Mode == fleet.ResolvedLane {
		loaded, err := LoadVerifiedWorktreeEnv(req.Workdir, req.PrimaryRepo)
		if err != nil {
			return nil, err
		}
		env = loaded
	}

	var release func()
	if req.Mode == fleet.ResolvedMain {
		target := req.Workdir
		if req.PrimaryRepo != nil {
			target = *req.PrimaryRepo
		}
		rel, err := m.lockRepo(ctx, target)
		if err != nil {
			return nil, err
		}
		release = rel
	}

	return &Lease{
		Workdir:       req.Workdir,
		PrimaryRepo:   req.PrimaryRepo,
		LaneBranch:    req.LaneBranch,
		EffectiveMode: req.Mode,
		Env:           env,
		release:       release,
	}, nil
}

// TeardownLaneIfUnchanged removes a lane worktree when it has no dirty files and no commits ahead of main.
func (m *Manager) TeardownLaneIfUnchanged(ctx context.Context, primaryRepo, laneDir, branchName string, daemonPath *string) (bool, error) {
	if _, err := os.Stat(laneDir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fleet.IOErr("stat "+laneDir, err)
	}
	unchanged, err := worktreeIsUnchanged(ctx, primaryRepo, laneDir, daemonPath)
	if err != nil || !unchanged {
		return false, err
	}
	if err := teardownLane(ctx, primaryRepo, branchName, daemonPath, teardownSafe); err != nil {
		return false, err
	}
	return true, nil
}

// PruneMergedLanes runs `bin/worktree teardown --prune-merged` in primaryRepo if present.
func (m *Manager) PruneMergedLanes(ctx context.Context, primaryRepo string, daemonPath *string) error {
	script := filepath.Join(primaryRepo, "bin", "worktree")
	if _, err := os.Lstat(script); err != nil {
		return nil
	}
	if err := verifyWorktreeScript(script); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, worktreeScriptTimeout)
	defer cancel()

	cmd := buildCleanSubprocess(tctx, script, primaryRepo, daemonPath, "teardown", "--prune-merged")
	var stderr diagnosticTail
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return fleet.WorkspaceErr("bin/worktree teardown --prune-merged timed out")
	}
	if err != nil {
		slog.Warn("bin/worktree teardown --prune-merged returned non-zero",
			"repo", primaryRepo,
			"stderr", strings.TrimSpace(stderr.String()),
			"error", err,
		)
	}
	return nil
}

func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func UsesLane(repo string, policy fleet.WorkspacePolicy, delivery fleet.DeliveryPolicy) bool {
	support := fleet.WorktreeUnavailable
	if isRegularFile(filepath.Join(repo, "bin", "worktree")) {
		support = fleet.WorktreeAvailable
	}
	return fleet.ResolveWorkspaceMode(policy, delivery, support) == fleet.ResolvedLane
}

func CheckLaneScript(repo string) error {
	script := filepath.Join(repo, "bin", "worktree")
	if err := verifyWorktreeScript(script); err != nil {
		return err
	}
	if err := unix.Access(script, unix.X_OK); err != nil {
		return fleet.WorkspaceErr("bin/worktree is not executable")
	}
	return nil
}

func verifyWorktreeScript(script string) error {
	info, err := os.Lstat(script)
	if err != nil {
		return fleet.IOErr("stat "+script, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fleet.Forbidden("refusing to execute non-regular or symlinked worktree script " + script)
	}
	if info.Mode().Perm()&0o002 != 0 {
		return fleet.Forbidden("refusing to execute world-writable worktree script " + script)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		euid := os.Geteuid()
		if euid < 0 || uint64(euid) > math.MaxUint32 {
			return fleet.Forbidden(fmt.Sprintf("invalid effective uid %d", euid))
		}
		myUID := uint32(euid)
		if st.Uid != myUID {
			return fleet.Forbidden(fmt.Sprintf("refusing to execute worktree script %s owned by uid %d (expected %d)", script, st.Uid, myUID))
		}
	}
	return nil
}

func currentOSUsername() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

func buildCleanSubprocess(ctx context.Context, program, workdir string, daemonPath *string, args ...string) *exec.Cmd {
	rawPath := os.Getenv("PATH")
	if daemonPath != nil && strings.TrimSpace(*daemonPath) != "" {
		rawPath = *daemonPath
	}
	if rawPath == "" {
		rawPath = "/usr/bin:/bin"
	}
	safePath := store.NormalizeDaemonSearchPath(rawPath)
	if safePath == "" {
		safePath = "/usr/bin:/bin"
	}

	resolvedProg := program
	if !filepath.IsAbs(program) && !strings.ContainsRune(program, filepath.Separator) {
		for _, dir := range filepath.SplitList(safePath) {
			cand := filepath.Join(dir, program)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() && unix.Access(cand, unix.X_OK) == nil {
				resolvedProg = cand
				break
			}
		}
	}

	cmd := exec.CommandContext(ctx, resolvedProg, args...)
	// Reap the script and children that might hold the output pipes open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = workdir
	env := make([]string, 0, 12)
	for _, key := range []string{"HOME", "LANG", "TERM", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "MISE_DATA_DIR", "MISE_CONFIG_DIR", "MISE_CACHE_DIR"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	if uname := currentOSUsername(); uname != "" {
		env = append(env, "USER="+uname, "LOGNAME="+uname)
	}
	env = append(env, "PATH="+safePath)
	cmd.Env = env
	return cmd
}

func (m *Manager) provisionLaneWithWait(ctx context.Context, primaryRepo, branchName string, daemonPath *string, maxWait, provisionTimeout time.Duration, before func(string) error) (string, map[string]string, error) {
	if before != nil {
		if err := before(primaryRepo); err != nil {
			return "", nil, err
		}
	}
	deadline := time.Now().Add(maxWait)
	for {
		if ctx.Err() != nil {
			return "", nil, fleet.Cancelled("cancelled while waiting for a free worktree lane")
		}
		dir, env, busyDetail, err := tryProvisionLane(ctx, primaryRepo, branchName, daemonPath, provisionTimeout)
		if err != nil {
			return "", nil, err
		}
		if busyDetail == "" {
			return dir, env, nil
		}
		if time.Now().After(deadline) {
			return "", nil, fleet.WorkspaceErr(fmt.Sprintf("timed out waiting for a free worktree lane in %s: %s", primaryRepo, busyDetail))
		}
		timer := time.NewTimer(m.laneRetryInterval())
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", nil, fleet.Cancelled("cancelled while waiting for a free worktree lane")
		}
	}
}

func isLaneBusyExit(code int, stderr string) bool {
	return code == 75 || strings.Contains(stderr, "setting up its lane failed (exit 75;")
}

func branchOrWorktreeExists(ctx context.Context, primaryRepo, branchName string, daemonPath *string) bool {
	if _, err := os.Lstat(filepath.Join(primaryRepo, ".claude", "worktrees", filepath.Base(branchName))); err == nil {
		return true
	}
	_, ok, err := runGit(ctx, primaryRepo, daemonPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName)
	return err == nil && ok
}

func failedLaneTeardownTarget(primaryRepo, branchName string) string {
	if strings.Contains(branchName, "/") {
		wtPath := filepath.Join(primaryRepo, ".claude", "worktrees", filepath.Base(branchName))
		if _, err := os.Lstat(wtPath); err == nil {
			return wtPath
		}
	}
	return branchName
}

func cleanupFailedLane(primaryRepo, branchName string, daemonPath *string) {
	cleanCtx, cancel := context.WithTimeout(context.Background(), failedLaneCleanupTimeout)
	defer cancel()
	if !branchOrWorktreeExists(cleanCtx, primaryRepo, branchName, daemonPath) {
		return
	}
	target := failedLaneTeardownTarget(primaryRepo, branchName)
	if err := teardownLane(cleanCtx, primaryRepo, target, daemonPath, teardownDiscard); err != nil {
		slog.Warn("failed to clean up partially provisioned worktree lane",
			"repo", primaryRepo,
			"branch", branchName,
			"error", err,
		)
		return
	}
	slog.Info("cleaned up partially provisioned worktree lane",
		"repo", primaryRepo,
		"branch", branchName,
	)
}

// diagnosticTail retains only the last 4 KiB even for a noisy build.
type diagnosticTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *diagnosticTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	const limit = 4096
	n := len(p)
	if n >= limit {
		t.buf = append(t.buf[:0], p[n-limit:]...)
		return n, nil
	}
	if overflow := len(t.buf) + n - limit; overflow > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[overflow:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *diagnosticTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), "�"))
}

func tryProvisionLane(ctx context.Context, primaryRepo, branchName string, daemonPath *string, timeout time.Duration) (dir string, env map[string]string, busyDetail string, err error) {
	script := filepath.Join(primaryRepo, "bin", "worktree")
	if err := verifyWorktreeScript(script); err != nil {
		return "", nil, "", err
	}
	existedBefore := branchOrWorktreeExists(ctx, primaryRepo, branchName, daemonPath)
	provisioned := false
	defer func() {
		if !provisioned && !existedBefore {
			cleanupFailedLane(primaryRepo, branchName, daemonPath)
		}
	}()

	if timeout <= 0 {
		timeout = fleet.DefaultProvisionTimeoutSecs * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := buildCleanSubprocess(tctx, script, primaryRepo, daemonPath, "next", branchName)
	var stdout bytes.Buffer
	var stderr diagnosticTail
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", nil, "", fleet.Cancelled("cancelled while provisioning worktree lane")
	}
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		message := fmt.Sprintf("bin/worktree next %s timed out after %s", branchName, timeout)
		if detail := stderr.String(); detail != "" {
			message += ": " + detail
		}
		return "", nil, "", fleet.WorkspaceErr(message)
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code := exitErr.ExitCode()
			detail := stderr.String()
			if isLaneBusyExit(code, detail) {
				if detail == "" {
					detail = "all lanes busy"
				}
				return "", nil, detail, nil
			}
			return "", nil, "", fleet.WorkspaceErr(fmt.Sprintf("bin/worktree next %s failed (exit %d): %s", branchName, code, detail))
		}
		return "", nil, "", fleet.IOErr(fmt.Sprintf("spawning %s next %s", script, branchName), runErr)
	}

	laneDir, err := parseLaneDir(stdout.String())
	if err != nil {
		return "", nil, "", err
	}
	loadedEnv, err := LoadVerifiedWorktreeEnv(laneDir, &primaryRepo)
	if err != nil {
		return "", nil, "", err
	}
	provisioned = true
	return laneDir, loadedEnv, "", nil
}

func parseLaneDir(stdout string) (string, error) {
	lines := strings.Split(stdout, "\n")
	var lanePath string
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			lanePath = t
			break
		}
	}
	if lanePath == "" {
		return "", fleet.WorkspaceErr("bin/worktree next produced empty stdout")
	}
	if !filepath.IsAbs(lanePath) || filepath.Clean(lanePath) == "/" {
		return "", fleet.WorkspaceErr(fmt.Sprintf("bin/worktree next printed invalid lane path '%s'", lanePath))
	}
	info, err := os.Stat(lanePath)
	if err != nil {
		return "", fleet.WorkspaceErr(fmt.Sprintf("bin/worktree next printed '%s' which is not an existing directory", lanePath))
	}
	if !info.IsDir() {
		return "", fleet.WorkspaceErr(fmt.Sprintf("bin/worktree next printed '%s' which is not a directory", lanePath))
	}
	return lanePath, nil
}

func teardownLane(ctx context.Context, primaryRepo, branchName string, daemonPath *string, mode teardownMode) error {
	script := filepath.Join(primaryRepo, "bin", "worktree")
	if err := verifyWorktreeScript(script); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, worktreeScriptTimeout)
	defer cancel()

	args := []string{"teardown", branchName}
	switch mode {
	case teardownSafe:
	case teardownDiscard:
		args = append(args, "--discard")
	}
	cmd := buildCleanSubprocess(tctx, script, primaryRepo, daemonPath, args...)
	var stderr diagnosticTail
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return fleet.WorkspaceErr(fmt.Sprintf("bin/worktree teardown %s timed out", branchName))
	}
	if err != nil {
		return fleet.WorkspaceErr(fmt.Sprintf("bin/worktree teardown %s failed: %s", branchName, strings.TrimSpace(stderr.String())))
	}
	return nil
}

func runGit(ctx context.Context, laneDir string, daemonPath *string, args ...string) (string, bool, error) {
	tctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	fullArgs := append([]string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.sshCommand=/bin/false",
		"-c", "protocol.ext.allow=never",
	}, args...)
	cmd := buildCleanSubprocess(tctx, "git", laneDir, daemonPath, fullArgs...)
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return "", false, fleet.WorkspaceErr("git inspection in lane timed out")
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.String(), false, nil
		}
		return "", false, fleet.IOErr("running git in lane", err)
	}
	return stdout.String(), true, nil
}

func worktreeIsUnchanged(ctx context.Context, primaryRepo, laneDir string, daemonPath *string) (bool, error) {
	if _, err := resolveVerifiedLinkedGitdir(laneDir, &primaryRepo); err != nil {
		slog.Warn("refusing git inspection on lane with unverified .git gitdir pointer",
			"lane", laneDir,
			"repo", primaryRepo,
		)
		return false, nil //nolint:nilerr // treat unverified gitdir as changed so teardown never deletes it
	}
	clean, err := worktreeStatusClean(ctx, laneDir, daemonPath)
	if err != nil || !clean {
		return false, err
	}
	ahead, ok := commitsAheadOfDefaultBranch(ctx, laneDir, daemonPath)
	return ok && ahead == 0, nil
}

func commitsAheadOfDefaultBranch(ctx context.Context, laneDir string, daemonPath *string) (uint64, bool) {
	candidates := make([]string, 0, 4)
	if out, ok, err := runGit(ctx, laneDir, daemonPath, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil && ok {
		head := strings.TrimSpace(out)
		if head != "" && !strings.HasPrefix(head, "-") {
			candidates = append(candidates, head)
		}
	}
	candidates = append(candidates, "origin/main", "main", "master")
	for _, base := range candidates {
		if strings.HasPrefix(base, "-") {
			continue
		}
		if out, ok, err := runGit(ctx, laneDir, daemonPath, "rev-list", "--count", "--end-of-options", base+"..HEAD"); err == nil && ok {
			if n, parseErr := strconv.ParseUint(strings.TrimSpace(out), 10, 64); parseErr == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func worktreeStatusClean(ctx context.Context, laneDir string, daemonPath *string) (bool, error) {
	out, ok, err := runGit(ctx, laneDir, daemonPath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t != "" && t != "?? worktree.env" {
			return false, nil
		}
	}
	return true, nil
}

// LoadVerifiedWorktreeEnv loads worktree.env only if its linked .git pointer resolves inside
// primaryRepo/.git/worktrees and its contents match the trusted gitdir copy byte-for-byte.
func LoadVerifiedWorktreeEnv(worktreeDir string, primaryRepo *string) (map[string]string, error) {
	envFile := filepath.Join(worktreeDir, "worktree.env")
	content, exists, err := store.ReadFileNoSymlink(envFile, maxWorktreeEnvBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return map[string]string{}, nil
	}
	gitdir, err := resolveVerifiedLinkedGitdir(worktreeDir, primaryRepo)
	if err != nil {
		return nil, err
	}
	trusted := filepath.Join(gitdir, "worktree.env")
	expected, exists, err := store.ReadFileNoSymlink(trusted, maxWorktreeEnvBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fleet.WorkspaceErr(fmt.Sprintf("refusing to load %s: trusted gitdir copy %s is missing", envFile, trusted))
	}
	if content != expected {
		return nil, fleet.WorkspaceErr(fmt.Sprintf("refusing to load %s: contents differ from trusted gitdir copy %s", envFile, trusted))
	}
	return ParseEnvFile(content), nil
}

func resolveVerifiedLinkedGitdir(worktreeDir string, primaryRepo *string) (string, error) {
	dotGit := filepath.Join(worktreeDir, ".git")
	raw, exists, err := store.ReadFileNoSymlink(dotGit, 4096)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fleet.WorkspaceErr(fmt.Sprintf("worktree %s is missing linked .git file", worktreeDir))
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(raw), "gitdir:")
	if !ok {
		return "", fleet.WorkspaceErr(fmt.Sprintf("worktree %s has invalid .git gitdir pointer", worktreeDir))
	}
	target = strings.TrimSpace(target)
	resolved := target
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(worktreeDir, resolved)
	}
	canonicalGitdir, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", fleet.WorkspaceErr(fmt.Sprintf("failed to resolve linked gitdir '%s': %v", resolved, err))
	}

	if primaryRepo != nil {
		expectedRoot, err := filepath.EvalSymlinks(filepath.Join(*primaryRepo, ".git", "worktrees"))
		if err != nil {
			return "", fleet.WorkspaceErr(fmt.Sprintf("primary repo %s has no .git/worktrees directory: %v", *primaryRepo, err))
		}
		rel, err := filepath.Rel(expectedRoot, canonicalGitdir)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", fleet.WorkspaceErr(fmt.Sprintf("refusing worktree %s: gitdir %s escapes %s", worktreeDir, canonicalGitdir, expectedRoot))
		}
	}
	return canonicalGitdir, nil
}

// ParseEnvFile parses simple KEY=VALUE / export KEY='VALUE' lines and drops dangerous keys.
func ParseEnvFile(content string) map[string]string {
	out := map[string]string{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimLeft(rest, " \t")
		}
		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if !isSimpleEnvKey(key) || fleet.IsDangerousEnvKey(key) {
			continue
		}
		out[key] = unquoteEnvValue(strings.TrimSpace(rawVal))
	}
	return out
}

func isSimpleEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func unquoteEnvValue(val string) string {
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		return strings.ReplaceAll(val[1:len(val)-1], `'\''`, `'`)
	}
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		s := strings.ReplaceAll(val[1:len(val)-1], `\"`, `"`)
		return strings.ReplaceAll(s, `\\`, `\`)
	}
	return val
}
