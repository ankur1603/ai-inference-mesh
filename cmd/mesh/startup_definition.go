package main

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func (j startupJob) definition() ([]byte, error) {
	switch runtime.GOOS {
	case "darwin":
		return j.launchAgent(), nil
	case "linux":
		return j.systemdUnit(), nil
	default:
		return j.windowsTask()
	}
}

func (j startupJob) launchAgent() []byte {
	arguments := append([]string{j.mesh}, j.args...)
	var entries strings.Builder
	for _, argument := range arguments {
		fmt.Fprintf(&entries, "<string>%s</string>\n", startupXML(argument))
	}
	logFile := startupXML(filepath.Join(j.data, "mesh.log"))
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array>%s</array>
<key>WorkingDirectory</key><string>%s</string>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>ThrottleInterval</key><integer>15</integer>
<key>Umask</key><integer>63</integer>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, startupXML(j.label), entries.String(), startupXML(j.workdir), logFile, logFile)
}

func (j startupJob) systemdUnit() []byte {
	quoted := func(arg string) string { return strconv.Quote(strings.ReplaceAll(arg, "%", "%%")) }
	arguments := []string{quoted(j.mesh)}
	for _, argument := range j.args {
		arguments = append(arguments, quoted(argument))
	}
	return fmt.Appendf(nil, `[Unit]
Description=AI Inference Mesh startup (%s)

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=:%s
Restart=on-failure
RestartSec=15s
UMask=0077

[Install]
WantedBy=default.target
`, j.label, quoted(j.workdir), strings.Join(arguments, " "))
}
