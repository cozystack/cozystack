# Tenant

A tenant is the main unit of security on the platform. The closest analogy would be Linux kernel namespaces.

Tenants can be created recursively and are subject to the following rules:

### Tenant naming

Tenant names must be alphanumeric:

-   Lowercase letters (`a-z`) and digits (`0-9`) only
-   Must start with a lowercase letter
-   Dashes (`-`) are **not allowed**, unlike with other services
-   Maximum length depends on the cluster configuration (Helm release prefix and root domain)

This restriction exists to keep consistent naming in tenants, nested tenants, and services deployed in them.
A tenant cannot be named `foo-bar` because parsing internal resource names like `tenant-foo-bar` would be ambiguous.

For example:

-   The root tenant is named `root`, but internally it's referenced as `tenant-root`.
-   A nested tenant could be named `foo`, which would result in `tenant-foo` in service names and URLs.

### Unique domains

Each tenant has its own domain.
By default, (unless otherwise specified), it inherits the domain of its parent with a prefix of its name.
For example, if the parent had the domain `example.org`, then `tenant-foo` would get the domain `foo.example.org` by default.

Kubernetes clusters created in this tenant namespace would get domains like: `kubernetes-cluster.foo.example.org`

Example:
```text       
tenant-root (example.org)
└── tenant-foo (foo.example.org)
    └── kubernetes-cluster1 (kubernetes-cluster1.foo.example.org)
```

### Nesting tenants and reusing parent services

Tenants can be nested.
A tenant administrator can create nested tenants using the "Tenant" application from the catalogue.

Higher-level tenants can view and manage the applications of all their children tenants.
If a tenant does not run their own cluster services, it can access ones of its parent.

For example, you create:
-   Tenant `tenant-u1` with a set of services like `etcd`, `ingress`, `monitoring`.
-   Tenant `tenant-u2` nested in `tenant-u1`.

Let's see what will happen when you run Kubernetes and Postgres under `tenant-u2` namespace.

Since `tenant-u2` does not have its own cluster services like `etcd`, `ingress`, and `monitoring`,
the applications running in `tenant-u2` will use the cluster services of the parent tenant.

This in turn means:

-    The Kubernetes cluster data will be stored in `etcd` for `tenant-u1`.
-    Access to the cluster will be through the common `ingress` of `tenant-u1`.
-    Essentially, all metrics will be collected in the `monitoring` from `tenant-u1`, and only that tenant will have access to them.

Example:
```
tenant-u1
├── etcd
├── ingress
├── monitoring
└── tenant-u2
    ├── kubernetes-cluster1
    └── postgres-db1
```

### Network isolation

Tenant network isolation is enforced with Cilium network policies. On the `isp-hosted` and `isp-hosted-slim` platform variants the CNI belongs to the host, so these policies are created only if the host serves the Cilium policy API when the tenant is installed or updated. On a host without Cilium, tenants get no network isolation from Cozystack, and isolating them is up to the host. If Cilium appears on the host later, the policies are created on the tenant's next chart or values change, not automatically.

## Parameters

### Common parameters

| Name                       | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | Type                  | Value   |
| -------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------- | ------- |
| `host`                     | The hostname used to access tenant services (defaults to using the tenant name as a subdomain for its parent tenant host).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `string`              | `""`    |
| `etcd`                     | Deploy own Etcd cluster.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `bool`                | `false` |
| `monitoring`               | Deploy own Monitoring Stack.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `bool`                | `false` |
| `tracingCentral`           | Send this tenant's traces to the shared VictoriaTraces store in tenant-root instead of a per-tenant backend; its Grafana reads them through a vmauth there that pins the tenant's own account, so tenants sharing the store cannot read each other's traces. It needs the tenant's own Monitoring (`monitoring: true`) and tenant-root hosting the store (`tracingCentralHost: true` on its Monitoring, with a `cluster`-mode tracingStorages entry named `generic`); without that the tenant's monitoring render fails rather than dropping spans. tenant-root, and whoever it admits to its Grafana, are inside the store's trust boundary. Applications should export over OTLP/HTTP, in requests below 3 MiB: spans above the platform's per-tenant write rate are retried over HTTP but dropped over gRPC, and a larger request is refused and not retried. | `bool`                | `false` |
| `ingress`                  | Deploy own Ingress Controller.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `bool`                | `false` |
| `gateway`                  | Deploy own Gateway API Gateway (backed by Cilium Gateway API controller). When `false` (the default), the tenant does not own a Gateway and instead publishes through the nearest ancestor tenant that owns one, regardless of whether `host` is empty or custom. Set to `true` to give the tenant its own Gateway with its own LoadBalancer IP and Certificate. A tenant with a custom (non-derived) `host` that needs its apex publicly reachable must set `true` explicitly, because an ancestor's TLS certificate does not cover a custom apex.                                                                                                                                                                                                                                                                                                              | `bool`                | `false` |
| `gatewayClass`             | GatewayClass for this tenant's own Gateway. Empty uses the platform default (`gateway.className`). Only the classes the operator lists in the platform's `gateway.tenantSelectableClasses`, plus that default, may be named here — anything else fails this tenant's own gateway release and reaches no other tenant. Read only when this tenant owns a Gateway; an inheriting tenant uses its ancestor's. Whether a class terminates TLS itself or at its provider's edge is declared once per class on the platform, not here.                                                                                                                                                                                                                                                                                                                               | `string`              | `""`    |
| `tlsOptions`               | Listener TLS options for this tenant's own Gateway, copied into `tls.options` of its TLS-terminate listeners. Keys must be Gateway API annotation keys (`domain/name`); they and their values belong to the GatewayClass implementation. When set, replaces the platform's `gateway.tlsOptions` for this tenant. Read only when this tenant owns a Gateway.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `map[string]string`   | `{}`    |
| `seaweedfs`                | Deploy own SeaweedFS.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | `bool`                | `false` |
| `computeplane`             | Deploy own ComputePlane — a single-tenant, Cozystack-managed cluster for untrusted-code applications. The tenant receives no admin kubeconfig for it. Automatic routing of catalog applications onto it (placement: ComputePlane) is a planned follow-up and is not available yet; until it lands, external catalogs target the cluster via its computeplane-cluster-admin-kubeconfig Secret. See design-proposals/compute-plane in cozystack/community.                                                                                                                                                                                                                                                                                                                                                                                                       | `bool`                | `false` |
| `schedulingClass`          | The name of a SchedulingClass CR to apply scheduling constraints for this tenant's workloads.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `string`              | `""`    |
| `allowedSchedulingClasses` | SchedulingClasses an application in this tenant may select through its own `schedulingClass`, in place of the tenant's. Empty allows none, so every application runs under the tenant's class. Inherited from the parent tenant, and not settable here, when the parent has a `schedulingClass` or a non-empty list.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `[]string`            | `[]`    |
| `resourceQuotas`           | Define resource quotas for the tenant.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `map[string]quantity` | `{}`    |
| `gpu`                      | GPU settings of the tenant.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `object`              | `{}`    |
| `gpu.vgpu`                 | Entitle the tenant to vGPU classes. Takes effect only when the parent tenant is entitled too; the root tenant takes its value from the platform's `gpu.vgpu`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `bool`                | `false` |


## Configuration

### Resource Quotas

The `resourceQuotas` parameter allows you to limit resources available to the tenant. Supported keys include:

**Compute resources** (converted to `requests.X` and `limits.X`):
- `cpu` - Total CPU cores (e.g., `"4"` or `"500m"`)
- `memory` - Total memory (e.g., `"4Gi"` or `"512Mi"`)
- `ephemeral-storage` - Ephemeral storage limit (e.g., `"10Gi"`)
- `storage` - Total persistent storage (e.g., `"100Gi"`)
- `hugepages-2Mi`, `hugepages-1Gi` - Total huge pages of that size (e.g., `"4Gi"`), converted to `requests.hugepages-<size>` only, as Kubernetes has no limits quota for huge pages

**Object count quotas** (passed as-is):
- `pods` - Maximum number of pods
- `services` - Maximum number of services
- `services.loadbalancers` - Maximum number of LoadBalancer services
- `services.nodeports` - Maximum number of NodePort services
- `configmaps` - Maximum number of ConfigMaps
- `secrets` - Maximum number of Secrets
- `persistentvolumeclaims` - Maximum number of PVCs

**GPU budgets** (checked when a VM, a worker pool or a Tenant is written, never rendered into the namespace ResourceQuota; a new or changed budget must be a whole number, at most 1000000):
- `<class>.gpuclass.cozystack.io/devices` - GPUs of one GPUClass, each vGPU counting as one
- `gpuclass.cozystack.io/devices` - GPUs of every class together

A class budget is a guaranteed reservation inside the tenant's total, and a class without a budget of its own shares what the total has left. A write that sets a first total below the tenant's own class budgets, or adds or raises one of them so that they exceed the total after the write, is refused; any other write is not refused for that excess, including one that lowers an existing total below them.

A `VMInstance` reserves the `count` of each class entry and a `KubernetesNodes` pool reserves `count` times `maxReplicas`, stopped VMs included. A tenant with only GPU budgets gets no ResourceQuota and no default LimitRange.

A raw-name GPU entry that sets `count` is refused when its `gpus` list is written, on a VM and on a worker pool alike. The chart renders one GPU per raw-name entry and never read that `count`, so drop it, or repeat the entry once per GPU. A stored application keeps working until its `gpus` list is edited.

A GPU budget bounds the reservations of its tenant's whole subtree. A sub-tenant's class budget counts against each ancestor's budget for that class and each ancestor's total, and a sub-tenant's total counts against each ancestor's total. Each write is checked on its own, so two writes at the same moment can both be admitted and together exceed a budget; ordering them waits on the shared quota lock of cozystack/cozystack#5397.

Class budgets cover class entries only: not raw-name GPU entries, which name a device-plugin resource directly, and not a KubeVirt VirtualMachine that a tenant administrator writes directly. Cap those with a native quota on the resource name, for example `nvidia.com/AD102GL_L40S: 2`, which is rendered as a `requests.` quota that Kubernetes charges against every pod requesting the resource.

A worker pool with class entries must keep `minReplicas` at or below `maxReplicas` when it is written: a new pool starts at `minReplicas` workers, and the reservation is `maxReplicas` times the count. Pools without class entries are not affected. A rolling update of a worker pool runs one extra worker at once, because the pool's `maxSurge` is 1, and the reservation does not include that worker.

Every authenticated user can read GPUClass objects, including their status: the free capacity of each class, the largest amount free on one node, and the name of the license Secret. Do not put anything confidential into a GPUClass.

Turning gpu-operator off, or switching to the container variant, stops the GPU webhooks and deletes every copy of the GPU license Secret in tenant namespaces. A running VM that uses a GPU class keeps its GPUs until it restarts; after a restart it starts without them. Applications that name a GPU class no longer render until GPUs for VMs are enabled again.

**Example:**
```yaml
resourceQuotas:
  cpu: 4
  memory: 4Gi
  storage: 10Gi
  services.loadbalancers: "3"
  pods: "50"
```
