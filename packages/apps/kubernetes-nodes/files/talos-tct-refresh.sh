# refresh_talos_config_template: brings the run-time values of the existing
# TalosConfigTemplate ${TCT_NAME} up to date and changes nothing else in it.
# A pool that keeps a template the chart would now render under another name
# keeps this one: its content came from the values the pool had when it was
# rendered, so it is not rendered again, only read as data and written back
# without passing through the shell.
#
# Reads NS, RELEASE, TCT_NAME, TCT_COPY_NAME, KCP_UID, SVC_IP, COREDNS_IP
# (empty on a pool that brings its own nameservers), TALOS_TOKEN,
# TALOS_CA_B64, K8S_CA_B64, CLUSTER_ID, CLUSTER_SECRET and BOOTSTRAP_TOKEN.
refresh_talos_config_template() {
  # yq reads the values through strenv, from the environment.
  export SVC_IP COREDNS_IP TALOS_TOKEN TALOS_CA_B64 K8S_CA_B64 CLUSTER_ID CLUSTER_SECRET BOOTSTRAP_TOKEN
  restoring=""
  copy_mark=workerclasses.cozystack.io/copy-of
  live="$(kubectl -n "$NS" get talosconfigtemplate "$TCT_NAME" --ignore-not-found -o json)" || return 1
  if [ -z "$live" ]; then
    live="$(kubectl -n "$NS" get talosconfigtemplate "$TCT_COPY_NAME" --ignore-not-found -o json)" || return 1
    if [ -z "$live" ] || [ "$(printf '%s' "$live" | jq --raw-output --arg mark "$copy_mark" '.metadata.annotations[$mark] // ""')" != "$TCT_NAME" ]; then
      echo "TalosConfigTemplate ${TCT_NAME}, which the pool keeps, does not exist: no worker can be created until the pool is rendered anew"
      return 0
    fi
    restoring=yes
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
  if [ -z "$restoring" ] && [ "$(printf '%s\n' "$data" | yq --output-format=json --indent=0 '.')" = "$(printf '%s\n' "$refreshed" | yq --output-format=json --indent=0 '.')" ]; then
    echo "TalosConfigTemplate ${TCT_NAME} kept, its run-time values are current"
    return 0
  fi
  manifest="$(printf '%s' "$live" | jq --arg data "$refreshed" --arg name "$TCT_NAME" --arg release "$RELEASE" --arg uid "$KCP_UID" '{
    apiVersion, kind,
    metadata: {
      name: $name,
      namespace: .metadata.namespace,
      ownerReferences: [{apiVersion: "controlplane.cluster.x-k8s.io/v1alpha1", kind: "KamajiControlPlane", name: $release, uid: $uid, controller: true, blockOwnerDeletion: true}]
    },
    spec: (.spec | .template.spec.data = $data)
  }')"
  # The spec is immutable, so a changed run-time value replaces the object
  # under the same name, as a rendered template is replaced. The live object
  # is the only copy of its content, which no render can make again, so the
  # replacement is first written under ${TCT_COPY_NAME}, and a run that finds
  # the template gone restores it from there. The copy is owned by the
  # KamajiControlPlane like the template: owned by the template, it would go
  # with the delete it is there to outlive. It is a template of the same kind
  # rather than a Secret because RBAC cannot narrow a create to one name, and
  # the Job may create TalosConfigTemplates already. It carries ${copy_mark}
  # naming the template it copies, and an object under the copy's name
  # without that mark is neither restored from nor deleted: the name alone
  # rests on how the chart names templates.
  if [ -n "$restoring" ]; then
    echo "TalosConfigTemplate ${TCT_NAME} does not exist; restoring it from ${TCT_COPY_NAME}"
    printf '%s\n' "$manifest" | kubectl apply --server-side --force-conflicts -f - || return 1
    kubectl delete talosconfigtemplate "$TCT_COPY_NAME" -n "$NS" --ignore-not-found || return 1
  elif ! out="$(printf '%s\n' "$manifest" | kubectl apply --server-side --force-conflicts -f - 2>&1)"; then
    case "$out" in
      *"is immutable"*)
        # A copy an earlier run left is immutable too, and while the template
        # exists it is not needed.
        copy="$(kubectl -n "$NS" get talosconfigtemplate "$TCT_COPY_NAME" --ignore-not-found -o json)" || return 1
        if [ -n "$copy" ]; then
          if [ "$(printf '%s' "$copy" | jq --raw-output --arg mark "$copy_mark" '.metadata.annotations[$mark] // ""')" != "$TCT_NAME" ]; then
            echo "TalosConfigTemplate ${TCT_COPY_NAME} is not a copy of ${TCT_NAME}, so ${TCT_NAME} cannot be replaced safely; both are left as they are" >&2
            return 1
          fi
          kubectl delete talosconfigtemplate "$TCT_COPY_NAME" -n "$NS" --ignore-not-found || return 1
        fi
        printf '%s\n' "$manifest" | jq --arg name "$TCT_COPY_NAME" --arg mark "$copy_mark" --arg of "$TCT_NAME" '.metadata.name = $name | .metadata.annotations[$mark] = $of' | kubectl apply --server-side --force-conflicts -f - || return 1
        kubectl delete talosconfigtemplate "$TCT_NAME" -n "$NS" || return 1
        printf '%s\n' "$manifest" | kubectl apply --server-side --force-conflicts -f - || return 1
        kubectl delete talosconfigtemplate "$TCT_COPY_NAME" -n "$NS" --ignore-not-found || return 1
        ;;
      *)
        printf '%s\n' "$out" >&2
        return 1
        ;;
    esac
  fi
  echo "TalosConfigTemplate ${TCT_NAME} kept, its run-time values replaced"
}
