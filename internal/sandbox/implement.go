package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"time"
)

//go:embed prompts/implement-v1.md
var implementInstructions string

// MaxArchiveBytes must also be enforced by the archive producer and agent intake.
const MaxArchiveBytes = 160 << 20

// MaxExportBytes bounds raw changed file content before JSON and event encoding.
const MaxExportBytes = 4 << 20

// Implement runs Pi with a disposable repository and exports changes on done.
func (c *Client) Implement(ctx context.Context, pod AgentPod, id, prompt string, files map[string]string, archive []byte, endpoint Endpoint, timeout time.Duration, maxTurns int) (Result, error) {
	return c.ImplementWithGoBundle(ctx, pod, id, prompt, files, archive, nil, endpoint, timeout, maxTurns)
}

func (c *Client) ImplementWithGoBundle(ctx context.Context, pod AgentPod, id, prompt string, files map[string]string, archive []byte, bundle *GoBundle, endpoint Endpoint, timeout time.Duration, maxTurns int) (Result, error) {
	task, err := newImplementTask(id, prompt, files, archive, endpoint.Model, timeout, maxTurns)
	if err != nil {
		return Result{}, err
	}
	var input io.Reader = bytes.NewReader(archive)
	if bundle != nil {
		task.GoBundleSize, task.GoBundleSHA256 = bundle.Size, bundle.SHA256
		task.Instructions += "\nGo dependencies for the base checkout are available through a local, read-only file proxy. Sandbox networking is disabled. If a missing module version prevents a required check, report the module and version; do not retry network access or change dependencies just to make a check pass."
		input = io.MultiReader(input, io.NewSectionReader(bundle.File, 0, bundle.Size))
	}
	return c.runTask(ctx, pod, task, input, endpoint, timeout)
}

func newImplementTask(id, prompt string, files map[string]string, archive []byte, model Model, timeout time.Duration, maxTurns int) (Task, error) {
	if len(archive) == 0 || len(archive) > MaxArchiveBytes || timeout < time.Second || maxTurns < 1 {
		return Task{}, errors.New("invalid implementation archive or budget")
	}
	digest := sha256.Sum256(archive)
	return Task{
		RunID: id, Prompt: prompt, Instructions: implementInstructions, Context: files, Model: model,
		Tools: []string{"read", "bash", "edit", "write", "done", "blocked"}, Export: true,
		TimeoutSecs: int(timeout.Seconds()), MaxTurns: maxTurns,
		ArchiveSize: int64(len(archive)), ArchiveSHA256: hex.EncodeToString(digest[:]),
	}, nil
}
