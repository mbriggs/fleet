//go:build darwin

package web

import (
	"math"
	"net"

	"golang.org/x/sys/unix"
)

func extractUdsPeerInfo(c net.Conn) UdsPeerInfo {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return UdsPeerInfo{}
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return UdsPeerInfo{}
	}
	var info UdsPeerInfo
	_ = raw.Control(func(fd uintptr) {
		if cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED); err == nil && cred != nil {
			u := cred.Uid
			info.UID = &u
		}
		if pid, err := unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID); err == nil && pid > 0 && pid <= math.MaxInt32 {
			p := int32(pid)
			info.PID = &p
			if pgid, err := unix.Getpgid(pid); err == nil && pgid > 0 && pgid <= math.MaxInt32 {
				pg := int32(pgid)
				info.PGID = &pg
			}
		}
	})
	return info
}
