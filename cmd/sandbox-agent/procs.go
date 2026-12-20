package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// procs starts child processes and waits for them.
//
// Without reaping it uses os/exec's Wait. With reaping (the supervisor is PID
// 1 or a child subreaper), orphaned descendants are reparented to the
// supervisor and must be reaped with wait4(-1), which would steal exit
// statuses from os/exec. So in that mode every child is started through
// start, which registers its pid under the same lock the reaper holds, and the
// reaper hands statuses of registered pids to their waiters. os/exec's Wait is
// never called; callers must use pipes (StdinPipe, StdoutPipe, StderrPipe),
// not io.Writer or io.Reader fields that need Wait to finish copying.
type procs struct {
	reap    bool
	mu      sync.Mutex
	waiters map[int]chan syscall.WaitStatus
}

func newProcs(reap bool) *procs {
	return &procs{reap: reap, waiters: map[int]chan syscall.WaitStatus{}}
}

// start starts cmd and returns a function that waits for it and returns its
// exit code (-1 if it was killed by a signal). A nil *procs does not reap.
func (p *procs) start(cmd *exec.Cmd) (wait func() (int, error), err error) {
	if p == nil || !p.reap {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return func() (int, error) {
			err := cmd.Wait()
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode(), nil
			}
			if err != nil {
				return -1, err
			}
			return 0, nil
		}, nil
	}
	p.mu.Lock()
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	ch := make(chan syscall.WaitStatus, 1)
	p.waiters[cmd.Process.Pid] = ch
	p.mu.Unlock()
	return func() (int, error) {
		ws := <-ch
		_ = cmd.Process.Release()
		if ws.Exited() {
			return ws.ExitStatus(), nil
		}
		return -1, nil
	}, nil
}

// loop reaps children until ctx ends. It wakes on SIGCHLD and once a second
// in case signals were coalesced.
func (p *procs) loop(ctx context.Context) {
	if p == nil || !p.reap {
		return
	}
	sig := make(chan os.Signal, 16)
	signal.Notify(sig, syscall.SIGCHLD)
	defer signal.Stop(sig)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		p.reapAll()
		select {
		case <-ctx.Done():
			return
		case <-sig:
		case <-t.C:
		}
	}
}

// reapAll reaps every exited child without blocking.
func (p *procs) reapAll() {
	for {
		p.mu.Lock()
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if pid > 0 {
			if ch, ok := p.waiters[pid]; ok {
				ch <- ws
				delete(p.waiters, pid)
			}
		}
		p.mu.Unlock()
		if pid <= 0 || err != nil {
			return
		}
	}
}

// killDescendants sends SIGKILL to every process descended from the
// supervisor, repeating until none are left or a few rounds pass (a process
// may fork while being killed). As PID 1 that is every other process in the
// pod. Pi's bash tool starts commands in their own process groups, so killing
// pi's group is not enough. Elsewhere it uses descendantPIDs, which is empty
// where /proc is not available.
func killDescendants() {
	self := os.Getpid()
	for range 10 {
		if self == 1 {
			// Signals every process except the caller.
			if err := syscall.Kill(-1, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
				return
			}
		} else {
			pids := descendantPIDs(self)
			if len(pids) == 0 {
				return
			}
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}
