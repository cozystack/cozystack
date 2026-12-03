{{- /*
  toYaml that fails instead of rendering nothing. Helm's toYaml returns an
  empty string when it cannot marshal a value, as for a DEL or C1 control
  character anywhere in it or U+0085 in a map key, and the object it was
  rendering would come out empty. A value that does marshal never comes out
  empty ("null", "{}", '""').

  Takes a 2-element list: the value, and the name of the field it came from,
  for the error message.

  {{ include "cozy-lib.yaml.toYaml" (list .Values.affinity "affinity") }}
*/}}
{{- define "cozy-lib.yaml.toYaml" -}}
{{- include "cozy-lib.checkInput" . -}}
{{- $out := toYaml (index . 0) -}}
{{- if eq $out "" -}}
{{-   fail (printf "%s cannot be written as YAML: remove control characters from it, and U+0085 from its keys" (index . 1)) -}}
{{- end -}}
{{- $out -}}
{{- end -}}

{{- /*
  fromYaml that fails on a parse error. Helm's fromYaml returns a map holding
  only the key "Error" instead, and a caller that reads the keys it expects
  finds none of them and goes on as if the input were empty. A map key "<<"
  is one way to get there: YAML reads it as a merge key, and a merge of a
  scalar is a parse error.

  Takes a 2-element list: the YAML text, and the name of the field it came
  from, for the error message. Returns the map as JSON, for the caller to read
  back with fromJson, which does not fail on it.

  {{ include "cozy-lib.yaml.fromYaml" (list $text "resourceQuotas") | fromJson }}
*/}}
{{- define "cozy-lib.yaml.fromYaml" -}}
{{- include "cozy-lib.checkInput" . -}}
{{- $out := fromYaml (index . 0) -}}
{{- if and (eq (len $out) 1) (hasPrefix "error " (toString (get $out "Error"))) -}}
{{-   fail (printf "%s cannot be read back from YAML: %s" (index . 1) (get $out "Error")) -}}
{{- end -}}
{{- toJson $out -}}
{{- end -}}

{{- /*
  Fails on any map key, at any depth, that begins with "$tplYaml". Charts that
  follow the NATS chart's convention render the value under such a key with
  tpl, so a map handed on to another chart as its values must not carry one.

  Takes a 2-element list: the name of the field, for the error message, and
  its value.

  {{ include "cozy-lib.yaml.assertNoTemplateKeys" (list "addons.cilium.valuesOverride" .Values.addons.cilium.valuesOverride) }}
*/}}
{{- define "cozy-lib.yaml.assertNoTemplateKeys" -}}
{{- include "cozy-lib.checkInput" . -}}
{{- $path := index . 0 -}}
{{- $value := index . 1 -}}
{{- if kindIs "map" $value -}}
{{-   range $key, $child := $value -}}
{{-     if hasPrefix "$tplYaml" $key -}}
{{-       fail (printf "%s: key %q is not allowed, as charts that follow the NATS chart's convention run its value as a template" $path $key) -}}
{{-     end -}}
{{-     include "cozy-lib.yaml.assertNoTemplateKeys" (list (printf "%s.%s" $path $key) $child) -}}
{{-   end -}}
{{- else if kindIs "slice" $value -}}
{{-   range $i, $child := $value -}}
{{-     include "cozy-lib.yaml.assertNoTemplateKeys" (list (printf "%s[%d]" $path $i) $child) -}}
{{-   end -}}
{{- end -}}
{{- end -}}
