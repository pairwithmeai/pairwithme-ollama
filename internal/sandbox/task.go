package sandbox

// The worker and cmd/sandbox-agent speak a one-shot protocol over the pod's
// attached stdin and stdout:
//
//	stdin:  32-byte event key, one JSON Task line, the source gzip tar, then optional Go bundle bytes
//	stdout: encrypted Event lines; result terminates the run.
//
// After the archive, each chat event receives a sequence of ChatReply
// lines on stdin, ending with Done. A repository_search event receives one
// RepositorySearchReply line. A reply with a CodeArchiveHeader is followed
// by exactly that header's Size raw bytes. Only one request is in flight.

// Task is everything one sandbox run needs besides the source archive.
type Task struct {
	RunID          string            `json:"run_id"`
	Prompt         string            `json:"prompt"`
	Instructions   string            `json:"instructions"`
	Context        map[string]string `json:"context,omitempty"` // file name -> content, written under /work/context
	Model          Model             `json:"model"`
	Tools          []string          `json:"tools"`
	Thinking       string            `json:"thinking,omitempty"`
	Export         bool              `json:"export,omitempty"`
	ReportProgress bool              `json:"report_progress,omitempty"`
	TimeoutSecs    int               `json:"timeout_secs"`
	MaxTurns       int               `json:"max_turns,omitempty"`

	ArchiveSize    int64  `json:"archive_size"`
	ArchiveSHA256  string `json:"archive_sha256"`
	GoBundleSize   int64  `json:"go_bundle_size,omitempty"`
	GoBundleSHA256 string `json:"go_bundle_sha256,omitempty"`
}

// Model contains only public settings safe for sandbox tools.
type Model struct {
	API           string `json:"api"` // pi API name, e.g. openai-responses
	ID            string `json:"id"`
	ContextWindow int    `json:"context_window,omitempty"`
	MaxTokens     int    `json:"max_tokens,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

// Event types. A heartbeat carries nothing; it keeps the attach stream from
// going idle while pi runs a long command.
const (
	EventChat             = "chat"
	EventRepositorySearch = "repository_search"
	EventLog              = "log"
	EventHeartbeat        = "heartbeat"
	EventResult           = "result"
	EventProgress         = "progress"
)

// Progress contains lifecycle metadata only, never model text or tool arguments.
type Progress struct {
	Phase        string `json:"phase"`
	Turn         int    `json:"turn,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	Tool         string `json:"tool,omitempty"`
	ToolCalls    int    `json:"tool_calls,omitempty"`
	StopReason   string `json:"stop_reason,omitempty"`
	InputTokens  int64  `json:"input_tokens,omitempty"`
	CacheTokens  int64  `json:"cached_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
	Attempt      int    `json:"attempt,omitempty"`
	Failed       bool   `json:"failed,omitempty"`
}

// Event is one stdout line from the sandbox agent.
type Event struct {
	Chat                    []byte    `json:"chat,omitempty"`
	RepositorySearchRequest           // fields used only by repository_search events
	Activity                string    `json:"activity,omitempty"` // only tool execution starts
	Type                    string    `json:"type"`               // chat, log, heartbeat or result
	Msg                     string    `json:"msg,omitempty"`
	Result                  *Result   `json:"result,omitempty"`
	Progress                *Progress `json:"progress,omitempty"`
}

// Outcomes reported in Result.Outcome.
const (
	OutcomeDone    = "done"
	OutcomeBlocked = "blocked"
	OutcomeFailed  = "failed"
)

const (
	FailureTimeout    = "timeout"
	FailureAgent      = "agent_error"
	FailureExportSize = "export_size"
	FailureModelLimit = "model_call_limit"
)

// StoppedBudget is Result.Stopped when the model proxy refused a call because
// the installation or repository reached its monthly budget.
const StoppedBudget = "budget"

// Result is how the run ended and, when the task asked for it, the changed tree.
type Result struct {
	Failure   string      `json:"failure,omitempty"`
	Outcome   string      `json:"outcome"`
	Summary   string      `json:"summary,omitempty"`  // markdown for the reply comment or PR body
	Complete  *bool       `json:"complete,omitempty"` // nil means complete for older markers
	Remaining []Remaining `json:"remaining,omitempty"`
	Title     string      `json:"title,omitempty"`   // PR title when changes are published
	Reason    string      `json:"reason,omitempty"`  // blocked reason
	Stopped   string      `json:"stopped,omitempty"` // why a done but incomplete run stopped early, such as StoppedBudget
	Detail    string      `json:"detail,omitempty"`
	Tests     []string    `json:"tests,omitempty"`
	Error     string      `json:"error,omitempty"`
	Changes   []Change    `json:"changes,omitempty"`
	Rejected  []Rejected  `json:"rejected,omitempty"`
	Turns     int         `json:"turns,omitempty"`
	// ToolCalls counts nonempty tool names on execution start, including failed and terminal tools.
	ToolCalls map[string]int `json:"tool_calls,omitempty"`
	// RepositoryResearch is set only by the worker after search returned hits.
	RepositoryResearch bool `json:"-"`
}

// IsComplete reports whether the run completed its request. Missing data from
// older done markers retains the original complete behavior.
func (r Result) IsComplete() bool { return r.Complete == nil || *r.Complete }

// Remaining is an unfinished spec item or task and what remains to do.
type Remaining struct {
	Item string `json:"item"`
	Note string `json:"note"`
}

// Change is one changed path against the base tree.
type Change struct {
	Path    string `json:"path"`
	Content []byte `json:"content,omitempty"` // base64 in JSON
	Mode    string `json:"mode,omitempty"`    // "100644" or "100755"
	Delete  bool   `json:"delete,omitempty"`
}

// Rejected is a changed path that cannot be published.
type Rejected struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // symlink, nested_repo, too_large, omitted
}
