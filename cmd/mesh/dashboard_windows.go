package main

import (
	"log"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func openWindowsDashboard(address string) {
	url := "http://" + address + "/"
	go func() {
		dir, err := windows.GetSystemDirectory()
		if err == nil {
			err = exec.Command(filepath.Join(dir, "rundll32.exe"), "url.dll,FileProtocolHandler", url).Run()
		}
		if err != nil {
			log.Printf("could not open the dashboard: %v; visit %s", err, url)
		}
	}()
}
