{{/*
StorageClass of a volume claim template. An installation that already exists
keeps the class its template has: the chart used to ignore .Values.storageClass,
so the volumes of such a release may be on the cluster's default class while its
values name another, and a claim cannot change its class.
Usage: include "clickhouse.storageClass" (list $ <kind> <name> <template name>)
*/}}
{{- define "clickhouse.storageClass" -}}
{{- $ := index . 0 }}
{{- $kind := index . 1 }}
{{- $template := index . 3 }}
{{- $apiVersion := ternary "clickhouse-keeper.altinity.com/v1" "clickhouse.altinity.com/v1" (eq $kind "ClickHouseKeeperInstallation") }}
{{- $class := $.Values.storageClass }}
{{- $existing := lookup $apiVersion $kind $.Release.Namespace (index . 2) }}
{{- range dig "spec" "templates" "volumeClaimTemplates" list ($existing | default dict) }}
  {{- if eq .name $template }}
    {{- $class = dig "spec" "storageClassName" "" . }}
  {{- end }}
{{- end }}
{{- $class }}
{{- end }}
