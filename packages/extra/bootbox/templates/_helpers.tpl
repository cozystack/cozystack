{{- define "bootbox.host" -}}
{{- $apex := .Values.host | default (include "cozy-lib.ns-host-required" .) -}}
{{- if not (regexMatch "^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*)?$" (toString $apex)) -}}
{{-   fail (printf "host %q must be a DNS name." (toString $apex)) -}}
{{- end -}}
{{- printf "bootbox.%s" $apex -}}
{{- end -}}

{{- define "bootbox.whitelist" -}}
{{- range . }}
{{-   range splitList "," (toString .) }}
{{-     if not (regexMatch "^([0-9]{1,3}(\\.[0-9]{1,3}){3}(/[0-9]{1,2})?|[0-9A-Fa-f:]*:[0-9A-Fa-f:.]*(/[0-9]{1,3})?)$" (trim .)) }}
{{-       fail (printf "whitelist entry %q is not an IP address or CIDR range." (trim .)) }}
{{-     end }}
{{-   end }}
{{- end }}
{{- join "," . }}
{{- end }}

{{/*
The client networks whitelistHTTP admits. An empty whitelist admits nobody
rather than everybody.
*/}}
{{- define "bootbox.sourceRange" -}}
{{- include "bootbox.whitelist" .Values.whitelist | default "0.0.0.0/32" }}
{{- end }}
