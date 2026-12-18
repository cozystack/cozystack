{{- /* Sets .Values.talos, .Values.kernelModules, .Values.osImage and
       .Values.proxmox.templateTags to what the pool renders, so the templates
       below read one effective configuration whatever its source.

       A pool with a WorkerClass takes all four from the class and may carry
       none of them itself. A pool without one predates WorkerClass and
       renders the values it stores, over files/worker-defaults.json where it
       stores none, exactly as the chart defaults rendered it before. */ -}}
{{- define "kubernetes-nodes.workerContext" -}}
{{- if not (hasKey . "workerContextResolved") -}}
{{- $raw := deepCopy .Values -}}
{{- $name := get .Values "workerClassName" | default "" | toString -}}
{{- $proxmox := deepCopy (.Values.proxmox | default dict) -}}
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
{{- /* Admission replaces a family alias with a class; a HelmRelease written
       around it reaches the chart with the alias itself. */ -}}
{{- if has $name (list "talos" "kairos") -}}
{{- fail (printf "workerClassName %q is a family alias that only admission resolves; a HelmRelease written directly must name a WorkerClass" $name) -}}
{{- end -}}
{{- $class := lookup "cozystack.io/v1alpha1" "WorkerClass" "" $name -}}
{{- if not $class -}}
{{- fail (printf "workerClassName %q: no WorkerClass of that name exists, or the render has no cluster to look it up (helm template)" $name) -}}
{{- end -}}
{{- $spec := $class.spec | default dict -}}
{{- if ne (toString $spec.bootstrap) "talos" -}}
{{- fail (printf "WorkerClass %q has bootstrap %q; this chart renders talos" $name (toString $spec.bootstrap)) -}}
{{- end -}}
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
{{- $_ := set .Values "proxmox" $proxmox -}}
{{- $_ := set . "workerContextResolved" true -}}
{{- end -}}
{{- end -}}
