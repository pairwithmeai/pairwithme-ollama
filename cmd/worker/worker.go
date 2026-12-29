// Package worker implements the Pub/Sub worker subcommand.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jbrisbin/pairwithme/internal/config"
	"github.com/jbrisbin/pairwithme/internal/events"
	"github.com/jbrisbin/pairwithme/internal/github"
	"github.com/jbrisbin/pairwithme/internal/messaging"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"github.com/jbrisbin/pairwithme/internal/sandbox"
	"github.com/jbrisbin/pairwithme/internal/secrets"
	"github.com/jbrisbin/pairwithme/internal/telemetry"
	"github.com/jbrisbin/pairwithme/internal/worker"
	"github.com/spf13/pflag"
)

type options struct {
	TraceProject   string `config:"trace-project" usage:"Google Cloud project for OTLP trace export; empty disables export"`
	CommandKeyFile string `config:"command-key-file" default:"/var/run/secrets/pairwithme/commands/key" usage:"File with a dedicated 32-byte command authentication key"`
	BaseURL        string `config:"-"`
	GCP            struct {
		Project         string `required:"true" usage:"Google Cloud project for Pub/Sub"`
		CredentialsFile string `usage:"Google credential JSON file; omit for Application Default Credentials"`
	} `config:"gcp"`
	PubSub       messaging.SubscriberConfig `config:"pubsub"`
	GitHub       github.Config              `config:"github"`
	ResultTopic  string                     `usage:"Optional Pub/Sub topic for sandbox results (not the webhook input topic)"`
	RepositoryID int64                      `required:"true" usage:"GitHub repository ID allowed to launch sandbox requests"`
	Ask          struct {
		RepositorySearch bool `config:"repository-search" usage:"Enable read-only issue and PR search for /ask"`
		RepositoryBrowse bool `config:"repository-browse" usage:"Enable read-only Git tree, file and commit history lookups for /ask"`
		FindCode         bool `config:"find-code" usage:"Enable indexed checkout search as an /ask fallback (requires repository-browse)"`
	}
	Spec struct {
		ReferenceTimeout   time.Duration `config:"reference-timeout" default:"8s" usage:"Whole /spec GitHub reference resolution deadline"`
		ReferenceAllowlist []string      `config:"reference-allowlist" usage:"CSV of cross-repository /spec read grants (owner/repo=repository-ID)"`
	}
	Implement struct {
		Enabled       bool          `usage:"Enable issue /implement and draft PR publication"`
		Image         string        `usage:"Implementation sandbox image; defaults to --sandbox.image"`
		Timeout       time.Duration `default:"30m" usage:"Maximum /implement task runtime, excluding pod startup"`
		MaxTurns      int           `config:"max-turns" default:"60" usage:"Maximum model turns per /implement request"`
		GoCacheBucket string        `config:"go-cache-bucket" usage:"GCS bucket for pinned /implement Go dependencies; empty disables prefetch"`
	}
	SenderIDs []string `config:"sender-ids" required:"true" usage:"CSV of GitHub user IDs allowed to launch sandbox requests"`
	Sandbox   struct {
		Namespace string        `default:"pairwithme-sandbox" usage:"Dedicated gVisor sandbox namespace"`
		Image     string        `required:"true" usage:"Sandbox image reference; use an immutable tag or digest"`
		CPU       string        `usage:"Sandbox pod CPU request and limit (e.g. 250m); empty keeps task defaults"`
		Memory    string        `usage:"Sandbox pod memory request and limit (e.g. 512Mi); empty keeps task defaults"`
		Timeout   time.Duration `default:"10m" usage:"Maximum model task runtime, excluding pod startup"`
		MaxTurns  int           `config:"max-turns" default:"20" usage:"Maximum model turns per request"`
	}
	Metrics struct {
		TokenSecret string `usage:"Secret Manager version resource containing the metrics bearer token"`
	}
	Ollama struct {
		URLFile       string `config:"url-file" required:"true" usage:"File containing the Ollama HTTPS tunnel URL"`
		Model         string `required:"true" usage:"Exact Ollama model tag"`
		ContextWindow int    `config:"context-window" default:"50000" usage:"Model context window size"`
		MaxTokens     int    `config:"max-tokens" default:"2048" usage:"Maximum tokens per model response"`
		TokenSecret   string `usage:"Secret Manager version resource containing the tunnel bearer token"`
		TokenFile     string `usage:"File containing the tunnel bearer token (alternative to --ollama.token-secret)"`
	}
}

func newFlags(opts *options) (*pflag.FlagSet, error) {
	flags := pflag.NewFlagSet("worker", pflag.ContinueOnError)
	return flags, config.Bind(flags, opts)
}

// FlagUsages describes the same flags accepted by Run.
func FlagUsages() (string, error) {
	flags, err := newFlags(new(options))
	if err != nil {
		return "", err
	}
	return flags.FlagUsages(), nil
}

// Run consumes Pub/Sub deliveries until the caller cancels the context.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var opts options
	flags, err := newFlags(&opts)
	if err != nil {
		fmt.Fprintf(stderr, "worker: %v\n", err)
		return 1
	}
	flags.SetOutput(stdout)
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		fmt.Fprintf(stderr, "worker: %v\n", err)
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "worker: unexpected arguments")
		return 2
	}
	if err := config.Validate(flags, &opts); err != nil {
		fmt.Fprintf(stderr, "worker: %v\n", err)
		return 2
	}
	ids, err := opts.validate()
	if err != nil {
		fmt.Fprintf(stderr, "worker: %v\n", err)
		return 2
	}
	if ctx.Err() != nil {
		return 0
	}
	shutdown, err := telemetry.Start(ctx, "pairwithme-worker", opts.TraceProject, opts.GCP.CredentialsFile)
	if err != nil {
		fmt.Fprintf(stderr, "worker tracing: %v\n", err)
		return 1
	}
	defer shutdown()
	if err := serve(ctx, opts, ids); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "worker: %v\n", err)
		return 1
	}
	return 0
}

func (o *options) validate() ([]int64, error) {
	if err := messaging.ValidateProject(o.GCP.Project); err != nil {
		return nil, err
	}
	if err := o.PubSub.Validate(); err != nil {
		return nil, err
	}
	if o.GitHub.AppID <= 0 {
		return nil, errors.New("--github.app-id must be positive")
	}
	if (o.GitHub.PrivateKeySecret == "") == (strings.TrimSpace(o.GitHub.PrivateKeyFile) == "") {
		return nil, errors.New("choose exactly one of --github.private-key-secret and --github.private-key-file")
	}
	if o.GitHub.PrivateKeySecret != "" && !secrets.ValidVersion(o.GitHub.PrivateKeySecret) {
		return nil, errors.New("--github.private-key-secret must be projects/PROJECT/secrets/SECRET/versions/VERSION (a number or latest)")
	}
	if strings.TrimSpace(o.Ollama.URLFile) == "" {
		return nil, errors.New("--ollama.url-file is required")
	}
	raw, err := os.ReadFile(o.Ollama.URLFile)
	if err != nil {
		return nil, fmt.Errorf("reading Ollama URL file: %w", err)
	}
	baseURL, err := ollamaBaseURL(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	if (o.Ollama.TokenSecret == "") == (strings.TrimSpace(o.Ollama.TokenFile) == "") {
		return nil, errors.New("choose exactly one of --ollama.token-secret and --ollama.token-file")
	}
	if o.Ollama.TokenSecret != "" && !secrets.ValidVersion(o.Ollama.TokenSecret) {
		return nil, errors.New("--ollama.token-secret must be projects/PROJECT/secrets/SECRET/versions/VERSION (a number or latest)")
	}
	if o.Metrics.TokenSecret != "" && !secrets.ValidVersion(o.Metrics.TokenSecret) {
		return nil, errors.New("--metrics.token-secret must be projects/PROJECT/secrets/SECRET/versions/VERSION (a number or latest)")
	}
	if o.Ollama.ContextWindow <= 0 || o.Ollama.MaxTokens <= 0 {
		return nil, errors.New("--ollama.context-window and --ollama.max-tokens must be positive")
	}
	if err := validateSandboxResources(o.Sandbox.CPU, o.Sandbox.Memory); err != nil {
		return nil, err
	}
	if o.Sandbox.MaxTurns <= 0 {
		return nil, errors.New("--sandbox.max-turns must be positive")
	}
	if o.Ask.FindCode && !o.Ask.RepositoryBrowse {
		return nil, errors.New("--ask.find-code requires --ask.repository-browse")
	}
	if o.Spec.ReferenceTimeout <= 0 {
		return nil, errors.New("--spec.reference-timeout must be positive")
	}
	if _, err := worker.ParseReferenceAllowlist(o.Spec.ReferenceAllowlist); err != nil {
		return nil, fmt.Errorf("--spec.reference-allowlist: %w", err)
	}
	if o.Sandbox.Timeout < time.Second || o.Sandbox.Timeout > time.Hour || o.PubSub.MaxExtension-o.Sandbox.Timeout-12*time.Minute < o.Spec.ReferenceTimeout {
		return nil, errors.New("--sandbox.timeout must be 1s to 1h and the ack extension must cover the timeout plus 12m and --spec.reference-timeout")
	}
	if o.Implement.Enabled && (o.Implement.Timeout < time.Second || o.Implement.Timeout > time.Hour || o.Implement.MaxTurns <= 0 || o.PubSub.MaxExtension-o.Implement.Timeout < worker.ImplementationAckOverhead) {
		return nil, errors.New("--implement.timeout must be 1s to 1h, --implement.max-turns must be positive, and the ack extension must cover the implementation timeout plus 22m")
	}
	if o.Implement.GoCacheBucket != "" {
		image := strings.TrimSpace(o.Implement.Image)
		if !o.Implement.Enabled || !sandbox.ValidGoCacheBucket(o.Implement.GoCacheBucket) || !regexp.MustCompile(`@sha256:[a-f0-9]{64}$`).MatchString(image) {
			return nil, errors.New("--implement.go-cache-bucket requires /implement, a bucket name, and a digest-pinned --implement.image with Go")
		}
		if o.PubSub.MaxExtension-o.Implement.Timeout < worker.ImplementationAckOverhead+sandbox.GoFetchTimeout {
			return nil, errors.New("--implement.go-cache-bucket requires an ack extension covering the implementation timeout plus 27m")
		}
	}
	if o.RepositoryID <= 0 || len(o.SenderIDs) == 0 {
		return nil, errors.New("--repository-id and --sender-ids must contain positive GitHub IDs")
	}
	if strings.TrimSpace(o.Ollama.Model) == "" || strings.TrimSpace(o.Sandbox.Namespace) == "" || strings.TrimSpace(o.Sandbox.Image) == "" {
		return nil, errors.New("model, sandbox namespace and sandbox image must not be empty")
	}
	ids := make([]int64, 0, len(o.SenderIDs))
	for _, value := range o.SenderIDs {
		id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("--sender-ids must contain positive GitHub IDs")
		}
		ids = append(ids, id)
	}
	o.BaseURL = baseURL
	return ids, nil
}

var (
	sandboxCPUQuantity    = regexp.MustCompile(`^(?:[0-9]+m|[0-9]+(?:\.[0-9]{1,3})?)$`)
	sandboxMemoryQuantity = regexp.MustCompile(`^[0-9]+(?:[KMGTPE]i|[kMGTPE])?$`)
	nonzeroDigit          = regexp.MustCompile(`[1-9]`)
)

func validateSandboxResources(cpu, memory string) error {
	if cpu != "" && (!sandboxCPUQuantity.MatchString(cpu) || !nonzeroDigit.MatchString(cpu)) {
		return errors.New("--sandbox.cpu must be positive whole millicores (e.g. 250m) or cores with up to three decimals (e.g. 0.25)")
	}
	if memory != "" && (!sandboxMemoryQuantity.MatchString(memory) || !nonzeroDigit.MatchString(memory)) {
		return errors.New("--sandbox.memory must be a positive whole byte quantity (e.g. 536870912, 512Mi or 1Gi)")
	}
	return nil
}

func (o *options) sandboxPod(image string) sandbox.AgentPod {
	return sandbox.AgentPod{Image: image, CPU: o.Sandbox.CPU, Memory: o.Sandbox.Memory}
}

func ollamaBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", errors.New("Ollama URL must be an HTTPS tunnel URL, without credentials, query or fragment")
	}
	switch u.Path {
	case "", "/", "/v1", "/v1/":
		u.Path = "/v1"
		return u.String(), nil
	default:
		return "", errors.New("Ollama URL must point to the tunnel root or /v1")
	}
}

func serve(ctx context.Context, o options, senderIDs []int64) error {
	auth, err := queue.LoadAuthenticator(o.CommandKeyFile)
	if err != nil {
		return err
	}
	token, err := loadToken(ctx, o.Ollama.TokenSecret, o.Ollama.TokenFile, o.GCP.CredentialsFile)
	if err != nil {
		return err
	}
	gh, err := github.Open(ctx, o.GitHub, o.GCP.CredentialsFile, o.RepositoryID)
	if err != nil {
		return err
	}
	client, err := sandbox.InCluster(o.Sandbox.Namespace)
	if err != nil {
		return err
	}
	var publish func(context.Context, []byte, map[string]string) error
	if strings.TrimSpace(o.ResultTopic) != "" {
		publisher, err := messaging.OpenPubSub(ctx, o.GCP.Project, o.GCP.CredentialsFile)
		if err != nil {
			return err
		}
		defer publisher.Close()
		publish = func(ctx context.Context, data []byte, attrs map[string]string) error {
			_, err := publisher.Publish(ctx, o.ResultTopic, data, attrs)
			return err
		}
	}
	receiver, err := messaging.OpenSubscriber(ctx, o.GCP.Project, o.GCP.CredentialsFile, o.PubSub)
	if err != nil {
		return err
	}
	defer receiver.Close()
	endpoint := sandbox.Endpoint{Model: sandbox.Model{
		API:           "openai-completions",
		ID:            o.Ollama.Model,
		ContextWindow: o.Ollama.ContextWindow,
		MaxTokens:     o.Ollama.MaxTokens,
	}, BaseURL: o.BaseURL, Token: token}
	allowlist, err := worker.ParseReferenceAllowlist(o.Spec.ReferenceAllowlist)
	if err != nil {
		return err
	}
	resolver := worker.ReferenceResolver{GitHub: gh, Timeout: o.Spec.ReferenceTimeout, AllowedCrossRepo: allowlist}
	metrics := newWorkerMetrics()
	if address := os.Getenv("PAIRWITHME_METRICS_LISTEN"); address != "" {
		metricsToken, err := loadMetricsToken(ctx, o.Metrics.TokenSecret, os.Getenv("PAIRWITHME_METRICS_TOKEN"), o.GCP.CredentialsFile, secrets.LoadToken)
		if err != nil {
			return err
		}
		stop, err := metrics.start(address, metricsToken)
		if err != nil {
			return err
		}
		defer stop()
	}
	consumer := worker.Consumer{
		ResolveSpec:  resolver.Resolve,
		RepositoryID: o.RepositoryID,
		GitHubAppID:  o.GitHub.AppID,
		SenderIDs:    senderIDs,
		GitHub:       gh,
		Reactions:    gh,
		Ask: func(ctx context.Context, d events.GitHubCommandDetected, question string) (sandbox.Result, error) {
			var tools sandbox.RepositoryTools
			if o.Ask.RepositorySearch {
				tools.Search = func(ctx context.Context, req sandbox.RepositorySearchRequest) sandbox.RepositorySearchReply {
					if req.PullRequest > 0 {
						files, partial, err := gh.SearchPullFiles(ctx, d.InstallationID, d.Repository.ID, d.Repository.FullName, req.PullRequest)
						if err != nil {
							return sandbox.RepositorySearchReply{Error: "Pull request diff is unavailable."}
						}
						diff := &sandbox.RepositoryPullDiff{Number: req.PullRequest, Files: make([]sandbox.RepositoryPullFile, 0, len(files))}
						for _, file := range files {
							diff.Files = append(diff.Files, sandbox.RepositoryPullFile(file))
						}
						return sandbox.RepositorySearchReply{Diff: diff, Partial: partial}
					}
					hits, partial, err := gh.SearchRepository(ctx, d.InstallationID, d.Repository.ID, d.Repository.FullName, d.Target.Number, req.Query)
					switch {
					case errors.Is(err, github.ErrSearchQuery):
						return sandbox.RepositorySearchReply{Error: github.ErrSearchQuery.Error()}
					case err != nil:
						return sandbox.RepositorySearchReply{Error: "Repository search is unavailable."}
					}
					reply := sandbox.RepositorySearchReply{Hits: make([]sandbox.RepositoryHit, 0, len(hits)), Partial: partial}
					for _, hit := range hits {
						reply.Hits = append(reply.Hits, sandbox.RepositoryHit(hit))
					}
					return reply
				}
			}
			if o.Ask.RepositoryBrowse {
				bindAskRepository(gh, d, &tools, o.Ask.FindCode)
			}
			return metrics.sandbox(func() (sandbox.Result, error) {
				return client.AskWithRepositoryTools(ctx, o.sandboxPod(o.Sandbox.Image), d.DeliveryID, question, endpoint, o.Sandbox.Timeout, o.Sandbox.MaxTurns, tools)
			})
		},
		Spec: func(ctx context.Context, id string, input worker.SpecInput) (sandbox.Result, error) {
			prompt, err := worker.EncodeSpecPrompt(input)
			if err != nil {
				return sandbox.Result{}, fmt.Errorf("encode spec input: %w", err)
			}
			return metrics.sandbox(func() (sandbox.Result, error) {
				return client.Spec(ctx, o.sandboxPod(o.Sandbox.Image), id, prompt, endpoint, o.Sandbox.Timeout, o.Sandbox.MaxTurns)
			})
		},
		Publish: publish,
	}
	if o.Implement.Enabled {
		image := strings.TrimSpace(o.Implement.Image)
		if image == "" {
			image = o.Sandbox.Image
		}
		consumer.Implement = &worker.Implementation{GitHub: gh, Run: func(ctx context.Context, id, prompt string, files map[string]string, archive []byte, bundle *sandbox.GoBundle) (sandbox.Result, error) {
			return metrics.sandbox(func() (sandbox.Result, error) {
				return client.ImplementWithGoBundle(ctx, o.sandboxPod(image), id, prompt, files, archive, bundle, endpoint, o.Implement.Timeout, o.Implement.MaxTurns)
			})
		}}
		if bucket := o.Implement.GoCacheBucket; bucket != "" {
			store, err := sandbox.NewGoGCSStore(ctx, bucket, o.GCP.CredentialsFile)
			if err != nil {
				return err
			}
			cache := sandbox.NewGoModuleCache(store, image, os.TempDir(), func(ctx context.Context, manifests sandbox.GoManifests, dst io.Writer) error {
				return client.FetchGoModules(ctx, o.sandboxPod(image), manifests, os.TempDir(), dst)
			})
			consumer.Implement.PrepareGoModules = cache.Prepare
		}
	}
	return receiver.Receive(ctx, auth.Require(metrics.delivery(consumer.Handle)))
}
