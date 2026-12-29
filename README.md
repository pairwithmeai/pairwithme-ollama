# Pair With Me (Ollama)

A self-hosted solution for exposing local or private [Ollama](https://ollama.com/) models through GitHub Issues and Pull Requests. Mention `@pairwithmeai /ask <question>` (or `@pairwithmeai <question>`) in an authorized repository, and the service reads the issue thread, runs isolated model inference inside an ephemeral gVisor Kubernetes pod, and posts the answer back as a GitHub comment.

The worker updates its reaction on the command comment: 👀 when accepted, 👍 when the sandbox starts, and 🚀 after the final reply is posted. The rocket stays on the comment. Reaction updates are best effort and leave other users’ reactions alone.

## Architecture

```
GitHub Issue / PR Comment (@pairwithmeai /ask ...)
   │
   │  HTTPS POST /webhook (HMAC-SHA256 signed)
   ▼
pairwithme webhook (Deployment in `pairwithme` namespace)
   │
   │  CloudEvent (ai.pairwithme.github.command.detected.v2)
   ▼
Google Cloud Pub/Sub (commands topic & worker subscription)
   │
   ▼
pairwithme worker (Deployment in `pairwithme` namespace)
   ├── 1. Fetches issue & recent thread comments via GitHub App API
   ├── 2. Deduplicates retries via `<!-- pairwithme-result:<delivery_id> -->` marker
   ├── 3. Launches ephemeral gVisor pod in `pairwithme-sandbox` namespace
   │      └── sandbox-agent + pi ◀── attach stream ──▶ worker ── HTTPS + bearer token ──▶ Ollama
   ├── 4. Deletes sandbox pod on completion
   └── 5. Posts reply comment to GitHub Issue / PR (and optionally publishes to `resultTopic`)
```

### Components & Security Boundaries

- **`pairwithme webhook`** ([cmd/webhook/](cmd/webhook/webhook.go)): Stateless HTTP server (`POST /webhook`, `GET /healthz`). Verifies `X-Hub-Signature-256`, ignores bot result comments (`<!-- pairwithme-result:... -->`) to prevent reply loops, and publishes structured CloudEvents to Pub/Sub.
- **`pairwithme worker`** ([cmd/worker/](cmd/worker/worker.go)): Subscribes to Pub/Sub, enforces repository (`--repository-id`) and user (`--sender-ids`) allowlists, fetches thread context via GitHub App installation tokens, creates and attaches to sandbox pods over the Kubernetes API, posts the answer back to GitHub, and acknowledges the Pub/Sub message only after the reply is published.
- **`sandbox-agent`** ([cmd/sandbox-agent/](cmd/sandbox-agent/main.go)): Runs inside short-lived pods using `runtimeClassName: gvisor`, `runAsNonRoot: true` (`65532:65532`), `readOnlyRootFilesystem: true`, `automountServiceAccountToken: false`, and a writable `/work` `emptyDir`. It drives the pinned `pi` CLI (`@earendil-works/pi-coding-agent`) with only `done` and `blocked` for comment tasks by default. [Opt-in `/ask` repository search](charts/pairwithme-worker/README.md#search-repository-history-with-ask) adds worker-backed issue and PR search. Opt-in [`/ask` Git tree and history browsing](charts/pairwithme-worker/README.md#browse-repository-files-and-commits-with-ask) adds read-only source evidence. Neither opens sandbox egress. Opt-in `/implement` also enables local file and shell tools in an offline repository checkout. The prompt separates quoted thread data from the request. The worker posts successful `/ask` and `/spec` replies as Markdown, and blocked or failed replies as literal text. It limits reply length and disables mentions in both formats.
- **Namespace & Network Isolation**: The Helm chart requires the sandbox namespace (`pairwithme-sandbox`) to be separate from the worker namespace (`pairwithme`). Sandbox pods carry no Kubernetes or GCP credentials and are governed by a `NetworkPolicy` that denies all ingress and egress by default unless explicitly enabled via `sandbox.egress.enabled` and explicit rules.
- **Ollama Endpoint**: Only the worker receives the tunnel URL and bearer token. Each run uses a fresh key sent on attach stdin to encrypt sandbox stdout. Pi uses a loopback endpoint that relays chat completions over Kubernetes attach. Ollama stays bound to your local machine or private network behind an authenticated HTTPS tunnel/gateway (such as ngrok) that validates `Authorization: Bearer <token>` and exposes `/v1/chat/completions`.

## Prerequisites

- **Kubernetes cluster** with the `gvisor` `RuntimeClass` available, plus `kubectl` and `helm` (`v3+`).
- **Google Cloud project** with a Pub/Sub topic (e.g. `pairwithme.commands`), a subscription for the worker (e.g. `pairwithme-ask-worker`), and Workload Identity Federation (or a GCP credentials JSON Secret).
- **GitHub App** with:
  - **Issues** (Read & Write) and **Pull requests** (Read & Write) permissions. Add **Contents** (Read-only) for `/spec` to read linked files, or **Contents** (Read & Write) to enable `/implement` draft PRs.
  - Subscribed to `Issue comment` and `Pull request review comment` webhook events.
  - App ID, RSA private key (`.pem`), and webhook signing secret.
- **Ollama** running with a tool-capable model preloaded, exposed over an authenticated HTTPS endpoint.

## Build and Push Images

Build both images for your Kubernetes node architecture (for example `linux/amd64`):

```sh
APP_IMAGE=REGISTRY/REPOSITORY/pairwithme:VERSION
SANDBOX_IMAGE=REGISTRY/REPOSITORY/pairwithme-sandbox:VERSION

docker build --platform linux/amd64 -t "$APP_IMAGE" .
docker build --platform linux/amd64 -f Dockerfile.sandbox --target node -t "$SANDBOX_IMAGE" .
docker push "$APP_IMAGE"
docker push "$SANDBOX_IMAGE"
```

## Deploy to Kubernetes

### 1. Create namespaces and secrets

Create separate namespaces for the control plane (`pairwithme`) and ephemeral sandboxes (`pairwithme-sandbox`):

```sh
kubectl create namespace pairwithme
kubectl create namespace pairwithme-sandbox
```

Generate a dedicated 32-byte command authentication key once per webhook and worker pair. Mount the same Secret in both charts using `commandKeySecretName`. Keep this key separate from GitHub and tunnel credentials. The worker verifies the HMAC on the exact Pub/Sub event before parsing it. The sandbox never receives this key.

```sh
openssl rand 32 | kubectl -n pairwithme create secret generic pairwithme-command-key --from-file=key=/dev/stdin
```

For upgrades, deploy the signing webhook first and drain outstanding unsigned messages before switching the worker and sandbox together. Unsigned or invalid messages are acknowledged and ignored. Coordinate key rotation across both releases. Keep topic publishing restricted to the intended identity and retain separate result and command topics.

Create the GitHub webhook signing secret in the `pairwithme` namespace:

```sh
kubectl -n pairwithme create secret generic pairwithme-github-webhook \
  --from-file=webhook-secret=/path/to/github-webhook-secret
```

Create the endpoint Secret in the worker namespace from a local file containing the HTTPS URL (with or without `/v1`). Keep the file outside the repository.

```sh
kubectl -n pairwithme create secret generic example-model-endpoint \
  --from-file=url=/path/to/ollama-tunnel-url
```

For the worker's GitHub App private key and Ollama tunnel bearer token, you can either store them in **GCP Secret Manager** (recommended on GKE with Workload Identity) or create Kubernetes Secrets in `pairwithme`:

```sh
# Optional Kubernetes Secret alternatives (if not using GCP Secret Manager):
kubectl -n pairwithme create secret generic pairwithme-github-app-key \
  --from-file=private-key.pem=/path/to/github-app-private-key.pem

kubectl -n pairwithme create secret generic pairwithme-ollama-token \
  --from-file=token=/path/to/ollama-tunnel-token
```

### 2. Deploy the webhook chart

Deploy [charts/pairwithme-webhook](charts/pairwithme-webhook/README.md) with `helm template ... | kubectl apply` (or `helm upgrade --install`):

```sh
helm template pairwithme-receiver ./charts/pairwithme-webhook \
  --namespace pairwithme \
  --set-string image.ref="$APP_IMAGE" \
  --set-string gcp.project=PROJECT_ID \
  --set-string pubsub.topic=pairwithme.commands \
  --set-string webhookSecret.name=pairwithme-github-webhook \
  --set-string serviceAccount.annotations."iam\.gke\.io/gcp-service-account"=WEBHOOK_GSA@PROJECT_ID.iam.gserviceaccount.com \
  | kubectl apply -n pairwithme -f -
```

> [!NOTE]
> See [charts/pairwithme-webhook/README.md](charts/pairwithme-webhook/README.md) for Ingress TLS options, using an existing service account, mounting a `gcp.credentialsSecret`, or attaching to an existing shared GKE Ingress.

### 3. Deploy the worker chart

Create a `worker-values.yaml` file for [charts/pairwithme-worker](charts/pairwithme-worker/README.md):

```yaml
image: REGISTRY/REPOSITORY/pairwithme:VERSION
serviceAccount:
  annotations:
    iam.gke.io/gcp-service-account: WORKER_GSA@PROJECT_ID.iam.gserviceaccount.com
gcpProject: PROJECT_ID
subscription: pairwithme-ask-worker
resultTopic: "" # optional Pub/Sub topic for sandbox ask/spec/implement completed events
repositoryID: "123456"
senderIDs: "1234,5678" # CSV of numeric GitHub user IDs allowed to invoke @pairwithmeai
github:
  appID: "987654"
  privateKeySecret: projects/PROJECT_ID/secrets/GITHUB_APP_PRIVATE_KEY/versions/latest
  # Or use the Kubernetes Secret created above instead of privateKeySecret:
  # privateKeySecretName: pairwithme-github-app-key
sandbox:
  namespace: pairwithme-sandbox
  image: REGISTRY/REPOSITORY/pairwithme-sandbox:VERSION
  maxTurns: 20
ollama:
  urlSecretName: example-model-endpoint
  model: YOUR_TOOL_CAPABLE_MODEL_TAG
  contextWindow: 50000
  maxTokens: 2048
  tokenSecret: projects/PROJECT_ID/secrets/OLLAMA_TUNNEL_TOKEN/versions/latest
  # Or use the Kubernetes Secret created above instead of tokenSecret:
  # secretName: pairwithme-ollama-token
```

Render and apply the worker chart with `kubectl`:

```sh
helm template pairwithme-queue ./charts/pairwithme-worker \
  --namespace pairwithme \
  -f worker-values.yaml \
  | kubectl apply -n pairwithme -f -
```

(Or install directly with `helm upgrade --install pairwithme-queue ./charts/pairwithme-worker --namespace pairwithme -f worker-values.yaml --wait`.)

## Trace GitHub jobs in Google Cloud

Build and deploy the updated webhook/worker app image and sandbox images (including the separate implementation image if configured). In **both** the webhook and worker Helm releases set `tracing.project: TRACE_PROJECT_ID` (CLI: `--trace-project=TRACE_PROJECT_ID`). Omit it to disable export. Both services send batched OTLP/HTTP protobuf to `https://telemetry.googleapis.com/v1/traces` using their existing Google credentials. Sandboxes need no Google identity, additional permissions, or egress. The existing Pub/Sub command topic is unchanged; no telemetry topic is required.

Enable `telemetry.googleapis.com` and `cloudtrace.googleapis.com` on the destination project. Grant each exporting workload identity `roles/telemetry.writer` and `roles/serviceusage.serviceUsageConsumer` on that project, using the same project for ingestion and quota. Operators viewing traces need Cloud Trace read access (for example `roles/cloudtrace.user`). The webhook and worker must be able to reach the Google Telemetry API over HTTPS. With GKE, prefer Workload Identity over credential files. See Google's [Telemetry API documentation](https://docs.cloud.google.com/stackdriver/docs/reference/telemetry/overview).

Post an authorized GitHub `/ask`, `/spec`, or `/implement` request and find it in **Trace Explorer** using the `pairwithme.github.delivery_id` or `pairwithme.repository` attribute. The trace joins webhook receipt and Pub/Sub publish to each worker attempt. Look for:

- `worker.accepted` and `worker.prepare`: delivery age, thread/context preparation, and spec reference or implementation archive work. `worker.prepare.go_modules` covers optional Go dependency setup before model inference.
- `sandbox.create`, `sandbox.start`, `sandbox.attach`, and `sandbox.cleanup`: pod lifecycle. `sandbox.agent` includes setup, inference, and export where applicable.
- `sandbox.turn.started` and `sandbox.turn`: turn number, duration, stop reason, provider-reported token counts, and tool count. `model.request` records relay calls; `sandbox.tool` records tool names, durations, and failures. Retry, compaction and the harness's completion nudge appear as separate spans when they occur.
- `worker.publish.*`: GitHub reply/draft/checkpoint and optional result-event publication. A redelivered command has a separate `pairwithme.attempt_id` in the same trace. `pairwithme.attempt` is present only when Pub/Sub supplies a delivery count.

Spans are exported asynchronously and are not a durable job ledger. Short start spans can appear before their corresponding work finishes, but there may be an export/indexing delay or a missing span after a crash. Telemetry excludes comment bodies, prompts, reasoning, tool arguments/results, provider errors, and credentials. Export failure does not affect command acknowledgement or retry decisions.

## Verify the Deployment

Check that the webhook and worker pods are running:

```sh
kubectl -n pairwithme get pods
```

Verify the webhook health endpoint:

```sh
kubectl -n pairwithme port-forward svc/pairwithme-receiver-webhook 8080:80
curl -fsS http://localhost:8080/healthz
```

Post an authorized `@pairwithmeai /ask ...` comment on a GitHub issue in the configured repository, then watch the ephemeral gVisor sandbox pod spin up and exit and check worker logs:

```sh
kubectl -n pairwithme-sandbox get pods -w
kubectl -n pairwithme logs -l app.kubernetes.io/name=pairwithme-worker -f
```

A successful run posts a reply comment to the issue prefixed with `<!-- pairwithme-result:<delivery_id> -->`. GitHub renders this HTML comment marker as hidden in the browser view, but you can verify it in the raw Markdown body. The worker uses the delivery ID to avoid posting duplicate replies on retries.

To retrieve the marker via GitHub CLI, run:
```sh
git clone your-repo  # ensure you have local access first
gh issue view 20 --repo pairwithmeai/pairwithme-ollama --json comments \
  --jq '.comments[] | .body | split("\n")[0] | select(startswith("<!-- pairwithme-result:"))'
```
This retrieves the marker comment, which identifies a reply—not necessarily a successful run. Replace `20` with your own smoke-test issue number and read the matching comment to confirm the outcome.

For a thread-based draft specification, post `@pairwithmeai /spec` in an authorized issue or PR conversation (not an inline review comment). Add optional guidance after `/spec`, including on separate lines. The worker uses the title, description, and a bounded chronological discussion.

Before inference, the worker can read `https://github.com` links in the description, retained comments, and request guidance. It supports same-repository `/blob/<ref>/<path>` file links (including `#L10` and `#L10-L20`), `/issues/<number>`, and `/pull/<number>`. File excerpts cite the actual commit. Linked conversations supply the opening description and recent comments; PRs can also supply changed-file and patch excerpts. External URLs and attachments aren't fetched, and the model cannot fetch links itself. Missing or truncated references do not block the spec.

Cross-repository issue and PR reads are disabled by default. See the [worker chart documentation](charts/pairwithme-worker/README.md#spec-reference-resolution) for the allowlist, permissions, limits, and `--spec.reference-timeout` (default `8s`).

### Implement an issue

Once an operator has enabled [`/implement`](charts/pairwithme-worker/README.md#implement-an-issue), post a **new** `@pairwithmeai /implement` comment on an issue. You can add guidance after the command. You must be on the worker's sender allowlist and have repository write access. The worker uses the latest eligible App-authored spec from before your comment, or implements the issue itself if none is in the recent discussion. It opens a **draft** PR and reports the request, selected spec and digest (if any), pinned base commit, and checks run. It never merges the PR.

`/implement` also loads [repository skills](charts/pairwithme-worker/README.md#repository-skills) from `.pairwithmeai/skills/<skill_name>/SKILL.md` in the pinned base checkout.

## Local Build, Test & Layout

Requires Go 1.26 or newer:

```sh
go build -o bin/pairwithme ./cmd/pairwithme
./bin/pairwithme help
./bin/pairwithme webhook --help
./bin/pairwithme worker --help
go test ./...
```

- `cmd/pairwithme/` — main CLI entry point (`webhook`, `worker`, `version`, `help`).
- `cmd/sandbox-agent/` — entry point inside the `Dockerfile.sandbox` container.
- `internal/webhook/` — GitHub webhook signature verification and CloudEvent publishing.
- `internal/worker/` — Pub/Sub consumer, thread context assembly, deduplication, and GitHub replies.
- `internal/github/` — GitHub App auth, issue and source reads, and draft PR publication.
- `internal/sandbox/` — Kubernetes Pod + WebSocket attach client and sandbox protocol.
- `charts/` — Helm charts for `pairwithme-webhook` and `pairwithme-worker`.

## License

Licensed under the MIT License. See [LICENSE.md](LICENSE.md).
