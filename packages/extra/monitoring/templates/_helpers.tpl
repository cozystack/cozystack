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

{{- define "monitoring.childValueShape" -}}
{{- $resources := dict "requests" (dict "cpu" "*" "memory" "*") "limits" (dict "cpu" "*" "memory" "*") -}}
{{- $bounds := dict "minAllowed" (dict "cpu" "*" "memory" "*") "maxAllowed" (dict "cpu" "*" "memory" "*") -}}
{{- dict
    "host" "*"
    "metricsStorages" (list (dict "name" "*" "retentionPeriod" "*" "deduplicationInterval" "*" "storage" "*" "storageClassName" "*" "vminsert" $bounds "vmselect" $bounds "vmstorage" $bounds))
    "logsStorages" (list (dict "name" "*" "retentionPeriod" "*" "storage" "*" "storageClassName" "*" "retentionDiskUsage" "*" "retentionDiskUsagePercent" "*"))
    "tracingStorages" (list (dict "name" "*" "mode" "*" "retentionPeriod" "*" "storage" "*" "storageClassName" "*" "retentionDiskUsageBytes" "*"))
    "tracingCentralHost" "*"
    "tracingCollector" (dict "enabled" "*" "replicas" "*" "samplingPercentage" "*" "redactAttributes" "*" "resources" $resources)
    "alerta" (dict "enabled" "*" "storage" "*" "storageClassName" "*" "resources" $resources "oidc" (dict "mode" "*") "alerts" (dict
        "telegram" (dict "token" "*" "chatID" "*" "disabledSeverity" "*")
        "slack" (dict "url" "*" "disabledSeverity" "*" "dashboardUrl" "*" "summaryFmt" "*")
        "email" (dict "to" "*" "from" "*" "smarthost" "*" "authUsername" "*" "repeatInterval" "*" "alertnames" "*" "severities" "*" "template" "*")))
    "grafana" (dict "enabled" "*" "db" (dict "size" "*") "resources" $resources)
    "vmagent" (dict "externalLabels" "*" "remoteWrite" (dict "urls" "*") "inlineScrapeConfig" "*")
    "oidc" (dict "mode" "*" "customConfig" (dict "config" "*" "secretRef" (dict "name" "*")) "users" (list (dict "email" "*" "role" "*")))
    "schedulingClass" "*"
  | toJson -}}
{{- end -}}

{{- define "monitoring.cutToShape" -}}
{{- $value := index . 0 -}}
{{- $shape := index . 1 -}}
{{- if and (kindIs "map" $shape) (kindIs "map" $value) -}}
{{-   $out := dict -}}
{{-   range $key, $child := $value -}}
{{-     if hasKey $shape $key -}}
{{-       $_ := set $out $key (include "monitoring.cutToShape" (list $child (get $shape $key)) | fromJson).v -}}
{{-     end -}}
{{-   end -}}
{{-   dict "v" $out | toJson -}}
{{- else if and (kindIs "slice" $shape) (kindIs "slice" $value) -}}
{{-   $out := list -}}
{{-   range $value -}}
{{-     $out = append $out (include "monitoring.cutToShape" (list . (first $shape)) | fromJson).v -}}
{{-   end -}}
{{-   dict "v" $out | toJson -}}
{{- else -}}
{{-   dict "v" $value | toJson -}}
{{- end -}}
{{- end -}}

{{- define "monitoring.childValues" -}}
{{- $values := (include "monitoring.cutToShape" (list (omit .Values "_cluster" "_namespace") (include "monitoring.childValueShape" . | fromJson)) | fromJson).v -}}
{{- with (dig "vmagent" "inlineScrapeConfig" "" $values) -}}
{{-   $scrape := fromYamlArray (toString .) -}}
{{-   if and (eq (len $scrape) 1) (kindIs "string" (first $scrape)) (hasPrefix "error" (first $scrape)) -}}
{{-     fail (printf "vmagent.inlineScrapeConfig must be a YAML list of scrape configs: %s" (first $scrape)) -}}
{{-   end -}}
{{-   $_ := set $values.vmagent "inlineScrapeConfig" (toYaml $scrape) -}}
{{- end -}}
{{- range $label, $_ := dig "vmagent" "externalLabels" dict $values -}}
{{-   if not (regexMatch "^[A-Za-z_][A-Za-z0-9_]*$" $label) -}}
{{-     fail (printf "vmagent.externalLabels key %q must be a label name: letters, digits and '_', not starting with a digit." $label) -}}
{{-   end -}}
{{- end -}}
{{- range $key, $_ := dig "oidc" "customConfig" "config" dict $values -}}
{{-   if not (regexMatch "^[a-z][a-z0-9_]*$" $key) -}}
{{-     fail (printf "oidc.customConfig.config key %q must be a grafana.ini key: lowercase letters, digits and '_', starting with a letter." $key) -}}
{{-   end -}}
{{- end -}}
{{- $values | toJson -}}
{{- end -}}
