{{/*
  "true" or "false": whether the server answers TLS. dig on a defaulted dict,
  because `tls: null` drops the key and leaves .Values.tls nil.
*/}}
{{- define "clickhouse.tls.enabled" -}}
{{- dig "enabled" false (.Values.tls | default dict) | default false -}}
{{- end -}}

{{- define "clickhouse.tls.volume" -}}
- name: server-tls
  secret:
    secretName: {{ .Release.Name }}.tls
    items:
      - key: tls.crt
        path: tls.crt
      - key: tls.key
        path: tls.key
{{- end -}}

{{/*
  Networks the platform's backup account may log in from. The sidecar shares
  the pod with the server; only the legacy CronJob connects from another pod.
  An EndpointAttachment keeps client addresses, and the chart cannot see one,
  so the public ranges go as soon as the release serves TLS. Clients the load
  balancer SNATs, or that sit in a private external network, still pass the
  CronJob list; the account's password is what stops them.
*/}}
{{- define "clickhouse.backupNetworks" -}}
{{- if ne (include "clickhouse.tls.enabled" .) "true" -}}
["::/0"]
{{- else if and .Values.backup.enabled .Values.backup.schedule (not .Values.backup.useSystemBucket) -}}
{{- /* A pod in a VPC sees every client on the default network as 169.254.1.1. */ -}}
["127.0.0.1", "::1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7"{{ if include "cozy-lib.vpc.objectName" . }}, "169.254.1.1"{{ end }}]
{{- else -}}
["127.0.0.1", "::1"]
{{- end -}}
{{- end -}}
