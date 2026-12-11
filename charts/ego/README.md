# ego Helm chart

Reality testing for AI agents: ego scores agent behaviour from OpenTelemetry traces. This chart runs the single
`ego` binary (UI, REST API, OTLP receivers) with a SQLite database on a PersistentVolumeClaim.

## Install

The chart and the image are published to GitHub Container Registry on every release tag:

- chart: `oci://ghcr.io/triageagent-dev/charts/ego`
- image: `ghcr.io/triageagent-dev/ego` (linux/amd64 and linux/arm64)

Try it in a cluster without a login (reachable only inside the cluster, or through `kubectl port-forward`):

```bash
kubectl create secret generic ego-otlp-token --from-literal=OTLP_TOKEN="$(openssl rand -hex 32)"

helm install ego oci://ghcr.io/triageagent-dev/charts/ego \
  --set auth.enabled=false --set vertex.enabled=false \
  --set otlpAuth.enabled=true --set otlpAuth.secret=ego-otlp-token
kubectl port-forward svc/ego 8001:8001      # UI and API
```

Point your OpenTelemetry exporter at `ego:4318` (OTLP/HTTP) or `ego:4317` (OTLP/gRPC) with the header
`Authorization=Bearer <the OTLP_TOKEN value>`; the receivers refuse pushes without a token.

`auth.enabled=false` serves every caller as admin, so only use it where the network limits who can reach the service.

## Production values

```yaml
auth:
  enabled: true
  githubClientId: <OAuth app client id>
  githubOrg: <your org>              # only active members may sign in
  publicUrl: https://ego.example.com # the OAuth callback is <publicUrl>/auth/callback
  githubClientSecret: ego-github-oauth   # Secret with GITHUB_CLIENT_SECRET
  sessionSecret: ego-session-secret      # Secret with SESSION_SECRET, at least 32 bytes
adminGithubUsers: [your-login]

otlpAuth:                 # senders must then send "Authorization: Bearer <token>"
  enabled: true
  secret: ego-otlp-token  # Secret with OTLP_TOKEN, at least 32 bytes

networkPolicy:            # lists who may reach 8001 (UI) and 4317/4318 (telemetry)
  enabled: true
  ingress: []             # see values.yaml for an example

httpRoute:                # Gateway API; the UI is served under /evals, "/" redirects there
  enabled: true
  hostname: ego.example.com
  parentRef: {name: <gateway>, namespace: <gateway namespace>, sectionName: https}
  # redirectScheme: https  # when TLS ends in front of the gateway (a load balancer): keeps "/" from redirecting to http
```

### A second org

An enterprise's managed GitHub accounts cannot join an org outside the enterprise. Give that org its own OAuth App
(callback `<publicUrl>/auth/callback/<name>`) and list it under `auth.githubSignIns`; `/auth/login` then shows one
button per sign-in:

```yaml
auth:
  githubSignIns:
    - name: acme
      org: acme-enterprise
      label: GitHub (Acme)
      clientId: <OAuth app client id>
      secret: ego-github-oauth-acme      # Secret with GITHUB_CLIENT_SECRET
```

It needs `defaultRole: none`: a person gets only what a role binding grants, whichever button they use. Their teams
are those of the org they last signed in with. Removing a sign-in does not end sessions already open: a browser session lasts up to
`sessionTTL` and an MCP client's sign-in up to 24h more; revoke them to end them sooner.

Create the Secrets first, for example:

```bash
kubectl create secret generic ego-session-secret --from-literal=SESSION_SECRET="$(openssl rand -hex 32)"
kubectl create secret generic ego-github-oauth --from-literal=GITHUB_CLIENT_SECRET=<secret>
```

An empty session secret is refused at start (the pod crash-loops) instead of silently serving without a login.

## Tenants and teams

Admins create senders (ingest tokens) and grant teams access to tenants through the API (see the main README, "Tenants
and teams"); the chart sets `auth.defaultRole: none`, so people no grant covers see nothing and every member needs a role binding (`adminGithubUsers` names the first admin). An install that relied on the old `member` default sets `auth.defaultRole: member` or adds bindings before it upgrades. Once a sender has a
token, the OTLP receivers require one. The shared `otlpAuth` token keeps working as a sender with no name.

## Judges

Judge metrics need a model. On GKE the default is Vertex AI through Workload Identity (`vertex.project`,
`serviceAccount.annotations`); `vertex.enabled=false` leaves only the metrics that need no model. The decision-model metrics (`jev_*`) read
the key `JEV_API_KEY` of the Secret named by `jevSecret` (optional), mounted as a file; `decision.url`, `decision.model` and `decision.maxStateBytes` point them at another decision model, such as one served by Ollama or Google's Gemini Decisions API (`https://generativelanguage.googleapis.com/v1beta/decisions`, model `gemini-decision-1`, its API key in `jevSecret`; behind a gateway that forwards to Google and holds the key, `decision.protocol: gemini` shapes the request). Behind a gateway that checks a JWT and holds the model's key itself,
`decision.token.audience` mounts a projected ServiceAccount token with that audience (rotated by the kubelet, read by ego on every call) at `/var/run/ego/decisions/token` and sends it as the bearer; set `jevSecret` to `""` with it, the chart refuses both, and name the gateway's in-cluster Service in `decision.url` (or use https), since ego refuses to send the token over plain http anywhere else. Interactive evaluation is capped per day
(`--eval-daily-tokens`, default 5M judge tokens). The per-member limits and a weight or daily cap per judge model are the value `evalLimits`: on Kubernetes git is the only source and the settings page shows them read only. A local run without the chart lets an admin set them on the settings page instead.

## Verifying a release

The image and `checksums.txt` of a release are signed with cosign (keyless, GitHub Actions identity). The chart is not
signed yet.

```bash
cosign verify ghcr.io/triageagent-dev/ego:<version> \
  --certificate-identity-regexp 'https://github.com/triageagent-dev/ego/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

All values and their defaults are documented in `values.yaml`.
