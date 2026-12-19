//go:build !windows

package main

import "syscall"

const portalAddressInUse = syscall.EADDRINUSE
