package localworker

import "os/exec"

func configureProcess(*exec.Cmd) {}

func stopProcess(worker *runningWorker) {
	_ = worker.cmd.Process.Kill()
	<-worker.done
}
