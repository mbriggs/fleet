//go:build darwin

package daemon

import (
	"log/slog"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// processBSDIdentity returns (startEpochSecs, pgid) for pid on macOS via kern.proc.pid sysctl.
func processBSDIdentity(pid int32) (startSecs int64, pgid int32, ok bool) {
	if pid <= 1 {
		return 0, 0, false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || kp == nil {
		return 0, 0, false
	}
	if kp.Proc.P_pid != pid {
		return 0, 0, false
	}
	return int64(kp.Proc.P_starttime.Sec), kp.Eproc.Pgid, true
}

func processStartEpochSecs(pid int32) *int64 {
	start, _, ok := processBSDIdentity(pid)
	if !ok {
		return nil
	}
	return &start
}

// ReapOrphanedPGID terminates an orphaned process group left by a prior daemon crash,
// only after verifying PGID leadership and start timestamp within ±2s so reused PIDs
// or copied databases can never kill an unrelated process.
func ReapOrphanedPGID(pgid int32, expectedStartedAt *int64) {
	if pgid <= 1 {
		return
	}
	if expectedStartedAt == nil {
		slog.Debug("skipping orphan PGID reap because no spawn timestamp was recorded", "pgid", pgid)
		return
	}
	actualStart, actualPGID, ok := processBSDIdentity(pgid)
	if !ok {
		return
	}
	if actualPGID != pgid {
		slog.Warn("refusing to signal PID that is no longer its own process group leader",
			"pgid", pgid, "actual_pgid", actualPGID)
		return
	}
	diff := actualStart - *expectedStartedAt
	if diff < 0 {
		diff = -diff
	}
	if diff > 2 {
		slog.Warn("refusing to signal PGID whose start time does not match interrupted session",
			"pgid", pgid, "expected", *expectedStartedAt, "actual", actualStart)
		return
	}

	if err := unix.Kill(-int(pgid), 0); err == nil {
		slog.Warn("terminating verified orphaned session process group from prior daemon", "pgid", pgid)
		_ = unix.Kill(-int(pgid), syscall.SIGTERM)
		time.Sleep(200 * time.Millisecond)
		if unix.Kill(-int(pgid), 0) == nil {
			_ = unix.Kill(-int(pgid), syscall.SIGKILL)
		}
	}
}
