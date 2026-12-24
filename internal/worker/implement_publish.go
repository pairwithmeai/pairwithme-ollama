package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/invocation"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
)

const checkpointPrefix = "<!-- pairwithme-checkpoint:"

var gitObjectID = regexp.MustCompile(`^[0-9a-f]{40}$`)
var githubWebHost = regexp.MustCompile(`^[a-zA-Z0-9.-]+(?::[0-9]+)?$`)

type implementationResult struct {
	Outcome        string `json:"outcome"`
	Failure        string `json:"failure,omitempty"`
	PullRequestURL string `json:"pull_request_url,omitempty"`
}

type implementationCheckpoint struct {
	Base       github.ImplementationBase `json:"base"`
	Commit     string                    `json:"commit"`
	Title      string                    `json:"title"`
	Narrative  string                    `json:"narrative"`
	Provenance string                    `json:"provenance"`
	Incomplete bool                      `json:"incomplete,omitempty"`
}

type implementationReady struct {
	implementationCheckpoint
	comment github.Comment
}

type implementationPublication struct {
	ready *implementationReady
	ref   string
	pr    *github.ImplementationPR
}

func (r implementationRun) marker(phase string) string {
	return invocation.ImplementReplyMarkerPrefix + "phase=" + phase + " delivery=" + r.d.DeliveryID + " -->"
}

func (r implementationRun) prMarker(commit string) string {
	return "<!-- pairwithme-implement-pr:v1 delivery=" + r.d.DeliveryID + " commit=" + commit + " -->"
}

func (r implementationRun) hasTerminal(comments []github.Comment) bool {
	for _, comment := range comments {
		if appAuthored(comment, r.appID) && strings.HasPrefix(comment.Body, r.marker("terminal")+"\n\n") {
			return true
		}
	}
	return false
}

func (r implementationRun) readyComment(comment github.Comment) (implementationReady, bool) {
	var record implementationCheckpoint
	if !appAuthored(comment, r.appID) || comment.ID <= 0 || comment.User.ID <= 0 || len(comment.Body) > github.MaxCommentBytes {
		return implementationReady{}, false
	}
	payload, ok := strings.CutPrefix(comment.Body, r.marker("ready")+"\n"+checkpointPrefix)
	encoded, _, terminated := strings.Cut(payload, " -->\n\n")
	if !ok || !terminated {
		return implementationReady{}, false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(data, &record) != nil || !gitObjectID.MatchString(record.Commit) || !gitObjectID.MatchString(record.Base.SHA) || !gitObjectID.MatchString(record.Base.Tree) || record.Base.Branch == "" || record.Title == "" {
		return implementationReady{}, false
	}
	return implementationReady{record, comment}, true
}

func (r implementationRun) checkpoint(ctx context.Context, id int64, record implementationCheckpoint) (err error) {
	ctx, span := events.StartSpan(ctx, "worker.publish.checkpoint")
	defer func() { events.EndSpan(span, err) }()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	body := r.marker("ready") + "\n" + checkpointPrefix + base64.StdEncoding.EncodeToString(data) + " -->\n\nOpening the draft pull request.\n\n" + record.Provenance
	if len(body) > github.MaxCommentBytes {
		return errors.New("implementation checkpoint exceeds GitHub comment limit")
	}
	return r.GitHub.UpdateComment(ctx, r.d.InstallationID, r.d.Repository.FullName, id, body)
}

func (r implementationRun) publicationState(ctx context.Context, comments []github.Comment) (implementationPublication, error) {
	inst, repo := r.d.InstallationID, r.d.Repository.FullName
	prs, err := r.GitHub.ImplementationPRs(ctx, inst, repo, r.branch)
	if err != nil {
		return implementationPublication{}, err
	}
	if len(prs) > 1 {
		return implementationPublication{}, github.ErrImplementationConflict
	}
	state := implementationPublication{}
	if len(prs) == 1 {
		state.pr = &prs[0]
	} else {
		state.ref, err = r.GitHub.ImplementationRef(ctx, inst, repo, r.branch)
		if err != nil {
			return implementationPublication{}, err
		}
	}
	for _, comment := range comments {
		ready, ok := r.readyComment(comment)
		if !ok || (state.pr != nil && !r.matchesPR(*state.pr, ready)) || (state.ref != "" && state.ref != ready.Commit) {
			continue
		}
		if state.ready == nil || compareComments(comment, state.ready.comment) < 0 {
			state.ready = &ready
		}
	}
	if state.ready == nil && (state.ref != "" || state.pr != nil) {
		return implementationPublication{}, github.ErrImplementationConflict
	}
	return state, nil
}

func (r implementationRun) matchesPR(pr github.ImplementationPR, ready implementationReady) bool {
	return pr.Number > 0 && safeRepoURL(pr.HTMLURL, r.d.Repository.FullName, "/pull/"+strconv.FormatInt(pr.Number, 10)) &&
		pr.User.ID == ready.comment.User.ID && pr.Head.Repo.ID == r.d.Repository.ID && pr.Head.Ref == r.branch &&
		pr.Head.SHA == ready.Commit && strings.HasPrefix(pr.Body, r.prMarker(ready.Commit)+"\n\n")
}

func (r implementationRun) publish(ctx context.Context, ready implementationReady, ref string, pr *github.ImplementationPR) (result *implementationResult, err error) {
	ctx, span := events.StartSpan(ctx, "worker.publish.draft")
	defer func() { events.EndSpan(span, err) }()
	ctx, cancel := context.WithTimeout(ctx, implementationPublishTimeout)
	defer cancel()
	inst, repo := r.d.InstallationID, r.d.Repository.FullName
	id := ready.comment.ID
	checkAccess := func() (bool, *implementationResult, error) {
		ok, err := r.access(ctx)
		if err != nil {
			result, err := r.stageError(ctx, id, "rechecking access before publication", ready.Provenance, err)
			return false, result, err
		}
		if !ok {
			result, err := r.lostAccess(ctx, id, ready.Provenance)
			return false, result, err
		}
		return true, nil, nil
	}
	if pr == nil {
		if ref == "" {
			if ok, result, err := checkAccess(); !ok {
				return result, err
			}
			if err := r.GitHub.CreateImplementationRef(ctx, inst, repo, r.branch, ready.Commit); err != nil {
				if !errors.Is(err, github.ErrImplementationConflict) {
					return r.stageError(ctx, id, "creating the draft branch", ready.Provenance, err)
				}
				current, lookupErr := r.GitHub.ImplementationRef(ctx, inst, repo, r.branch)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if current == "" {
					return r.conflict(ctx, id, ready.Provenance)
				}
				if current != ready.Commit {
					// A different attempt may have published its authenticated checkpoint.
					return nil, errors.New("implementation ref changed during creation; reconcile on retry")
				}
			}
		}
		if ok, result, err := checkAccess(); !ok {
			return result, err
		}
		actual, err := r.GitHub.ImplementationRef(ctx, inst, repo, r.branch)
		if err != nil {
			return nil, err
		}
		if actual != ready.Commit {
			return r.conflict(ctx, id, ready.Provenance)
		}
		// Check again after creating the ref: another delivery handler could
		// have completed (or a maintainer closed the PR) in the meantime.
		prs, err := r.GitHub.ImplementationPRs(ctx, inst, repo, r.branch)
		if err != nil {
			return nil, err
		}
		if len(prs) > 1 || (len(prs) == 1 && !r.matchesPR(prs[0], ready)) {
			return r.conflict(ctx, id, ready.Provenance)
		}
		if len(prs) == 1 {
			pr = &prs[0]
		} else {
			body := r.prMarker(ready.Commit) + "\n\n" + ready.Narrative + fmt.Sprintf("\n\nCloses #%d.\n\n", r.d.Target.Number) + ready.Provenance
			create, creating := events.StartSpan(ctx, "worker.publish.pull_request")
			created, err := r.GitHub.CreateImplementationPR(create, inst, repo, r.branch, ready.Base.Branch, ready.Title, body)
			events.EndSpan(creating, err)
			if errors.Is(err, github.ErrImplementationConflict) {
				prs, lookupErr := r.GitHub.ImplementationPRs(ctx, inst, repo, r.branch)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if len(prs) != 1 || !r.matchesPR(prs[0], ready) {
					return r.conflict(ctx, id, ready.Provenance)
				}
				created, err = prs[0], nil
			}
			if err != nil {
				return r.stageError(ctx, id, "opening the draft pull request", ready.Provenance, err)
			}
			if !r.matchesPR(created, ready) {
				return r.conflict(ctx, id, ready.Provenance)
			}
			pr = &created
		}
	}
	outcome, label := "done", "draft pull request"
	if ready.Incomplete {
		outcome, label = "incomplete", "incomplete draft pull request"
	}
	body := fmt.Sprintf("Opened [%s #%d](%s).\n\n%s\n\n%s", label, pr.Number, pr.HTMLURL, ready.Narrative, ready.Provenance)
	return r.finish(ctx, id, implementationResult{Outcome: outcome, PullRequestURL: pr.HTMLURL}, body)
}

func (r implementationRun) finish(ctx context.Context, id int64, result implementationResult, body string) (final *implementationResult, err error) {
	ctx, span := events.StartSpan(ctx, "worker.publish.reply")
	defer func() { events.EndSpan(span, err) }()
	d := r.d
	body = r.marker("terminal") + "\n\n" + body
	if id > 0 {
		if err := r.GitHub.UpdateComment(ctx, d.InstallationID, d.Repository.FullName, id, body); err != nil {
			return nil, err
		}
	} else if _, err := r.GitHub.CreateComment(ctx, d.InstallationID, d.Repository.FullName, d.Target.Number, body); err != nil {
		return nil, err
	}
	return &result, nil
}

func (r implementationRun) lostAccess(ctx context.Context, id int64, proof string) (*implementationResult, error) {
	return r.finish(ctx, id, implementationResult{Outcome: "refused"}, "Stopped publication because the requester no longer has write access.\n\n"+proof)
}

func (r implementationRun) conflict(ctx context.Context, id int64, proofs ...string) (*implementationResult, error) {
	return r.finish(ctx, id, implementationResult{Outcome: sandbox.OutcomeFailed, Failure: "publication_conflict"},
		"Could not publish or verify the draft for this delivery. The worker did not overwrite an existing branch or pull request.\n\n"+strings.Join(proofs, "\n\n"))
}

func (r implementationRun) stageError(ctx context.Context, id int64, stage, proof string, err error) (*implementationResult, error) {
	var api *github.Error
	permanent := errors.Is(err, github.ErrImplementationSource) || errors.Is(err, github.ErrReferenceDenied)
	if errors.As(err, &api) {
		switch api.Status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
			permanent = true
		}
	}
	if !permanent {
		return nil, fmt.Errorf("%s: %w", stage, err)
	}
	return r.finish(ctx, id, implementationResult{Outcome: sandbox.OutcomeFailed, Failure: "implementation_stage"},
		"Could not finish `/implement` while "+stage+". Check the repository contents, service limits, or App permissions before retrying.\n\n"+proof)
}

func (c Consumer) publishImplementationResult(ctx context.Context, d events.GitHubCommandDetected, result implementationResult) error {
	return c.publishResultEvent(ctx, d.DeliveryID, ImplementResultType, struct {
		DeliveryID string               `json:"delivery_id"`
		Repository events.RepositoryRef `json:"repository"`
		Target     events.TargetRef     `json:"target"`
		implementationResult
	}{d.DeliveryID, d.Repository, d.Target, result})
}

func safeRepoURL(raw, repo, suffix string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && githubWebHost.MatchString(u.Host) && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.RawPath == "" && strings.EqualFold(u.Path, "/"+repo+suffix)
}

func trustedIssueURL(raw, repo string, number int64) string {
	suffix := fmt.Sprintf("/issues/%d", number)
	if safeRepoURL(raw, repo, suffix) {
		return raw
	}
	return "https://github.com/" + repo + suffix
}
