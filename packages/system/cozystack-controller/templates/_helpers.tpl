{{- /*
  Bucket sizes feed accounting, so they are read from the platform's store in
  tenant-root, which keeps the SeaweedFS series of every namespace, rather
  than from whichever tenant store a namespace's monitoring label names.
  Without the platform stack, label discovery stays.
*/}}
{{- define "cozystack-controller.seaweedfsMetricsEndpoint" -}}
{{- with .Values.cozystackController.seaweedfsMetricsEndpoint -}}
{{- . -}}
{{- else -}}
{{- if eq (index (.Values._cluster | default dict) "monitoring-enabled" | default "" | toString) "true" -}}
http://vmselect-shortterm.tenant-root.svc:8481/select/0/prometheus
{{- end -}}
{{- end -}}
{{- end -}}
