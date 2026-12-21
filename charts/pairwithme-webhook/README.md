# Deploy the Pair With Me webhook

This chart installs the GitHub webhook Deployment and Service, with optional service account, Ingress, or GKE backend configuration. It does not install the Pub/Sub topic, a subscriber/worker, or an ingress controller.

## Before deploying

- Use the existing Pub/Sub topic that the worker subscribes to. Grant the webhook's Google identity `roles/pubsub.publisher` on that topic. On GKE, use Workload Identity Federation. You can reuse an existing Kubernetes service account with `serviceAccount.create=false` and `serviceAccount.name`, or set `serviceAccount.annotations` if linking a new account to a Google service account. Configure the corresponding IAM binding outside this chart.
- Create the [shared command key](../../README.md#1-create-namespaces-and-secrets) before installation. Set `commandKeySecretName` to the same Secret as the worker. The file at `--command-key-file` must contain exactly 32 random bytes. Upgrade the webhook before enabling verification on the worker.
- Keep the GitHub webhook signing secret in a Kubernetes Secret in the release namespace. The chart mounts the exact bytes as a file. It does not need the GitHub App private key.
- Ensure the nodes can pull the image. Build for the node architecture (`linux/amd64` on x86 nodes, `linux/arm64` on Arm nodes).

From the repository root, with your registry and cluster credentials configured:

```sh
IMAGE=REGISTRY/REPOSITORY/pairwithme:VERSION
NAMESPACE=pairwithme

docker build --platform linux/amd64 -t "$IMAGE" .
docker push "$IMAGE"

# For a new Secret only; reuse the existing Secret if it already holds the right key.
kubectl -n "$NAMESPACE" create secret generic pairwithme-github-webhook \
  --from-file=webhook-secret=/path/to/github-webhook-secret

helm upgrade --install pairwithme-receiver ./charts/pairwithme-webhook \
  --namespace "$NAMESPACE" --wait \
  --set-string image.ref="$IMAGE" \
  --set-string gcp.project=PROJECT_ID \
  --set-string pubsub.topic=pairwithme.commands \
  --set-string webhookSecret.name=pairwithme-github-webhook \
  --set serviceAccount.create=false \
  --set-string serviceAccount.name=EXISTING_PUBLISHER_KSA
```

Create the namespace first if needed. If the topic lives in another project, pass its full name (`projects/TOPIC_PROJECT/topics/TOPIC_ID`). If you cannot use Workload Identity, the chart can mount an existing `gcp.credentialsSecret.name` instead; prefer Workload Identity to long-lived credentials.

Point your HTTPS frontend at the Service `pairwithme-receiver-webhook` (port `80`). For a new deployment with an existing Ingress controller, you can set `ingress.enabled=true`, `ingress.host`, `ingress.className`, and `ingress.tlsSecretName` in a values file. Only `/webhook` is routed; `/healthz` stays internal. This chart does not provision GKE ManagedCertificates or static IPs.

## If the existing GKE release already serves GitHub

The lowest-risk cutover is **an in-place webhook update in the existing release**, rather than installing a second chart with the same hostname or IP. Build and push the image from this repo, then update the webhook branch of `pairwithme-server/charts/pairwithme/templates/deployments.yaml` to use its own image reference and run `/pairwithme webhook`. Do not pass the old `serve` prefix, `--log.*`, or `--tracing.*` flags to this image. Add the command key mount at `/var/run/secrets/pairwithme/commands/key`. Keep the existing secret mount, Pub/Sub flags, service account, and probes. Leave the worker and proxy images and arguments unchanged. This keeps the existing GKE Ingress, TLS, and DNS in place; no second Helm release is required.

If you want to split Helm ownership instead, install this chart in the existing Ingress's namespace with `ingress.enabled=false` and `service.sharedGkeIngress=true`. The latter provisions the pod NEG and a `/healthz` BackendConfig for the new Service without creating an Ingress. Update only the existing Ingress's `/webhook` backend in its owning chart. Do not blindly disable the webhook in the old chart: that can change or remove its shared Ingress. See the [pairwithme-dev cutover guide](../pairwithme-dev/README.md).

## Verify

For the standalone release, `kubectl -n pairwithme port-forward svc/pairwithme-receiver-webhook 8080:80` lets you check `curl -fsS http://localhost:8080/healthz`. This checks HTTP readiness, not Pub/Sub permissions. Keep SSL verification enabled in GitHub and confirm a signed delivery to `https://YOUR_HOST/webhook`: a supported request returns `202` after Pub/Sub confirms publishing, and an ignored event returns `204`. Also verify that the worker receives the intended message from its subscription.
