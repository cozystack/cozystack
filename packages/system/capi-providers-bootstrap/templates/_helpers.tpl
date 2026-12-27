{{- define "capi-providers-bootstrap.assertUpgradeWindow" -}}
{{- if .Capabilities.APIVersions.Has "operator.cluster.x-k8s.io/v1alpha2" -}}
{{- $provider := lookup "operator.cluster.x-k8s.io/v1alpha2" "BootstrapProvider" .Release.Namespace "kubeadm" -}}
{{- $installed := dig "status" "installedVersion" "" ($provider | default dict) -}}
{{- if and (kindIs "string" $installed) (ne $installed "") -}}
{{- $current := semver $installed -}}
{{- $target := semver .Chart.AppVersion -}}
{{- if or (gt $current.Major $target.Major) (and (eq $current.Major $target.Major) (gt $current.Minor $target.Minor)) (and (eq $current.Major $target.Major) (eq $current.Minor $target.Minor) (gt $current.Patch $target.Patch)) -}}
{{- fail "Cluster API provider downgrades are not supported" -}}
{{- end -}}
{{- if or (ne $current.Major $target.Major) (gt (sub $target.Minor $current.Minor) 3) -}}
{{- fail "kubeadm provider cannot skip more than three minor versions; upgrade the core provider package first to run the intermediate migration" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The Talos bootstrap ConfigMap's version, defined once so the ConfigMap name, its
version label and the Talos provider's spec.version cannot drift apart. The
version label is what keeps a renamed ConfigMap from matching twice:
capi-operator lists every ConfigMap the selector matches and refuses a provider
while more than one is returned, before it reads spec.version
(processProviderConfigMaps). The kubeadm pair uses the chart appVersion instead
because it tracks the upstream Cluster API release.
*/}}
{{- define "capi-providers-bootstrap.talosVersion" -}}
v0.6.13-bootstrap-talos
{{- end -}}

{{/*
The Kairos pair's version, for the same reason: KAIROS_COMPONENT_VERSION in the
Makefile with the -bootstrap-kairos suffix.
*/}}
{{- define "capi-providers-bootstrap.kairosVersion" -}}
v0.2.3-cozystack.0-bootstrap-kairos
{{- end -}}
