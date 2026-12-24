{{/*
Gateway API helpers for an application that publishes a hostname of its own.

The application renders a ListenerSet in its namespace, attached to the tenant
Gateway cozy-lib.ns-gateway names, and routes whose parentRef is that
ListenerSet. cozystack-controller issues the certificate the ListenerSet asks for
with issueCertificates. The certificate Secret is read from the
ListenerSet's namespace, so nothing is copied into the Gateway's. Gate all of it
on cozy-lib.ns-gateway being non-empty: the helpers that need the Gateway fail
the render without one.
*/}}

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
                   the shared address, and admission refuses it.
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

The label issueCertificates sets is a contract with the controller
(issueCertificatesLabel in internal/controller/tenantgateway), not a user API.

Every listener takes routes from the ListenerSet's own namespace alone.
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
  - name: {{ $listener | quote }}
    hostname: {{ required (printf "cozy-lib.gateway.listenerset: listener %q needs a hostname" $listener) .hostname | quote }}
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
cozy-lib.gateway.certificate renders the cert-manager Certificate a Terminate
listener serves, issued by the ClusterIssuer cozystack-controller publishes for
the tenant Gateway.

Prefer issueCertificates of cozy-lib.gateway.listenerset. A Helm release that
holds a Certificate waits for its ACME order, and one that fails takes the
ListenerSet down with the rollback.

That ClusterIssuer exists only while the Gateway runs certMode http01, so a
caller renders this in that mode alone. HTTP-01 issues no wildcard certificate,
hence the refusal of a wildcard hostname.

Invoked with a single dict argument:

  {{ include "cozy-lib.gateway.certificate" (dict
       "root"       $
       "name"       (printf "%s-tls" .Release.Name)
       "hostname"   $host
  ) }}

Parameters:
  - root       (required) the chart's root context.
  - name       (required) Certificate name.
  - hostname   (required) the one name the certificate covers.
  - secretName (optional) TLS Secret it is stored in; defaults to name.
  - labels     (optional) metadata.labels.
*/}}
{{- define "cozy-lib.gateway.certificate" -}}
{{-   if not (kindIs "map" .) -}}
{{-     fail "cozy-lib.gateway.certificate: expected a single dict argument" -}}
{{-   end -}}
{{-   $name := required "cozy-lib.gateway.certificate: name is required" .name -}}
{{-   $hostname := required "cozy-lib.gateway.certificate: hostname is required" .hostname -}}
{{-   $gateway := include "cozy-lib.gateway.requireNamespace" (list "cozy-lib.gateway.certificate" .root) -}}
{{-   if hasPrefix "*" $hostname -}}
{{-     fail (printf "cozy-lib.gateway.certificate: %q is a wildcard, which the HTTP-01 challenge issues no certificate for" $hostname) -}}
{{-   end -}}
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ $name | quote }}
{{-   with .labels }}
  labels: {{- toYaml . | nindent 4 }}
{{-   end }}
spec:
  secretName: {{ .secretName | default $name | quote }}
  dnsNames:
  - {{ $hostname | quote }}
  issuerRef:
    group: cert-manager.io
    kind: ClusterIssuer
    name: {{ printf "tenant-gateway-%s" $gateway | quote }}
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
