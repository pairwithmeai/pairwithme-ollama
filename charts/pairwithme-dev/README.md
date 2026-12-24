# Deploy to pairwithme-dev using the existing GKE Ingress

Use the [webhook](../pairwithme-webhook/) and [worker](../pairwithme-worker/) charts. There is no separate dev chart or Ollama Ingress. Ollama stays on your machine behind its authenticated HTTPS tunnel; only sandbox inference traffic goes to that tunnel.

## Keep one owner for the shared IP

The existing `pairwithme-server/charts/pairwithme` release owns the GKE Ingress. Its shared configuration puts the GitHub webhook and platform host rules on **one** Ingress with one global static IP, a ManagedCertificate for both hosts, and a FrontendConfig. Do not create a second GKE Ingress using that IP.

If you only need the Ollama worker, leave the shared Ingress and existing webhook alone. Install the [worker](../pairwithme-worker/README.md) into `pairwithme-dev` with a dedicated subscription on the webhook's command topic. If the legacy worker also consumes that topic, both subscriptions can receive the same event. Route commands to only one worker for the test repository before enabling `/implement`. The Ollama worker also needs the updated Ollama webhook for `/implement` so it can verify the comment-created action.

## If you are also replacing the webhook

The smallest change is to update only the webhook Deployment in the Ingress-owning release. Keep its Service, selector, health check, and Ingress intact. See the [in-place update instructions](../pairwithme-webhook/README.md#if-the-existing-gke-release-already-serves-github).

For a split release, install the webhook chart **in the Ingress's namespace** (an Ingress Service backend cannot cross namespaces). Along with the usual image, Pub/Sub, identity, and signing-secret values, set:

```yaml
service:
  sharedGkeIngress: true
ingress:
  enabled: false
```

The chart creates the webhook Service with a pod NEG and a GKE BackendConfig that checks `/healthz` on port 8080. It creates no public frontend. Port-forward to the new Service and verify `/healthz` before changing the route.

In the **owning** server chart, update only the `service.name` under the shared Ingress's exact `/webhook` path in `templates/ingress.yaml` to the new Service name (for example `pairwithme-receiver-webhook`). Keep `port.name: http`. Render the owner's chart with its existing values and verify that the Ingress name, static IP annotation, certificate, FrontendConfig, and platform rule are unchanged before upgrading that release. Keep `webhook.enabled` and its ingress values enabled there: disabling them changes the server chart's shared-Ingress logic.

After the GKE backend is healthy, redeliver a signed GitHub webhook and check that the platform host still works. Roll back by restoring the prior Service reference in the owning chart. Confirm that only the intended worker posts the GitHub reply. For `/implement` enablement and a disposable-issue smoke test, see the [worker instructions](../pairwithme-worker/README.md#implement-an-issue).
