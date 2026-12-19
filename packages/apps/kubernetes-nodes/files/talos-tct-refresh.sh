# refresh_talos_config_template: brings the run-time values of the existing
# TalosConfigTemplate ${TCT_NAME} up to date and changes nothing else in it.
# A pool that keeps a template the chart would now render under another name
# keeps this one: its content came from the values the pool had when it was
# rendered, so it is not rendered again, only read as data and written back
# without passing through the shell.
#
# Reads NS, RELEASE, TCT_NAME, KCP_UID, SVC_IP, COREDNS_IP (empty on a pool
# that brings its own nameservers), TALOS_TOKEN, TALOS_CA_B64, K8S_CA_B64,
# CLUSTER_ID, CLUSTER_SECRET and BOOTSTRAP_TOKEN, and RETRY_SECONDS, the pause
# between applies, 5 when unset.
refresh_talos_config_template() {
  # yq reads the values through strenv, from the environment.
  export SVC_IP COREDNS_IP TALOS_TOKEN TALOS_CA_B64 K8S_CA_B64 CLUSTER_ID CLUSTER_SECRET BOOTSTRAP_TOKEN
  live="$(kubectl -n "$NS" get talosconfigtemplate "$TCT_NAME" --ignore-not-found -o json)" || return 1
  if [ -z "$live" ]; then
    echo "TalosConfigTemplate ${TCT_NAME}, which the pool keeps, does not exist: no worker can be created until the pool is rendered anew"
    return 0
  fi
  data="$(printf '%s' "$live" | jq --raw-output '.spec.template.spec.data')"
  refreshed="$(printf '%s\n' "$data" | ALIAS="${RELEASE}.${NS}.svc" yq '
    .machine.token = strenv(TALOS_TOKEN) |
    .machine.ca.crt = strenv(TALOS_CA_B64) |
    (.machine.network.extraHostEntries[] | select(.aliases[] == strenv(ALIAS)) | .ip) = strenv(SVC_IP) |
    (select(strenv(COREDNS_IP) != "") | .machine.network.nameservers) = [strenv(COREDNS_IP)] |
    .cluster.id = strenv(CLUSTER_ID) |
    .cluster.secret = strenv(CLUSTER_SECRET) |
    .cluster.token = strenv(BOOTSTRAP_TOKEN) |
    .cluster.ca.crt = strenv(K8S_CA_B64)
  ')"
  if [ "$(printf '%s\n' "$data" | yq --output-format=json --indent=0 '.')" = "$(printf '%s\n' "$refreshed" | yq --output-format=json --indent=0 '.')" ]; then
    echo "TalosConfigTemplate ${TCT_NAME} kept, its run-time values are current"
    return 0
  fi
  manifest="$(printf '%s' "$live" | jq --arg data "$refreshed" --arg release "$RELEASE" --arg uid "$KCP_UID" '{
    apiVersion, kind,
    metadata: {
      name: .metadata.name,
      namespace: .metadata.namespace,
      ownerReferences: [{apiVersion: "controlplane.cluster.x-k8s.io/v1alpha1", kind: "KamajiControlPlane", name: $release, uid: $uid, controller: true, blockOwnerDeletion: true}]
    },
    spec: (.spec | .template.spec.data = $data)
  }')"
  # The spec is immutable, so a changed run-time value replaces the object
  # under the same name, as a rendered template is replaced. The live object
  # is the only copy of its content, which no render can make again: the
  # delete comes only once an apply has been refused as immutable, and the
  # apply after it is retried without a bound, since giving up would leave
  # the pool without its template and the next run with nothing to refresh.
  if ! out="$(printf '%s\n' "$manifest" | kubectl apply --server-side --force-conflicts -f - 2>&1)"; then
    case "$out" in
      *"is immutable"*)
        kubectl delete talosconfigtemplate "$TCT_NAME" -n "$NS"
        until printf '%s\n' "$manifest" | kubectl apply --server-side --force-conflicts -f -; do
          echo "TalosConfigTemplate ${TCT_NAME} is deleted and its apply failed; applying it again"
          sleep "${RETRY_SECONDS:-5}"
        done
        ;;
      *)
        printf '%s\n' "$out" >&2
        return 1
        ;;
    esac
  fi
  echo "TalosConfigTemplate ${TCT_NAME} kept, its run-time values replaced"
}
