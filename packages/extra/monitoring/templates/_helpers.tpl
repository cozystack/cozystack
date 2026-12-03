{{- define "monitoring.childValueShape" -}}
{{- $resources := dict "requests" (dict "cpu" "*" "memory" "*") "limits" (dict "cpu" "*" "memory" "*") -}}
{{- $bounds := dict "minAllowed" (dict "cpu" "*" "memory" "*") "maxAllowed" (dict "cpu" "*" "memory" "*") -}}
{{- dict
    "host" "*"
    "metricsStorages" (list (dict "name" "*" "retentionPeriod" "*" "deduplicationInterval" "*" "storage" "*" "storageClassName" "*" "vminsert" $bounds "vmselect" $bounds "vmstorage" $bounds))
    "logsStorages" (list (dict "name" "*" "retentionPeriod" "*" "storage" "*" "storageClassName" "*"))
    "alerta" (dict "storage" "*" "storageClassName" "*" "resources" $resources "alerts" (dict
        "telegram" (dict "token" "*" "chatID" "*" "disabledSeverity" "*")
        "slack" (dict "url" "*" "disabledSeverity" "*" "dashboardUrl" "*" "summaryFmt" "*")
        "email" (dict "to" "*" "from" "*" "smarthost" "*" "authUsername" "*" "repeatInterval" "*" "alertnames" "*" "severities" "*")))
    "grafana" (dict "db" (dict "size" "*") "resources" $resources)
    "vmagent" (dict "externalLabels" "*" "remoteWrite" (dict "urls" "*"))
    "oidc" (dict "mode" "*" "customConfig" (dict "config" "*" "secretRef" (dict "name" "*")) "users" (list (dict "email" "*" "role" "*")))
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
