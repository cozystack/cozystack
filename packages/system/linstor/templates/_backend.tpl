{{- /*
Whether piraeus-operator runs in external mode against blockstor-apiserver.
That is backend blockstor once blockstorMigration is cleared, and not before:
while blockstor adopts a LINSTOR cluster's volumes, every piraeus object
(LinstorCluster, LinstorSatelliteConfiguration and what they reference)
renders exactly as under backend linstor, so the operator, which keeps
running, finds nothing to change and keeps linstor-csi on LINSTOR. Templates
of blockstor's own components follow .Values.backend instead.
*/ -}}
{{- define "linstor.piraeusExternal" -}}
{{- if and (eq .Values.backend "blockstor") (not .Values.blockstorMigration) }}true{{ end -}}
{{- end -}}

{{- /*
The CSI image on every LinstorCluster podTemplate. Where piraeus runs in
external mode, blockstor serves the storage API and the package ships
blockstor-csi, the linstor-csi fork whose node plugin opens LUKS above DRBD
with a tenant's key; for a class without its tenant-key option it behaves as
linstor-csi. Elsewhere, including through a blockstorMigration, it ships
linstor-csi, since the volumes are still LINSTOR's.
*/ -}}
{{- define "linstor.csiImage" -}}
{{- if include "linstor.piraeusExternal" . -}}
{{ .Values.blockstorCSI.image.repository }}:{{ .Values.blockstorCSI.image.tag }}
{{- else -}}
{{ .Values.linstorCSI.image.repository }}:{{ .Values.linstorCSI.image.tag }}
{{- end -}}
{{- end -}}

{{- /*
The KMS base URLs a tenant key Secret may name, for the node plugin's
--kms-allowed-addresses. The driver accepts only https URLs, and a comma
would split one address into two.
*/ -}}
{{- define "linstor.kmsAllowedAddresses" -}}
{{- range .Values.blockstorCSI.kmsAllowedAddresses }}
{{- if or (not (hasPrefix "https://" .)) (contains "," .) }}
{{- fail (printf "blockstorCSI.kmsAllowedAddresses: %q is not an https base URL" .) }}
{{- end }}
{{- end }}
{{- join "," .Values.blockstorCSI.kmsAllowedAddresses }}
{{- end -}}
