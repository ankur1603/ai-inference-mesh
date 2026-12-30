//go:build !darwin && !linux

package localcontrol

import "net"

func authorized(*net.UnixConn, uint32) bool { return false }
