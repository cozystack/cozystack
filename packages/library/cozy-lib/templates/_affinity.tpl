{{- /*
  An affinity, checked and written as YAML. The charts hand the affinity to
  an operator's custom resource as it is written, so only the three fields of
  a Kubernetes Affinity are accepted.

  Takes a 2-element list: the affinity, and the name of the field it came
  from, for the error message.

  {{ include "cozy-lib.affinity.toYaml" (list .Values.affinity "affinity") }}
*/}}
{{- define "cozy-lib.affinity.toYaml" -}}
{{- include "cozy-lib.checkInput" . -}}
{{- $affinity := index . 0 -}}
{{- $field := index . 1 -}}
{{- if not (kindIs "map" $affinity) -}}
{{-   fail (printf "%s must be an object holding nodeAffinity, podAffinity or podAntiAffinity" $field) -}}
{{- end -}}
{{- range $key, $_ := $affinity -}}
{{-   if not (has $key (list "nodeAffinity" "podAffinity" "podAntiAffinity")) -}}
{{-     fail (printf "%s.%s is not a field of an affinity: use nodeAffinity, podAffinity or podAntiAffinity" $field $key) -}}
{{-   end -}}
{{- end -}}
{{- include "cozy-lib.yaml.toYaml" (list $affinity $field) -}}
{{- end -}}
