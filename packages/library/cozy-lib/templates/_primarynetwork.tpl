{{/*
The cozyplane VPC an application's pods run in, as the name of its
VirtualPrivateCloud (the value of the sdn.cozystack.io/vpc annotation), or
empty when they run on the default network. Read from `primaryNetwork.name`,
the field vm-instance uses for the VPC of its pod interface.

Invoke as {{ include "cozy-lib.primaryNetwork.vpc" $ }}.
*/}}
{{- define "cozy-lib.primaryNetwork.vpc" -}}
{{- with dig "name" "" (.Values.primaryNetwork | default dict) -}}
{{- printf "virtualprivatecloud-%s" . -}}
{{- end -}}
{{- end }}

{{/*
Refuses a primaryNetwork the cluster cannot honour: a VPC on a cluster without
the cozyplane networking variant, and a change of network for an application
that already runs. Its pods keep the network they were created in: they join a
VPC through an annotation the operator copies onto them, and moving them would
change every address clients and peers know them by.

Invoke as {{ include "cozy-lib.primaryNetwork.validate" (list $ $live $liveVPC) }},
where $live is the running object the network is read from (empty before the
application exists) and $liveVPC the VPC it carries, empty for none.
*/}}
{{- define "cozy-lib.primaryNetwork.validate" -}}
{{- $root := index . 0 -}}
{{- $live := index . 1 -}}
{{- $liveVPC := index . 2 | default "" -}}
{{- $vpc := include "cozy-lib.primaryNetwork.vpc" $root -}}
{{- if and $vpc (not ($root.Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC")) -}}
{{- fail "primaryNetwork names a cozyplane VPC, but the cluster does not serve sdn.cozystack.io: it needs the cozyplane networking variant. Leave primaryNetwork empty" -}}
{{- end -}}
{{- if and $live (ne $liveVPC $vpc) -}}
{{- $describe := dict "" "the default network" -}}
{{- if $liveVPC }}{{ $_ := set $describe $liveVPC (printf "network %s" (trimPrefix "virtualprivatecloud-" $liveVPC)) }}{{ end -}}
{{- if $vpc }}{{ $_ := set $describe $vpc (printf "network %s" (trimPrefix "virtualprivatecloud-" $vpc)) }}{{ end -}}
{{- fail (printf "primaryNetwork can only be set when the application is created: it runs in %s and this change asks for %s. Create a new application in the network and move the data" (index $describe $liveVPC) (index $describe $vpc)) -}}
{{- end -}}
{{- end }}

{{/*
The annotation that puts a pod, or attaches a Service, to the application's
VPC, as one `key: value` line; empty without a VPC. A Service attached to a
VPC gets an address of the VPC and its name in the VPC's DNS, which is how
clients in the network reach it.

Invoke as {{ include "cozy-lib.primaryNetwork.annotation" $ }}.
*/}}
{{- define "cozy-lib.primaryNetwork.annotation" -}}
{{- with include "cozy-lib.primaryNetwork.vpc" . -}}
sdn.cozystack.io/vpc: {{ . | quote }}
{{- end -}}
{{- end }}

{{/*
ServiceVIPClaims that publish an application's Services into its VPC, for an
application whose pods stay on the default network. A published Service gets
an address of the VPC and its name in the VPC's DNS, while its backends stay
the pods where they run, so clients in the network connect by the usual name
and the network's security groups apply at that address. Empty without a VPC.

Invoke as {{ include "cozy-lib.primaryNetwork.serviceVIPClaims" (list $ (list "<service>" ...)) }}.
*/}}
{{- define "cozy-lib.primaryNetwork.serviceVIPClaims" -}}
{{- $root := index . 0 -}}
{{- $vpc := include "cozy-lib.primaryNetwork.vpc" $root -}}
{{- if $vpc -}}
{{- if not ($root.Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/ServiceVIPClaim") -}}
{{- fail "primaryNetwork publishes the application into a cozyplane VPC, but the cluster does not serve sdn.cozystack.io ServiceVIPClaim: it needs the cozyplane networking variant at a version that publishes Services. Leave primaryNetwork empty" -}}
{{- end -}}
{{- range $service := index . 1 }}
---
apiVersion: sdn.cozystack.io/v1alpha1
kind: ServiceVIPClaim
metadata:
  name: {{ $service }}
spec:
  vpcRef:
    namespace: {{ $root.Release.Namespace }}
    name: {{ $vpc }}
  serviceName: {{ $service }}
{{- end }}
{{- end -}}
{{- end }}
