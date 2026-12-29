package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

const (
	providerID   = "pairwithme"
	maxTaskBytes = 16 << 20
	maxRecord    = 16 << 20 // largest pi RPC record kept; longer ones are skipped
	maxNudges    = 1        // extra prompts asking pi to call done or blocked
)

// Config configures one run. Zero fields take the defaults noted.
type Config struct {
	PiPath    string // pi binary
	WorkRoot  string // /work
	AgentDir  string // PI_CODING_AGENT_DIR; default <WorkRoot>/home/.pi
	GitPath   string // default "git"
	Extension string // bundled pi extension, if present

	// Reap makes the agent a child subreaper (Linux) that reaps every child
	// and kills every remaining descendant when pi exits.
	Reap bool

	ExtraEnv []string // appended to pi's environment (tests)

	SendChat             func([]byte)
	SendRepositorySearch func(sandbox.RepositorySearchRequest)
	ToolLog              func(message, activity string) // tool starts only; ordinary diagnostics do not count
	Progress             func(sandbox.Progress)
	finishNudge          string // optional task-specific RPC reminder
}

func (c *Config) defaults() {
	if c.WorkRoot == "" {
		c.WorkRoot = "/work"
	}
	if c.AgentDir == "" {
		c.AgentDir = filepath.Join(c.WorkRoot, "home", ".pi")
	}
	if c.GitPath == "" {
		c.GitPath = "git"
	}
}

func (c *Config) repoDir() string    { return filepath.Join(c.WorkRoot, "repo") }
func (c *Config) cacheDir() string   { return filepath.Join(c.WorkRoot, "cache") }
func (c *Config) sessionDir() string { return filepath.Join(c.WorkRoot, "session") }
func (c *Config) contextDir() string { return filepath.Join(c.WorkRoot, "context") }

// execute constructs the immutable result.
// All descendants are stopped before it returns.
func execute(ctx context.Context, cfg Config, in *bufio.Reader, log func(string)) (result sandbox.Result) {
	cfg.defaults()
	defer func() {
		if result.Outcome == sandbox.OutcomeFailed && result.Failure == "" {
			result.Failure = sandbox.FailureAgent
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				result.Failure = sandbox.FailureTimeout
			}
		}
	}()
	fail := func(format string, args ...any) sandbox.Result {
		code := sandbox.FailureAgent
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = sandbox.FailureTimeout
		}
		return sandbox.Result{Outcome: sandbox.OutcomeFailed, Failure: code, Error: fmt.Sprintf(format, args...)}
	}
	for _, d := range []string{cfg.repoDir(), cfg.sessionDir(), cfg.contextDir(), cfg.AgentDir,
		filepath.Join(cfg.cacheDir(), "tmp"), filepath.Join(cfg.cacheDir(), "go-build")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fail("prepare %s: %v", d, err)
		}
	}
	task, err := readTask(in)
	if err != nil {
		return fail("task: %v", err)
	}
	if !task.ReportProgress {
		cfg.Progress = nil
	}
	report := func(phase string, failed bool) {
		if cfg.Progress != nil {
			cfg.Progress(sandbox.Progress{Phase: phase, Failed: failed})
		}
	}
	report("prepare_start", false)
	if task.TimeoutSecs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(task.TimeoutSecs)*time.Second)
		defer cancel()
	}
	if err := receiveArchive(in, task.ArchiveSize, task.ArchiveSHA256, cfg.cacheDir(), cfg.repoDir()); err != nil {
		return fail("intake: %v", err)
	}
	if task.GoBundleSize != 0 || task.GoBundleSHA256 != "" {
		if !task.Export {
			return fail("Go dependency bundle requires an implementation task")
		}
		proxy, err := sandbox.InstallGoBundle(ctx, in, task.GoBundleSize, task.GoBundleSHA256, cfg.cacheDir())
		if err != nil {
			return fail("install Go dependencies: %v", err)
		}
		cfg.ExtraEnv = append(append([]string(nil), cfg.ExtraEnv...), "GOPROXY=file://"+proxy, "GOFLAGS=-mod=readonly")
	}
	p := newProcs(cfg.Reap)
	if cfg.Reap {
		if err := setSubreaper(true); err != nil {
			log(fmt.Sprintf("PR_SET_CHILD_SUBREAPER: %v", err))
		}
		reapCtx, reapCancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { p.loop(reapCtx); close(done) }()
		defer func() { reapCancel(); <-done; _ = setSubreaper(false) }()
	}
	defer func() {
		killDescendantsIf(cfg.Reap)
	}()
	g := gitRunner{path: cfg.GitPath, repo: cfg.repoDir(), ceiling: cfg.WorkRoot, procs: p}
	base, err := commitBase(ctx, g)
	if err != nil {
		return fail("base commit: %v", err)
	}
	if err := writeContext(cfg.contextDir(), task.Context); err != nil {
		return fail("context: %v", err)
	}
	var search func(sandbox.RepositorySearchRequest)
	if slices.Contains(task.Tools, sandbox.RepositorySearchTool) || slices.Contains(task.Tools, sandbox.RepositoryBrowseTool) {
		search = cfg.SendRepositorySearch
	}
	var code *codeSearch
	if search != nil && !task.Export && slices.Contains(task.Tools, sandbox.FindCodeTool) {
		code = &codeSearch{scratch: cfg.cacheDir()}
	}
	baseURL, closeRelay, err := startRelay(in, cfg.SendChat, search, code)
	if err != nil {
		return fail("start model relay: %v", err)
	}
	defer closeRelay()
	if search != nil {
		cfg.finishNudge = "You stopped without ending the run. Call done with the answer supported by the evidence. If it is insufficient, say so and summarize what you actually checked and what remains unverified."
		searchURL := strings.TrimSuffix(baseURL, "/v1") + sandbox.RepositorySearchPath
		cfg.ExtraEnv = append(append([]string(nil), cfg.ExtraEnv...), "PAIRWITHME_REPOSITORY_SEARCH_URL="+searchURL)
		if slices.Contains(task.Tools, sandbox.RepositorySearchTool) {
			cfg.ExtraEnv = append(cfg.ExtraEnv, "PAIRWITHME_REPOSITORY_ISSUE_SEARCH=1")
		}
		if slices.Contains(task.Tools, sandbox.RepositoryBrowseTool) {
			cfg.ExtraEnv = append(cfg.ExtraEnv, "PAIRWITHME_REPOSITORY_BROWSE=1")
		}
		if code != nil {
			cfg.ExtraEnv = append(cfg.ExtraEnv, "PAIRWITHME_FIND_CODE=1")
		}
		if slices.Contains(task.Tools, sandbox.RepositoryPullDiffTool) {
			cfg.ExtraEnv = append(cfg.ExtraEnv, "PAIRWITHME_REPOSITORY_PR_DIFF=1")
		}
	}
	args, err := preparePi(cfg, task, baseURL)
	if err != nil {
		return fail("pi config: %v", err)
	}
	log(fmt.Sprintf("starting pi for run %s", task.RunID))
	report("prepare_end", false)
	stats, piErr := runPi(ctx, cfg, p, args, task.RunID, task.Prompt, task.MaxTurns, log)

	killDescendantsIf(cfg.Reap)
	result = readMarkers(cfg.WorkRoot)
	result.Turns, result.ToolCalls = stats.Turns, stats.ToolCalls
	if result.Outcome == "" {
		msg := "pi ended without calling done or blocked"
		if piErr != nil {
			msg = piErr.Error()
		}
		result.Outcome, result.Error = sandbox.OutcomeFailed, msg
	}
	if task.Export && result.Outcome == sandbox.OutcomeDone {
		report("export_start", false)
		g.index = filepath.Join(cfg.cacheDir(), "export.index")
		exportCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := exportChanges(exportCtx, g, base, false)
		report("export_end", err != nil)
		if err != nil {
			if errors.Is(err, errExportTooLarge) {
				return sandbox.Result{Outcome: sandbox.OutcomeFailed, Failure: sandbox.FailureExportSize}
			}
			return fail("export: %v", err)
		}
		result.Changes, result.Rejected = res.Changes, res.Rejected
	}
	return result
}

func readTask(in *bufio.Reader) (sandbox.Task, error) {
	var t sandbox.Task
	line, err := in.ReadSlice('\n')
	for errors.Is(err, bufio.ErrBufferFull) && len(line) < maxTaskBytes {
		var more []byte
		more, err = in.ReadSlice('\n')
		line = append(append([]byte(nil), line...), more...)
	}
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(line, &t); err != nil {
		return t, err
	}
	switch {
	case t.Model.ID == "" || t.Model.API != "openai-completions":
		return t, errors.New("model id and openai-completions api are required")
	case strings.ContainsAny(t.Model.ID, "\x00\n"):
		return t, errors.New("invalid model id")
	case len(t.Tools) == 0:
		return t, errors.New("tools are required")
	case strings.TrimSpace(t.Prompt) == "":
		return t, errors.New("prompt is required")
	}
	for _, tool := range t.Tools {
		if tool == "" || strings.ContainsAny(tool, ", \x00\n") {
			return t, fmt.Errorf("invalid tool name %q", tool)
		}
	}
	return t, nil
}

// writeContext writes the task's context files. Names are single path
// segments; the prompt refers to them as /work/context/<name>.
func writeContext(dir string, files map[string]string) error {
	for name, content := range files {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			return fmt.Errorf("invalid context file name %q", name)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// preparePi writes pi's model and settings files and returns its arguments.
func preparePi(cfg Config, t sandbox.Task, baseURL string) ([]string, error) {
	instructions := filepath.Join(cfg.WorkRoot, "instructions.md")
	if err := os.WriteFile(instructions, []byte(t.Instructions), 0o644); err != nil {
		return nil, err
	}
	model := map[string]any{"id": t.Model.ID, "reasoning": t.Model.Reasoning}
	if t.Model.ContextWindow > 0 {
		model["contextWindow"] = t.Model.ContextWindow
	}
	if t.Model.MaxTokens > 0 {
		model["maxTokens"] = t.Model.MaxTokens
	}
	models := map[string]any{"providers": map[string]any{providerID: map[string]any{
		"baseUrl": baseURL,
		"api":     t.Model.API,
		"apiKey":  "local-relay",
		"models":  []any{model},
	}}}
	if err := writeJSON(filepath.Join(cfg.AgentDir, "models.json"), models); err != nil {
		return nil, err
	}
	if err := writeJSON(filepath.Join(cfg.AgentDir, "settings.json"), map[string]any{"compaction": map[string]any{"enabled": true}}); err != nil {
		return nil, err
	}
	args := []string{"--mode", "rpc", "--session-dir", cfg.sessionDir(), "--model", providerID + "/" + t.Model.ID}
	if t.Thinking != "" {
		args = append(args, "--thinking", t.Thinking)
	}
	// Project discovery stays off, so a repository cannot load code into
	// pi's own runtime. Only the bundled extension is loaded, and its done
	// and blocked tools are always enabled: --tools limits pi to the names
	// it lists, extension tools included.
	tools := append([]string(nil), t.Tools...)
	var ext []string
	if cfg.Extension != "" {
		if st, err := os.Stat(cfg.Extension); err == nil && !st.IsDir() {
			ext = []string{"--extension", cfg.Extension}
			tools = append(tools, "done", "blocked")
		}
	}
	args = append(args, "--tools", strings.Join(dedupeStrings(tools), ","), "--append-system-prompt", instructions)
	args = append(args, ext...)
	args = append(args, "--offline", "--no-approve", "--no-mcp", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-context-files")
	// Only implementation tasks have a checked-out snapshot and local file tools.
	// Explicit --skill paths are honored even with --no-skills.
	if t.Export {
		skills, err := repositorySkillPaths(cfg.repoDir())
		if err != nil {
			return nil, fmt.Errorf("discover repository skills: %w", err)
		}
		for _, skill := range skills {
			args = append(args, "--skill", "./"+skill)
		}
	}
	return args, nil
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

type piStats struct {
	Turns     int
	ToolCalls map[string]int
}

// Inherit only the sandbox image's shell and toolchain settings. Secrets
// must stay outside the pod entirely, since tools can inspect other processes.
func piEnvironment() []string {
	var env []string
	for _, key := range []string{
		"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "TZ", "DO_NOT_TRACK",
		"npm_config_cache", "npm_config_store_dir", "COREPACK_HOME", "COREPACK_ENABLE_DOWNLOAD_PROMPT",
		"GOTOOLCHAIN", "GOFLAGS", "GOPROXY", "GOSUMDB", "GOPATH", "GOMODCACHE", "GOCACHE",
		"PIP_CACHE_DIR", "PIP_BREAK_SYSTEM_PACKAGES", "PYTHONUSERBASE",
	} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// runPi starts pi, sends the prompt and waits for the agent to finish. If pi
// stops without calling done or blocked it is nudged once. It returns the
// observed turn and tool execution totals, including on failure.
func runPi(ctx context.Context, cfg Config, p *procs, args []string, runID, prompt string, maxTurns int, log func(string)) (stats piStats, err error) {
	cmd := exec.Command(cfg.PiPath, args...)
	cmd.Dir = cfg.repoDir()
	cmd.Env = append(piEnvironment(), "PI_CODING_AGENT_DIR="+cfg.AgentDir, "PAIRWITHME_WORK="+cfg.WorkRoot, "PAIRWITHME_RUN_ID="+runID)
	cmd.Env = append(cmd.Env, cfg.ExtraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return stats, err
	}
	// Own the read end: exec.Wait must not close it before buffered exit
	// records have been consumed (a fast pi exit otherwise loses totals).
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return stats, err
	}
	defer stdout.Close()
	cmd.Stdout = stdoutWriter
	cmd.Stderr = io.Discard // Pi diagnostics may include prompt or provider data.
	wait, err := p.start(cmd)
	_ = stdoutWriter.Close()
	if err != nil {
		return stats, err
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() { _, _ = wait(); close(exited) }()
	stopPi := func() {
		_ = stdin.Close()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			killDescendantsIf(cfg.Reap)
			<-exited
		}
	}
	defer stopPi()

	send := func(id, message string) error {
		b, _ := json.Marshal(map[string]string{"id": id, "type": "prompt", "message": message})
		_, err := stdin.Write(append(b, '\n'))
		return err
	}
	if err := send("prompt-0", prompt); err != nil {
		return stats, fmt.Errorf("send prompt: %w", err)
	}

	records := make(chan piRecord, 64)
	go readRecords(stdout, records)
	nudges, modelErr := 0, ""
	progress := piProgress{send: cfg.Progress}
	for {
		select {
		case <-ctx.Done():
			log("run deadline reached; stopping pi")
			return stats, fmt.Errorf("run timed out after %d turns", stats.Turns)
		case rec, ok := <-records:
			if !ok {
				return stats, errors.New("pi exited")
			}
			progress.observe(rec, stats.Turns+1)
			switch rec.Type {
			case "turn_end":
				stats.Turns++
				if hasMarker(cfg.WorkRoot) {
					return stats, nil
				}
				if maxTurns > 0 && stats.Turns >= maxTurns {
					return stats, errors.New("model turn limit reached")
				}
			case "tool_execution_start":
				if rec.ToolName != "" {
					if stats.ToolCalls == nil {
						stats.ToolCalls = make(map[string]int)
					}
					stats.ToolCalls[rec.ToolName]++
				}
				summary := toolSummary(rec.ToolName, rec.Args)
				msg := fmt.Sprintf("turn %d: %s %s", stats.Turns+1, rec.ToolName, summary)
				if cfg.ToolLog != nil && rec.ToolName != "" {
					cfg.ToolLog(msg, rec.ToolName+": "+summary)
				} else {
					log(msg)
				}
			case "tool_execution_end":
				if d := time.Duration(rec.DurationMs * float64(time.Millisecond)); rec.IsError || d >= slowTool {
					status := "finished"
					if rec.IsError {
						status = "failed"
					}
					log(fmt.Sprintf("turn %d: %s %s after %s", stats.Turns+1, rec.ToolName, status, d.Round(time.Second)))
				}
			case "response":
				if rec.Success != nil && !*rec.Success {
					return stats, fmt.Errorf("pi refused %s: %s", rec.Command, rec.Error)
				}
			case "message_end":
				// The last assistant message says whether the model call failed;
				// pi has already retried what it considers transient.
				if m := rec.Message; m != nil && m.Role == "assistant" {
					modelErr = ""
					if m.StopReason == "error" {
						modelErr = m.ErrorMessage
					}
				}
			case "agent_settled":
				// agent_end can be followed by retries or compaction; only
				// agent_settled means pi is idle and will accept a prompt.
				if hasMarker(cfg.WorkRoot) {
					return stats, nil
				}
				if modelErr != "" {
					return stats, fmt.Errorf("model request failed: %s", modelErr)
				}
				if rec.Aborted || nudges >= maxNudges {
					return stats, nil
				}
				nudges++
				if cfg.Progress != nil {
					cfg.Progress(sandbox.Progress{Phase: "harness_nudge", Attempt: nudges})
				}
				log("pi stopped without done or blocked; asking it to finish")
				nudge := cfg.finishNudge
				if nudge == "" {
					nudge = "You stopped without ending the run. Call the done tool with your result, or the blocked tool if you cannot continue."
				}
				if err := send(fmt.Sprintf("prompt-%d", nudges), nudge); err != nil {
					return stats, err
				}
			}
		}
	}
}

type piRecord struct {
	Type         string     `json:"type"`
	Command      string     `json:"command"`
	Success      *bool      `json:"success"`
	Error        string     `json:"error"`
	Aborted      bool       `json:"aborted"`
	Message      *piMessage `json:"message"`
	Attempt      int        `json:"attempt"`
	ErrorMessage string     `json:"errorMessage"`

	// tool_execution_start and tool_execution_end
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	IsError    bool            `json:"isError"`
	DurationMs float64         `json:"durationMs"`
}

// slowTool is how long a tool runs before its end is logged too.
const slowTool = time.Minute

// toolSummary is a one-line description of a tool call for progress logs:
// the command for bash, the path for file tools, otherwise the arguments.
func toolSummary(tool string, raw json.RawMessage) string {
	var args map[string]any
	_ = json.Unmarshal(raw, &args)
	var s string
	for _, key := range []string{"command", "path", "pattern"} {
		if v, ok := args[key].(string); ok {
			s = v
			break
		}
	}
	if s == "" && len(raw) > 0 && string(raw) != "{}" && string(raw) != "null" {
		s = string(raw)
	}
	suffix := ""
	if path, ok := args["path"].(string); ok && path != "" && (tool == "edit" || tool == "write") {
		s = path // never include content or replacements for file tools
		if tool == "edit" {
			if edits, ok := args["edits"].([]any); ok {
				valid := true
				for _, edit := range edits {
					m, ok := edit.(map[string]any)
					_, oldOK := m["oldText"].(string)
					_, newOK := m["newText"].(string)
					valid = valid && ok && oldOK && newOK
				}
				if valid {
					suffix = fmt.Sprintf(" (%d edits)", len(edits))
				}
			} else if _, present := args["edits"]; !present {
				_, oldOK := args["oldText"].(string)
				_, newOK := args["newText"].(string)
				if oldOK && newOK {
					suffix = " (1 edits)"
				}
			}
		} else if content, ok := args["content"].(string); ok {
			lines := strings.Count(content, "\n")
			if content != "" && !strings.HasSuffix(content, "\n") {
				lines++
			}
			suffix = fmt.Sprintf(" (%d lines)", lines)
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxSummary-len(suffix) {
		s = string(r[:maxSummary-len(suffix)]) + "…"
	}
	return s + suffix
}

const maxSummary = 160

type piMessage struct {
	Role         string   `json:"role"`
	StopReason   string   `json:"stopReason"`
	ErrorMessage string   `json:"errorMessage"`
	Usage        *piUsage `json:"usage"`
}

// piUsage is an assistant message's provider-reported token usage.
type piUsage struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cacheRead"`
}

// readRecords decodes pi's LF-separated RPC records. U+2028 and U+2029 stay
// inside their record. Oversized or non-JSON lines are skipped.
func readRecords(r io.Reader, out chan<- piRecord) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	skipping := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !skipping && len(buf)+len(chunk) > maxRecord {
			skipping, buf = true, nil // too large: discard up to the next LF
		}
		if !skipping {
			buf = append(buf, chunk...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !skipping && len(buf) > 0 {
			var rec piRecord
			if json.Unmarshal(buf, &rec) == nil && rec.Type != "" {
				out <- rec
			}
		}
		buf, skipping = buf[:0], false
		if err != nil {
			return
		}
	}
}

func hasMarker(work string) bool {
	for _, name := range []string{"done.json", "blocked.json"} {
		if _, err := os.Stat(filepath.Join(work, name)); err == nil {
			return true
		}
	}
	return false
}

// readMarkers turns the extension's done or blocked marker into a result.
// Done wins when both exist.
func readMarkers(work string) sandbox.Result {
	var done struct {
		Summary   string              `json:"summary"`
		Title     string              `json:"title"`
		Tests     []string            `json:"tests"`
		Complete  *bool               `json:"complete"`
		Remaining []sandbox.Remaining `json:"remaining"`
	}
	if b, err := readLimited(filepath.Join(work, "done.json"), 256<<10); err == nil && json.Unmarshal(b, &done) == nil {
		return sandbox.Result{Outcome: sandbox.OutcomeDone, Summary: done.Summary, Title: done.Title, Tests: done.Tests, Complete: done.Complete, Remaining: done.Remaining}
	}
	var blocked struct {
		Reason string `json:"reason"`
		Detail string `json:"detail"`
	}
	if b, err := readLimited(filepath.Join(work, "blocked.json"), 256<<10); err == nil && json.Unmarshal(b, &blocked) == nil {
		return sandbox.Result{Outcome: sandbox.OutcomeBlocked, Reason: blocked.Reason, Detail: blocked.Detail}
	}
	return sandbox.Result{}
}

func killDescendantsIf(reap bool) {
	if reap {
		killDescendants()
	}
}
