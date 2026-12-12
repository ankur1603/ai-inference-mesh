package localworker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Process owns one worker group and can replace it without closing the HTTP API.
type Process struct {
	mu     sync.Mutex
	python string
	args   []string
	socket string
	active *runningWorker
}

type runningWorker struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func NewProcess(python string, args []string, socket string) *Process {
	return &Process{python: python, args: append(args, "--socket", socket), socket: socket}
}

func (p *Process) Ensure(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != nil {
		select {
		case <-p.active.done:
			p.stop()
		default:
			return nil
		}
	}
	return p.start(ctx)
}

func (p *Process) Restart(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop()
	return p.start(ctx)
}

func (p *Process) Done() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active.done
}

func (p *Process) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop()
}

func (p *Process) stop() {
	if p.active == nil {
		return
	}
	// The launcher can exit before its ranks have released the ring ports.
	group := -p.active.cmd.Process.Pid
	_ = syscall.Kill(group, syscall.SIGKILL)
	<-p.active.done
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(group, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	p.active = nil
}

func (p *Process) start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(p.socket); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale worker socket: %w", err)
	}
	cmd := exec.Command(p.python, p.args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start MLX worker: %w", err)
	}
	worker := &runningWorker{cmd: cmd, done: make(chan struct{})}
	p.active = worker
	go func() {
		worker.err = cmd.Wait()
		close(worker.done)
	}()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-worker.done:
			p.stop()
			if worker.err == nil {
				return fmt.Errorf("MLX worker exited unexpectedly during startup")
			}
			return fmt.Errorf("MLX worker exited during startup: %w", worker.err)
		case <-ctx.Done():
			p.stop()
			return fmt.Errorf("wait for MLX worker: %w", ctx.Err())
		case <-ticker.C:
			if info, err := os.Stat(p.socket); err == nil && info.Mode()&os.ModeSocket != 0 {
				return nil
			}
		}
	}
}
