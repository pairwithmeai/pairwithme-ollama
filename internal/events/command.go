// Package events defines versioned, provider-independent workflow contracts.
package events

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

const GitHubCommandDetectedV2 = "ai.pairwithme.github.command.detected.v2"
const GitHubWebhookSource = "https://pairwithme.ai/github/webhooks"
const CLISource = "pairwithme/cli"
const StructuredContentType = "application/cloudevents+json"

type Command string

const (
	Ask       Command = "/ask"
	Cancel    Command = "/cancel"
	Implement Command = "/implement"
	Spec      Command = "/spec"
	Review    Command = "/review"
	Status    Command = "/status"
)

type RepositoryRef struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}
type TargetRef struct {
	Number        int64 `json:"number"`
	IsPullRequest bool  `json:"is_pull_request"`
}
type CommentRef struct {
	Kind      string    `json:"kind,omitempty"`   // issue (also PR conversation), or review; omitted means issue
	Action    string    `json:"action,omitempty"` // required by the worker for write commands
	ID        int64     `json:"id"`
	URL       string    `json:"url"`
	Author    string    `json:"author"`
	Body      string    `json:"body,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// GitHubCommandDetected contains references and the request text, not raw webhook bodies or secrets.
// DeliveryID is also the CloudEvent ID so retries retain the same event identity.
type GitHubCommandDetected struct {
	DeliveryID     string        `json:"delivery_id"`
	InstallationID int64         `json:"installation_id"`
	Repository     RepositoryRef `json:"repository"`
	Target         TargetRef     `json:"target"`
	Comment        CommentRef    `json:"comment"`
	Sender         string        `json:"sender"`
	SenderUserID   int64         `json:"sender_user_id,omitempty"`
	Command        Command       `json:"command"`
}

var repoName = regexp.MustCompile(`^[^/\s]+/[^/\s]+$`)

func (d GitHubCommandDetected) Validate() error {
	if strings.TrimSpace(d.DeliveryID) == "" || len(d.DeliveryID) > 256 {
		return fmt.Errorf("delivery_id must contain between 1 and 256 bytes")
	}
	if d.InstallationID <= 0 {
		return fmt.Errorf("installation ID must be positive")
	}
	if d.Repository.ID <= 0 || d.Target.Number <= 0 || d.Comment.ID <= 0 {
		return fmt.Errorf("repository, target and comment IDs must be positive")
	}
	if !repoName.MatchString(d.Repository.FullName) {
		return fmt.Errorf("repository.full_name must be owner/repository")
	}
	if d.Command != Ask && d.Command != Spec && d.Command != Review && d.Command != Implement && d.Command != Cancel && d.Command != Status {
		return fmt.Errorf("unsupported command")
	}
	if d.Comment.Kind != "" && d.Comment.Kind != "issue" && d.Comment.Kind != "review" {
		return fmt.Errorf("comment.kind must be issue or review")
	}
	u, err := url.Parse(d.Comment.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("comment.url must be an absolute HTTPS URL")
	}
	if strings.TrimSpace(d.Comment.Author) == "" || strings.TrimSpace(d.Sender) == "" {
		return fmt.Errorf("comment author and sender are required")
	}
	return nil
}
func (d GitHubCommandDetected) subject() string {
	return fmt.Sprintf("repositories/%d/issues/%d", d.Repository.ID, d.Target.Number)
}

// NewGitHubCommand constructs a CloudEvents 1.0 structured-JSON event.
// observedAt is the durable acceptance time; retain the serialized event on retry.
func NewGitHubCommand(d GitHubCommandDetected, observedAt time.Time) (cloudevents.Event, error) {
	e := cloudevents.NewEvent()
	if err := d.Validate(); err != nil {
		return e, err
	}
	if observedAt.IsZero() {
		return e, fmt.Errorf("event time is required")
	}
	e.SetID(d.DeliveryID)
	e.SetSource(GitHubWebhookSource)
	e.SetType(GitHubCommandDetectedV2)
	e.SetSubject(d.subject())
	e.SetTime(observedAt.UTC())
	if err := e.SetData("application/json", d); err != nil {
		return e, err
	}
	return e, e.Validate()
}

// DecodeGitHubCommand validates both the CloudEvent envelope and v1 payload.
func DecodeGitHubCommand(e cloudevents.Event) (GitHubCommandDetected, error) {
	var d GitHubCommandDetected
	if err := e.Validate(); err != nil {
		return d, fmt.Errorf("invalid CloudEvent: %w", err)
	}
	if e.SpecVersion() != "1.0" || e.Type() != GitHubCommandDetectedV2 || (e.Source() != GitHubWebhookSource && e.Source() != CLISource) || e.DataContentType() != "application/json" || e.Time().IsZero() {
		return d, fmt.Errorf("unsupported command event envelope")
	}
	if err := e.DataAs(&d); err != nil {
		return d, fmt.Errorf("invalid command event data: %w", err)
	}
	if err := d.Validate(); err != nil {
		return d, err
	}
	if e.ID() != d.DeliveryID || e.Subject() != d.subject() {
		return d, fmt.Errorf("event identity or subject does not match data")
	}
	return d, nil
}
