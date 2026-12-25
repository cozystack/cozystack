# robotlb

Hetzner Cloud Load Balancers for LoadBalancer Services on bare-metal Hetzner nodes

**Homepage:** <https://github.com/aenix-io/go-robotlb>

The chart runs the go-robotlb controller as a Deployment with its own ServiceAccount, a ClusterRole `<fullname>-cr` and a ClusterRoleBinding `<fullname>-crb`. It reads the values keys of robotlb's chart, so a values file written for that chart keeps working. Keys the chart does not know are rejected.

## Installing

The controller reads the Hetzner Cloud API token from `ROBOTLB_HCLOUD_TOKEN`. Keep it in a Secret and list the Secret in `existingSecrets`; every key of a listed Secret becomes an environment variable of the controller. A variable set in `envs` or by the chart wins over a Secret key of the same name, since Kubernetes puts `env` above `envFrom`. The chart never creates a Secret.

```bash
kubectl create namespace robotlb-system
kubectl create secret generic hcloud-token --namespace robotlb-system \
  --from-literal=ROBOTLB_HCLOUD_TOKEN=<token>
helm install robotlb ./charts/robotlb --namespace robotlb-system \
  --set 'existingSecrets[0]=hcloud-token'
```

With `serviceAccount.create` false the chart still renders the ClusterRole and its binding, for the ServiceAccount named in `serviceAccount.name`, or the namespace's `default` ServiceAccount when the name is empty.

The image tag defaults to the chart's `appVersion`. In a checkout `version` and `appVersion` are the placeholder `0.0.0`, set at release, so set `image.repository` and `image.tag` to an image that exists.

## Controller settings

Every controller flag has an environment variable: `--default-lb-type` is `ROBOTLB_DEFAULT_LB_TYPE`, and `robotlb --help` lists the flags. Set them in `envs`:

```yaml
envs:
  ROBOTLB_LOG_LEVEL: "INFO"
  ROBOTLB_DEFAULT_LB_LOCATION: "fsn1"
  ROBOTLB_RESYNC_INTERVAL: 600
```

Integers may be left unquoted; the chart writes them out in decimal. Quote other values: YAML reads a bare `on`, `off`, `yes` or `no` as a boolean, so `ROBOTLB_LOG_LEVEL: off` would arrive as `false`. A variable written without a value, `NAME:`, is set to an empty string. `ROBOTLB_LOG_LEVEL` is the exception, because it has a default in this chart: Helm drops a null key that has a default, and the controller falls back to its own default. Some variables belong to the chart and are refused in `envs`: `ROBOTLB_METRICS_BIND_ADDRESS` comes from `metrics.port`, `ROBOTLB_HEALTH_PROBE_BIND_ADDRESS` from `probes.port`, `ROBOTLB_LEADER_ELECT` and `ROBOTLB_LEADER_ELECTION_NAMESPACE` from `leaderElection.enabled`, and `ROBOTLB_LEADER_ELECTION_ID` from the release's full name. Each port also sets the container port of the same name, which the probes and the metrics Service use.

## One release per cluster

Install one release per cluster. Every release serves the `robotlb` class and, with `ROBOTLB_HANDLE_UNCLASSED` left on, Services without a class, and all of them put the same `robotlb/finalizer` on a Service, so two releases would act on the same Services even with different `ROBOTLB_LB_CLASS` values. Different `ROBOTLB_SERVICE_PROXY_NAME` values do not separate them either: each release would release the Services of the other and delete their balancers.

## Managed certificates

When a Service goes, the controller deletes its balancer and the managed certificates it created for the Service, except one that is still in use. A Warning event `LoadBalancerCertificateInUse` names that certificate, and its users when Hetzner lists them. The controller leaves it in the project: delete it by hand if no one needs it. Here and below, a successful reconcile is one that gets as far as its Hetzner Cloud calls, is neither skipped as unchanged nor held back by the rate limit pause, and whose Hetzner Cloud calls and status write end without an error, so a reconcile of a paused Service is not one. When a successful reconcile finds the managed certificate for the Service's domains waiting to be issued, without a failure, the Service gets a Normal event `LoadBalancerCertificatePending`, unless the successful reconcile before it found the certificate for those domains not issued too; after a restart, a change of leader, a completed release or name-based cleanup, the next successful reconcile that finds it waiting can raise it, also after a failure.

## Replicas and leader election

With `leaderElection.enabled` false, the default, the chart refuses `replicas` above 1 and replaces the pod with the `Recreate` strategy, so two controllers never act on the same balancers. It still sets `ROBOTLB_LEADER_ELECT` to `false`, so a key of that name in a Secret from `existingSecrets` cannot turn leader election on without the Role below.

With `leaderElection.enabled` true, the controller holds a lease in the release namespace before it reconciles. The chart grants the lease verbs, and the event verbs leader election uses, through a Role and RoleBinding in that namespace, whatever `serviceAccount.permissions` holds. It rolls the pods with `RollingUpdate` and accepts any number of replicas.

Either way the chart sets `ROBOTLB_LEADER_ELECTION_ID` to the release's full name, which the controller takes as the name of its lease.

Helm 4 installs a new release with server-side apply by default, and upgrades a release with the apply method it used before ([Helm overview](https://helm.sh/docs/overview/)); `--server-side=true` or `--server-side=false` overrides that. If a Deployment used `RollingUpdate` without its own `maxSurge` and `maxUnavailable`, for example in a release of another chart, the API server filled in its `rollingUpdate` values. A server-side upgrade to this chart with leader election off can then fail with `spec.strategy.rollingUpdate: Forbidden`, and the Deployment stays as it was.

For a Helm release, this prints the method its next upgrade uses by default, `ssa` for server-side apply or `csa` for client-side apply. A revision that Helm 3 wrote records no method and counts as `csa`:

```bash
helm get metadata <release> --namespace <namespace> --output json | jq --raw-output '.applyMethod // "csa"'
```

This prints the field managers that own the Deployment's `rollingUpdate` values:

```bash
kubectl get deployment <deployment> --namespace <namespace> --output json --show-managed-fields \
  | jq --raw-output '.metadata.managedFields[]? | select(.fieldsV1."f:spec"."f:strategy"."f:rollingUpdate") | "\(.manager) \(.operation)"'
```

If the Deployment's `spec.strategy` has `rollingUpdate` values and this prints nothing, a server-side upgrade to this chart with leader election off fails, whichever tool runs it; a client-side upgrade does not hit the `rollingUpdate` error.

One way past the error is to run that upgrade with `--server-side=false`; Helm applies later upgrades of the release the same way. In a Flux HelmRelease, `spec.upgrade.serverSideApply: disabled` is the counterpart of that flag ([HelmRelease API](https://fluxcd.io/flux/components/helm/api/v2/)).

The other way keeps server-side apply and works whatever runs the upgrade: before it, set the strategy to `Recreate` without `rollingUpdate`. The patch does not restart the pods.

```bash
kubectl patch deployment <deployment> --namespace <namespace> --type json \
  --patch '[{"op":"replace","path":"/spec/strategy","value":{"type":"Recreate"}}]'
```

The patch makes `kubectl-patch` a co-owner of `.spec.strategy.type`. A later server-side `helm upgrade` that turns `leaderElection.enabled` on then fails with a conflict on that field; run that one upgrade with `--force-conflicts`, and the upgrades after it need no flag.

## Metrics

The controller serves Prometheus metrics at `/metrics` on `metrics.port`. `metrics.service.enabled` puts a ClusterIP Service in front of it, and `metrics.serviceMonitor.enabled` adds a Prometheus Operator ServiceMonitor for that Service, so the ServiceMonitor needs the Service. Without these values the chart renders neither.

Next to the Hetzner Cloud request metrics, the controller exports the rate limit budget of the Hetzner Cloud API:

| Metric | Type | Meaning |
| --- | --- | --- |
| `robotlb_hetzner_ratelimit_limit` | gauge | Requests per hour the budget holds, from the latest answer that reports it; 0 until one does |
| `robotlb_hetzner_ratelimit_remaining` | gauge | Requests left in the budget, from the latest answer that reports it; 0 until one does |
| `robotlb_hetzner_ratelimit_gate_closed` | gauge | 1 while the controller sends no request because Hetzner answered 429, else 0 |
| `robotlb_hetzner_ratelimit_pause_seconds` | gauge | Seconds left of that pause; 0 while requests go out |
| `robotlb_hetzner_ratelimit_exceeded_total` | counter | Answers with 429; the requests held back during a pause are not counted |

A controller that has sent no request yet reports 0 for both the limit and the remaining requests, so compare the remaining requests only together with the limit, for example `robotlb_hetzner_ratelimit_remaining < 100 and robotlb_hetzner_ratelimit_limit > 0`.

It also counts the Services it serves as the last successful reconcile of this replica left them: after a restart, a change of leader or on a standby replica, a Service counts from the first successful reconcile of it on this replica. A paused Service this replica does not know yet instead counts in `robotlb_balancers_managed` from the first reconcile of it on this replica when it is served, is not being deleted, carries the finalizer and has a published ingress address, with zero target and certificate gauges until a successful reconcile finds their conditions. Otherwise it does not count. A paused reconcile leaves the gauges of a Service this replica already knows unchanged. A Service no longer counts once the Hetzner Cloud calls of a release of it end without an error, also when the release then fails to remove the finalizer, or when a reconcile forgets it by name because it was deleted or stopped being served without the finalizer. A conflict on that finalizer removal counts it again in `robotlb_services_conflict_backoff`. A Service recreated under the same name drops the previous UID's records.

| Metric | Type | Meaning |
| --- | --- | --- |
| `robotlb_balancers_managed` | gauge | Services that have a balancer |
| `robotlb_services_targets_missing` | gauge | Services whose balancer refused some of their targets |
| `robotlb_targets_dropped` | gauge | Targets the limit of the balancer type left out, over all Services |
| `robotlb_certificates_pending` | gauge | Services whose managed certificate waits to be issued and that do not count as failed |
| `robotlb_certificates_failed` | gauge | Services whose managed certificate a successful reconcile found failed or refused, until it is issued or the managed domains change; a retry after the failure still counts here, unless the controller restarted, changed leader, completed a release of the Service or forgot it by name since |
| `robotlb_services_conflict_backoff` | gauge | Services that had a reconcile fail only on a status write conflict, or a release fail only on a conflict clearing the status or removing the finalizer, since their last successful reconcile, until a release gets through its Hetzner Cloud calls without a conflict on the finalizer removal, or the Service is forgotten by name; an unrelated failure or a pause leaves them counted, and a 409 together with a rate limit or another failure does not count |

Unlike the gauges above, `robotlb_services_conflict_backoff` is set by a failed reconcile or release. A conflict on a status write or on the finalizer removal raises no event, so this gauge is how a lasting one shows up, for example from an admission webhook that answers 409. A single conflict clears within seconds, so alert on one that stays, for example `robotlb_services_conflict_backoff > 0` for 15 minutes. A Service paused while a conflict is pending keeps the alert firing until it is unpaused and reconciled successfully, released or forgotten by name.

## Security defaults

The pod runs as user 65534 with `runAsNonRoot` and the `RuntimeDefault` seccomp profile; the container has a read-only root filesystem, no privilege escalation and no capabilities. A key set in `podSecurityContext` or `securityContext` replaces that default, and a key set to `null` removes it. The container requests 10m CPU and 32Mi memory and has no limits. `resources` merges with this default the same way, so a memory limit below 32Mi needs a lower request too.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| affinity | object | `{}` | Affinity |
| envs | object | `{"ROBOTLB_LOG_LEVEL":"INFO"}` | Controller settings as `ROBOTLB_*` environment variables, `NAME: value`. The Hetzner token belongs in a Secret listed in `existingSecrets`. The listen address and leader election variables are set by the chart and refused here. |
| existingSecrets | list | `[]` | Secrets in the release namespace whose keys become environment variables of the controller; one of them holds `ROBOTLB_HCLOUD_TOKEN` |
| fullnameOverride | string | `""` | Replaces the whole object name prefix |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| image.repository | string | `"ghcr.io/aenix-io/robotlb"` | Controller image repository |
| image.tag | string | `""` | Image tag; empty runs the chart's appVersion |
| imagePullSecrets | list | `[]` | Secrets for pulling the image, as `- name: <secret>` entries |
| leaderElection.enabled | bool | `false` | Run the controller with a leader lease in the release namespace: sets `ROBOTLB_LEADER_ELECT` to true instead of false, sets `ROBOTLB_LEADER_ELECTION_NAMESPACE`, grants the lease through a namespaced Role, and rolls pods instead of recreating them |
| metrics.port | int | `8080` | Port of the metrics endpoint; sets `ROBOTLB_METRICS_BIND_ADDRESS` and the `metrics` container port |
| metrics.service.enabled | bool | `false` | Expose the metrics port through a ClusterIP Service |
| metrics.serviceMonitor.enabled | bool | `false` | Create a Prometheus Operator ServiceMonitor for the metrics Service; needs `metrics.service.enabled` |
| metrics.serviceMonitor.interval | string | `""` | Scrape interval, such as `30s`; empty is the Prometheus default |
| metrics.serviceMonitor.labels | object | `{}` | Labels added to the ServiceMonitor, for a Prometheus that selects monitors by label |
| nameOverride | string | `""` | Replaces the chart name in object names |
| nodeSelector | object | `{}` | Node selector |
| podAnnotations | object | `{}` | Pod annotations |
| podLabels | object | `{}` | Pod labels |
| podSecurityContext | object | `{"runAsNonRoot":true,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"}}` | Pod security context; set a key to null to drop a default |
| probes.port | int | `8081` | Port of `/healthz` and `/readyz`; sets `ROBOTLB_HEALTH_PROBE_BIND_ADDRESS` and the `probes` container port |
| replicas | int | `1` | Controller pods; more than one needs `leaderElection.enabled` |
| resources | object | `{"requests":{"cpu":"10m","memory":"32Mi"}}` | Container resources |
| securityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | Container security context; set a key to null to drop a default |
| serviceAccount.annotations | object | `{}` | ServiceAccount annotations |
| serviceAccount.automount | bool | `true` | Mount the ServiceAccount's API token; the controller needs it to reach the API server |
| serviceAccount.create | bool | `true` | Create the ServiceAccount |
| serviceAccount.name | string | `""` | ServiceAccount name; empty is the release fullname, or `default` when `create` is false |
| serviceAccount.permissions | list | Services and their status, Nodes, EndpointSlices | RBAC rules of the controller's ClusterRole, rendered as given. Creating and patching core events, which the controller's events need, is always granted after them, and the leader lease is granted separately. |
| tolerations | list | `[]` | Tolerations |
