package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultGitTimeout = 2 * time.Minute
	maxGitOutput      = 64 << 20
	// emptyTree is git's well-known empty tree (SHA-1), used as the
	// attribute source so work-tree .gitattributes are ignored.
	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

// gitRunner runs git against one work tree with a fixed, hardened
// environment: no system or global config, hooks, fsmonitor, user excludes,
// attributes files or replace objects, explicit GIT_DIR and GIT_WORK_TREE, a
// ceiling directory and a timeout on every call.
//
// GIT_ATTR_SOURCE needs git 2.40; the spike image ships 2.39, where it is
// ignored. Nothing here depends on it: the base commit is written with
// fast-import and export hashes the bytes on disk itself.
type gitRunner struct {
	path    string
	repo    string // work tree; GIT_DIR is <repo>/.git
	ceiling string // GIT_CEILING_DIRECTORIES
	index   string // GIT_INDEX_FILE; "" for the repository's own index
	procs   *procs
	timeout time.Duration
}

func (g gitRunner) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	full := append([]string{
		"-c", "core.autocrlf=false",
		"-c", "core.quotePath=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.excludesFile=" + os.DevNull,
		"-c", "core.attributesFile=" + os.DevNull,
		"-c", "commit.gpgSign=false",
		"-c", "init.defaultBranch=main",
	}, args...)
	cmd := exec.Command(g.path, full...)
	cmd.Dir = g.repo
	env := make([]string, 0, len(os.Environ())+16)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"GIT_DIR="+filepath.Join(g.repo, ".git"),
		"GIT_WORK_TREE="+g.repo,
		"GIT_CEILING_DIRECTORIES="+g.ceiling,
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_ATTR_SOURCE="+emptyTree,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+baseCommitAuthor,
		"GIT_AUTHOR_EMAIL="+baseCommitEmail,
		"GIT_AUTHOR_DATE="+baseCommitDate,
		"GIT_COMMITTER_NAME="+baseCommitAuthor,
		"GIT_COMMITTER_EMAIL="+baseCommitEmail,
		"GIT_COMMITTER_DATE="+baseCommitDate,
	)
	if g.index != "" {
		env = append(env, "GIT_INDEX_FILE="+g.index)
	}
	cmd.Env = env
	timeout := g.timeout
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	out, stderr, code, err := runCmd(ctx, g.procs, cmd, stdin, timeout)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d", code)
	}
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, fmt.Errorf("git %s: %v: %s", args[0], err, msg)
	}
	return out, nil
}

// runCmd runs cmd in its own process group with pipes for stdio, so it works
// with or without reaping, and kills the group on timeout or when ctx ends.
func runCmd(ctx context.Context, p *procs, cmd *exec.Cmd, stdin io.Reader, timeout time.Duration) (stdout, stderr []byte, code int, err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var inW io.WriteCloser
	if stdin != nil {
		if inW, err = cmd.StdinPipe(); err != nil {
			return nil, nil, -1, err
		}
	}
	outR, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, -1, err
	}
	errR, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, -1, err
	}
	wait, err := p.start(cmd)
	if err != nil {
		return nil, nil, -1, err
	}
	pid := cmd.Process.Pid
	var timedOut atomic.Bool
	kill := func() {
		timedOut.Store(true)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	timer := time.AfterFunc(timeout, kill)
	stopCtx := context.AfterFunc(ctx, kill)

	var wg sync.WaitGroup
	var outB, errB bytes.Buffer
	if inW != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(inW, stdin)
			_ = inW.Close()
			if pr, ok := stdin.(*io.PipeReader); ok {
				_ = pr.CloseWithError(io.ErrClosedPipe)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&outB, io.LimitReader(outR, maxGitOutput))
		_, _ = io.Copy(io.Discard, outR)
		_ = outR.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&errB, io.LimitReader(errR, 64<<10))
		_, _ = io.Copy(io.Discard, errR)
		_ = errR.Close()
	}()
	wg.Wait()
	code, err = wait()
	timer.Stop()
	stopCtx()
	if err == nil && timedOut.Load() {
		err = fmt.Errorf("killed after %s or cancellation", timeout)
	}
	if err == nil && outB.Len() >= maxGitOutput {
		err = fmt.Errorf("output exceeds %d bytes", maxGitOutput)
	}
	return outB.Bytes(), errB.Bytes(), code, err
}
