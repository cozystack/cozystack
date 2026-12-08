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

{{- /* The buffer lines of a Fluent Bit output, rendered in the fluent-bit
       subchart's scope with (list $ "platform") for the default outputs to
       global.target and (list $ "tenant") for the per-tenant ones.

       The node holds at most buffer.totalLimitMB megabytes whatever the
       tenant count. buffer.tenant.totalLimitMB of it is shared evenly by the
       tenant outputs, each taking at most buffer.tenant.limitMBPerOutput; the
       rest is split among the three default outputs, which keep their share
       when tenants come and go. A tenant output gives up a chunk after
       buffer.tenant.retryLimit retries: a chunk holds one of the 2048 tasks a
       Fluent Bit process has until its last retry, so a tenant store that
       stays unreachable must not hold them for long, or every output on the
       node stops. The default outputs retry for as long as their store needs. */ -}}
{{- define "monitoring-agents.fluentBit.outputBuffer" -}}
{{- $ := index . 0 -}}
{{- $kind := index . 1 -}}
{{- $buffer := $.Values.buffer -}}
{{- $total := int $buffer.totalLimitMB -}}
{{- $tenantTotal := int $buffer.tenant.totalLimitMB -}}
{{- if ge $tenantTotal $total -}}
{{-   fail (printf "fluent-bit.buffer.tenant.totalLimitMB (%d) must be below fluent-bit.buffer.totalLimitMB (%d): the default outputs take the rest" $tenantTotal $total) -}}
{{- end -}}
{{- if eq $kind "tenant" -}}
{{- $outputs := max 1 (len (include "monitoring-agents.tenantLogRoutes" $ | fromJson)) -}}
storage.total_limit_size {{ max 1 (min (int $buffer.tenant.limitMBPerOutput) (div $tenantTotal $outputs)) }}M
Retry_Limit {{ $buffer.tenant.retryLimit }}
{{- else -}}
storage.total_limit_size {{ div (sub $total $tenantTotal) 3 }}M
Retry_Limit {{ $buffer.retryLimit }}
{{- end -}}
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

{{- /* A Kubernetes quantity as a whole number of bytes. */}}
{{- define "monitoring-agents.quantityBytes" -}}
{{- $q := toString . -}}
{{- $number := regexFind "^[0-9]+" $q -}}
{{- $suffix := trimPrefix $number $q -}}
{{- $scale := dict "" 1 "k" 1000 "M" 1000000 "G" 1000000000 "T" 1000000000000 "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 -}}
{{- if or (not $number) (not (hasKey $scale $suffix)) -}}
{{-   fail (printf "vmagent.tenantRouting.storage must be a whole number with an optional k, M, G, T, Ki, Mi, Gi or Ti suffix, got %q" $q) -}}
{{- end -}}
{{- mul (int64 $number) (int64 (get $scale $suffix)) -}}
{{- end -}}

{{- /* Non-empty when the vmagent has a destination: VMAgent refuses an empty
       remoteWrite, so a release with nowhere to write runs no vmagent. */ -}}
{{- define "monitoring-agents.vmagent.writes" -}}
{{- if or .Values.vmagent.remoteWrite.urls .Values.vmagent.extraRemoteWrite (and .Values.global.tenantRouting (include "monitoring-agents.tenantLogRoutes" . | fromJson)) -}}
true
{{- end -}}
{{- end -}}
