# Pair With Me

One Go module, one service executable (`pairwithme`), and a separate sandbox entry point (`sandbox-agent`). Service flags use pflag and the tag-based binder in `internal/config/`.

## Build and run

Requires Go 1.26 or newer.

```sh
go build -o bin/pairwithme ./cmd/pairwithme
./bin/pairwithme help
./bin/pairwithme version --json
./bin/pairwithme webhook --help
go test ./...
```

You can also run a command without building first: `go run ./cmd/pairwithme version`.

## GitHub webhook

The webhook verifies signed GitHub deliveries and publishes supported comment and installation events to an existing Google Cloud Pub/Sub topic. It preserves the existing `@pairwithmeai` GitHub handle and CloudEvent identifiers so existing integrations still work.

```sh
./bin/pairwithme webhook \
  --github.webhook-secret-file=/path/to/webhook-secret \
  --gcp.project=PROJECT_ID \
  --pubsub.topic=TOPIC_ID
```

Use Application Default Credentials or pass `--gcp.credentials-file`. The identity needs permission to publish to the topic. The secret file must contain the exact GitHub webhook secret bytes. Configure GitHub to send to `POST /webhook` via HTTPS at your ingress. The service listens on port 8080 by default and exposes `GET /healthz`.

## Deploy to Kubernetes

Build the container with the root `Dockerfile`. See the [webhook Helm chart and deployment guide](charts/pairwithme-webhook/README.md) for a standalone install or an in-place update of the existing GKE release.

For one always-on webhook pod and one worker pod, see the [worker and sandbox deployment guide](charts/pairwithme-worker/README.md). Build the on-demand sandbox with `docker build -f Dockerfile.sandbox --target node -t pairwithme-sandbox:dev .`. The worker initially supports comment-only `/ask`, sends inference to an authenticated Ollama tunnel, and publishes results to a separate Pub/Sub topic.

## Layout

- `cmd/pairwithme/` — service entry point; registers subcommands.
- `cmd/help/`, `cmd/version/`, `cmd/webhook/`, `cmd/worker/` — subcommands linked into that binary.
- `cmd/sandbox-agent/` — entry point inside the on-demand sandbox image.
- `internal/cli/` — argument dispatch, help routing, and exit codes.
- `internal/webhook/` — the webhook HTTP service, backed by `internal/events/`, `internal/invocation/`, and `internal/messaging/`.

To add a utility, create a regular Go package in `cmd/<name>/`, implement `Run(ctx context.Context, args []string, stdout, stderr io.Writer) int`, and register it in `cmd/pairwithme/main.go`. The router adds it to `help` automatically. Return `0` for success, `1` for runtime errors, or `2` for invalid usage; only `main` calls `os.Exit`.

Commands define their options as tagged structs. Create a fresh `pflag.FlagSet` per invocation, call `config.Bind`, parse the arguments, then call `config.Validate` before using the options. Follow `cmd/version/` to expose `FlagUsages` from the same binding so `help <command>` shows the actual flags. See [configuration binding](internal/config/README.md) for supported tags.
