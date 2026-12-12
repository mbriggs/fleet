//go:build darwin

package ipc

import (
	"fmt"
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
	expectedUID := uint32(os.Geteuid())
	if cred.Uid != expectedUID {
		return fmt.Errorf("refusing to communicate with daemon socket %s owned by uid %d (expected %d)", socketPath, cred.Uid, expectedUID)
	}
	return nil
}
