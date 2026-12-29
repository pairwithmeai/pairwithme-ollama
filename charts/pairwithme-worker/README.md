# Deploy the Pair With Me worker

The steady state is one webhook pod and one worker pod. The worker starts a short-lived `gvisor` sandbox pod for each accepted request, then deletes it. There is no warm pool, Firestore, hosted model proxy, or persistent sandbox storage. Ollama and ngrok run on your local machine.

This worker handles `/ask`, `/spec`, and opt-in `/implement` for one configured GitHub repository and a list of allowed user IDs. It fetches issue/PR context via GitHub App authentication, runs inference in gVisor, posts results on GitHub, and optionally publishes completion events to `--result-topic`. `/ask` and `/spec` cannot run shell commands or directly fetch URLs. Opt-in `/ask` repository search uses the worker’s GitHub API client. `/implement` can edit and test local source in an offline sandbox and publish a draft PR through the worker. `/review`, `/status`, and `/cancel` are not handled. Use a **dedicated input subscription** for this worker during rollout; do not point it at the legacy worker's subscription. The worker acknowledges unsupported and unapproved events without running them.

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

### Expose worker metrics to the platform

To load the metrics bearer token from GCP Secret Manager, set this in your worker Helm values:

```yaml
metrics:
  tokenSecret: projects/1045169785700/secrets/ollama-metrics-token/versions/latest
```

Grant the worker’s GKE Workload Identity `roles/secretmanager.secretAccessor` on that secret. The worker reads the token at startup; restart the worker to pick up a new version after rotating the token. If the worker cannot load the token, it fails startup rather than serving unauthenticated metrics.

Alternatively, set `metrics.secretName` to an existing Kubernetes Secret in the worker namespace with a `token` key. Choose only one source; the token must be at least 32 characters. Leaving both unset disables the metrics listener and Service.

The chart enables `GET /metrics` on `<worker-deployment>-metrics:9091` as an internal ClusterIP Service. Configure the platform to send `Authorization: Bearer <token>`. Do not expose this endpoint through a public Ingress. Restrict access to the platform; use TLS or a service mesh on untrusted networks. For local testing, port-forward the Service.

The JSON response reports one process's delivery and sandbox job counters and reset time. It does not contain job content or IDs. When trace export is enabled, new `worker.run` spans carry `pairwithme.worker.variant=ollama` so the platform can distinguish them from other workers in a shared trace project.

### Size the gVisor sandbox pods

Set `--sandbox.cpu=250m --sandbox.memory=512Mi` on the worker, or pass the same settings through Helm:

```yaml
sandbox:
  cpu: "250m"
  memory: "512Mi"
```

These example values set both the request and limit on newly launched `/ask`, `/spec`, and `/implement` sandbox containers. They do not change the worker or webhook Deployment's resources. You can set either independently. Omitted values keep their task defaults: `500m` CPU and `1Gi` memory for `/ask` and `/spec`, `2` CPU and `8Gi` memory for `/implement`. Use millicores or decimal cores for CPU and whole byte quantities such as `512Mi` or `1Gi` for memory.

GKE Autopilot can raise requests to satisfy its minimums or CPU-to-memory ratios, so check the admitted sandbox Pod's resources before estimating savings. Test a representative `/implement` before lowering limits for all sandboxes: short comment tasks may fit while builds and tests are throttled or run out of memory.

### Upgrading authentication and sandbox transport

Create the [shared command key](../../README.md#1-create-namespaces-and-secrets) and configure `commandKeySecretName` on both releases. Upgrade the webhook first. Wait for unsigned deliveries to drain before upgrading the worker. The worker acknowledges and discards messages with missing or invalid authentication. Both services read the key at startup. Keep the key out of the sandbox namespace.

The GitHub installation token is restricted to the configured repository and Issues write permission for the issue and PR conversation endpoints. Custom GitHub REST base URLs require HTTPS. The worker separates thread content from the request.

### Search repository history with /ask

Deploy the updated worker and sandbox image, then opt in:

```yaml
ask:
  repositorySearch: true
```

The CLI equivalent is `--ask.repository-search=true`. Approve at least **Issues: Read** and **Pull requests: Read** for the search token on the App installation; the existing **Issues: Read & Write** grant is still required to post replies.

For example, post `@pairwithmeai /ask Have we previously changed webhook retry behavior? Summarize the relevant issues and PRs and note any decisions worth carrying into the spec.` When useful, Pi searches titles, bodies, and comments in the current repository, excluding the current issue or PR. It gets up to five hits per keyword query, with at most three queries and an eight-second worker deadline per call. GitHub indexing can omit fresh or unindexed content. A search failure doesn't prevent an answer from the current thread.

For questions such as `@pairwithmeai /ask How did we implement reactions in this repo?`, Pi can inspect the relevant PR by number and answer from its changed-file patches instead of just pointing at the PR. Each run can read up to two same-repository PR diffs, with up to 16 files and 12 KiB of patch excerpts per PR and an eight-second worker deadline per call. A diff describes that PR, not necessarily the current branch. Missing or truncated patches limit what the answer can establish.

The worker holds read-only installation tokens scoped to the repository. The sandbox remains offline. These two tools return bounded search and patch excerpts, which /ask can summarize with issue and PR numbers. Those excerpts go to the configured inference endpoint and summaries can appear in the posted reply and optional result topic. A later `/spec` in the same thread can see up to three prior research replies from this App in its recent comment window, as attributed evidence only. `/implement` can use the resulting spec; neither command gets the search tool.

### Browse repository files and commits with /ask

Deploy the updated worker and sandbox image, approve **Contents: Read** on the GitHub App installation, and opt in:

```yaml
ask:
  repositoryBrowse: true
```

The CLI equivalent is `--ask.repository-browse=true`. This is independent of `ask.repositorySearch`. The `browse_repository` tool can find file paths by keyword and list directories via the Git Trees API, read regular text files via the Git Blobs API, and page through commit history (optionally filtered by a repository-relative path). Its first lookup pins the default branch for the run. It can also read earlier snapshots at commit IDs returned by its own history lookups. History is bounded and path filtering does not follow renames. For an unknown implementation file, use `find` with one keyword (such as `skills`) to search paths in the pinned Git tree, then read relevant matching files. This is not a search of file contents. Use directory listings if the tree search is unavailable or doesn't find promising paths. An empty issue/PR search or a missing optional configuration directory does not establish that a feature is unimplemented. A missing path or wrong entry type returns a navigation result with the nearest confirmed directory and a bounded list of its entries. That result only describes the requested path, not whether the feature exists. Trace Explorer records it as `pairwithme.repository_browse.outcome`, not a tool failure.

The worker binds the tool to the repository that received the request and keeps the repository-scoped, read-only token outside the sandbox. Browsing does not fetch a checkout or provide shell access, uploads, write tools, wiki access, access to external repositories, or symlink or submodule traversal. File and commit excerpts go to the configured inference endpoint. This tool does not enable `/spec` or `/implement` behavior.

Each run gets up to eight browse calls, with an eight-second deadline per call and a shared budget of 64 GitHub requests and 12 MiB of API responses (2 MiB per response). A find page returns up to 20 matching paths, a list page covers up to 50 directory entries, and a history page covers up to 10 commits. All stop after page 10. A read covers up to 120 lines and 12 KiB at a time from a regular text blob no larger than 256 KiB. Results flag partial evidence and give a next page or line when available. Trace Explorer records the tool name as `browse_repository` on `sandbox.tool` spans. Filter by `pairwithme.github.delivery_id` and inspect the `worker.repository_browse` span for the action and, on failure, `pairwithme.repository_browse.failure_reason` plus `pairwithme.github.http_status` when the GitHub client reports an HTTP status. No paths, file contents, tokens, or raw errors are added to the trace. If a tool error has no corresponding worker browse span, the request may have failed in the sandbox before it reached the worker.

Try `@pairwithmeai /ask Read ROADMAP.md and check the default branch for evidence that each milestone has landed. Cite the paths or commits you checked and tell me what you could not verify.` If the evidence isn't sufficient, `/ask` should say so and summarize what it actually checked rather than treat missing results as proof a milestone is incomplete.

### Search code when lighter /ask lookups fall short

Opt in with `ask.findCode: true` alongside `ask.repositoryBrowse: true` (CLI: `--ask.find-code=true --ask.repository-browse=true`). Use worker and sandbox images that both include the feature and keep `sandbox.egress.enabled: false`. It uses the same **Contents: Read** grant; it does not require `/implement` to be enabled.

For a current-code question, Pi can call `find_code` if an initial path or issue/PR lookup did not produce useful leads. Only then does the worker fetch the pinned default-branch archive and pass it to the offline sandbox. The source is unpacked separately from Pi's workspace and discarded after indexing. Pi can see returned excerpts and verify them with `browse_repository`, but gets no shell, write tools, repository skills, or PR creation. Returned excerpts can go to the configured inference endpoint.

The fallback allows three literal searches per run and returns at most ten excerpts per query, with paths, line ranges for text matches, and the pinned commit SHA. It searches paths and UTF-8 text in source, tests, and docs. Coverage can be partial: checkout intake is limited to 20,000 files and 128 MiB of file data, and indexing is limited to 256 KiB per text file, 24 MiB of indexed paths and text, and three seconds. If the remaining evidence is insufficient, `/ask` should say what it checked rather than infer that a feature is absent.

### Draft or revise an implementation spec

On an authorized issue or PR conversation (not an inline review), post `@pairwithmeai /spec` for a fresh draft. Add optional prose after `/spec`, on the same line or across several lines. The worker supplies the title, description, recent discussion in chronological order, and supported references. It passes your guidance separately. The command drafts a plan; it does not edit files, run shell commands, or open a PR.

To revise, post a **new** comment such as `@pairwithmeai /spec Keep the plan, but add rollback tests.` With guidance, the worker selects the newest eligible spec posted before your comment. It checks up to 52 recent comments for GitHub bot and App attribution. A human copy, a different bot, a legacy untyped reply, or a blocked/failed reply isn't a baseline. The worker applies the proposed edits to the prior spec and posts the **full revised spec** as a new comment. Earlier comments are left unchanged. If the edits don't match or the full revision won't fit, the worker posts a blocked reply rather than a partial spec. If there is no eligible baseline, it drafts a fresh spec using your guidance; bare `/spec` always starts fresh.

Successful specs are bounded to 12 KiB including metadata. They retain headings, lists, code, and supported GitHub citations, but do not activate mentions, model-supplied HTML, images, or external links. Blocked and failed specs have distinct labels and literal detail. The **raw Markdown body**, not the rendered GitHub view, starts with a hidden `<!-- pairwithme-spec:v1 outcome=done delivery=<id> -->` marker (`blocked` or `failed` for other terminal outcomes).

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

### Implement an issue

`/implement` is off by default. Deploy the updated webhook, worker, and sandbox image before enabling it. The worker requires the webhook to attest that the issue comment was newly created; older producers that don't send that action won't launch implementation. On GitHub, approve **Contents: Read & Write** and **Pull requests: Read & Write** for the App installation. Keep **Issues: Read & Write**. The worker mints a separate Contents read token to prepare and authorize work, and a Contents/Pull requests write token to publish; both are restricted to the configured repository. Do not grant Workflows write permission.

```yaml
implement:
  enabled: true
  image: "" # defaults to sandbox.image; pin a Go, Node, or Python image as needed
  timeout: 30m
  maxTurns: 60
sandbox:
  egress:
    enabled: false
```

The corresponding flags are `--implement.enabled`, `--implement.image`, `--implement.timeout`, and `--implement.max-turns`. The Pub/Sub acknowledgment extension must cover the implementation timeout plus 22 minutes. The worker uses the same configured Ollama model and calls it only through the attach relay. Source excerpts, diffs, and test output may reach that inference endpoint; enable the command only when the repository is authorized for that disclosure. The Helm chart rejects implementation with sandbox egress enabled. Verify the cluster enforces network policy for gVisor and that no other policy permits these pods to connect out. The sandbox image must already have the tools and dependencies needed by offline checks.

Post a **new** issue comment with `@pairwithmeai /implement` and optional guidance. Edits and inline review comments don't run the command; PR conversations get an issue-only notice. The sender must be allowlisted and have repository write access, which the worker checks again before publishing. The worker selects the newest successful typed spec by this App among up to 52 recent comments from before the request; if none qualifies, it uses the issue. The draft and issue reply list the request, selected spec and the digest of its exact published body, and the pinned base commit. Conflicting guidance should yield a blocked reply asking for a decision.

The worker can publish added, modified, and deleted regular files, but not workflow changes. It won't overwrite a path excluded or transformed by the source archive. The archive is limited to 20,000 files and 128 MiB of regular file contents, with a 4 MiB per-file limit. A run can export up to 4 MiB of changed contents and propose up to 100 changed paths for publication. Larger results fail without opening a draft. Partial work or filtered paths are called out in an `[Incomplete]` draft when there are publishable changes. Otherwise the worker posts a terminal issue reply without a PR. A draft can still trigger repository CI configured to run on drafts; review that configuration before enabling the command.

Publication uses a deterministic branch without force updates. Before creating the branch, the worker saves an App-authored checkpoint in its progress comment. Redelivery can use checkpoints in the latest 150 comments to recover the same draft, even if it was closed. If the checkpoint is no longer visible or the branch or draft doesn't match it, the worker refuses to overwrite or replace it. This is not an exactly-once guarantee for progress comments or optional `ai.pairwithme.sandbox.implement.completed.v1` events. Set `implement.enabled: false` to stop accepting new work.

#### Cache Go dependencies before `/implement`

This is opt-in. Deploy worker and Go sandbox images that both contain the feature, then configure an existing private GCS bucket:

```yaml
implement:
  enabled: true
  image: us-central1-docker.pkg.dev/PROJECT/REPO/ollama-sandbox-go@sha256:REPLACE_WITH_DIGEST
  goCacheBucket: my-private-go-module-cache
sandbox:
  egress:
    enabled: false
```

Grant the **worker** Google identity `storage.objects.get` and `storage.objects.create` on the bucket (or on the `go-modules/v1/` prefix). Do not grant pod identities access or allow other principals to populate this prefix. Set a bucket lifecycle rule to expire old bundles. The chart creates neither the bucket nor its IAM/lifecycle policy. The worker needs outbound HTTPS to GCS and `proxy.golang.org` (including the Go proxy's signed ZIP redirects to its bucket on `storage.googleapis.com`). The Kubernetes policy stays deny-all for both the fetch pod and the implementation pod; neither needs DNS, cloud credentials, or signed URLs. The worker relays only Go proxy and checksum requests from the fetch pod over attach. This setup sends pinned module paths and versions to the public Go services; only enable it for repositories authorized for that disclosure. Private modules/registries are not supported.

After pinning the checkout, the worker checks the cache before starting the model. A cold run starts a disposable fetch pod using the same Go image. The pod runs `go mod download` on the root `go.mod` and optional `go.sum`, using the local toolchain and Go checksum validation. The worker saves a bundle of successful upstream module responses only if the resolver succeeds without modifying the committed manifests. A warm run skips the fetch pod. Both transfer the bundle to the implementation sandbox, where Go uses a local `file://` proxy and `-mod=readonly`. Artifacts are keyed by installation, repository, image digest and manifest content, not branch. No sandbox files or compiled build artifacts are saved. With a custom `--pubsub.max-extension`, allow the implementation timeout plus **27 minutes** (including up to five minutes for Go dependency setup).

This currently supports a root Go module with committed checksums; it does not resolve Go workspaces, local replacements, or dependencies first added by the model during the run. A missing module version should be reported, not worked around by opening egress. Bundles are capped at 256 MiB and individual upstream responses at 64 MiB.

For a dev smoke test, start with an empty cache for a real Go issue. Verify the worker reports `Go module cache populated`, the `worker.prepare.go_modules` trace span precedes the model, and the build/tests run with egress disabled. Retry with the same manifests and verify `Go module cache hit` with no fetch pod. Use a pinned module version that does not exist to verify an actionable blocked reply and no model calls. When disabled, `/implement` continues to run with the dependencies originally available in its image.

#### Repository skills

Commit a `SKILL.md` under `.pairwithmeai/skills/<skill_name>/` on the repository's default branch. For example, `.pairwithmeai/skills/test-checklist/SKILL.md` could contain:

```markdown
---
name: test-checklist
description: Use when changing Go code to choose and report targeted tests.
---

Run the tests for the packages you changed. Report the exact commands and their outcomes.
```

Pi advertises skill names and descriptions from the pinned base checkout at startup, then reads the full instructions when relevant. To request a skill by name, post a new issue comment such as `@pairwithmeai /implement Use the test-checklist skill.` A skill may refer to supporting files relative to its directory. Skills do not grant additional tools or network access; review them like other repository instructions. Pi's normal project discovery remains disabled. `/ask` and `/spec` do not receive a repository checkout and do not load repository skills.

#### Dev smoke test

1. Use a disposable issue in an authorized test repo and a dedicated command route; make sure the legacy worker will not handle the same command. Verify the App permissions, the pinned images, and sandbox egress denial.
2. Run `/spec` on the issue. Once the typed spec is visible, post a new `/implement` comment. Check that the issue progress comment links one draft, that the draft contains the expected diff, and that both show matching request/spec provenance, base commit, and reported checks. Confirm no workflow changes were published.
3. Redeliver the same GitHub delivery. Verify the draft, branch, and terminal reply were not replaced. Try an edited invocation and a user without write access; neither should start implementation.

`go test ./internal/worker -run TestImplementGitHubWorkflow` covers the webhook, authenticated queue, and GitHub API boundaries with a simulated sandbox. It does not replace the dev smoke test.

### Upgrading from direct sandbox access

Rebuild and deploy the worker and sandbox images together. The attach protocol changed. Replace the old `ollama.url` value with `ollama.urlSecretName` and remove the old value from deployment inputs. Rotate any URL previously committed to Git and the bearer token previously sent to sandboxes. Old Git and Helm revisions may retain the URL.

Pi sees a loopback URL and a placeholder key. The relay only exposes chat completions unless repository lookup is enabled for the current /ask run. The worker enforces the configured model and output limit. Each request, including retries and compaction, consumes one of `sandbox.maxTurns` calls for comment tasks or `implement.maxTurns` for implementation. The endpoint must support OpenAI-compatible streaming with a final `[DONE]` event. Sandbox stdout carries authenticated AES-GCM frames under a per-run key sent over attach stdin. Pi stderr is discarded. Only the worker should be allowed to attach. Continue restricting pod log access, especially for older runs that emitted encoded chat requests. Encryption protects recorded protocol frames, not a process intentionally writing directly to its own logs.

Alternatively, set `ollama.secretName` instead of `ollama.tokenSecret` to mount an existing Kubernetes Secret with key `token` (`--ollama.token-file`).

```sh
helm upgrade --install pairwithme-queue charts/pairwithme-worker \
  --namespace pairwithme -f worker-values.yaml --wait
```

Submit an authorized `@pairwithmeai /ask ...` comment. Watch for a gVisor sandbox to start and exit, and confirm the reply is posted on the GitHub issue/PR. Check the raw comment body for the unchanged `<!-- pairwithme-result:<delivery_id> -->` marker. Cold starts can take minutes.

Pub/Sub is at-least-once. If a retry finds a matching existing reply in the comments it reads, the worker acknowledges without re-running inference or posting again. For `/spec` this requires verified App attribution and the same delivery ID; during rollout, an authentic legacy marker can also suppress a retry. This is not an exactly-once guarantee for concurrent processing or replies that fall outside the lookup window. If optional result-topic publishing failed after the GitHub post, the duplicate path does not recover the missed result event.

### Google Cloud tracing

Set `tracing.project` to the Cloud Trace destination project in both the webhook and worker releases. See [Trace GitHub jobs in Google Cloud](../../README.md#trace-github-jobs-in-google-cloud) for API and IAM setup, required image upgrades, and the delivery/repository attributes to query.

### Dev smoke test for typed `/spec` replies

1. With the build deployed to dev, use an authorized test conversation. Put a same-repository code permalink in the description, a linked issue in an earlier comment, and a linked PR plus multiline guidance in the `/spec` invocation. Include an external URL as a non-fetch test.
2. Correlate the GitHub delivery ID with the webhook publish, worker receipt, the `gvisor` sandbox start and cleanup, and the GitHub reply. Check the visible headings and citations, and verify the hidden `outcome=done` marker and App attribution in the raw GitHub API response. Confirm reference resolution stayed on the configured GitHub API.
3. Post new revision guidance and confirm the new spec revises the prior draft. Redeliver the original webhook with its original delivery ID while its reply is still in the lookup window. Confirm the worker acknowledges the duplicate with no new sandbox or reply.
4. Record the deployed image digest, GitHub comment URLs, and the delivery and sandbox observations in the issue or PR.

`go test ./internal/worker -run TestSpecGitHubWorkflow` covers this flow at the webhook, queue-authentication, worker, and GitHub API boundaries with a simulated sandbox result. It does not replace the live dev run. The [previous dev `/spec` reply](https://github.com/pairwithmeai/pairwithme-ollama/issues/10#issuecomment-8014879662) used an untyped marker and does not verify typed replies or revisions.
