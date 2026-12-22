{{- /*
  Same condition as monitoring.tracingCentral in packages/system/monitoring,
  which renders the collector this chart accounts for; the two must agree.
*/ -}}
{{- define "monitoring.tracingCentral" -}}
{{- if and (ne .Release.Namespace "tenant-root") (eq (toString (dig "tracingCentral" false (.Values._namespace | default dict))) "true") -}}true{{- end -}}
{{- end -}}

{{- /* Same condition as monitoring.tracingCentralStore in packages/system/monitoring,
       which renders the vmauth this chart accounts for. */}}
{{- define "monitoring.tracingCentralStore" -}}
{{- if and (eq .Release.Namespace "tenant-root") (eq (toString .Values.tracingCentralHost) "true") -}}
{{-   range .Values.tracingStorages -}}
{{-     if and (eq .name "generic") (eq (.mode | default "cluster") "cluster") }}true{{ end -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- /* The values of the monitoring-system release. cozystack-controller
       derives them from the tenant's Monitoring settings (shape cut, scrape
       config and key checks, internal/controller/tenantclaim/monitoring.go)
       and hands them over in the reserved _systemValues value; this chart
       only passes them through. Rendering without them would install the
       system chart on its defaults, storage sizes included, so it fails. */ -}}
{{- define "monitoring.childValues" -}}
{{- if not (hasKey .Values "_systemValues") -}}
{{- fail (printf "release %s/%s carries no _systemValues: the Monitoring module is reconciled by cozystack-controller from the Tenant's spec.modules.monitoring" .Release.Namespace .Release.Name) -}}
{{- end -}}
{{- index .Values "_systemValues" | default dict | toJson -}}
{{- end -}}
