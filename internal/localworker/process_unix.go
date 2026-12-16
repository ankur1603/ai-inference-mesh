//go:build unix

package localworker

import (
	"os/exec"
	"syscall"
	"time"
)

func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func stopProcess(worker *runningWorker) {
	// The launcher can exit before its ranks have released the ring ports.
	group := -worker.cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGKILL)
	<-worker.done
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(group, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}
