{{- define "nats.assertPlainConfig" }}
{{-   $path := index . 0 }}
{{-   $value := index . 1 }}
{{-   if kindIs "map" $value }}
{{-     range $k, $v := $value }}
{{-       if or (hasPrefix "$tplYaml" $k) (hasSuffix "$include" $k) (contains "<<" $k) }}
{{-         fail (printf "%s: key %q is not allowed in NATS configuration" $path $k) }}
{{-       end }}
{{-       include "nats.assertPlainConfig" (list (printf "%s.%s" $path $k) $v) }}
{{-     end }}
{{-   else if kindIs "slice" $value }}
{{-     range $i, $v := $value }}
{{-       include "nats.assertPlainConfig" (list (printf "%s[%d]" $path $i) $v) }}
{{-     end }}
{{-   else if and (kindIs "string" $value) (contains "<<" $value) }}
{{-     fail (printf "%s: \"<<\" is not allowed in NATS configuration values" $path) }}
{{-   end }}
{{- end }}

{{- define "nats.resolver" }}
{{-   $in := . }}
{{-   $out := dict }}
{{-   range $k := list "enabled" "dir" "merge" "patch" }}
{{-     if hasKey $in $k }}
{{-       $_ := set $out $k (index $in $k) }}
{{-     end }}
{{-   end }}
{{-   with $in.pvc }}
{{-     if not (kindIs "map" .) }}
{{-       fail "config.resolver.pvc must be an object" }}
{{-     end }}
{{-     $pvc := dict }}
{{-     range $k := list "enabled" "size" "storageClassName" }}
{{-       if hasKey $in.pvc $k }}
{{-         $_ := set $pvc $k (index $in.pvc $k) }}
{{-       end }}
{{-     end }}
{{-     $_ := set $out "pvc" $pvc }}
{{-   end }}
{{-   if and (hasKey $out "dir") (not (regexMatch "^/[A-Za-z0-9._/-]*$" (toString $out.dir))) }}
{{-     fail (printf "config.resolver.dir %q must be an absolute path of letters, digits, '.', '_', '-' and '/'" (toString $out.dir)) }}
{{-   end }}
{{-   if and (hasKey $out "enabled") (not (kindIs "bool" $out.enabled)) }}
{{-     fail "config.resolver.enabled must be a boolean" }}
{{-   end }}
{{-   with $out.pvc }}
{{-     if and (hasKey . "storageClassName") .storageClassName (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" (toString .storageClassName))) }}
{{-       fail "config.resolver.pvc.storageClassName must be a DNS-1123 subdomain" }}
{{-     end }}
{{-     if and (hasKey . "size") .size (not (regexMatch "^[0-9]+(\\.[0-9]+)?([KMGTPE]i?)?$" (toString .size))) }}
{{-       fail "config.resolver.pvc.size must be a storage quantity such as 1Gi" }}
{{-     end }}
{{-     if and (hasKey . "enabled") (not (kindIs "bool" .enabled)) }}
{{-       fail "config.resolver.pvc.enabled must be a boolean" }}
{{-     end }}
{{-   end }}
{{-   include "nats.assertPlainConfig" (list "config.resolver" $out) }}
{{-   toJson $out }}
{{- end }}
