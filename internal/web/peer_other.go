//go:build !darwin

package web

import (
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
		if ucred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); err == nil && ucred != nil {
			u := ucred.Uid
			info.UID = &u
			if ucred.Pid > 0 {
				p := int32(ucred.Pid)
				info.PID = &p
				if pgid, err := unix.Getpgid(int(ucred.Pid)); err == nil && pgid > 0 {
					pg := int32(pgid)
					info.PGID = &pg
				}
			}
		}
	})
	return info
}
