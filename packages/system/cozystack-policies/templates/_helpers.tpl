{{- /*
  cozystack-policies.annotations: every policy and binding here is kept by
  Helm. They moved here from cozystack-basics, and the release that adopts
  them (this one, in the cozystack-engine package) upgrades before
  cozystack-basics drops them: without keep on the live objects, the
  cozystack-basics upgrade would delete what this release had just adopted,
  and the platform would run without its admission policies. Keep also
  means an uninstall of this release leaves the policies in place, which
  is the side a security control should fail to.
*/ -}}
{{- define "cozystack-policies.annotations" -}}
annotations:
  helm.sh/resource-policy: keep
{{- end }}
