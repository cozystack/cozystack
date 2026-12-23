# refresh_kairos_config_template: brings the run-time values of the existing
# KairosConfigTemplate ${KCT_NAME} up to date and changes nothing else in it:
# the address on the /etc/hosts line of the apiserver alias, and the
# nameserver of the resolved drop-in. A pool that keeps a template the chart
# would now render under another name keeps this one: its content came from
# the values the pool had when it was rendered, so it is not rendered again,
# only read as data and written back without passing through the shell.
#
# Reads NS, RELEASE, KCT_NAME, KCP_UID, SVC_IP and COREDNS_IP.
refresh_kairos_config_template() {
  live="$(kubectl -n "$NS" get kairosconfigtemplate "$KCT_NAME" --ignore-not-found -o json)" || return 1
  if [ -z "$live" ]; then
    echo "KairosConfigTemplate ${KCT_NAME}, which the pool keeps, does not exist: no worker can be created until the pool is rendered anew"
    return 0
  fi
  spec="$(printf '%s' "$live" | jq --compact-output --arg svc "$SVC_IP" --arg dns "$COREDNS_IP" --arg alias "${RELEASE}.${NS}.svc" '
    .spec | .template.spec.files |= map(
      if .path == "/etc/hosts" then
        .content |= (split("\n") | map(split(" ") as $f | if ($f | length) > 1 and $f[1] == $alias then ([$svc] + $f[1:] | join(" ")) else . end) | join("\n"))
      elif .path == "/etc/systemd/resolved.conf.d/cozystack.conf" then
        .content |= (split("\n") | map(if startswith("DNS=") then "DNS=" + $dns else . end) | join("\n"))
      else . end)')" || return 1
  if [ "$spec" = "$(printf '%s' "$live" | jq --compact-output '.spec')" ]; then
    echo "KairosConfigTemplate ${KCT_NAME} kept, its run-time values are current"
    return 0
  fi
  printf '%s' "$live" | jq --argjson spec "$spec" --arg release "$RELEASE" --arg uid "$KCP_UID" '{
    apiVersion, kind,
    metadata: {
      name: .metadata.name,
      namespace: .metadata.namespace,
      ownerReferences: [{apiVersion: "controlplane.cluster.x-k8s.io/v1alpha1", kind: "KamajiControlPlane", name: $release, uid: $uid, controller: true, blockOwnerDeletion: true}]
    },
    spec: $spec
  }' | kubectl apply --server-side --force-conflicts -f - || return 1
  echo "KairosConfigTemplate ${KCT_NAME} kept, its run-time values replaced"
}
