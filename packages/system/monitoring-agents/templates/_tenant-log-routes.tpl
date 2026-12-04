{{- /*
  Where each tenant namespace's metrics and logs go, as JSON
  {"routes": {"<target>": ["<namespace>", ...]}, "dropped": ["<namespace>", ...]}.

  The tenant chart sets namespace.cozystack.io/monitoring on every tenant
  namespace to the nearest tenant (itself or an ancestor) that runs its own
  monitoring stack, and namespace.cozystack.io/monitoring-fallback to the
  tenant's monitoringFallback. A namespace is routed to the tenant its
  monitoring label names when that is a tenant other than global.target and
  either the namespace's own tenant (it runs the stack) or the fallback is not
  "drop". A namespace without a stack of its own whose fallback is "drop" is
  dropped: only what the platform reads of it stays, in global.target. Any
  other namespace stays on the default outputs.

  lookup results are not part of the digest helm-controller compares, so a
  namespace gaining, changing or losing either label does not re-render this
  release by itself. The tenantlogrouting reconciler in cozystack-controller
  (internal/controller/tenantlogrouting) forces an upgrade of this release
  whenever either label changes on any namespace, so a new selection here that
  reads anything beyond those labels must be taught to the reconciler too.
  Offline renders (helm template, dry-run) get no namespaces back from lookup
  and route nothing.
*/ -}}
{{- define "monitoring-agents.tenantTargets" -}}
{{- $routes := dict -}}
{{- $dropped := list -}}
{{- $namespaces := lookup "v1" "Namespace" "" "" -}}
{{- range $ns := ($namespaces.items | default list) -}}
{{- $labels := $ns.metadata.labels | default dict -}}
{{- $target := index $labels "namespace.cozystack.io/monitoring" | default "" -}}
{{- $own := eq $target $ns.metadata.name -}}
{{- if and (not $own) (eq (index $labels "namespace.cozystack.io/monitoring-fallback" | default "") "drop") -}}
{{- $dropped = append $dropped $ns.metadata.name -}}
{{- else if and $target (ne $target $.Values.global.target) -}}
{{- $_ := set $routes $target (append (get $routes $target | default list) $ns.metadata.name) -}}
{{- end -}}
{{- end -}}
{{- dict "routes" $routes "dropped" $dropped | toJson -}}
{{- end -}}

{{- /* The routes alone, as JSON {"<target>": ["<namespace>", ...]}. */ -}}
{{- define "monitoring-agents.tenantLogRoutes" -}}
{{- (include "monitoring-agents.tenantTargets" . | fromJson).routes | toJson -}}
{{- end -}}

{{- /* The namespaces of which tenant-root keeps only what the platform reads,
       as a JSON list: the dropped ones, and the routed ones when tenant
       routing is on. */ -}}
{{- define "monitoring-agents.platformOnlyNamespaces" -}}
{{- $targets := include "monitoring-agents.tenantTargets" . | fromJson -}}
{{- $out := $targets.dropped -}}
{{- if .Values.global.tenantRouting -}}
{{- range $_, $namespaces := $targets.routes -}}
{{- $out = concat $out $namespaces -}}
{{- end -}}
{{- end -}}
{{- $out | sortAlpha | toJson -}}
{{- end -}}

{{- /* Lines for each Fluent Bit output while tenant routing buffers on disk. */ -}}
{{- define "monitoring-agents.fluentBit.outputBuffer" -}}
{{- if .Values.global.tenantRouting -}}
storage.total_limit_size {{ .Values.tenantRoutingBuffer.totalLimitSizePerOutput }}
Retry_Limit {{ .Values.tenantRoutingBuffer.retryLimit }}
{{- end -}}
{{- end -}}
