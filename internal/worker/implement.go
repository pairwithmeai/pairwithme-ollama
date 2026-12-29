package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/invocation"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	ImplementResultType          = "ai.pairwithme.sandbox.implement.completed.v1"
	implementationPrepTimeout    = 3 * time.Minute
	implementationPublishTimeout = 5 * time.Minute
	// Prep + publication + sandbox startup and result/export grace.
	ImplementationAckOverhead = implementationPrepTimeout + implementationPublishTimeout + 14*time.Minute
	implementationHistory     = 150
	implementationChangeLimit = 100
)

type ImplementationGitHub interface {
	GitHubClient
	UpdateComment(context.Context, int64, string, int64, string) error
	CanImplement(context.Context, int64, int64, string, string, int64) (bool, error)
	ImplementationBase(context.Context, int64, int64, string) (github.ImplementationBase, error)
	ImplementationTree(context.Context, int64, string, string) ([]github.TreeFile, error)
	ImplementationArchive(context.Context, int64, string, string) (github.ImplementationArchive, error)
	StageImplementation(context.Context, int64, string, github.ImplementationBase, string, []github.FileChange) (string, error)
	ImplementationRef(context.Context, int64, string, string) (string, error)
	CreateImplementationRef(context.Context, int64, string, string, string) error
	ImplementationPRs(context.Context, int64, string, string) ([]github.ImplementationPR, error)
	CreateImplementationPR(context.Context, int64, string, string, string, string, string) (github.ImplementationPR, error)
}

type Implementation struct {
	GitHub           ImplementationGitHub
	PrepareGoModules func(ctx context.Context, installation, repository int64, archive []byte) (*sandbox.GoBundle, error)
	Run              func(ctx context.Context, id, prompt string, files map[string]string, archive []byte, bundle *sandbox.GoBundle) (sandbox.Result, error)
}

type implementationRun struct {
	*Implementation
	d      events.GitHubCommandDetected
	appID  int64
	branch string
	react  func(string)
}

func (c Consumer) handleImplement(ctx context.Context, msg queue.Message, d events.GitHubCommandDetected) {
	if c.Implement == nil || d.Comment.Kind != "issue" || d.Comment.Action != "created" || !validSpecDeliveryID(d.DeliveryID) || !github.ValidReferenceRepository(d.Repository.FullName) {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("run.status", "refused"))
		msg.Ack()
		return
	}
	if c.Implement.GitHub == nil || c.Implement.Run == nil || c.GitHubAppID <= 0 {
		slog.ErrorContext(ctx, "implement dispatch is not configured", "message_id", msg.ID)
		msg.Nack()
		return
	}
	hash := sha256.Sum256([]byte(d.DeliveryID))
	react, closeReactions := commentReactions(ctx, c.Reactions, d)
	defer closeReactions()
	run := implementationRun{
		Implementation: c.Implement, d: d, appID: c.GitHubAppID,
		branch: fmt.Sprintf("pairwithme/issue-%d-%x", d.Target.Number, hash[:16]), react: react,
	}
	result, err := run.execute(ctx)
	if err == nil && result != nil {
		react(github.ReactionRocket)
	}
	if result != nil {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("run.status", result.Outcome))
	}
	if err == nil && result != nil && c.Publish != nil {
		err = c.publishImplementationResult(ctx, d, *result)
	}
	if err != nil {
		slog.WarnContext(ctx, "implementation delivery will retry", "message_id", msg.ID, "error", err)
		msg.Nack()
		return
	}
	msg.Ack()
}

func (r implementationRun) access(ctx context.Context) (bool, error) {
	d := r.d
	return r.GitHub.CanImplement(ctx, d.InstallationID, d.Repository.ID, d.Repository.FullName, d.Sender, d.SenderUserID)
}

func (r implementationRun) thread(ctx context.Context) (github.Issue, []github.Comment, error) {
	d := r.d
	issue, err := r.GitHub.Issue(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number)
	if err != nil {
		return issue, nil, err
	}
	comments, err := r.GitHub.RecentComments(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, issue.CommentCount, implementationHistory)
	return issue, comments, err
}

func (r implementationRun) execute(ctx context.Context) (final *implementationResult, err error) {
	d, gh := r.d, r.GitHub
	inst, repo, number := d.InstallationID, d.Repository.FullName, d.Target.Number
	prep, cancelPrep := context.WithTimeout(ctx, implementationPrepTimeout)
	defer cancelPrep()
	prep, preparing := events.StartSpan(prep, "worker.prepare")
	defer func() { events.EndSpan(preparing, err) }()
	allowed, err := r.access(prep)
	if errors.Is(err, github.ErrReferenceDenied) {
		return nil, nil // name didn't resolve to the configured repository ID
	}
	if err != nil {
		return nil, err
	}
	issue, comments, err := r.thread(prep)
	if err != nil {
		return nil, err
	}
	if r.hasTerminal(comments) {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("duplicate", true), attribute.String("run.status", "duplicate"))
		r.react(github.ReactionRocket)
		return nil, nil
	}
	r.react(github.ReactionEyes)
	if !allowed {
		return r.finish(prep, 0, implementationResult{Outcome: "refused"}, "`/implement` requires write access to this repository.")
	}
	if d.Target.IsPullRequest || issue.PullRequest != nil {
		return r.finish(prep, 0, implementationResult{Outcome: "refused"}, "`/implement` works on issues. Post it on the issue you want implemented.")
	}
	if d.Comment.CreatedAt.IsZero() || len(invocation.ImplementGuidance(d.Comment.Body)) > 16<<10 {
		return r.finish(prep, 0, implementationResult{Outcome: "refused"}, "This request is missing its comment timestamp or its guidance exceeds 16 KiB. Post a new `/implement` comment with shorter guidance.")
	}
	state, err := r.publicationState(prep, comments)
	if errors.Is(err, github.ErrImplementationConflict) {
		return r.conflict(prep, 0)
	}
	if err != nil {
		return r.stageError(prep, 0, "checking for an existing draft", "", err)
	}
	if state.ready != nil {
		preparing.SetAttributes(attribute.String("run.status", "resume_publication"))
		preparing.End()
		cancelPrep()
		return r.publish(ctx, *state.ready, state.ref, state.pr)
	}
	prompt, files, proof := r.inputs(issue, comments)
	base, err := gh.ImplementationBase(prep, inst, d.Repository.ID, repo)
	if err != nil {
		return r.stageError(prep, 0, "pinning the source", proof, err)
	}
	proof += "\n- Base commit: `" + base.SHA + "`"
	progress, err := gh.CreateComment(prep, inst, repo, number, r.marker("running")+"\n\nImplementing this issue in an isolated sandbox.\n\n"+proof)
	if err != nil {
		return nil, err
	}
	if progress <= 0 {
		return nil, errors.New("missing implementation progress comment ID")
	}
	source, fetching := events.StartSpan(prep, "worker.prepare.archive")
	archive, err := gh.ImplementationArchive(source, inst, repo, base.SHA)
	events.EndSpan(fetching, err)
	if err != nil {
		return r.stageError(prep, progress, "preparing the source archive", proof, err)
	}
	if archive.Omitted > 0 {
		warning := fmt.Sprintf("%d archive entries were omitted (unsupported or outside the intake limits).", archive.Omitted)
		files["source-notes.txt"] = warning
		proof += "\n- Source: " + warning
	}
	preparing.End()
	cancelPrep()
	var bundle *sandbox.GoBundle
	if r.PrepareGoModules != nil {
		deps, span := events.StartSpan(ctx, "worker.prepare.go_modules")
		deps, cancel := context.WithTimeout(deps, sandbox.GoFetchTimeout)
		bundle, err = r.PrepareGoModules(deps, inst, d.Repository.ID, archive.Data)
		cancel()
		events.EndSpan(span, err)
		if err != nil {
			var depErr *sandbox.GoDependencyError
			body := "Could not prepare the offline Go dependency bundle. Check the fetch pod and cache configuration before retrying."
			if errors.As(err, &depErr) {
				body = depErr.Error() + "."
			}
			if errors.Is(err, context.DeadlineExceeded) {
				body = "Preparing the offline Go dependency bundle timed out."
			}
			slog.WarnContext(ctx, "Go dependency setup failed", "delivery_id", d.DeliveryID, "error", err)
			finish, cancelFinish := context.WithTimeout(ctx, implementationPublishTimeout)
			defer cancelFinish()
			return r.finish(finish, progress, implementationResult{Outcome: sandbox.OutcomeBlocked, Failure: "go_dependency_setup"}, "**Implementation blocked before starting the model**\n\n"+boundedLiteral(neutralizeReplyText(body), 1024)+"\n\n"+proof)
		}
	}
	runCtx := sandbox.WithStartedCallback(ctx, func() { r.react(github.ReactionThumbsUp) })
	result, err := r.Run(runCtx, d.DeliveryID, prompt, files, archive.Data, bundle)
	if bundle != nil {
		bundle.Close()
	}
	archive.Data = nil
	if err != nil {
		return nil, err
	}
	publication, cancel := context.WithTimeout(ctx, implementationPublishTimeout)
	defer cancel()
	publication, publishing := events.StartSpan(publication, "worker.publish.implementation")
	defer func() { events.EndSpan(publishing, err) }()
	if result.Outcome != sandbox.OutcomeDone {
		failure := ""
		if result.Outcome != sandbox.OutcomeBlocked {
			result.Outcome = sandbox.OutcomeFailed
			failure = sandbox.FailureAgent
			if result.Failure == sandbox.FailureTimeout || result.Failure == sandbox.FailureExportSize || result.Failure == sandbox.FailureModelLimit {
				failure = result.Failure
			}
		}
		return r.finish(publication, progress, implementationResult{Outcome: result.Outcome, Failure: failure}, implementationFailure(result)+"\n\n"+proof)
	}
	var tree []github.TreeFile
	if len(result.Changes) > 0 && len(result.Changes) <= implementationChangeLimit {
		tree, err = gh.ImplementationTree(publication, inst, repo, base.Tree)
		if err != nil {
			return r.stageError(publication, progress, "checking the source tree before publication", proof, err)
		}
	}
	changes, skipped, err := filterImplementationChanges(result, archive.Files, tree)
	if err != nil {
		return r.stageError(publication, progress, "validating exported changes", proof, err)
	}
	incomplete := !result.IsComplete() || len(skipped) > 0
	narrative := implementationNarrative(result, skipped)
	if len(changes) == 0 {
		heading := "Finished without any publishable changes."
		outcome := "no_changes"
		if incomplete {
			heading = "Stopped without any publishable changes."
			outcome = "incomplete"
		}
		return r.finish(publication, progress, implementationResult{Outcome: outcome}, heading+"\n\n"+narrative+"\n\n"+proof)
	}
	allowed, err = r.access(publication)
	if err != nil {
		return r.stageError(publication, progress, "rechecking access before publication", proof, err)
	}
	if !allowed {
		return r.lostAccess(publication, progress, proof)
	}
	title := implementationTitle(result.Title, issue.Title, number, incomplete)
	stage, staging := events.StartSpan(publication, "worker.publish.commit")
	commit, err := gh.StageImplementation(stage, inst, repo, base, title+fmt.Sprintf("\n\nRefs #%d", number), changes)
	events.EndSpan(staging, err)
	if err != nil {
		return r.stageError(publication, progress, "staging the draft commit", proof, err)
	}
	record := implementationCheckpoint{Base: base, Commit: commit, Title: title, Narrative: narrative, Provenance: proof, Incomplete: incomplete}
	if err := r.checkpoint(publication, progress, record); err != nil {
		return nil, err
	}
	// Observe the authenticated checkpoint and any competing branch/PR before
	// making the staged commit reachable. Never trust a locally guessed bot ID.
	_, comments, err = r.thread(publication)
	if err != nil {
		return nil, err
	}
	if r.hasTerminal(comments) {
		r.react(github.ReactionRocket)
		return nil, nil
	}
	state, err = r.publicationState(publication, comments)
	if errors.Is(err, github.ErrImplementationConflict) {
		return r.conflict(publication, progress, proof)
	}
	if err != nil {
		return nil, err
	}
	if state.ready == nil {
		return nil, errors.New("implementation checkpoint not yet visible on GitHub")
	}
	return r.publish(publication, *state.ready, state.ref, state.pr)
}

func (r implementationRun) inputs(issue github.Issue, history []github.Comment) (string, map[string]string, string) {
	d := r.d
	trigger := github.Comment{ID: d.Comment.ID, CreatedAt: d.Comment.CreatedAt}
	comments := slices.DeleteFunc(slices.Clone(history), func(cm github.Comment) bool {
		return cm.ID == trigger.ID || cm.CreatedAt.IsZero() || compareComments(cm, trigger) >= 0
	})
	slices.SortFunc(comments, compareComments)
	truncated := len(comments) > maxThreadComments+2 || issue.CommentCount > len(history)
	if len(comments) > maxThreadComments+2 {
		comments = comments[len(comments)-maxThreadComments-2:]
	}
	files := make(map[string]string)
	issueURL := trustedIssueURL(issue.HTMLURL, d.Repository.FullName, d.Target.Number)
	proof := "### Implementation provenance\n- Request: "
	proof += fmt.Sprintf("[issue comment](%s#issuecomment-%d)", issueURL, d.Comment.ID)
	var selected github.Comment
	for _, cm := range slices.Backward(comments) {
		if cm.ID <= 0 || !appAuthored(cm, r.appID) || len(cm.Body) > maxSpecReplyBytes {
			continue
		}
		if _, outcome, markdown, ok := parseSpecReply(cm.Body); ok && outcome == sandbox.OutcomeDone && markdown != "" {
			_, exact, _ := strings.Cut(cm.Body, "\n\n")
			files["spec.md"] = exact
			selected = cm
			break
		}
	}
	if selected.ID > 0 {
		digest := sha256.Sum256([]byte(files["spec.md"]))
		proof += fmt.Sprintf("\n- Spec: [selected spec](%s#issuecomment-%d), SHA-256 `%x`", issueURL, selected.ID, digest)
	} else {
		proof += "\n- Spec: none in the eligible recent discussion; built from the issue."
	}
	type evidenceComment struct {
		Author                 string `json:"author"`
		Text                   string `json:"text"`
		RequesterClarification bool   `json:"requester_clarification,omitempty"`
	}
	var excerpts []evidenceComment
	description := github.Truncate(issue.Body, maxThreadBytes/2)
	title := github.Truncate(issue.Title, 512)
	remaining := maxThreadBytes - len(title) - len(description)
	truncated = truncated || description != issue.Body || title != issue.Title
	for _, cm := range slices.Backward(comments) {
		// Do not let a pasted typed reply compete with the selected contract,
		// even when the copy is otherwise ordinary quoted discussion.
		if isWorkerReply(cm, r.appID) || strings.HasPrefix(cm.Body, invocation.SpecReplyMarkerPrefix) || strings.TrimSpace(cm.Body) == "" {
			continue
		}
		text := github.Truncate(cm.Body, remaining)
		truncated = truncated || text != cm.Body
		if text != "" {
			excerpts = append(excerpts, evidenceComment{github.Truncate(cm.User.Login, 100), text, selected.ID > 0 && cm.User.ID == d.SenderUserID && compareComments(cm, selected) > 0})
		}
		remaining -= len(text)
		if remaining == 0 || text != cm.Body {
			break
		}
	}
	slices.Reverse(excerpts)
	thread, _ := json.Marshal(map[string]any{"title": title, "description": description, "comments": excerpts, "thread_truncated": truncated})
	files["issue.json"] = string(thread)
	prompt, _ := json.Marshal(map[string]any{"repository": d.Repository.FullName, "issue_number": d.Target.Number, "request": invocation.ImplementGuidance(d.Comment.Body), "spec_selected": selected.ID > 0})
	return string(prompt), files, proof
}
