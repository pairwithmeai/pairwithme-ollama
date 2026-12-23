---
name: rollout
description: Build, select, pin, or roll out Pair With Me Ollama images from the pairwithme-ollama repository to its split webhook and worker Helm releases. Use for Ollama dev image updates in Artifact Registry, including coordinated worker and gVisor sandbox upgrades.
---

# Roll out Pair With Me Ollama

Use this skill from the root of `pairwithme-ollama`, which contains `Dockerfile.sandbox` and `charts/pairwithme-worker`. Use the separate server skill for the legacy release in `pairwithme-server`.

| Build | Default Artifact Registry image name | Helm value |
| --- | --- | --- |
| `cloudbuild.yaml` using `Dockerfile` | `ollama` | Worker `image`, webhook `image.ref` |
| `cloudbuild.sandbox.yaml` using `Dockerfile.sandbox` | `ollama-sandbox-node`, `ollama-sandbox-go`, `ollama-sandbox-python` | Worker `sandbox.image` points to the one approved target. Use `node` for dev `/ask`. |

## Identify the deployment

Confirm the project, registry, Kubernetes context, namespace, and Helm releases before building or making changes. Resolve the namespace and Helm release names from the target environment. The worker uses `charts/pairwithme-worker` and the webhook uses `charts/pairwithme-webhook`. Derive the sandbox namespace from the worker values.

Use the operator's ignored values files for the two charts, typically `charts/<chart>/values-<environment>.yaml`. Compare candidate pins with those files and, when targeting the cluster, the live Helm values and running images. Project values and digests from the live deployment belong in local overrides. Keep environment-specific values, endpoint URLs, and credential material out of Git, PRs, and build contexts. Inspect live values and rendered manifests locally. Share only the fields needed to verify the rollout, with private identifiers and Secret references redacted from public output. Only make a PR for requested changes to tracked code or generic chart defaults.

## Resolve or build images

For an existing release, use the requested immutable tag or digest and resolve it in Artifact Registry. If the user asks for the most recently created image, sort by creation time. If they ask for the image currently tagged `latest`, resolve that tag directly. These can point to different builds. For example:

```bash
gcloud artifacts docker images list "$REGISTRY/ollama" \
  --include-tags --sort-by='~CREATE_TIME' --limit=15 \
  --format='table(version,tags,createTime)'
```

For a rebuild, run the checked-in Cloud Build configs from the repository root. Record the source revision and use a unique tag. Both configs build Linux AMD64 and smoke-test before publishing. The sandbox config builds all three targets.

```bash
gcloud builds submit --project "$PROJECT" --region "$REGION" \
  --config cloudbuild.yaml --substitutions "_TAG=$BUILD_TAG" .
gcloud builds submit --project "$PROJECT" --region "$REGION" \
  --config cloudbuild.sandbox.yaml --substitutions "_TAG=$BUILD_TAG" .
gcloud builds describe "$BUILD_ID" --project "$PROJECT" --region "$REGION" \
  --format='table(status,results.images[].name,results.images[].digest)'
```

Run only the builds needed for the selected releases. Check the public build defaults for `_LOCATION` and `_REPOSITORY`. Override them for the target registry when needed. For a local Docker or Podman build, match the same platform, Dockerfile, target, and smoke checks. Record the digest returned by the registry push. Pin all selected images as complete `registry/project/repository/image@sha256:<digest>` references. Use the digests from the intended build or release rather than independently selecting the newest worker and sandbox when the attach protocol changes.

## Render and roll out

Update the image fields in the ignored overrides and lint and render the affected charts. Check the rendered image references, worker sandbox argument, namespace, and Secret mounts without echoing private values. If the live releases already use the intended pins, report that and skip the upgrade. Use the following pattern with Helm 4 for a rollout the user requests:

```bash
helm upgrade "$WEBHOOK_RELEASE" charts/pairwithme-webhook \
  --kube-context "$KUBE_CONTEXT" --namespace "$NAMESPACE" \
  --values "$WEBHOOK_VALUES" --reset-values --rollback-on-failure --wait --timeout 10m

helm upgrade "$WORKER_RELEASE" charts/pairwithme-worker \
  --kube-context "$KUBE_CONTEXT" --namespace "$NAMESPACE" \
  --values "$WORKER_VALUES" --reset-values --rollback-on-failure --wait --timeout 10m
```

Supply complete values files when using `--reset-values`. For an image-only change, update only the affected releases. The worker chart sets the sandbox image for future pods. On an attach protocol change, update worker `image` and `sandbox.image` in the same Helm upgrade, and preserve a compatible pair for rollback. On the migration to signed Pub/Sub commands, mount the same `commandKeySecretName` in webhook and worker, deploy the signing webhook first, and let pending unsigned requests drain before upgrading the worker. Keep the URL in the worker's Secret referenced by `ollama.urlSecretName`. Preserve the shared Ingress and its owning release during a routine image rollout.

## Verify

Confirm Helm revisions, selected digests, pod readiness, and restart counts. Check `/healthz` when the webhook changes. Verify the worker uses the intended sandbox digest with a synthetic request, confirm gVisor pod cleanup, and check the affected path through the model relay when a live inference test is in scope. A readiness check only establishes that the Deployment rolled out. A simulated model response can validate sandbox behavior. Report which parts of the live path were exercised and whether rollback was needed. Use an authorized GitHub test destination before posting a public test comment.

For installation, credentials, or ingress changes, read the relevant README under `charts/pairwithme-worker`, `charts/pairwithme-webhook`, or `charts/pairwithme-dev`.
