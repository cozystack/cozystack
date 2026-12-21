{{- /*
  Where each tenant namespace's metrics and logs go, as JSON
  {"routes": {"<target>": ["<namespace>", ...]}, "dropped": ["<namespace>", ...]}.

  The tenant chart sets namespace.cozystack.io/monitoring on every tenant
  namespace to the nearest tenant (itself or an ancestor) that runs its own
  monitoring stack. A namespace is routed to the tenant its monitoring label
  names when that is a tenant other than global.target. A namespace whose
  label names global.target or no tenant at all is dropped: global.target
  takes nothing of another tenant, so only what the platform reads of it
  stays there. global.target's own namespace and the platform's,
  which carry no monitoring label, stay on the default outputs.

  lookup results are not part of the digest helm-controller compares, so a
  namespace gaining, changing or losing the label does not re-render this
  release by itself. The tenantlogrouting reconciler in cozystack-controller
  (internal/controller/tenantlogrouting) forces an upgrade of this release
  whenever the label changes on any namespace, so a new selection here that
  reads anything beyond it must be taught to the reconciler too.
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
{{- if and (hasKey $labels "namespace.cozystack.io/monitoring") (ne $ns.metadata.name $.Values.global.target) -}}
{{- if and (not $own) (or (not $target) (eq $target $.Values.global.target)) -}}
{{- $dropped = append $dropped $ns.metadata.name -}}
{{- else -}}
{{- $_ := set $routes $target (append (get $routes $target | default list) $ns.metadata.name) -}}
{{- end -}}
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

{{- /* The buffer lines of each Fluent Bit output, rendered in the
       fluent-bit subchart's scope: its share of the node's budget among the
       three default outputs, while global.target has a logs store, and the
       per-tenant ones. */ -}}
{{- define "monitoring-agents.fluentBit.outputBuffer" -}}
{{- $defaults := ternary 0 3 (eq (toString .Values.global.targetEnabled) "false") -}}
{{- $outputs := max 1 (add $defaults (len (include "monitoring-agents.tenantLogRoutes" . | fromJson))) -}}
storage.total_limit_size {{ max 1 (div (int .Values.buffer.totalLimitMB) $outputs) }}M
Retry_Limit {{ .Values.buffer.retryLimit }}
{{- end -}}

{{- /* Every routed namespace, as a sorted JSON list. Each one's own scrapes
       are collected by the vmagent of the Monitoring its label names. */ -}}
{{- define "monitoring-agents.routedNamespaces" -}}
{{- $out := list -}}
{{- range $_, $namespaces := include "monitoring-agents.tenantLogRoutes" . | fromJson -}}
{{- $out = concat $out $namespaces -}}
{{- end -}}
{{- $out | sortAlpha | toJson -}}
{{- end -}}
