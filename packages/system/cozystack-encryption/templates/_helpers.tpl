{{- /*
The key controller ships only where the cluster serves the admission policies
that narrow what it may do with Secrets: RBAC cannot limit its Secret create
by name, so without them it would hold more than the design grants.
*/ -}}
{{- define "cozystack-encryption.enabled" -}}
{{- if .Capabilities.APIVersions.Has "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy" }}true{{ end -}}
{{- end -}}

{{- define "cozystack-encryption.username" -}}
system:serviceaccount:{{ .Release.Namespace }}:cozystack-key-controller
{{- end -}}

{{- /*
The storage drivers the key controller reads, validated against the ones this
build implements. The platform names them for the backend it runs, and the
package refuses to render without one: a key controller that reads no
backend's records could not hold the generation guard.
*/ -}}
{{- define "cozystack-encryption.drivers" -}}
{{- $drivers := .Values.drivers -}}
{{- if not (kindIs "slice" $drivers) -}}
{{- fail (printf "drivers must be a list, got %v" $drivers) -}}
{{- end -}}
{{- if not $drivers -}}
{{- fail "drivers is empty: name the storage drivers that encrypt under a tenant key, of: blockstor-csi" -}}
{{- end -}}
{{- range $drivers -}}
{{- if not (has . (list "blockstor-csi")) -}}
{{- fail (printf "drivers: unknown driver %v; this build knows blockstor-csi" .) -}}
{{- end -}}
{{- end -}}
{{- join "," $drivers -}}
{{- end -}}
