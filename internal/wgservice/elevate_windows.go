package wgservice

import (
	"context"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func programFiles() string {
	path, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, windows.KF_FLAG_DEFAULT)
	if err != nil {
		return `C:\Program Files`
	}
	return path
}

func elevate(ctx context.Context, binary string, args ...string) error {
	if windows.GetCurrentProcessToken().IsElevated() {
		_, err := run(ctx, binary, args...)
		return err
	}
	base, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	quoted := make([]string, len(args))
	for index, arg := range args {
		quoted[index] = windows.EscapeArg(arg)
	}
	literal := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	command := "$p = Start-Process -Verb RunAs -Wait -PassThru -FilePath " + literal(binary) +
		" -ArgumentList " + literal(strings.Join(quoted, " ")) + "; exit $p.ExitCode"
	_, err = run(ctx, filepath.Join(base, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoProfile", "-NonInteractive", "-Command", command)
	return err
}
