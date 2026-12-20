package events

import (
	"fmt"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

const GitHubInstallationChangedV1 = "ai.pairwithme.github.installation.changed.v1"

type InstallationRef struct {
	ID      int64                  `json:"id"`
	AppID   int64                  `json:"app_id"`
	Account InstallationAccountRef `json:"account"`
}

type InstallationAccountRef struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

type InstallerRef struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// GitHubInstallationChanged is a state and repository delta, not a GitHub payload.
// ObservedAt is the webhook's observation time, not an ordering guarantee.
type GitHubInstallationChanged struct {
	DeliveryID          string          `json:"delivery_id"`
	ObservedAt          time.Time       `json:"observed_at"`
	Installation        InstallationRef `json:"installation"`
	State               string          `json:"state,omitempty"` // Empty leaves the state unchanged.
	Installer           *InstallerRef   `json:"installer,omitempty"`
	RepositoriesAdded   []RepositoryRef `json:"repositories_added,omitempty"`
	RepositoriesRemoved []RepositoryRef `json:"repositories_removed,omitempty"`
}

func (d GitHubInstallationChanged) Validate() error {
	if strings.TrimSpace(d.DeliveryID) == "" || len(d.DeliveryID) > 256 {
		return fmt.Errorf("delivery_id must contain between 1 and 256 bytes")
	}
	if d.ObservedAt.IsZero() {
		return fmt.Errorf("observed_at is required")
	}
	account := d.Installation.Account
	if d.Installation.ID <= 0 || d.Installation.AppID <= 0 || account.ID <= 0 {
		return fmt.Errorf("installation, app and account IDs must be positive")
	}
	if strings.TrimSpace(account.Login) == "" || strings.TrimSpace(account.Type) == "" {
		return fmt.Errorf("installation account login and type are required")
	}
	switch d.State {
	case "", "active", "suspended", "deleted":
	default:
		return fmt.Errorf("unsupported installation state")
	}
	if d.Installer != nil && (d.Installer.ID <= 0 || strings.TrimSpace(d.Installer.Login) == "") {
		return fmt.Errorf("installer requires a positive ID and nonblank login")
	}
	for _, repositories := range [][]RepositoryRef{d.RepositoriesAdded, d.RepositoriesRemoved} {
		for _, repo := range repositories {
			if repo.ID <= 0 || !repoName.MatchString(repo.FullName) {
				return fmt.Errorf("repository requires a positive ID and owner/repository full_name")
			}
		}
	}
	return nil
}

func (d GitHubInstallationChanged) subject() string {
	return fmt.Sprintf("installations/%d", d.Installation.ID)
}

// NewGitHubInstallationChanged builds a CloudEvents 1.0 event with a stable delivery ID.
func NewGitHubInstallationChanged(d GitHubInstallationChanged) (cloudevents.Event, error) {
	e := cloudevents.NewEvent()
	if err := d.Validate(); err != nil {
		return e, err
	}
	d.ObservedAt = d.ObservedAt.UTC()
	e.SetID(d.DeliveryID)
	e.SetSource(GitHubWebhookSource)
	e.SetType(GitHubInstallationChangedV1)
	e.SetSubject(d.subject())
	e.SetTime(d.ObservedAt)
	if err := e.SetData("application/json", d); err != nil {
		return e, err
	}
	return e, e.Validate()
}

// DecodeGitHubInstallationChanged validates the CloudEvent envelope and v1 payload.
func DecodeGitHubInstallationChanged(e cloudevents.Event) (GitHubInstallationChanged, error) {
	var d GitHubInstallationChanged
	if err := e.Validate(); err != nil {
		return d, fmt.Errorf("invalid CloudEvent: %w", err)
	}
	if e.SpecVersion() != "1.0" || e.Type() != GitHubInstallationChangedV1 || e.Source() != GitHubWebhookSource || e.DataContentType() != "application/json" || e.Time().IsZero() {
		return d, fmt.Errorf("unsupported installation event envelope")
	}
	if err := e.DataAs(&d); err != nil {
		return d, fmt.Errorf("invalid installation event data: %w", err)
	}
	if err := d.Validate(); err != nil {
		return d, err
	}
	if e.ID() != d.DeliveryID || e.Subject() != d.subject() || !e.Time().Equal(d.ObservedAt) {
		return d, fmt.Errorf("event ID, subject or time does not match installation data")
	}
	return d, nil
}
