{{/*
Gateway API helpers for an application that publishes a hostname of its own.

The application renders a ListenerSet in its namespace, attached to the tenant
Gateway cozy-lib.ns-gateway names, and routes whose parentRef is that
ListenerSet. cozystack-controller issues the certificate the ListenerSet asks for
with issueCertificates. The certificate Secret is read from the
ListenerSet's namespace, so nothing is copied into the Gateway's. Gate all of it
on cozy-lib.gateway.ownListener: the helpers that need the Gateway fail the
render without one.
*/}}

{{/*
cozy-lib.gateway.atEdge returns "true" when TLS for a GatewayClass ends upstream
of the Gateway, and nothing otherwise.

Parameters:
  - cluster   (required) .Values._cluster.
  - className (required) GatewayClass name.
*/}}
{{- define "cozy-lib.gateway.atEdge" -}}
{{-   $className := .className -}}
{{-   $atEdge := false -}}
{{-   range splitList "," ((index (.cluster | default dict) "gateway-edge-classes") | default "") -}}
{{-     if and (trim .) (eq (trim .) $className) -}}
{{-       $atEdge = true -}}
{{-     end -}}
{{-   end -}}
{{-   if $atEdge }}true{{ end -}}
{{- end -}}

{{/*
cozy-lib.gateway.certMode returns the certMode of a tenant Gateway: edge,
existingSecret, or the platform's ACME solver, http01 or dns01.

The gateway chart sets it on the TenantGateway, and whatever writes a namespace's
cozystack-values Secret (the tenant chart, or cozystack-basics for tenant-root)
publishes it to applications as _namespace.gateway-cert-mode. All take it from
here, because an application that disagrees with its Gateway publishes a name
nothing serves.

Parameters:
  - cluster   (required) .Values._cluster.
  - className (optional) the class the Gateway's owner selected; the platform
              default when empty.
*/}}
{{- define "cozy-lib.gateway.certMode" -}}
{{-   $cluster := .cluster | default dict -}}
{{-   $defaultClass := (index $cluster "gateway-class-name") | default "" | trim | default "cilium" -}}
{{-   $className := .className | default "" | trim | default $defaultClass -}}
{{-   if include "cozy-lib.gateway.atEdge" (dict "cluster" $cluster "className" $className) -}}
edge
{{-   else if index $cluster "wildcard-secret-name" -}}
existingSecret
{{-   else -}}
{{-     (index $cluster "solver") | default "http01" -}}
{{-   end -}}
{{- end -}}

{{/*
cozy-lib.gateway.ownListener returns "true" when an application of this namespace
brings a ListenerSet for its hostname, and nothing otherwise.

Only under certMode http01: with dns01 and existingSecret the Gateway's wildcard
listener already serves the name, and an edge-terminated Gateway admits no
ListenerSet.
Usage: {{ include "cozy-lib.gateway.ownListener" . }}
*/}}
{{- define "cozy-lib.gateway.ownListener" -}}
{{-   if eq (include "cozy-lib.ns-gateway-cert-mode" .) "http01" }}true{{ end -}}
{{- end -}}

{{/*
cozy-lib.gateway.requireNamespace returns cozy-lib.ns-gateway, or fails naming
the helper that needed it. Internal to this file.
*/}}
{{- define "cozy-lib.gateway.requireNamespace" -}}
{{-   $gateway := include "cozy-lib.ns-gateway" (index . 1) -}}
{{-   if not $gateway -}}
{{-     fail (printf "%s: this namespace publishes on no Gateway (_namespace.gateway is empty); render it only when cozy-lib.ns-gateway is set" (index . 0)) -}}
{{-   end -}}
{{-   $gateway -}}
{{- end -}}

{{/*
cozy-lib.gateway.listenerset renders a ListenerSet attached to the tenant
Gateway.

Invoked with a single dict argument:

  {{ include "cozy-lib.gateway.listenerset" (dict
       "root"      $
       "name"      .Release.Name
       "listeners" (list
         (dict "name" "https" "hostname" $host "secretName" (printf "%s-tls" .Release.Name))
         (dict "name" "grpc"  "hostname" $grpcHost "mode" "Passthrough")
       )
  ) }}

Parameters:
  - root      (required) the chart's root context.
  - name      (required) ListenerSet name.
  - listeners (required) non-empty list of dicts:
      - name       (required) listener name, the sectionName a route pins.
      - hostname   (required) a listener without one would match every name on
                   the shared address, and admission refuses it. It has to be
                   the host of the tenant or a name under it.
      - port       (optional) defaults to 443.
      - mode       (optional) Terminate, the default, or Passthrough.
      - secretName (required for Terminate, refused for Passthrough) TLS Secret
                   in this namespace.
  - labels    (optional) metadata.labels.
  - issueCertificates (optional) true to have cozystack-controller keep a
                   Certificate for every secretName, and delete it and the Secret
                   with the ListenerSet. It does so on a Gateway in certMode
                   http01 alone. Leave it out when the Secret comes from elsewhere,
                   and render no Certificate for the same Secret when it is set:
                   the controller waits until that one is gone.

An application that can also publish through an Ingress passes the Secret of
that Ingress, so a tenant moving to the Gateway serves the certificate it already
holds. The controller takes the Secret over once the Certificate of the Ingress is
gone, and orders nothing if the same ACME server issued it.

The label issueCertificates sets is a contract with the controller
(issueCertificatesLabel in internal/controller/tenantgateway), not a user API.

Every listener takes routes from the ListenerSet's own namespace alone.

A hostname outside the tenant's domain fails the render. The policy
cozystack-listenerset-hostname-policy would refuse it anyway, but as an admission
error on an object the user never wrote.
*/}}
{{- define "cozy-lib.gateway.listenerset" -}}
{{-   if not (kindIs "map" .) -}}
{{-     fail "cozy-lib.gateway.listenerset: expected a single dict argument" -}}
{{-   end -}}
{{-   $name := required "cozy-lib.gateway.listenerset: name is required" .name -}}
{{-   $gateway := include "cozy-lib.gateway.requireNamespace" (list "cozy-lib.gateway.listenerset" .root) -}}
{{-   if not .listeners -}}
{{-     fail "cozy-lib.gateway.listenerset: listeners is required" -}}
{{-   end -}}
{{-   $domain := include "cozy-lib.ns-host" .root | lower -}}
apiVersion: gateway.networking.k8s.io/v1
kind: ListenerSet
metadata:
  name: {{ $name | quote }}
{{-   if or .labels .issueCertificates }}
  labels:
{{-     with .labels }}
    {{- toYaml . | nindent 4 }}
{{-     end }}
{{-     if .issueCertificates }}
    gateway.cozystack.io/issue-certificates: "true"
{{-     end }}
{{-   end }}
spec:
  parentRef:
    group: gateway.networking.k8s.io
    kind: Gateway
    name: cozystack
    namespace: {{ $gateway | quote }}
  listeners:
{{-   range .listeners }}
{{-     $listener := required "cozy-lib.gateway.listenerset: listener name is required" .name }}
{{-     $mode := .mode | default "Terminate" }}
{{-     if not (has $mode (list "Terminate" "Passthrough")) }}
{{-       fail (printf "cozy-lib.gateway.listenerset: listener %q has mode %q, expected Terminate or Passthrough" $listener $mode) }}
{{-     end }}
{{-     if and (eq $mode "Terminate") (not .secretName) }}
{{-       fail (printf "cozy-lib.gateway.listenerset: listener %q terminates TLS and needs a secretName" $listener) }}
{{-     end }}
{{-     if and (eq $mode "Passthrough") .secretName }}
{{-       fail (printf "cozy-lib.gateway.listenerset: listener %q passes TLS through, so its secretName would never be served" $listener) }}
{{-     end }}
{{-     $hostname := required (printf "cozy-lib.gateway.listenerset: listener %q needs a hostname" $listener) .hostname }}
{{-     if and $domain (ne (lower $hostname) $domain) (not (hasSuffix (printf ".%s" $domain) (lower $hostname))) }}
{{-       fail (printf "hostname %q is outside the domain of this tenant, %q. The tenant publishes through a Gateway, which serves that domain and the names under it alone. Use a hostname there, or publish the tenant through an ingress controller." $hostname $domain) }}
{{-     end }}
  - name: {{ $listener | quote }}
    hostname: {{ $hostname | quote }}
    port: {{ .port | default 443 | int }}
    protocol: {{ ternary "TLS" "HTTPS" (eq $mode "Passthrough") }}
    tls:
      mode: {{ $mode }}
{{-     if eq $mode "Terminate" }}
      certificateRefs:
      - group: ""
        kind: Secret
        name: {{ .secretName | quote }}
{{-     end }}
    allowedRoutes:
      namespaces:
        from: Same
{{-   end }}
{{- end -}}

{{/*
cozy-lib.gateway.parentRef renders the parentRef of a route attached to a
ListenerSet in the route's own namespace.

Invoked with a single dict argument, as one item of spec.parentRefs:

  parentRefs:
  - {{- include "cozy-lib.gateway.parentRef" (dict "name" .Release.Name "sectionName" "https") | nindent 4 }}

Parameters:
  - name        (required) ListenerSet name.
  - sectionName (optional) listener to attach to; every listener of the set
                whose hostname matches when left out.
*/}}
{{- define "cozy-lib.gateway.parentRef" -}}
{{-   if not (kindIs "map" .) -}}
{{-     fail "cozy-lib.gateway.parentRef: expected a single dict argument" -}}
{{-   end -}}
group: gateway.networking.k8s.io
kind: ListenerSet
name: {{ required "cozy-lib.gateway.parentRef: name is required" .name | quote }}
{{-   with .sectionName }}
sectionName: {{ . | quote }}
{{-   end }}
{{- end -}}

{{/*
cozy-lib.gateway.routeParentRef renders the parentRef of a route that exists
whatever the certMode: the application's ListenerSet when it brings its own
listener, the tenant Gateway otherwise. No sectionName on the Gateway, so the
hostname selects the listener.

Takes the parameters of cozy-lib.gateway.parentRef, and:
  - root (required) the chart's root context.
*/}}
{{- define "cozy-lib.gateway.routeParentRef" -}}
{{-   if include "cozy-lib.gateway.ownListener" .root -}}
{{-     include "cozy-lib.gateway.parentRef" . -}}
{{-   else -}}
group: gateway.networking.k8s.io
kind: Gateway
name: cozystack
namespace: {{ include "cozy-lib.gateway.requireNamespace" (list "cozy-lib.gateway.routeParentRef" .root) | quote }}
{{-   end -}}
{{- end -}}
