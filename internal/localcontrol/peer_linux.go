package localcontrol

import (
	"golang.org/x/sys/unix"
	"net"
)

func authorized(c *net.UnixConn, uid uint32) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	ok := false
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		ok = err == nil && cred != nil && cred.Uid == uid
	})
	return err == nil && ok
}
