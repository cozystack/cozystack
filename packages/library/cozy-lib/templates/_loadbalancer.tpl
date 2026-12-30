{{/*
"true" when the load balancer serving Services without a loadBalancerClass
reaches them through their node ports instead of delivering traffic addressed to
the Service's own address, "false" otherwise, including when the platform
published nothing. Where it is "true", a Service without a class needs its node
ports, and a proxy that matches on the Service address never sees its traffic.
It does not answer for a Service that names a class.

  {{- if eq (include "cozy-lib.network.loadBalancerForwardsToNodePorts" .) "true" }}
*/}}
{{- define "cozy-lib.network.loadBalancerForwardsToNodePorts" -}}
{{- eq (index (.Values._cluster | default dict) "load-balancer-forwards-to-node-ports" | toString) "true" -}}
{{- end }}
