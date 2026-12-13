//go:build darwin

package ipc

import (
	"fmt"
	"math"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func verifyPeerUID(conn net.Conn, socketPath string) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("expected UnixConn for %s", socketPath)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("reading daemon socket peer credentials: %w", err)
	}
	var cred *unix.Xucred
	var sysErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sysErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return fmt.Errorf("reading daemon socket peer credentials: %w", err)
	}
	if sysErr != nil || cred == nil {
		return fmt.Errorf("reading daemon socket peer credentials: %w", sysErr)
	}
	euid := os.Geteuid()
	if euid < 0 || uint64(euid) > math.MaxUint32 {
		return fmt.Errorf("invalid effective uid %d", euid)
	}
	expectedUID := uint32(euid)
	if cred.Uid != expectedUID {
		return fmt.Errorf("refusing to communicate with daemon socket %s owned by uid %d (expected %d)", socketPath, cred.Uid, expectedUID)
	}
	return nil
}
