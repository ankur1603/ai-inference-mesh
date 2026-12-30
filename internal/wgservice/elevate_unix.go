//go:build !windows

package wgservice

import (
	"context"
	"errors"
	"os"
	"runtime"
)

const appleElevation = `on run argv
	set commandText to ""
	repeat with itemValue in argv
		set commandText to commandText & space & quoted form of (itemValue as text)
	end repeat
	do shell script commandText with administrator privileges
end run`

func programFiles() string { return "" }

func elevate(ctx context.Context, binary string, args ...string) error {
	if os.Geteuid() == 0 {
		_, err := run(ctx, binary, args...)
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		if ctx.Value(unattendedKey{}) == true {
			return errors.New("WireGuard needs local approval. Check the tunnel service and enable automatic recovery if needed")
		}
		_, err := run(ctx, "/usr/bin/osascript", append([]string{"-e", appleElevation, binary}, args...)...)
		return err
	case "linux":
		_, err := run(ctx, "/usr/bin/pkexec", append([]string{binary}, args...)...)
		return err
	default:
		return errors.New("local WireGuard service management is unavailable on this OS")
	}
}
