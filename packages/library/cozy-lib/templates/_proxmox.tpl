{{- /*
cozy-lib.proxmox.network: resolves the name of a Proxmox tenant network into
what a capmox NIC and a ProxmoxCluster need. The facts come from values, not
from the cluster: the proxmox-network package renders a ConfigMap
proxmox-network-values in every namespace that owns a network, and the release
reads it through an optional valuesFrom entry as `_proxmoxNetworks`. A zone
edit changes the ConfigMap and so upgrades the release. Only the networks the
package listed for the release namespace are in it, so a name cannot reach
another tenant's network.

The one lookup is the existence of the network's InClusterIPPool: it copies
nothing into the render, and fails it while the pool is not there yet.

Returns YAML: {zone, bridge, vlan, mtu, gateway, prefix, pool}. mtu is the
network's, else the zone's, else 0 (unset). Fails the render with a message
naming what is missing, so the tenant's HelmRelease shows why no machine is
created.

Usage: include "cozy-lib.proxmox.network" (dict "values" .Values "namespace" ns "name" name "field" "proxmox.network")
*/}}
{{- define "cozy-lib.proxmox.network" -}}
{{- if not .name -}}
{{- fail (printf "%s.name: set the name of a Proxmox tenant network of this namespace" .field) -}}
{{- end -}}
{{- $net := dig .name "" (.values._proxmoxNetworks | default dict) -}}
{{- if not $net -}}
{{- fail (printf "%s: no Proxmox tenant network %q for namespace %s: ask the platform operator to add it to a ProxmoxNetworkZone (proxmox-network package); if it is listed, the release has not picked up the proxmox-network-values ConfigMap yet" .field .name .namespace) -}}
{{- end -}}
{{- if not (lookup "ipam.cluster.x-k8s.io/v1alpha2" "InClusterIPPool" .namespace $net.pool) -}}
{{- fail (printf "%s: the IP pool %s/%s of Proxmox tenant network %q is not rendered yet; the proxmox-network package creates it from the zone table" .field .namespace $net.pool .name) -}}
{{- end -}}
{{- $net | toYaml -}}
{{- end -}}
