{{/*
The cozyplane VPC an application's pods run in, as the name of its VPC object
(the value of the sdn.cozystack.io/vpc annotation), or empty when they run on
the default network. Read from `vpc.name`.

Invoke as {{ include "cozy-lib.vpc.objectName" $ }}.
*/}}
{{- define "cozy-lib.vpc.objectName" -}}
{{- with dig "name" "" (.Values.vpc | default dict) -}}
{{- printf "virtualprivatecloud-%s" . -}}
{{- end -}}
{{- end }}

{{/*
Refuses a vpc the cluster cannot honour: a VPC on a cluster without the
cozyplane networking variant, and a change of VPC for an application that
already runs. Its pods keep the VPC they were created in: they join it through
an annotation the operator copies onto them, and moving them would change every
address clients and peers know them by.

Invoke as {{ include "cozy-lib.vpc.validate" (list $ $live $liveVPC) }}, where
$live is the running object the VPC is read from (empty before the application
exists) and $liveVPC the VPC it carries, empty for none.
*/}}
{{- define "cozy-lib.vpc.validate" -}}
{{- $root := index . 0 -}}
{{- $live := index . 1 -}}
{{- $liveVPC := index . 2 | default "" -}}
{{- $vpc := include "cozy-lib.vpc.objectName" $root -}}
{{- if and $vpc (not ($root.Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC")) -}}
{{- fail "vpc names a cozyplane VirtualPrivateCloud, but the cluster does not serve sdn.cozystack.io: it needs the cozyplane networking variant. Leave vpc empty" -}}
{{- end -}}
{{- if and $live (ne $liveVPC $vpc) -}}
{{- $describe := dict "" "on the default network" -}}
{{- if $liveVPC }}{{ $_ := set $describe $liveVPC (printf "in VirtualPrivateCloud %s" (trimPrefix "virtualprivatecloud-" $liveVPC)) }}{{ end -}}
{{- if $vpc }}{{ $_ := set $describe $vpc (printf "in VirtualPrivateCloud %s" (trimPrefix "virtualprivatecloud-" $vpc)) }}{{ end -}}
{{- fail (printf "vpc can only be set when the application is created: it runs %s and this change asks for it to run %s. Create a new application there and move the data" (index $describe $liveVPC) (index $describe $vpc)) -}}
{{- end -}}
{{- end }}

{{/*
The annotation that puts a pod in the application's VPC, or attaches a Service
to it, as one `key: value` line; empty without a VPC. A Service attached to a
VPC gets an address of the VPC and its name in the VPC's DNS, which is how
clients in the VPC reach it.

Invoke as {{ include "cozy-lib.vpc.annotation" $ }}.
*/}}
{{- define "cozy-lib.vpc.annotation" -}}
{{- with include "cozy-lib.vpc.objectName" . -}}
sdn.cozystack.io/vpc: {{ . | quote }}
{{- end -}}
{{- end }}
