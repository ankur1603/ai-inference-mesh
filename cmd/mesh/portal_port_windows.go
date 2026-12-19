package main

import "golang.org/x/sys/windows"

// Winsock reports WSAEADDRINUSE, distinct from Go's Unix compatibility errno.
const portalAddressInUse = windows.WSAEADDRINUSE
