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
cozyplane networking variant, SecurityGroups cozyplane would not attach, a
RouteTable with no VPC to route, and a
change of VPC for an application that already runs. Its pods keep the VPC they were created in: they join it through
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
{{- $groups := dig "securityGroups" list ($root.Values.vpc | default dict) -}}
{{- if and $groups (not $vpc) -}}
{{- fail "vpc.securityGroups names SecurityGroups of a VirtualPrivateCloud, but vpc.name is empty: name the VirtualPrivateCloud, or remove the groups" -}}
{{- end -}}
{{- if gt (len $groups) 16 -}}
{{- fail (printf "vpc.securityGroups names %d SecurityGroups, and cozyplane attaches a pod to at most 16" (len $groups)) -}}
{{- end -}}
{{- if ne (len $groups) (len (uniq $groups)) -}}
{{- fail "vpc.securityGroups names a SecurityGroup twice" -}}
{{- end -}}
{{- $routeTable := dig "routeTable" "" ($root.Values.vpc | default dict) -}}
{{- if and $routeTable (not $vpc) -}}
{{- fail (printf "vpc.routeTable %q names a RouteTable of a VirtualPrivateCloud, but vpc.name is empty: name the VirtualPrivateCloud, or remove the route table" $routeTable) -}}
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

{{/*
The annotations of a pod of the application: the one that puts it in the VPC,
with vpc.securityGroups the one that attaches it to those SecurityGroups, and
with vpc.routeTable the one that names its RouteTable; empty without a VPC.
Services take cozy-lib.vpc.annotation, groups and the table are a pod's.
cozyplane reads the table when it sets up a pod's network and at no other
time, so a pod keeps the table it was created with.

Invoke as {{ include "cozy-lib.vpc.podAnnotations" $ }}.
*/}}
{{- define "cozy-lib.vpc.podAnnotations" -}}
{{- with include "cozy-lib.vpc.annotation" . -}}
{{ . }}
{{- with dig "securityGroups" list ($.Values.vpc | default dict) }}
sdn.cozystack.io/security-groups: {{ join "," . | quote }}
{{- end }}
{{- with dig "routeTable" "" ($.Values.vpc | default dict) }}
sdn.cozystack.io/route-table: {{ . | quote }}
{{- end }}
{{- end -}}
{{- end }}

{{/*
The annotation that takes a RouteTable away from pods that were given one:
the key written empty, which cozyplane reads as the VPC's default table.
For operators that never drop an annotation they once put on a pod or its
template, where leaving the key out would keep the old table. Empty unless
the live annotations carry the key, so an application that never named a
table renders as it did.

Invoke as {{ include "cozy-lib.vpc.clearedRouteTable" (list $ $liveAnnotations) }}.
*/}}
{{- define "cozy-lib.vpc.clearedRouteTable" -}}
{{- $root := index . 0 -}}
{{- $liveAnnotations := index . 1 | default dict -}}
{{- if and (include "cozy-lib.vpc.objectName" $root) (not (dig "routeTable" "" ($root.Values.vpc | default dict))) (hasKey $liveAnnotations "sdn.cozystack.io/route-table") -}}
sdn.cozystack.io/route-table: ""
{{- end -}}
{{- end }}
