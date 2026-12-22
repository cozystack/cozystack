{{- /* tenant.name is the tenant's namespace. cozystack-controller allocates it
       (a TenantAllocation named after it) and hands it to this chart in the
       reserved _tenantNamespace value; reserved keys are refused in, and
       filtered out of, Application specs, so a tenant cannot set it. New
       namespaces are named "<parent>-<random>" (under tenant-root,
       "tenant-<random>") with no dash in the random part, so the ancestry
       helpers below keep reading the hierarchy from the name. The tenant name
       itself (the release name minus "tenant-") may carry dashes. */ -}}
{{- define "tenant.name" -}}
{{- $ns := index .Values "_tenantNamespace" | default "" -}}
{{- if not $ns -}}
{{- fail (printf "release %s/%s carries no _tenantNamespace: the tenant namespace is allocated by cozystack-controller from the TenantClaim of this tenant" .Release.Namespace .Release.Name) -}}
{{- end -}}
{{- if not (hasPrefix "tenant-" $ns) -}}
{{- fail (printf "the tenant namespace should start with \"tenant-\": %s" $ns) -}}
{{- end -}}
{{- if not (hasPrefix "tenant-" .Release.Namespace) -}}
{{- fail (printf "The release namespace should start with \"tenant-\": %s" .Release.Namespace) -}}
{{- end -}}
{{- $ns -}}
{{- end }}

{{/*
  tenant.ancestorNamespaces encodes the strict ancestor chain as a JSON array
  for callers using fromJsonArray. Like tenant.ancestorTenantLabels, it takes
  the tenant's own namespace name: tenant-root is implicit, while the other
  ancestors are dash-prefixes. The tenant itself is excluded, so tenant-root
  has no ancestors. Service ownership does not restrict this chain: even a
  tenant with its own ingress needs ancestor ingress for hairpin traffic.
*/}}
{{- define "tenant.ancestorNamespaces" -}}
{{- $ancestors := list -}}
{{- if ne . "tenant-root" -}}
{{- $ancestors = append $ancestors "tenant-root" -}}
{{- $parts := splitList "-" . -}}
{{- range $i, $v := $parts -}}
{{- if and (ne $i 0) (lt $i (sub (len $parts) 1)) -}}
{{- $ancestors = append $ancestors (join "-" (slice $parts 0 (add $i 1))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $ancestors | toJson -}}
{{- end -}}

{{/*
  tenant.gatewayEffective resolves whether THIS tenant should own a
  dedicated Gateway resource. Returns the literal string "true" or
  "false" (callers must compare with `eq ... "true"`, bool coercion
  is not safe).

  When the helper returns "false" the tenant does NOT skip Gateway
  routing — it attaches its published Routes to the Gateway of the
  nearest ancestor that owns one, via _namespace.gateway propagation
  in namespace.yaml. This mirrors the existing _namespace.ingress
  inheritance: a child tenant publishes through its parent's
  publishing layer unless it explicitly asks for its own.

  Rules:
    1. gateway: true → "true". The tenant gets its own Service / LB IP /
       Certificate.
    2. gateway: false (the default) → "false". The tenant inherits the
       parent's Gateway through _namespace.gateway. Derived-apex children
       (`host` empty) flow naturally: their predefined hostnames
       *.<name>.<parent-apex> are routed by the ancestor's controller
       which extends listener / SAN coverage as children attach. If no
       ancestor owns a Gateway, _namespace.gateway stays empty and apps
       fall back to Ingress (legacy path).

  Custom-apex tenants (operator sets tenant.spec.host to something
  not derived from the parent apex, e.g. `customer1.io`) must opt in
  explicitly via `gateway: true` if they want public exposure. The
  ancestor's TLS cert does not cover their apex and Let's Encrypt
  wildcards are single-level, so silent inheritance would either
  leak through the wrong cert or fail to terminate TLS. Forcing the
  explicit flag keeps "I want my apex routable" a deliberate choice.
*/}}
{{- define "tenant.gatewayEffective" -}}
{{- if .Values.gateway -}}true{{- else -}}false{{- end -}}
{{- end -}}

{{/*
  tenant.ancestorTenantLabels emits the full set of
  `tenant.cozystack.io/<ancestor>: ""` namespace labels for the tenant whose
  namespace name is passed as the single argument (e.g. "tenant-ktj-htdev").

  Every tenant descends from tenant-root, so that label is always emitted.
  The remaining ancestors are encoded in the namespace name itself: tenant.name
  constructs each child namespace as `<parent-namespace>-<word>`, so every
  progressive dash-prefix of the name is a real ancestor namespace
  (tenant-ktj-htdev -> tenant-ktj, tenant-ktj-htdev). The last prefix is the
  tenant's own name, so its self-label is included too.

  Deriving the chain from the name (rather than from a lookup of the parent
  namespace's labels) is deterministic: it needs no cluster state, renders
  identically offline, and converges on every reconcile regardless of the
  order in which parent and child HelmReleases reconcile. It replaces an
  earlier splitList over `.Release.Namespace` that only ever reached one level
  up and therefore dropped tenant-root for tenants at depth >= 2 — breaking the
  `<ancestor>-egress` CiliumClusterwideNetworkPolicy that grants an ancestor
  reachability to its descendants via the `tenant.cozystack.io/<ancestor>`
  namespace label.
*/}}
{{- define "tenant.ancestorTenantLabels" -}}
{{- $parts := splitList "-" . -}}
tenant.cozystack.io/tenant-root: ""
{{- range $i, $v := $parts }}
{{- if ne $i 0 }}
{{ printf "tenant.cozystack.io/%s: \"\"" (join "-" (slice $parts 0 (add $i 1))) }}
{{- end }}
{{- end }}
{{- end -}}

{{- /* The shared-central tracing hops out of a tenant: an opted-in tenant with
       Monitoring (which deploys the collector and Grafana that use them),
       never tenant-root, which hosts the shared store. Both egress rules read
       this one condition so the write and read paths cannot be split. */}}
{{- define "tenant.tracingCentralEgress" -}}
{{- if and (ne (include "tenant.name" .) "tenant-root") .Values.tracingCentral .Values.monitoring -}}true{{- end -}}
{{- end -}}

{{- /* Every variant but the isp-hosted ones installs Cilium itself, so the
       policies render unconditionally there: a CRD missing at render time
       must fail the install, not leave the tenant unisolated for good, since
       helm-controller does not re-render a release when discovery changes.
       isp-hosted runs on the host's CNI, which may or may not be Cilium. */ -}}
{{- define "tenant.ciliumPolicies" -}}
{{- if not (has (include "cozy-lib.bundle-name" .) (list "isp-hosted" "isp-hosted-slim")) -}}
true
{{- else if and (.Capabilities.APIVersions.Has "cilium.io/v2/CiliumNetworkPolicy") (.Capabilities.APIVersions.Has "cilium.io/v2/CiliumClusterwideNetworkPolicy") -}}
true
{{- end -}}
{{- end -}}
