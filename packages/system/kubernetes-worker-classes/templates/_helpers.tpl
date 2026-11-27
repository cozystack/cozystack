{{- define "workerclasses.registrationName" -}}
{{- printf "%s-%s" .Release.Namespace .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- define "workerclasses.image" -}}
{{- include "cozy-lib.image" (list (.Files.Get "images/kubernetes-worker-controller.tag" | trim) .) -}}
{{- end -}}

{{- define "workerclasses.platformTalos" -}}
{{- $talos := dig "talos" dict (.Values.platform | default dict) -}}
{{- if not (kindIs "map" $talos) -}}
{{- fail "platform.talos must be an object of Talos settings" -}}
{{- end -}}
{{- $known := list "version" "schematicID" "imageFactoryURL" "imageFactoryCA" "installerRepository" "registryMirrors" "sysctls" -}}
{{- range $key, $value := $talos -}}
{{- if not (has $key $known) -}}
{{- fail (printf "platform.talos.%s is not a Talos setting; the settings are %s" $key (join ", " $known)) -}}
{{- end -}}
{{- if kindIs "invalid" $value -}}
{{- else if has $key (list "registryMirrors" "sysctls") -}}
{{- if not (kindIs "map" $value) -}}
{{- fail (printf "platform.talos.%s must be an object" $key) -}}
{{- end -}}
{{- else if not (kindIs "string" $value) -}}
{{- fail (printf "platform.talos.%s must be a string; quote a version such as \"v1.13.6\"" $key) -}}
{{- end -}}
{{- end -}}
{{- /* The formats the controller checks before it serves; a value it refuses
       stops it at start, and its webhooks then refuse every pool write. The
       patterns are those of internal/kubernetesworker/config/resolve.go, which
       refuses more than these patterns do. An empty string keeps the release
       default, as it does there. */ -}}
{{- $formats := dict "version" "^v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9a-z.]+)?$" "schematicID" "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" "imageFactoryURL" "^https?://[A-Za-z0-9._~:/?#\\[\\]@!&'()*+,;=%-]+$" "installerRepository" "^([A-Za-z0-9]|\\[[0-9A-Fa-f:.]+\\])[-A-Za-z0-9._:/@]*$" -}}
{{- range $key, $pattern := $formats -}}
{{- $value := get $talos $key -}}
{{- if and (kindIs "string" $value) (ne $value "") -}}
{{- if not (regexMatch $pattern $value) -}}
{{- fail (printf "platform.talos.%s %q does not match %s" $key $value $pattern) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* The WorkerClass CRD limits, which the controller also checks. */ -}}
{{- $sysctls := get $talos "sysctls" | default dict -}}
{{- if gt (len $sysctls) 128 -}}
{{- fail "platform.talos.sysctls takes at most 128 entries" -}}
{{- end -}}
{{- $mirrors := get $talos "registryMirrors" | default dict -}}
{{- if gt (len $mirrors) 64 -}}
{{- fail "platform.talos.registryMirrors takes at most 64 registries" -}}
{{- end -}}
{{- range $name, $value := $sysctls -}}
{{- if not (kindIs "string" $value) -}}
{{- fail (printf "platform.talos.sysctls.%s must be a string; quote the value" $name) -}}
{{- end -}}
{{- end -}}
{{- range $registry, $mirror := $mirrors -}}
{{- if kindIs "invalid" $mirror -}}
{{- else if not (kindIs "map" $mirror) -}}
{{- fail (printf "platform.talos.registryMirrors.%s must be an object" $registry) -}}
{{- end -}}
{{- range $key, $value := $mirror -}}
{{- if and (kindIs "invalid" $value) (has $key (list "endpoints" "skipFallback" "overridePath")) -}}
{{- else if eq $key "endpoints" -}}
{{- if not (kindIs "slice" $value) -}}
{{- fail (printf "platform.talos.registryMirrors.%s.endpoints must be a list of URLs" $registry) -}}
{{- end -}}
{{- if gt (len $value) 32 -}}
{{- fail (printf "platform.talos.registryMirrors.%s.endpoints takes at most 32 URLs" $registry) -}}
{{- end -}}
{{- range $value -}}
{{- if not (kindIs "string" .) -}}
{{- fail (printf "platform.talos.registryMirrors.%s.endpoints must be a list of URLs" $registry) -}}
{{- end -}}
{{- end -}}
{{- else if has $key (list "skipFallback" "overridePath") -}}
{{- if not (kindIs "bool" $value) -}}
{{- fail (printf "platform.talos.registryMirrors.%s.%s must be true or false" $registry $key) -}}
{{- end -}}
{{- else -}}
{{- fail (printf "platform.talos.registryMirrors.%s.%s is not a mirror setting; the settings are endpoints, skipFallback, overridePath" $registry $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $talos -}}
{{- end -}}
