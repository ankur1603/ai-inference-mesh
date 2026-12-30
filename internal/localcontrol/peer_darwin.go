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
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		ok = err == nil && cred != nil && cred.Uid == uid
	})
	return err == nil && ok
}
