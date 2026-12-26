{{- define "seaweedfs.whitelist" -}}
{{- range . }}
{{-   range splitList "," (toString .) }}
{{-     if not (regexMatch "^([0-9]{1,3}(\\.[0-9]{1,3}){3}(/[0-9]{1,2})?|[0-9A-Fa-f:]*:[0-9A-Fa-f:.]*(/[0-9]{1,3})?)$" (trim .)) }}
{{-       fail (printf "filer.whitelist entry %q is not an IP address or CIDR range." (trim .)) }}
{{-     end }}
{{-   end }}
{{- end }}
{{- join "," . }}
{{- end }}
