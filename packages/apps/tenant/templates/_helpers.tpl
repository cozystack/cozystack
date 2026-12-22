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
  for callers using fromJsonArray. It takes the tenant's own namespace name: tenant-root is implicit, while the other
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
