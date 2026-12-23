# Deploy the Pair With Me worker

The steady state is one webhook pod and one worker pod. The worker starts a short-lived `gvisor` sandbox pod for each accepted request, then deletes it. There is no warm pool, Firestore, hosted model proxy, or persistent sandbox storage. Ollama and ngrok run on your local machine.

This worker handles `/ask` and `/spec` requests from one configured GitHub repository and a list of allowed user IDs. It fetches the issue/PR header and bounded thread comments via GitHub App authentication, deduplicates retries by delivery ID, runs inference inside the gVisor sandbox, posts the answer back as a GitHub issue comment, and optionally publishes result events to `--result-topic`. `/spec` can also resolve supported GitHub links before inference. The model does not fetch URLs or run shell commands. The worker does not handle `/implement`, `/review`, `/status`, or `/cancel`. Use a **dedicated input subscription** for this worker during rollout; do not point it at the legacy worker's subscription. The worker acknowledges unsupported and unapproved events without running them.

## Build

Build for the architecture of your Kubernetes nodes, for example:

```sh
APP_IMAGE=REGISTRY/REPOSITORY/pairwithme:VERSION
SANDBOX_IMAGE=REGISTRY/REPOSITORY/pairwithme-sandbox:VERSION

docker build --platform linux/amd64 -t "$APP_IMAGE" .
docker build --platform linux/amd64 -f Dockerfile.sandbox --target node -t "$SANDBOX_IMAGE" .
docker push "$APP_IMAGE"
docker push "$SANDBOX_IMAGE"
```

The `node` target includes pi and the sandbox agent. The `go` and `python` build targets remain available if you need their toolchains later; they aren't required for `/ask`. Use immutable references in the deployment and ensure the nodes can pull both images.

## Configure the cluster and model

1. Use a dedicated namespace for sandboxes with the `gvisor` RuntimeClass available. Create it before installing the chart; use a fresh name if the legacy chart still owns `pairwithme-sandbox` or its service account. Only the worker's service account should be able to create or attach to pods there. The sandbox pod has no Kubernetes or Google service account credentials.
2. Create a subscription on the webhook's command topic (and optionally a separate results topic if you also want Pub/Sub result events). Configure retry backoff and a dead-letter topic on the input subscription for repeated infrastructure failures. Grant the worker identity `roles/pubsub.subscriber` on the input subscription (and `roles/pubsub.publisher` on the results topic if `resultTopic` is set). Use GKE Workload Identity Federation to bind that identity to the worker Kubernetes service account (whose name is the Helm release name). Give the sandbox account no IAM roles.
3. Configure GitHub App credentials so the worker can read issue threads and post replies. Provide `github.appID` and either `github.privateKeySecret` (a Secret Manager version resource, granting `roles/secretmanager.secretAccessor`) or `github.privateKeySecretName` (an existing Kubernetes Secret in the release namespace with key `private-key.pem`).
4. Keep Ollama bound to localhost and use an authenticated ngrok HTTPS endpoint. The worker's OpenAI-compatible client sends `Authorization: Bearer …` and calls `/v1/chat/completions`. Configure the edge or local gateway to enforce that bearer token and allow only the inference route; don't publish Ollama's raw API or rely on the URL being secret. Use a preloaded model that supports tool calling. Store the tunnel's bearer token in Secret Manager and grant the worker identity `roles/secretmanager.secretAccessor` on that secret. This is the token your endpoint validates, not the ngrok agent authtoken. Confirm an unauthenticated request is rejected.
5. Keep `sandbox.egress.enabled` false and verify that the cluster enforces NetworkPolicy for gVisor. Inference needs no sandbox DNS or outbound network access. Only the worker needs to reach the tunnel.

Create the endpoint Secret in the worker namespace from a local file containing the HTTPS URL (with or without `/v1`). Keep the file outside the repository.

```sh
kubectl -n pairwithme create secret generic example-model-endpoint \
  --from-file=url=/path/to/ollama-tunnel-url
```

Use the webhook's [existing deployment guide](../pairwithme-webhook/README.md) for the receiver. For the worker, create a values file such as:

```yaml
image: REGISTRY/REPOSITORY/pairwithme:VERSION
gcpProject: PROJECT_ID
subscription: pairwithme-ask-worker
resultTopic: "" # optional: set to also publish CloudEvents to a Pub/Sub topic
repositoryID: "123456"
senderIDs: "1234,5678"
github:
  appID: "987654"
  privateKeySecret: projects/PROJECT_ID/secrets/GITHUB_APP_PRIVATE_KEY/versions/latest
sandbox:
  namespace: pairwithme-ask-sandbox
  image: REGISTRY/REPOSITORY/pairwithme-sandbox:VERSION
  maxTurns: 20
ollama:
  urlSecretName: example-model-endpoint
  model: YOUR_TOOL_CAPABLE_MODEL_TAG
  contextWindow: 50000
  maxTokens: 2048
  tokenSecret: projects/PROJECT_ID/secrets/OLLAMA_TUNNEL_TOKEN/versions/latest
```

For a linked Google service account, set `serviceAccount.annotations` with `iam.gke.io/gcp-service-account` and set up the IAM binding in GCP. For direct Workload Identity Federation, grant the topic/subscription permissions to the Kubernetes service account principal instead.

`ollama.urlSecretName` mounts key `url` read-only in the worker. The `--ollama.url-file` flag contains only the file path. Restart the worker after changing the URL or token.

### Upgrading authentication and sandbox transport

Create the [shared command key](../../README.md#1-create-namespaces-and-secrets) and configure `commandKeySecretName` on both releases. Upgrade the webhook first. Wait for unsigned deliveries to drain before upgrading the worker. The worker acknowledges and discards messages with missing or invalid authentication. Both services read the key at startup. Keep the key out of the sandbox namespace.

The GitHub installation token is restricted to the configured repository and Issues write permission for the issue and PR conversation endpoints. Custom GitHub REST base URLs require HTTPS. The worker separates thread content from the request and posts replies as literal text to prevent active Markdown and mentions.

### Spec reference resolution

The worker reads only supported `https://github.com` file, issue, and PR links from the bounded target thread and `/spec` guidance. It uses the configured GitHub REST API, not link destinations, and doesn't follow redirects, attachments, or links from fetched excerpts. File reads are single-repository only. The worker resolves full commit SHAs, branch names, and tags (longest matching ref first, up to eight ref components; branch wins a tie), then reads a regular UTF-8 text file at the pinned commit. Linked issues and PRs supply bounded top-level conversation; PRs can also supply changed-file names and inline patches.

The existing reply token stays scoped to Issues write on the target repository. Resolution uses separate read-only installation tokens: Contents read for files, Issues read for issues, and Pull requests read for PRs. Approve any newly added GitHub App permissions on the installation. Missing permissions leave the optional reference unavailable without blocking inference.

```yaml
spec:
  referenceTimeout: 8s
  referenceAllowlist: [] # e.g. ["other-owner/project=987654321"]
```

Set `spec.referenceTimeout` (CLI `--spec.reference-timeout`) to a positive Go duration, such as `20s`. It includes token minting and all resolver requests. With a custom `--pubsub.max-extension`, leave enough time for the sandbox timeout plus 12 minutes and the reference deadline. The optional `spec.referenceAllowlist` (CLI `--spec.reference-allowlist` as CSV) permits cross-repository **issue and PR** reads only. Each entry names a repository and its numeric ID, and the same GitHub App installation must have access to it. By adding an entry you authorize source material to reach the configured inference endpoint and potentially be quoted in the target thread or result topic. Leave the list empty unless that disclosure is appropriate.

A run considers at most eight unique references in source order, with 32 API requests (including token mints), 2 MiB of response bodies, 512 KiB per content response, 16 KiB of added JSON, and 4 KiB of excerpt text per reference. Individual excerpts include at most 80 file lines, five recent discussion comments per conversation, or five changed files per PR. When limits or failures prevent a complete read, the worker sends available excerpts with status notes and continues to inference.

### Upgrading from direct sandbox access

Rebuild and deploy the worker and sandbox images together. The attach protocol changed. Replace the old `ollama.url` value with `ollama.urlSecretName` and remove the old value from deployment inputs. Rotate any URL previously committed to Git and the bearer token previously sent to sandboxes. Old Git and Helm revisions may retain the URL.

Pi sees a loopback URL and a placeholder key. Even a shell with access to Pi's files can only use the relay for chat completions during that run. The worker enforces the configured model and output limit. Each request, including retries and compaction, consumes one of `sandbox.maxTurns` calls. The endpoint must support OpenAI-compatible streaming with a final `[DONE]` event. Sandbox stdout carries authenticated AES-GCM frames under a per-run key sent over attach stdin. Pi stderr is discarded. Only the worker should be allowed to attach. Continue restricting pod log access, especially for older runs that emitted encoded chat requests. Encryption protects recorded protocol frames, not a process intentionally writing directly to its own logs.

Alternatively, set `ollama.secretName` instead of `ollama.tokenSecret` to mount an existing Kubernetes Secret with key `token` (`--ollama.token-file`).

```sh
helm upgrade --install pairwithme-queue charts/pairwithme-worker \
  --namespace pairwithme -f worker-values.yaml --wait
```

Submit an authorized `@pairwithmeai /ask ...` comment. Watch for a gVisor sandbox to start and exit, and confirm the reply comment is posted on the GitHub issue/PR with a `<!-- pairwithme-result:... -->` marker. Cold starts can take minutes. The worker acknowledges an accepted request after posting the reply (and publishing to `resultTopic` if configured). Pub/Sub is at-least-once: if a retry arrives after the comment was already posted, the worker detects the `<!-- pairwithme-result:<delivery_id> -->` marker on the thread and acknowledges without re-running inference.
