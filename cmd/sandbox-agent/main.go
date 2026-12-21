// Command sandbox-agent is the entrypoint of a language sandbox pod. It runs
// one task and exits:
//
//  1. read a sandbox.Task line and the source archive from stdin;
//  2. unpack the archive into /work/repo and commit it as the local base;
//  3. run pi in RPC mode against the model proxy named in the task;
//  4. write a sandbox.Event result line to stdout, with the changed tree
//     when the task asks for it.
//
// Stderr is reserved for diagnostics outside the protocol: pi's own stderr,
// panics, and startup errors before task processing.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

func main() {
	cfg := Config{}
	flag.StringVar(&cfg.PiPath, "pi", "/usr/local/bin/pi", "pi binary")
	flag.StringVar(&cfg.WorkRoot, "work", "/work", "work root (repo, session, home, cache)")
	flag.StringVar(&cfg.GitPath, "git", "git", "git binary")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	cfg.AgentDir = os.Getenv("PI_CODING_AGENT_DIR")
	if cfg.AgentDir == "" {
		cfg.AgentDir = filepath.Join(cfg.WorkRoot, "home", ".pi")
	}
	cfg.Extension = os.Getenv("PAIRWITHME_PI_EXTENSION")
	signal.Ignore(syscall.SIGPIPE)
	// In the pod the agent is PID 1; on Linux it reaps orphans and kills
	// leftover descendants of pi's tools.
	cfg.Reap = runtime.GOOS == "linux"
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	out := &eventWriter{w: bufio.NewWriter(os.Stdout)}
	cfg.SendChat = func(body []byte) { out.write(sandbox.Event{Type: sandbox.EventChat, Chat: body}) }
	stopBeat := out.heartbeat(heartbeatEvery)
	cfg.ToolLog = func(msg, activity string) {
		out.write(sandbox.Event{Type: sandbox.EventLog, Msg: msg, Activity: activity})
	}
	result := execute(ctx, cfg, bufio.NewReaderSize(os.Stdin, 1<<20), func(msg string) {
		out.write(sandbox.Event{Type: sandbox.EventLog, Msg: msg})
	})
	stopBeat()
	out.write(sandbox.Event{Type: sandbox.EventResult, Result: &result})
}

// heartbeatEvery keeps the attached stdout busy. The cluster's API server
// closes an attach stream after five idle minutes, and a long build or test
// can be silent for longer than that.
const heartbeatEvery = 30 * time.Second

// eventWriter serializes event lines from the run and the heartbeat.
type eventWriter struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func (e *eventWriter) write(ev sandbox.Event) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_, _ = e.w.Write(append(b, '\n'))
	_ = e.w.Flush()
}

// heartbeat writes a heartbeat event every interval until the returned
// function is called; that function returns after the last write.
func (e *eventWriter) heartbeat(every time.Duration) func() {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				e.write(sandbox.Event{Type: sandbox.EventHeartbeat})
			}
		}
	}()
	return func() { close(done); <-stopped }
}
