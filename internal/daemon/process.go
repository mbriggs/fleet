package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/mbriggs/fleet/internal/fleet"
	"github.com/mbriggs/fleet/internal/store"
)

const (
	outputChannelCap   = 512
	logChannelCap      = 512
	maxLineBytes       = 256 * 1024
	maxLogFileBytes    = 32 * 1024 * 1024
	maxShellCapBytes   = 64 * 1024
	pipeDrainDeadline  = 2 * time.Second
	sigtermGraceWindow = 3 * time.Second
)

// ControlKind orders session control signals so Cancel > GuardrailExceeded > ParkForHuman > Running.
// Lower-priority signals can NEVER overwrite a higher-priority signal.
type ControlKind int

const (
	ControlRunning ControlKind = iota
	ControlParkForHuman
	ControlGuardrailExceeded
	ControlCancel
)

// ControlSignal carries the active control state for a session actor.
type ControlSignal struct {
	Kind      ControlKind
	GraceSecs uint64
	Reason    string
}

// SessionController is a priority-ordered latch for controlling one active session goroutine.
// Cancel > GuardrailExceeded > ParkForHuman > Running.
type SessionController struct {
	mu      sync.Mutex
	sig     ControlSignal
	notify  chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	doneSet bool
	status  fleet.SessionStatus

	reachedFleet atomic.Bool // the model has contacted agent.sock
}

func NewSessionController(parent context.Context, initial fleet.SessionStatus) *SessionController {
	ctx, cancel := context.WithCancel(parent)
	return &SessionController{
		sig:    ControlSignal{Kind: ControlRunning},
		notify: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		status: initial,
	}
}

func (c *SessionController) Context() context.Context { return c.ctx }

func (c *SessionController) Signal() ControlSignal {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sig
}

func (c *SessionController) NotifyCh() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notify
}

func (c *SessionController) Done() <-chan struct{} {
	return c.done
}

func (c *SessionController) SetStatus(st fleet.SessionStatus) {
	c.mu.Lock()
	c.status = st
	if !st.IsExecuting() && !c.doneSet {
		c.doneSet = true
		close(c.done)
	}
	c.mu.Unlock()
}

func (c *SessionController) Status() fleet.SessionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Apply transitions the latch if next has strictly higher priority than the current signal.
// Returns true if the signal was applied.
func (c *SessionController) Apply(next ControlSignal) bool {
	c.mu.Lock()
	if next.Kind <= c.sig.Kind {
		c.mu.Unlock()
		return false
	}
	c.sig = next
	old := c.notify
	c.notify = make(chan struct{})
	shouldCancel := next.Kind == ControlCancel || next.Kind == ControlGuardrailExceeded
	c.mu.Unlock()

	close(old)
	if shouldCancel {
		c.cancel()
	}
	return true
}

func (c *SessionController) RequestCancel() bool {
	return c.Apply(ControlSignal{Kind: ControlCancel})
}

func (c *SessionController) RequestGuardrail(reason string) bool {
	return c.Apply(ControlSignal{Kind: ControlGuardrailExceeded, Reason: reason})
}

func (c *SessionController) RequestPark(graceSecs uint64) bool {
	return c.Apply(ControlSignal{Kind: ControlParkForHuman, GraceSecs: graceSecs})
}

func (c *SessionController) Finish(finalStatus fleet.SessionStatus) {
	c.SetStatus(finalStatus)
	c.cancel()
}

// StopKind classifies why a supervised process exited.
type StopKind int

const (
	StopExited StopKind = iota
	StopTimedOut
	StopCancelled
	StopParkedForHuman
	StopGuardrailExceeded
)

type StopReason struct {
	Kind     StopKind
	ExitCode int32
	Reason   string
}

type OutputLine struct {
	IsStderr bool
	Text     string
}

type ProcessSpec struct {
	Program          string
	Args             []string
	Workdir          string
	Env              map[string]string
	StdinPayload     *string
	InteractiveStdin bool
	Timeout          time.Duration
}

type ProcessOutcome struct {
	StopReason StopReason
	DurationMS int64
}

type ShellCheckOutcome struct {
	DrainTimedOut  bool
	Stdout, Stderr string
	ExitCode       int32
	Output         string
	TimedOut       bool
}

// PGIDCallback is invoked synchronously right after cmd.Start() with (pgid, startEpochSecs).
type PGIDCallback func(pgid int32, startedAt *int64)

func currentOSUsername() string {
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	if cur, err := user.Current(); err == nil && cur.Username != "" {
		return cur.Username
	}
	return ""
}

func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func resolveProgramInEnv(program string, env map[string]string) string {
	if filepath.IsAbs(program) || strings.ContainsRune(program, filepath.Separator) {
		return program
	}
	pathVal := env["PATH"]
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, program)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	return program
}

type stdinMode uint8

const (
	stdinNone stdinMode = iota
	stdinPipeMode
)

type childPipes struct {
	stdoutR *os.File
	stdoutW *os.File
	stderrR *os.File
	stderrW *os.File
	stdinR  *os.File
	stdinW  *os.File
}

func attachChildPipes(cmd *exec.Cmd, mode stdinMode) (childPipes, error) {
	var p childPipes
	var err error
	p.stdoutR, p.stdoutW, err = os.Pipe()
	if err != nil {
		return childPipes{}, fleet.IOErr("creating stdout pipe", err)
	}
	p.stderrR, p.stderrW, err = os.Pipe()
	if err != nil {
		p.closeAll()
		return childPipes{}, fleet.IOErr("creating stderr pipe", err)
	}
	if mode == stdinPipeMode {
		p.stdinR, p.stdinW, err = os.Pipe()
		if err != nil {
			p.closeAll()
			return childPipes{}, fleet.IOErr("creating stdin pipe", err)
		}
		cmd.Stdin = p.stdinR
	}
	cmd.Stdout = p.stdoutW
	cmd.Stderr = p.stderrW
	return p, nil
}

func (p childPipes) closeChildEnds() {
	if p.stdoutW != nil {
		_ = p.stdoutW.Close()
	}
	if p.stderrW != nil {
		_ = p.stderrW.Close()
	}
	if p.stdinR != nil {
		_ = p.stdinR.Close()
	}
}

func (p childPipes) closeParentReadEnds() {
	if p.stdoutR != nil {
		_ = p.stdoutR.Close()
	}
	if p.stderrR != nil {
		_ = p.stderrR.Close()
	}
}

func (p childPipes) closeAll() {
	p.closeChildEnds()
	p.closeParentReadEnds()
	if p.stdinW != nil {
		_ = p.stdinW.Close()
	}
}

func prepareLogPath(logPath string) error {
	if parent := filepath.Dir(logPath); parent != "" && parent != "." {
		if err := store.EnsureOwnerDir(parent); err != nil {
			return err
		}
	}
	if info, err := os.Lstat(logPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fleet.Forbidden("refusing to write log to symlink " + logPath)
	}
	return nil
}

func startStdinWriter(stdinPipe io.WriteCloser, spec ProcessSpec, stdinCh <-chan string) (stopCh chan struct{}, doneCh <-chan struct{}) {
	stop := make(chan struct{})
	done := make(chan struct{})
	if stdinPipe == nil {
		close(done)
		return stop, done
	}
	go func() {
		defer close(done)
		defer func() { _ = stdinPipe.Close() }()
		if spec.StdinPayload != nil {
			if _, werr := io.WriteString(stdinPipe, *spec.StdinPayload); werr != nil {
				return
			}
		}
		if !spec.InteractiveStdin || stdinCh == nil {
			return
		}
		for {
			select {
			case msg, ok := <-stdinCh:
				if !ok {
					return
				}
				if _, werr := io.WriteString(stdinPipe, msg); werr != nil {
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return stop, done
}

func drainOutputPipes(outDone, errDone <-chan struct{}, stdoutPipe, stderrPipe *os.File, readStop chan struct{}) {
	drainTimer := time.NewTimer(pipeDrainDeadline)
	select {
	case <-outDone:
	case <-drainTimer.C:
		_ = stdoutPipe.Close()
	}
	select {
	case <-errDone:
	case <-drainTimer.C:
		_ = stderrPipe.Close()
	}
	drainTimer.Stop()
	close(readStop)
	<-outDone
	<-errDone
}

// RunSupervised spawns spec in its own process group (Setpgid: true), streams bounded stdout/stderr
// to logPath and lineCh, optionally forwards interactive stdin lines, and guarantees full PGID teardown.
func RunSupervised(
	spec ProcessSpec,
	logPath string,
	lineCh chan<- OutputLine,
	ctrl *SessionController,
	stdinCh <-chan string,
	onPGID PGIDCallback,
) (ProcessOutcome, error) {
	if err := prepareLogPath(logPath); err != nil {
		return ProcessOutcome{}, err
	}

	prog := resolveProgramInEnv(spec.Program, spec.Env)
	cmd := exec.CommandContext(context.Background(), prog, spec.Args...)
	cmd.Dir = spec.Workdir
	cmd.Env = envMapToSlice(spec.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	inMode := stdinNone
	if spec.StdinPayload != nil || spec.InteractiveStdin {
		inMode = stdinPipeMode
	}
	pipes, err := attachChildPipes(cmd, inMode)
	if err != nil {
		return ProcessOutcome{}, err
	}

	started := time.Now()
	if err := cmd.Start(); err != nil {
		pipes.closeAll()
		return ProcessOutcome{}, fleet.IOErr(fmt.Sprintf("spawning '%s' in %s", spec.Program, spec.Workdir), err)
	}
	pipes.closeChildEnds()
	defer pipes.closeParentReadEnds()

	var stdinPipe io.WriteCloser
	if pipes.stdinW != nil {
		stdinPipe = pipes.stdinW
	}

	childPID := clampInt32(cmd.Process.Pid)
	if onPGID != nil && childPID > 1 {
		onPGID(childPID, processStartEpochSecs(childPID))
	}

	stdinStop, stdinDone := startStdinWriter(stdinPipe, spec, stdinCh)

	fileCh := make(chan string, logChannelCap)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		writeRawLog(logPath, fileCh)
	}()

	outDone := make(chan struct{})
	errDone := make(chan struct{})
	readStop := make(chan struct{})
	go func() {
		defer close(outDone)
		streamBoundedPipe(pipes.stdoutR, pipeStdout, lineCh, fileCh, readStop)
	}()
	go func() {
		defer close(errDone)
		streamBoundedPipe(pipes.stderrR, pipeStderr, lineCh, fileCh, readStop)
	}()

	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()

	stopReason, supErr := superviseLoop(childPID, waitDone, &waitErr, ctrl, spec.Timeout)
	close(stdinStop)
	if stdinPipe != nil {
		_ = stdinPipe.Close()
	}

	// Always reap any lingering grandchildren in the process group BEFORE waiting for pipe EOF
	// so background descendants that inherited stdout/stderr cannot hang pipe draining.
	terminateProcessGroup(childPID, waitDone)
	drainOutputPipes(outDone, errDone, pipes.stdoutR, pipes.stderrR, readStop)
	close(fileCh)
	<-logDone
	<-stdinDone

	if supErr != nil {
		return ProcessOutcome{}, supErr
	}
	return ProcessOutcome{
		StopReason: stopReason,
		DurationMS: time.Since(started).Milliseconds(),
	}, nil
}

func superviseLoop(
	childPID int32,
	waitDone <-chan struct{},
	waitErrPtr *error,
	ctrl *SessionController,
	timeout time.Duration,
) (StopReason, error) {
	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()

	var parkTimer *time.Timer
	var parkC <-chan time.Time
	defer func() {
		if parkTimer != nil {
			parkTimer.Stop()
		}
	}()

	for {
		sig := ctrl.Signal()
		switch sig.Kind {
		case ControlRunning:
			// Continue waiting for child exit or subsequent control signal.
		case ControlCancel:
			terminateProcessGroup(childPID, waitDone)
			return StopReason{Kind: StopCancelled}, nil
		case ControlGuardrailExceeded:
			terminateProcessGroup(childPID, waitDone)
			return StopReason{Kind: StopGuardrailExceeded, Reason: sig.Reason}, nil
		case ControlParkForHuman:
			if parkTimer == nil {
				parkTimer = time.NewTimer(fleet.SafeSecondsDuration(sig.GraceSecs))
				parkC = parkTimer.C
			}
		}

		notifyCh := ctrl.NotifyCh()
		select {
		case <-waitDone:
			werr := *waitErrPtr
			exitCode := extractExitCode(werr)
			if werr != nil {
				var exitErr *exec.ExitError
				if !errors.As(werr, &exitErr) {
					return StopReason{}, fleet.IOErr("waiting for child process", werr)
				}
			}
			// Re-check controller after exit so Park/Cancel/Guardrail always wins cleanly.
			finalSig := ctrl.Signal()
			switch finalSig.Kind {
			case ControlCancel:
				return StopReason{Kind: StopCancelled}, nil
			case ControlGuardrailExceeded:
				return StopReason{Kind: StopGuardrailExceeded, Reason: finalSig.Reason}, nil
			case ControlParkForHuman:
				return StopReason{Kind: StopParkedForHuman}, nil
			default:
				return StopReason{Kind: StopExited, ExitCode: exitCode}, nil
			}
		case <-timeoutTimer.C:
			terminateProcessGroup(childPID, waitDone)
			return StopReason{Kind: StopTimedOut}, nil
		case <-parkC:
			slog.Warn("parked harness exceeded grace ceiling; terminating process group", "pgid", childPID)
			terminateProcessGroup(childPID, waitDone)
			return StopReason{Kind: StopParkedForHuman}, nil
		case <-notifyCh:
		}
	}
}

func extractExitCode(err error) int32 {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return clampInt32(exitErr.ExitCode())
	}
	return -1
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// terminateProcessGroup sends SIGTERM to -pgid, waits up to 3s for leader exit (or 50ms for
// grandchildren if leader already exited), then SIGKILLs -pgid if anything remains alive.
func terminateProcessGroup(pgid int32, waitDone <-chan struct{}) {
	if pgid <= 1 {
		return
	}
	if unix.Kill(-int(pgid), 0) == nil {
		_ = unix.Kill(-int(pgid), syscall.SIGTERM)
		select {
		case <-waitDone:
			time.Sleep(50 * time.Millisecond)
		default:
			t := time.NewTimer(sigtermGraceWindow)
			select {
			case <-waitDone:
			case <-t.C:
			}
			t.Stop()
		}
		if unix.Kill(-int(pgid), 0) == nil {
			_ = unix.Kill(-int(pgid), syscall.SIGKILL)
		}
	}
	select {
	case <-waitDone:
	case <-time.After(500 * time.Millisecond):
	}
}

func writeRawLog(logPath string, ch <-chan string) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Warn("failed to open raw.log", "path", logPath, "error", err)
		for range ch {
		}
		return
	}
	defer func() { _ = f.Close() }()

	var written int64
	if info, err := f.Stat(); err == nil {
		written = info.Size()
	}
	capped := false
	for chunk := range ch {
		if capped {
			continue
		}
		nextLen := written + int64(len(chunk)) + 1
		if nextLen > maxLogFileBytes {
			_, _ = io.WriteString(f, "[fleet: raw.log truncated at 32 MiB]\n")
			capped = true
			continue
		}
		if _, err := io.WriteString(f, chunk+"\n"); err == nil {
			written = nextLen
		}
	}
}

type pipeStream uint8

const (
	pipeStdout pipeStream = iota
	pipeStderr
)

func streamBoundedPipe(r io.Reader, stream pipeStream, lineCh chan<- OutputLine, fileCh chan<- string, stop <-chan struct{}) {
	br := bufio.NewReaderSize(r, 16*1024)
	isStderr := stream == pipeStderr
	for {
		line, ok, err := readBoundedLine(br, maxLineBytes)
		if err != nil || !ok {
			return
		}
		logLine := line
		if isStderr {
			logLine = "[stderr] " + line
		}
		select {
		case fileCh <- logLine:
		case <-stop:
			return
		}
		select {
		case lineCh <- OutputLine{IsStderr: isStderr, Text: line}:
		case <-stop:
			return
		}
	}
}

// readBoundedLine reads one '\n'-terminated line up to maxBytes, discarding any trailing bytes
// past maxBytes until '\n' so unbounded lines cannot OOM the daemon.
func readBoundedLine(br *bufio.Reader, maxBytes int) (string, bool, error) {
	var buf []byte
	truncated := false
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			chunk := frag
			hasNL := chunk[len(chunk)-1] == '\n'
			if hasNL {
				chunk = chunk[:len(chunk)-1]
			}
			if !truncated {
				rem := maxBytes - len(buf)
				if len(chunk) > rem {
					buf = append(buf, chunk[:rem]...)
					truncated = true
				} else {
					buf = append(buf, chunk...)
				}
			}
			if hasNL {
				break
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 && !truncated {
				return "", false, nil
			}
			break
		}
		if err != nil {
			return "", false, err
		}
	}
	if len(buf) > 0 && buf[len(buf)-1] == '\r' {
		buf = buf[:len(buf)-1]
	}
	s := sanitizeUTF8(buf)
	if truncated {
		s += "...[truncated]"
	}
	return s, true, nil
}

func sanitizeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// RunShellCheck executes a cancellable deterministic shell check (`pre_check` / `post_check`).
func RunShellCheck(
	command, workdir string,
	env map[string]string,
	timeout time.Duration,
	ctrl *SessionController,
	onPGID PGIDCallback,
) (ShellCheckOutcome, error) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", command)
	cmd.Dir = workdir
	cmd.Env = envMapToSlice(env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	pipes, err := attachChildPipes(cmd, stdinNone)
	if err != nil {
		return ShellCheckOutcome{}, err
	}

	if err := cmd.Start(); err != nil {
		pipes.closeAll()
		return ShellCheckOutcome{}, fleet.IOErr(fmt.Sprintf("spawning shell check '%s'", command), err)
	}
	pipes.closeChildEnds()
	defer pipes.closeParentReadEnds()
	stdoutPipe := pipes.stdoutR
	stderrPipe := pipes.stderrR
	childPID := clampInt32(cmd.Process.Pid)
	if onPGID != nil && childPID > 1 {
		onPGID(childPID, processStartEpochSecs(childPID))
	}

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() { outCh <- collectBoundedStream(stdoutPipe, maxShellCapBytes) }()
	go func() { errCh <- collectBoundedStream(stderrPipe, maxShellCapBytes) }()

	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var exitCode int32
	timedOut := false
	for {
		if ctrl.Signal().Kind == ControlCancel {
			terminateProcessGroup(childPID, waitDone)
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
			return ShellCheckOutcome{}, fleet.Cancelled("cancelled during shell check")
		}
		notifyCh := ctrl.NotifyCh()
		select {
		case <-waitDone:
			if waitErr != nil {
				var exitErr *exec.ExitError
				if !errors.As(waitErr, &exitErr) {
					return ShellCheckOutcome{}, fleet.IOErr("waiting for shell check", waitErr)
				}
			}
			exitCode = extractExitCode(waitErr)
			goto done
		case <-timer.C:
			terminateProcessGroup(childPID, waitDone)
			exitCode = 124
			timedOut = true
			goto done
		case <-notifyCh:
		}
	}

done:
	terminateProcessGroup(childPID, waitDone)

	var stdout, stderr string
	var incomplete bool
	drain := time.NewTimer(pipeDrainDeadline)
	defer drain.Stop()
	for outCh != nil || errCh != nil {
		select {
		case stdout = <-outCh:
			outCh = nil
		case stderr = <-errCh:
			errCh = nil
		case <-drain.C:
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
			// Closing the parent read ends unblocks both collectors. Receive
			// their buffered output so post_check retains its exit diagnostics.
			incomplete = true
		}
	}
	return ShellCheckOutcome{DrainTimedOut: incomplete, Stdout: strings.TrimSpace(stdout), Stderr: strings.TrimSpace(stderr), ExitCode: exitCode, Output: strings.TrimSpace(stdout + stderr), TimedOut: timedOut}, nil
}

func collectBoundedStream(r io.Reader, capBytes int) string {
	br := bufio.NewReaderSize(r, 8*1024)
	var b strings.Builder
	for {
		line, ok, err := readBoundedLine(br, capBytes)
		if err != nil || !ok {
			break
		}
		if b.Len() < capBytes {
			rem := capBytes - b.Len()
			take := min(len(line), rem)
			for take > 0 && !utf8.ValidString(line[:take]) {
				take--
			}
			b.WriteString(line[:take])
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// acquireInstanceLock acquires an exclusive non-blocking flock on $FLEET_HOME/daemon.lock (O_NOFOLLOW, 0600).
func acquireInstanceLock(lockPath string) (*os.File, error) {
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fleet.Forbidden("refusing to lock symlink " + lockPath)
		}
		return nil, fleet.IOErr("opening "+lockPath, err)
	}
	f := os.NewFile(uintptr(fd), lockPath)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fleet.Conflict("another fleet daemon already holds " + lockPath)
		}
		return nil, fleet.IOErr("locking "+lockPath, err)
	}
	return f, nil
}
