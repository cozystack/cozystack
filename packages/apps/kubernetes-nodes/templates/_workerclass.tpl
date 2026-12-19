{{- /* Sets .Values.talos, .Values.kernelModules, .Values.osImage and
       .Values.proxmox.templateTags to what the pool renders, so the templates
       below read one effective configuration whatever its source, and
       .workerClass to the class's name, bootstrap and Kairos image.

       A pool with a WorkerClass takes all four from the class and may carry
       none of them itself; a Kairos class sets none of them. A pool without
       one predates WorkerClass, is Talos, and renders the values it stores,
       over files/worker-defaults.json where it stores none, exactly as the
       chart defaults rendered it before. */ -}}
{{- define "kubernetes-nodes.workerContext" -}}
{{- if not (hasKey . "workerContextResolved") -}}
{{- $raw := deepCopy .Values -}}
{{- $name := get .Values "workerClassName" | default "" | toString -}}
{{- $proxmox := deepCopy (.Values.proxmox | default dict) -}}
{{- $workerClass := dict "name" $name "bootstrap" "talos" -}}
{{- $keys := get .Values "sshKeys" | default list -}}
{{- range $keys -}}
{{- if or (eq (printf "%v" .) "") (contains "\n" (printf "%v" .)) (contains "\r" (printf "%v" .)) -}}{{- fail "sshKeys: a key must be a single non-empty line" -}}{{- end -}}
{{- end -}}
{{- if eq $name "" -}}
{{- $defaults := .Files.Get "files/worker-defaults.json" | fromJson -}}
{{- $talos := deepCopy $defaults.talos -}}
{{- range $k, $v := ($raw.talos | default dict) -}}
{{- /* A stored null is not set: Helm dropped it against the chart default. */ -}}
{{- if not (kindIs "invalid" $v) -}}{{- $_ := set $talos $k $v -}}{{- end -}}
{{- end -}}
{{- $_ := set .Values "talos" $talos -}}
{{- $_ := set .Values "osImage" ($raw.osImage | default dict) -}}
{{- if kindIs "invalid" $proxmox.templateTags -}}{{- $_ := set $proxmox "templateTags" list -}}{{- end -}}
{{- else -}}
{{- $own := list -}}
{{- range $field := list "talos" "kernelModules" "osImage" -}}
{{- if hasKey $raw $field -}}{{- $own = append $own $field -}}{{- end -}}
{{- end -}}
{{- if hasKey ($raw.proxmox | default dict) "templateTags" -}}{{- $own = append $own "proxmox.templateTags" -}}{{- end -}}
{{- if $own -}}
{{- fail (printf "pool: %s is set by the WorkerClass %q and cannot be set on a pool" (join ", " $own) $name) -}}
{{- end -}}
{{- /* Admission replaces the talos alias with a class and refuses kairos; a
       HelmRelease written around admission reaches the chart with either. */ -}}
{{- if eq $name "kairos" -}}
{{- fail "workerClassName \"kairos\": the platform publishes no class for the \"kairos\" alias; name a WorkerClass with bootstrap kairos" -}}
{{- end -}}
{{- if eq $name "talos" -}}
{{- fail "workerClassName \"talos\" is a family alias that only admission resolves; a HelmRelease written directly must name a WorkerClass" -}}
{{- end -}}
{{- $class := lookup "cozystack.io/v1alpha1" "WorkerClass" "" $name -}}
{{- if not $class -}}
{{- fail (printf "workerClassName %q: no WorkerClass of that name exists, or the render has no cluster to look it up (helm template)" $name) -}}
{{- end -}}
{{- $spec := $class.spec | default dict -}}
{{- $_ := set $workerClass "bootstrap" (toString $spec.bootstrap) -}}
{{- if eq $workerClass.bootstrap "kairos" -}}
{{- include "kubernetes-nodes.kairosPool" (dict "root" . "name" $name "spec" $spec "keys" $keys) -}}
{{- $_ := set $workerClass "image" $spec.image -}}
{{- $_ := set .Values "talos" dict -}}
{{- $_ := set .Values "osImage" dict -}}
{{- if eq (.Values.substrate | default "kubevirt") "proxmox" -}}
{{- $tags := dig "substrates" "proxmox" "templateTags" list $spec -}}
{{- if not $tags -}}
{{- fail (printf "substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags; Kairos WorkerClass %q has none" $name) -}}
{{- end -}}
{{- $_ := set $proxmox "templateTags" $tags -}}
{{- end -}}
{{- else if ne $workerClass.bootstrap "talos" -}}
{{- fail (printf "WorkerClass %q has bootstrap %q; this chart renders talos and kairos" $name $workerClass.bootstrap) -}}
{{- else -}}
{{- $settings := $spec.talos | default dict -}}
{{- $_ := set .Values "talos" (dict
      "version" $settings.version
      "schematicID" $settings.schematicID
      "imageFactoryURL" $settings.imageFactoryURL
      "installerRepository" $settings.installerRepository
      "imageFactoryCA" ($settings.imageFactoryCA | default "")
      "registryMirrors" ($settings.registryMirrors | default dict)
      "sysctls" ($settings.sysctls | default dict)) -}}
{{- if hasKey $spec "kernelModules" -}}{{- $_ := set .Values "kernelModules" $spec.kernelModules -}}{{- end -}}
{{- $_ := set .Values "osImage" dict -}}
{{- if eq (.Values.substrate | default "kubevirt") "kubevirt" -}}
{{- $_ := set .Values "osImage" (dig "substrates" "kubevirt" "osImage" dict $spec) -}}
{{- end -}}
{{- if eq (.Values.substrate | default "kubevirt") "proxmox" -}}
{{- $tags := dig "substrates" "proxmox" "templateTags" list $spec -}}
{{- if not $tags -}}
{{- fail (printf "substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags; WorkerClass %q has none" $name) -}}
{{- end -}}
{{- $_ := set $proxmox "templateTags" $tags -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $keys (eq $workerClass.bootstrap "talos") -}}
{{- fail (printf "%s: sshKeys is unsupported because Talos has no SSH server" (ternary "pool without a WorkerClass" (printf "WorkerClass %q" $name) (eq $name ""))) -}}
{{- end -}}
{{- $_ := set .Values "proxmox" $proxmox -}}
{{- $_ := set . "workerClass" $workerClass -}}
{{- $_ := set . "workerContextResolved" true -}}
{{- end -}}
{{- end -}}

{{- /* The checks admission makes on a pool of a Kairos class, repeated for a
       HelmRelease written without admission. The class is the only source of
       the disk and the Kubernetes release: this chart ships no default disk.
       On proxmox the disk is the template the class's
       substrates.proxmox.templateTags select instead of image.reference. */ -}}
{{- define "kubernetes-nodes.kairosPool" -}}
{{- $root := .root -}}
{{- $image := .spec.image | default dict -}}
{{- if not $image.reference -}}
{{- fail (printf "WorkerClass %q has bootstrap kairos and no image; a Kairos class names its worker disk in image.reference" .name) -}}
{{- end -}}
{{- if not (has ($root.Values.substrate | default "kubevirt") (list "kubevirt" "proxmox")) -}}
{{- fail (printf "WorkerClass %q selects Kairos workers, which are supported on the kubevirt and proxmox substrates only" .name) -}}
{{- end -}}
{{- if $root.Values.gpus -}}
{{- fail (printf "WorkerClass %q: gpus: Kairos workers have no NVIDIA driver path; use a Talos class for a GPU pool" .name) -}}
{{- end -}}
{{- if gt (len .keys) 1 -}}
{{- fail (printf "sshKeys has %d keys, and a pool on the Kairos WorkerClass %q takes one: the Kairos bootstrap provider authorizes a single key" (len .keys) .name) -}}
{{- end -}}
{{- $minimum := ($root.Files.Get "files/kairos-defaults.json" | fromJson).kairosMinimumKubernetesMinor -}}
{{- if not (semverCompare (printf ">=%s.0-0" $minimum) (printf "%s.0" $root.Values.version)) -}}
{{- fail (printf "pool version %s: Kairos workers need Kubernetes %s or later; raise the pool's version and choose a Kairos WorkerClass for that minor" $root.Values.version $minimum) -}}
{{- end -}}
{{- $release := toString $image.kubernetesVersion -}}
{{- if not (hasPrefix (printf "%s." $root.Values.version) $release) -}}
{{- fail (printf "WorkerClass %q carries Kubernetes %s, which is not a release of the pool's version %s" .name $release $root.Values.version) -}}
{{- end -}}
{{- end -}}
