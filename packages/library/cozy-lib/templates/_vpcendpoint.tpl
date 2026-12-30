{{/*
The name a pod in a VPC reaches the Kubernetes API by: the VPC's endpoint for
the API answers to the Service's own name. For KUBERNETES_SERVICE_HOST, which
otherwise holds the Service's cluster address, unreachable from a VPC.

Invoke as {{ include "cozy-lib.vpc.kubernetesAPIHost" $ }}.
*/}}
{{- define "cozy-lib.vpc.kubernetesAPIHost" -}}
kubernetes.default.svc
{{- end }}

{{/*
Refuses a VPC that has no endpoint for the Kubernetes API, for an application
whose pods call the API: they would start and wait on it forever. The
VirtualPrivateCloud application creates the endpoint with
endpoints.kubernetesAPI. Checked only where the VPC itself can be read, so a
render without a cluster passes.

Invoke as {{ include "cozy-lib.vpc.requireKubernetesAPI" $ }}.
*/}}
{{- define "cozy-lib.vpc.requireKubernetesAPI" -}}
{{- $vpc := include "cozy-lib.vpc.objectName" . -}}
{{- if $vpc -}}
{{- if lookup "sdn.cozystack.io/v1alpha1" "VPC" .Release.Namespace $vpc -}}
{{- if not (lookup "sdn.cozystack.io/v1alpha1" "VPCEndpoint" .Release.Namespace (printf "%s-kube-apiserver" $vpc)) -}}
{{- fail (printf "the pods of this application call the Kubernetes API, and VirtualPrivateCloud %s has no endpoint for it: set endpoints.kubernetesAPI on the VirtualPrivateCloud first" (trimPrefix "virtualprivatecloud-" $vpc)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}
