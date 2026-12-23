//go:build !windows

package main

import "errors"

func startupWindowsTool() string { return "" }

func (startupJob) windowsTask() ([]byte, error) {
	return nil, errors.New("Windows startup task registration is only available on Windows")
}
