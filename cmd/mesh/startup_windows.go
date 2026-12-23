package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func startupWindowsTool() string {
	base, err := windows.GetSystemDirectory()
	if err != nil {
		return `C:\Windows\System32\schtasks.exe`
	}
	return filepath.Join(base, "schtasks.exe")
}

func (j startupJob) windowsTask() ([]byte, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	arguments := make([]string, len(j.args))
	for index, arg := range j.args {
		arguments[index] = windows.EscapeArg(arg)
	}
	sid := startupXML(user.User.Sid.String())
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
<Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%s</UserId></LogonTrigger></Triggers>
<Principals><Principal id="MeshUser"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
<StartWhenAvailable>true</StartWhenAvailable><ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
<RestartOnFailure><Interval>PT1M</Interval><Count>3</Count></RestartOnFailure></Settings>
<Actions Context="MeshUser"><Exec><Command>%s</Command><Arguments>%s</Arguments><WorkingDirectory>%s</WorkingDirectory></Exec></Actions>
</Task>
`, sid, sid, startupXML(j.mesh), startupXML(strings.Join(arguments, " ")), startupXML(j.workdir)), nil
}
