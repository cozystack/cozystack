#!/usr/bin/env bash

cozy_worker_upgrade_required() {
  [ "${COZY_WORKER_UPGRADE_MODE:-off}" = required ]
}

cozy_worker_upgrade_budget() {
  local reserve=$1 deadline=${COZY_WORKER_UPGRADE_DEADLINE:-}
  case "$deadline" in ''|*[!0-9]*) echo "required upgrade deadline is missing or invalid" >&2; return 2 ;; esac
  if [ "$((deadline - $(date +%s)))" -lt "$reserve" ]; then
    echo "required upgrade has insufficient job headroom (${reserve}s needed); not run" >&2
    return 1
  fi
}

# The reserves below are summed from the lane's copy of kubernetes-latest,
# which the runner writes next to the suite.
COZY_WORKER_UPGRADE_LANE_TEST_FILE=chainsaw-upgrade-test
COZY_WORKER_UPGRADE_SUITE=${COZY_WORKER_UPGRADE_SUITE:-hack/e2e-chainsaw/kubernetes-latest/$COZY_WORKER_UPGRADE_LANE_TEST_FILE.yaml}
COZY_CHAINSAW_CONFIG=${COZY_CHAINSAW_CONFIG:-hack/e2e-chainsaw/.chainsaw.yaml}
_cozy_worker_upgrade_secs='def secs: if test("^[0-9]+s$") then .[:-1] | tonumber elif test("^[0-9]+m$") then .[:-1] | tonumber * 60 elif test("^[0-9]+h$") then .[:-1] | tonumber * 3600 else error("unsupported duration \(.)") end;'

# The lane's copy of the suite; E2E (in-tree) runs what it leaves out on a
# fresh install.
cozy_worker_upgrade_lane_suite() {
  yq 'select(document_index == 0) | .spec.steps[] |= (.try |= map(select((.description // "") | test("^in-tree only:") | not)) | .finally |= map(select((.description // "") | test("^in-tree only:") | not)))' "$1" > "$2"
}

_cozy_worker_upgrade_steps() {
  yq --output-format=json 'select(document_index == 0) | .spec.steps' "$COZY_WORKER_UPGRADE_SUITE"
}

_cozy_worker_upgrade_cleanup() {
  yq --output-format=json '.spec.timeouts.cleanup' "$COZY_CHAINSAW_CONFIG" | jq --exit-status --raw-output "$_cozy_worker_upgrade_secs"'secs'
}

# jq definitions that price one Chainsaw operation. An operation they cannot
# price fails the sum rather than counting as free.
_cozy_worker_upgrade_defs() {
  local apply assert
  apply=$(yq '.spec.timeouts.apply' "$COZY_CHAINSAW_CONFIG") || return 1
  assert=$(yq '.spec.timeouts.assert' "$COZY_CHAINSAW_CONFIG") || return 1
  printf '%s def opsecs: if .script then .script.timeout | secs elif .assert then (.assert.timeout // "%s") | secs elif .apply then (.apply.timeout // "%s") | secs else error("operation without a known ceiling: \(keys)") end; def runs($m): (.script.content // "") | contains($m);' \
    "$_cozy_worker_upgrade_secs" "$assert" "$apply"
}

# The other Tests of the file run in the same chainsaw invocation, in an order
# Chainsaw does not guarantee, so a reserve carries them too.
_cozy_worker_upgrade_other_tests() {
  local cleanup defs
  cleanup=$(_cozy_worker_upgrade_cleanup) || return 1
  defs=$(_cozy_worker_upgrade_defs) || return 1
  yq --output-format=json 'select(document_index > 0 and .kind == "Test")' "$COZY_WORKER_UPGRADE_SUITE" \
    | jq --exit-status --slurp --raw-output --argjson cleanup "$cleanup" "$defs"'
      map([.spec.steps[] | (.try[]?, .finally[]?) | opsecs] | add // 0 | . + $cleanup) | add // 0'
}

# Seconds the operations from the one running <marker> on still need, as
# Chainsaw runs them.
cozy_worker_upgrade_reserve_from() {
  local ops cleanup others defs
  defs=$(_cozy_worker_upgrade_defs) || return 1
  ops=$(_cozy_worker_upgrade_steps | jq --exit-status --raw-output --arg marker "$1" "$defs"'
    . as $steps
    | ([$steps[] | [.try[]? | runs($marker)] | any] | index(true)) as $step
    | if $step == null then error("no operation runs \($marker)") else . end
    | ($steps[$step].try | map(runs($marker)) | index(true)) as $at
    | ([$steps[$step].try[$at:][] | opsecs] | add)
      + ([$steps[$step].finally[]? | opsecs] | add // 0)
      + ([$steps[$step + 1:][] | (.try[]?, .finally[]?) | opsecs] | add // 0)') || return 1
  cleanup=$(_cozy_worker_upgrade_cleanup) || return 1
  others=$(_cozy_worker_upgrade_other_tests) || return 1
  echo $(( ops + cleanup + others ))
}

# The PATH adapter registers native timeout groups, including POSIX sh calls,
# without changing their flags or individual deadlines. It only owns this
# phase's registered groups, not arbitrary sessions or absolute bypasses.
# Both asynchronous launchers need explicit stdin redirection: Bash otherwise
# substitutes /dev/null and a heredoc script can exit successfully without work.
cozy_worker_upgrade_timeout() (
  local duration=$1 rc=0 monitor='' waited=0 scope owner=0 native group pid pass started inherited=''
  shift
  [[ "$duration" =~ ^[1-9][0-9]*s$ ]] || { echo "invalid positive phase bound: $duration" >&2; return 2; }
  unset -f timeout
  native=${_COZY_TIMEOUT_BIN:-$(command -v timeout)}
  [ -x "$native" ] || return 127
  if [ -n "${_COZY_TIMEOUT_SCOPE:-}" ]; then
    scope=$_COZY_TIMEOUT_SCOPE
    [ -n "${_COZY_TIMEOUT_BIN:-}" ] && [ "$native" != "$scope/bin/timeout" ] && [ -x "$scope/bin/timeout" ] \
      && [ -d "$scope/groups" ] && [ "$(cat "$scope/state" 2>/dev/null)" = running ] || return 125
    inherited=" $(cd "$scope/groups" && echo *) "
  else
    scope=$(mktemp --directory) || return 1
    owner=1
  fi
  _cozy_timeout_cleanup() {
    # Stop admission before reading registrations, including children starting
    # while the outer timeout is already terminating its own group.
    if [ "$owner" -eq 1 ]; then rm --force "$scope/state"; fi
    if [ -n "$monitor" ] && [ "$waited" -eq 0 ]; then
      builtin kill -TERM "$monitor" 2>/dev/null || true
    fi
    # A registered launcher can be between admission and setpgid during the
    # first sweep. Its parent group is then stopped; the second catches its
    # completed transition without following unrelated process trees. A nested
    # bound sweeps only the groups registered after it started: an enclosing
    # bound's stdout is held by whatever ran inside this one.
    # Assumes nested bounds run one at a time; concurrent siblings
    # would sweep each other's groups.
    for pass in 1 2; do
      for group in "$scope/groups/"*; do
        [ -f "$group" ] || continue
        pid=${group##*/}
        case "$pid" in ''|*[!0-9]*) continue ;; esac
        [ "$pid" -gt 1 ] || continue
        case "$inherited" in *" $pid "*) continue ;; esac
        builtin kill -KILL -- "-$pid" 2>/dev/null || true
        [ "$pass" -eq 1 ] || rm --force "$group"
      done
    done
    if [ "$owner" -eq 1 ]; then
      rm --force "$scope/state" "$scope/bin/timeout"
      rmdir "$scope/groups" "$scope/bin" "$scope" 2>/dev/null || true
    fi
  }
  trap _cozy_timeout_cleanup EXIT
  trap 'exit 143' TERM
  trap 'exit 130' INT
  if [ "$owner" -eq 1 ]; then
    mkdir --parents "$scope/bin" "$scope/groups" || return 1
    printf '%s\n' running > "$scope/state" || return 1
    cat > "$scope/bin/timeout" <<'SCOPE_TIMEOUT' || return 1
#!/usr/bin/env bash
child=''
_scope_timeout_cleanup() {
  if [ -n "$child" ]; then
    builtin kill -KILL -- "-$child" 2>/dev/null || true
    rm --force "$_COZY_TIMEOUT_SCOPE/groups/$child"
  fi
}
trap _scope_timeout_cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
bash --noprofile --norc -c '
  printf "%s\n" "$$" > "$_COZY_TIMEOUT_SCOPE/groups/$$" || exit 125
  [ "$(cat "$_COZY_TIMEOUT_SCOPE/state" 2>/dev/null)" = running ] || exit 125
  exec "$_COZY_TIMEOUT_BIN" "$@"
' _ "$@" <&0 &
child=$!
wait "$child"
status=$?
exit "$status"
SCOPE_TIMEOUT
    chmod +x "$scope/bin/timeout" || return 1
  fi
  export _COZY_TIMEOUT_BIN="$native" _COZY_TIMEOUT_SCOPE="$scope" PATH="$scope/bin:$PATH"
  started=$SECONDS
  "$scope/bin/timeout" --signal=KILL "$duration" "$@" <&0 &
  monitor=$!
  wait "$monitor" || rc=$?
  waited=1
  # Only this bound running out reads as 124: a child killed before it keeps its
  # own status, and its own timeout before it is an ordinary failure, rc 1
  # ("a child killed before its bound keeps its own status"). SECONDS, not
  # date: tests stand in for date.
  if [ $(( SECONDS - started )) -ge "${duration%s}" ]; then
    [ "$rc" -ne 137 ] || rc=124
  elif [ "$rc" -eq 124 ]; then
    echo "the command timed out on its own before its ${duration} bound" >&2
    rc=1
  fi
  return "$rc"
)

# The passing-path console capture is sized as the last work in its operation,
# and a required upgrade still has to record the preserved workers after it.
cozy_worker_upgrade_decline_green_capture() {
  COZY_GREEN_CAPTURE_RESERVE=$((COZY_OP_CEILING + 1))
}

cozy_worker_upgrade_preflight() {
  local reserve
  reserve=$(cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight) || return 1
  cozy_worker_upgrade_budget "$reserve" || return 1
  bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json >/dev/null || return 1
  [ -f _out/worker-upgrade-baseline/packages/core/installer/Chart.yaml ] || return 1
  COZY_UPGRADE_CONTEXT=$(yq --unwrapScalar '.current-context' "${KUBECONFIG:?}") || return 1
  export COZY_UPGRADE_CONTEXT
  local current expected
  current=$(helm --kube-context "$COZY_UPGRADE_CONTEXT" get values installer --namespace cozy-system --output json) || return 1
  expected=$(bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json) || return 1
  jq --exit-status --argjson expected "$expected" '.cozystackOperator as $actual | $expected.cozystackOperator | to_entries | all(.[]; .value == $actual[.key])' <<< "$current" >/dev/null || return 1
  cozy_worker_upgrade_scenario_valid
}

# The Talos chart default keys the run's candidate moves from the baseline's;
# finalize builds the candidates with hack/worker-upgrade-inputs.sh defaults.
cozy_worker_upgrade_scenario_moves() {
  case "${COZY_WORKER_UPGRADE_SCENARIO:-}" in
    equal) ;;
    moved) echo sysctls ;;
    *) echo "unknown worker upgrade scenario: ${COZY_WORKER_UPGRADE_SCENARIO:-<unset>}" >&2; return 1 ;;
  esac
}

cozy_worker_upgrade_rolls_back() {
  [ "${COZY_WORKER_UPGRADE_SCENARIO:-}" = equal ]
}

# A candidate that moves other defaults than its run asks for would run the
# other run's checks, or a run nobody asked for.
cozy_worker_upgrade_scenario_valid() {
  local want moved
  want=$(cozy_worker_upgrade_scenario_moves) || return 1
  moved=$(cozy_worker_upgrade_talos_defaults_moved) || return 1
  [ "$moved" = "$want" ] || {
    echo "the ${COZY_WORKER_UPGRADE_SCENARIO} run wants its candidate to move the Talos chart defaults [${want//$'\n'/, }] from the baseline's, and it moves [${moved//$'\n'/, }]" >&2
    return 1
  }
}

# The Talos chart default keys that differ between the baseline and the
# candidate, one per line.
cozy_worker_upgrade_talos_defaults_moved() {
  local baseline candidate
  baseline=$(yq --output-format=json --indent=0 '.talos' _out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml) || return 1
  candidate=$(jq --compact-output '.talos' packages/apps/kubernetes-nodes/files/worker-defaults.json) || return 1
  jq --null-input --raw-output --argjson b "$baseline" --argjson c "$candidate" '($b + $c | keys[]) as $k | select($b[$k] != $c[$k]) | $k'
}

cozy_worker_upgrade_compare() {
  local dir=_out/cozyreport/snapshots/worker-upgrade part
  _cozy_worker_upgrade_template_changes "$1" || return 1
  for part in parent custom md0; do
    [ -d "$dir/before/$part" ] || { echo "worker upgrade: no before capture of $part" >&2; return 1; }
    diff --recursive "$dir/before/$part" "$dir/$1/$part" || return 1
  done
}

cozy_worker_upgrade_minor() {
  local baseline candidate minor
  baseline=$(yq --unwrapScalar 'keys | .[]' _out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/files/versions.yaml) || return 1
  candidate=$(yq --unwrapScalar 'keys | .[]' packages/apps/kubernetes-nodes/files/versions.yaml) || return 1
  minor=$(printf '%s\n' "$baseline" | grep --fixed-strings --line-regexp --file=<(printf '%s\n' "$candidate") | sort --version-sort | tail -n 1)
  [ -n "$minor" ] || { echo "baseline and candidate share no Kubernetes minor" >&2; return 1; }
  printf '%s\n' "$minor"
}

# The custom pool stores the baseline chart's whole Talos block, the image
# factory aside when the in-sandbox mirror is up, so its legacy class carries
# the baseline's settings alone and a later change of the chart defaults
# reaches no key of it. v1.8.0 starts an ingress-nginx Pod on every worker,
# whatever its roles, so the kubelet reservations leave room for it beside the
# tenant's Deployments, which land here when this worker is Ready first. They
# still differ from the chart's defaults: a candidate that drops them rolls it.
cozy_worker_upgrade_create_custom() {
  local parent=$1 storage factory version schematic minor talos
  storage=$(cozy_e2e_storage_class) || return 1
  minor=$(cozy_worker_upgrade_minor) || return 1
  local values=_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml
  # yq prints an absent key as the string "null"; it must not reach the pool.
  version=$(yq --exit-status --unwrapScalar '.talos.version | select(tag == "!!str" and . != "")' "$values") || { echo "baseline kubernetes-nodes values have no talos.version" >&2; return 1; }
  schematic=$(yq --exit-status --unwrapScalar '.talos.schematicID | select(tag == "!!str" and . != "")' "$values") || { echo "baseline kubernetes-nodes values have no talos.schematicID" >&2; return 1; }
  factory=$(resolve_talos_image_factory_url) || return 1
  talos=$(yq --output-format=json '.talos' "$values" | jq --compact-output --arg factory "$factory" 'if $factory != "" then .imageFactoryURL = $factory else . end') || return 1
  kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test apply --filename - <<EOF || return 1
apiVersion: apps.cozystack.io/v1alpha1
kind: KubernetesNodes
metadata:
  name: ${parent}-custom
spec:
  cluster: ${parent}
  talos: ${talos}
  version: ${minor}
  instanceType: ""
  minReplicas: 1
  maxReplicas: 1
  diskSize: 20Gi
  storageClass: ${storage}
  resources: {cpu: 1, memory: 4Gi}
  podCpuLimit: 2
  podCpuRequest: 100m
  kernelModules: []
  kubelet:
    systemReservedCpu: 60m
    kubeReservedCpu: 60m
EOF
}

# The tenant API through a LoadBalancer of the lane's own: run_kubernetes_test
# deletes its LB and kubeconfig once it passes. The label lets cozy_cleanup
# reap this one with the others.
cozy_worker_upgrade_tenant() {
  local parent=$1 lb="kubernetes-${1}-upgrade-e2e-lb" ip conf
  COZY_UPGRADE_KC="tenantkubeconfig-${parent}-upgrade"
  kubectl --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test delete service "$lb" --ignore-not-found --wait=true --timeout=60s || return 1
  kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test apply --filename - <<EOF || return 1
apiVersion: v1
kind: Service
metadata:
  name: ${lb}
  labels:
    cozystack-e2e.io/tenant-api-lb: "${parent}"
spec:
  type: LoadBalancer
  selector:
    kamaji.clastix.io/name: kubernetes-${parent}
  ports:
  - name: kube-apiserver
    port: 6443
    targetPort: 6443
EOF
  timeout 90 bash -c 'until [ -n "$(kubectl --request-timeout=20s --context "$1" --namespace tenant-test get service "$2" --output jsonpath="{.status.loadBalancer.ingress[0].ip}" 2>/dev/null)" ]; do sleep 2; done' _ "$COZY_UPGRADE_CONTEXT" "$lb" || return 1
  ip=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get service "$lb" --output jsonpath='{.status.loadBalancer.ingress[0].ip}') || return 1
  conf=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get secret "kubernetes-${parent}-admin-kubeconfig" --output jsonpath='{.data.super-admin\.conf}') || return 1
  [ -n "$conf" ] || { echo "kubernetes-${parent}-admin-kubeconfig holds no super-admin.conf" >&2; return 1; }
  printf '%s' "$conf" | base64 --decode > "$COZY_UPGRADE_KC" || return 1
  # Same trade as run_kubernetes_test: the LB IP is not in the serving
  # certificate, and the suite tests the cluster, not its serving identity.
  yq --inplace ".clusters[0].cluster.server = \"https://${ip}:6443\" | .clusters[0].cluster.\"insecure-skip-tls-verify\" = true | del(.clusters[0].cluster.\"certificate-authority-data\")" "$COZY_UPGRADE_KC" || return 1
  timeout 60 bash -c 'until kubectl --kubeconfig "$1" get --raw /healthz >/dev/null 2>&1; do sleep 2; done' _ "$COZY_UPGRADE_KC" || return 1
  COZY_UPGRADE_TENANT_CONTEXT=$(yq --unwrapScalar '.current-context' "$COZY_UPGRADE_KC") || return 1
  export COZY_UPGRADE_KC COZY_UPGRADE_TENANT_CONTEXT
}

cozy_worker_upgrade_workloads() {
  local parent=$1 machines node pool pools=${*:2}
  pools=${pools:-md0 custom}
  for pool in $pools; do
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machinedeployments.v1beta1.cluster.x-k8s.io "kubernetes-${parent}-${pool}" >/dev/null || return 1
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test wait machinedeployments.v1beta1.cluster.x-k8s.io "kubernetes-${parent}-${pool}" --for=jsonpath='{.status.v1beta2.readyReplicas}'=1 --timeout=5m || return 1
  done
  # Read once both pools are ready: the custom pool may still be converging
  # before, and a Machine replaced during the waits would leave a stale node.
  machines=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machines.v1beta1.cluster.x-k8s.io --selector "cluster.x-k8s.io/cluster-name=kubernetes-${parent}" --output json) || return 1
  [ "$(jq '[.items[] | select(.status.nodeRef.name != null)] | length' <<< "$machines")" -eq 2 ] || return 1
  for pool in $pools; do
    node=$(jq --raw-output --arg md "kubernetes-${parent}-${pool}" '.items[] | select(.metadata.labels["cluster.x-k8s.io/deployment-name"] == $md) | .status.nodeRef.name' <<< "$machines") || return 1
    [ -n "$node" ] && [ "$node" != null ] || return 1
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" get node "$node" >/dev/null || return 1
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" wait node "$node" --for condition=Ready --timeout=3m || return 1
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" apply --filename - <<EOF || return 1
apiVersion: v1
kind: Pod
metadata:
  name: worker-upgrade-${pool}
  namespace: default
spec:
  nodeSelector:
    kubernetes.io/hostname: ${node}
  containers:
  - name: nginx
    image: nginx:1.31.3-alpine@sha256:4a73073bd557c65b759505da037898b61f1be6cbcc3c2c3aeac22d2a470c1752
    readinessProbe:
      httpGet: {path: /, port: 80}
      periodSeconds: 2
EOF
    kubectl --request-timeout=20s --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" --namespace default wait pod "worker-upgrade-${pool}" --for condition=Ready --timeout=2m || return 1
    local assigned
    assigned=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" --namespace default get pod "worker-upgrade-${pool}" --output 'jsonpath={.spec.nodeName}') || return 1
    [ "$assigned" = "$node" ] || { echo "upgrade workload for $pool did not schedule on its worker" >&2; return 1; }
  done
}

# A snapshot read waits no longer than what is left of the snapshot's ceiling.
_cozy_worker_upgrade_snapshot_read_secs() {
  local left=$(( $1 - $(date +%s) ))
  if [ "$left" -le 0 ]; then
    echo "worker upgrade snapshot: ran out of its ${_cozy_worker_upgrade_snapshot_secs}s ceiling" >&2
    return 1
  fi
  [ "$left" -le 20 ] || left=20
  echo "$left"
}

# The template labels and annotations the comparison leaves out, written into
# the sample's observations as the keys that differ from the capture before the
# upgrade, so a change to them is reported rather than silent.
_cozy_worker_upgrade_template_changes() {
  local dir=_out/cozyreport/snapshots/worker-upgrade pool kind changes
  changes=$dir/$1-observations/template-metadata-changed.txt
  : > "$changes" || return 1
  for pool in md0 custom; do
    for kind in machinedeployments machinesets; do
      jq --raw-output --arg pool "$pool" --arg kind "$kind" --slurpfile was "$dir/before-observations/$pool-$kind-template-metadata.json" '
        def shown($from; $key): if $from | has($key) then $from[$key] | tojson else "absent" end;
        . as $now | $was[0] as $was
        | ("labels", "annotations") as $field
        | ($was[$field] + $now[$field] | keys[]) as $key
        | select($was[$field][$key] != $now[$field][$key])
        | "\($pool) \($kind) \($field) \($key): \(shown($was[$field]; $key)) -> \(shown($now[$field]; $key))"' \
        "$dir/$1-observations/$pool-$kind-template-metadata.json" >> "$changes" || return 1
    done
  done
  if [ -s "$changes" ]; then
    echo "worker upgrade: template labels and annotations left out of the comparison changed since the upgrade began:" >&2
    cat "$changes" >&2
  fi
}

# cozy_worker_upgrade_snapshot PARENT OUTPUT [before]. The capture before the
# upgrade also requires classless pools, or the run would migrate nothing.
cozy_worker_upgrade_snapshot() (
  set -euo pipefail
  local parent=$1 output=$2 phase=${3:-} kind object name template hash nodes node read
  local deadline=$(( $(date +%s) + _cozy_worker_upgrade_snapshot_secs ))
  mkdir --parents "$output/parent" "$output/md0" "$output/custom" "$output-observations" || exit 1
  local selector="cluster.x-k8s.io/deployment-name in (kubernetes-${parent}-md0,kubernetes-${parent}-custom)"
  for kind in machinedeployments machinesets machines virtualmachines virtualmachineinstances; do
    local list_resource=$kind spec=.spec
    case "$kind" in machinedeployments|machinesets|machines) list_resource="${kind}.v1beta1.cluster.x-k8s.io" ;; esac
    # Cluster API copies template labels and annotations into the MachineSets
    # and Machines in place and never replaces a worker for them
    # (MachineTemplateDeepCopyRolloutFields, https://github.com/kubernetes-sigs/cluster-api/blob/v1.14.4/core/reconcilers/machinedeployment/mdutil/util.go#L416-L425),
    # so these two are left out and the rest of the spec is compared.
    case "$kind" in machinedeployments|machinesets) spec='.spec | del(.template.metadata.labels, .template.metadata.annotations)' ;; esac
    if [ "$kind" = machinedeployments ]; then
      # The deployment-name label is on the MachineDeployment's selector and
      # template, not on the object, so it is picked by name.
      read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
      object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get "$list_resource" --output json) || exit 1
      object=$(jq --arg default "kubernetes-${parent}-md0" --arg custom "kubernetes-${parent}-custom" '.items |= map(select(.metadata.name == $default or .metadata.name == $custom))' <<< "$object") || exit 1
    elif [ "$kind" = virtualmachines ]; then
      read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
      object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get "$list_resource" --output json) || exit 1
      object=$(jq --arg default "kubernetes-${parent}-md0" --arg custom "kubernetes-${parent}-custom" '.items |= map(select(.spec.template.metadata.labels["cluster.x-k8s.io/deployment-name"] as $name | $name == $default or $name == $custom))' <<< "$object") || exit 1
    else
      read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
      object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get "$list_resource" --selector "$selector" --output json) || exit 1
    fi
    jq --exit-status '.items | length == 2' <<< "$object" >/dev/null || {
      echo "worker upgrade snapshot: want the md0 and custom $kind, found $(jq '.items | length' <<< "$object")" >&2
      exit 1
    }
    local ready_filter
    case "$kind" in
      machines|virtualmachineinstances) ready_filter='all(.items[]; .status.phase == "Running")' ;;
      virtualmachines) ready_filter='all(.items[]; any(.status.conditions[]?; .type == "Ready" and .status == "True"))' ;;
      machinedeployments|machinesets) ready_filter='all(.items[]; .status.v1beta2.readyReplicas == 1)' ;;
    esac
    if ! jq --exit-status "$ready_filter" <<< "$object" >/dev/null; then
      echo "worker upgrade snapshot: $kind are not ready" >&2
      jq '[.items[] | {name:.metadata.name,phase:.status.phase,readyReplicas:.status.v1beta2.readyReplicas,ready:[.status.conditions[]? | select(.type == "Ready") | .status]}]' <<< "$object" >&2
      exit 1
    fi
    local pool part
    for pool in md0 custom; do
      # A MachineDeployment is the pool by name, the rest by the label CAPI
      # carries from it, on the object or on the VM's template.
      part=$(jq --arg md "kubernetes-${parent}-${pool}" '.items |= map(select(.metadata.name == $md or (.metadata.labels["cluster.x-k8s.io/deployment-name"] // .spec.template.metadata.labels["cluster.x-k8s.io/deployment-name"]) == $md))' <<< "$object") || exit 1
      jq --exit-status '.items | length == 1' <<< "$part" >/dev/null || { echo "worker upgrade snapshot: want one $pool $kind" >&2; exit 1; }
      # A rollout creates a MachineSet of the next revision.
      jq --sort-keys '[.items[] | {kind, name:.metadata.name, uid:.metadata.uid, revision:.metadata.annotations["machinedeployment.clusters.x-k8s.io/revision"], providerID:.spec.providerID, nodeRef:.status.nodeRef}]' <<< "$part" > "$output/$pool/$kind.json" || exit 1
      hash=$(jq --sort-keys "[.items[] | {name:.metadata.name,spec:($spec)}]" <<< "$part" | sha256sum) || exit 1
      printf '%s\n' "${hash%% *}" > "$output/$pool/$kind-spec.sha256" || exit 1
      case "$kind" in
        machinedeployments|machinesets)
          jq '.items[0].spec.template.metadata | {labels:(.labels // {}), annotations:(.annotations // {})}' <<< "$part" > "$output-observations/$pool-$kind-template-metadata.json" || exit 1 ;;
      esac
    done
  done
  for name in "$parent" "${parent}-md0" "${parent}-custom"; do
    local dir=$output/${name#"$parent"-}
    [ "$name" != "$parent" ] || dir=$output/parent
    kind=kubernetesnodeses.apps.cozystack.io
    [ "$name" != "$parent" ] || kind=kuberneteses.apps.cozystack.io
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get "$kind" "$name" --output json) || exit 1
    if [ "$phase" = before ] && ! jq --exit-status '.spec | has("workerClassName") | not' <<< "$object" >/dev/null; then
      echo "worker upgrade snapshot: $name already has a WorkerClass before the upgrade, so the run would migrate nothing" >&2
      exit 1
    fi
    hash=$(jq --sort-keys '.spec' <<< "$object" | sha256sum) || exit 1
    # GET defaults may disappear without changing stored Helm values or workers.
    printf '%s\n' "${hash%% *}" > "$output-observations/application-$name.sha256" || exit 1
    jq --sort-keys '{uid:.metadata.uid}' <<< "$object" > "$dir/application.json" || exit 1
    local hr="kubernetes-nodes-$name"
    [ "$name" != "$parent" ] || hr="kubernetes-$parent"
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --output json) || exit 1
    jq --exit-status 'any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<< "$object" >/dev/null || exit 1
    if [ "$name" = "$parent" ]; then
      hash=$(jq --sort-keys '.spec.values' <<< "$object" | sha256sum) || exit 1
      jq --sort-keys --arg hash "${hash%% *}" '{uid:.metadata.uid,valuesSHA256:$hash}' <<< "$object" > "$dir/release.json" || exit 1
    else
      jq --sort-keys '{uid:.metadata.uid}' <<< "$object" > "$dir/release.json" || exit 1
    fi
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    COZY_DIAG_READ_TIMEOUT=$(( read > 3 ? (read - 2) / 2 : 1 )) COZY_DIAG_READ_GRACE=1 cozy_guard_helmrelease tenant-test "$hr" required || exit 1
  done
  for name in md0 custom; do
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machinedeployments.v1beta1.cluster.x-k8s.io "kubernetes-$parent-$name" --output json) || exit 1
    for kind in bootstrap infrastructure; do
      if [ "$kind" = bootstrap ]; then
        template=$(jq --raw-output '.spec.template.spec.bootstrap.configRef.name' <<< "$object") || exit 1
        local resource=talosconfigtemplates.bootstrap.cluster.x-k8s.io
      else
        template=$(jq --raw-output '.spec.template.spec.infrastructureRef.name' <<< "$object") || exit 1
        local resource=kubevirtmachinetemplates.infrastructure.cluster.x-k8s.io
      fi
      local raw uid
      read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
      raw=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get "$resource" "$template" --output json) || exit 1
      uid=$(jq --raw-output '.metadata.uid' <<< "$raw") || exit 1
      # CABPT v0.7.0 returns an unset hostname as {}, and v0.6 leaves it out.
      hash=$(jq --sort-keys '.spec | del(.template.spec.hostname | select(. == {}))' <<< "$raw" | sha256sum) || exit 1
      printf '%s %s %s\n' "$template" "$uid" "${hash%% *}" > "$output/$name/$kind.sha256" || exit 1
    done
  done
  read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
  nodes=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machines.v1beta1.cluster.x-k8s.io --selector "$selector" --output json) || exit 1
  for name in md0 custom; do
    node=$(jq --raw-output --arg md "kubernetes-${parent}-${name}" '.items[] | select(.metadata.labels["cluster.x-k8s.io/deployment-name"] == $md) | .status.nodeRef.name' <<< "$nodes") || exit 1
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" get node "$node" --output json) || exit 1
    jq --exit-status 'any(.status.conditions[]; .type == "Ready" and .status == "True") and (.spec.providerID | test("^kubevirt://.+"))' <<< "$object" >/dev/null || exit 1
    jq --sort-keys '{name:.metadata.name,uid:.metadata.uid,providerID:.spec.providerID}' <<< "$object" > "$output/$name/node.json" || exit 1
    read=$(_cozy_worker_upgrade_snapshot_read_secs "$deadline") || exit 1
    object=$(kubectl --request-timeout="${read}s" --context "$COZY_UPGRADE_TENANT_CONTEXT" --kubeconfig "$COZY_UPGRADE_KC" --namespace default get pod "worker-upgrade-$name" --output json) || exit 1
    jq --exit-status 'any(.status.conditions[]; .type == "Ready" and .status == "True") and (.spec.nodeName != null)' <<< "$object" >/dev/null || exit 1
    jq --sort-keys '{uid:.metadata.uid,nodeName:.spec.nodeName}' <<< "$object" > "$output/$name/workload.json" || exit 1
  done
)

cozy_worker_upgrade_before() {
  local parent=$1
  cozy_worker_upgrade_tenant "$parent" || return 1
  cozy_worker_upgrade_workloads "$parent" || return 1
  cozy_worker_upgrade_snapshot "$parent" _out/cozyreport/snapshots/worker-upgrade/before before || return 1
  local hr object version values='{}'
  : > _out/worker-upgrade-release-revisions.jsonl
  for hr in "kubernetes-$parent" "kubernetes-nodes-$parent-md0" "kubernetes-nodes-$parent-custom"; do
    object=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --output json) || return 1
    version=$(jq --exit-status --raw-output '.status.history | map(.version) | max | select(type == "number" and . > 0)' <<< "$object") || return 1
    jq --null-input --compact-output --arg name "$hr" --argjson version "$version" '{name:$name,version:$version}' >> _out/worker-upgrade-release-revisions.jsonl || return 1
    case "$hr" in kubernetes-nodes-*) values=$(jq --compact-output --arg pool "${hr##*-}" --argjson hr "$object" '. + {($pool): $hr.spec.values}' <<< "$values") || return 1 ;; esac
  done
  printf '%s\n' "$values" > _out/worker-upgrade-values-before.json || return 1
  cp _out/worker-upgrade-release-revisions.jsonl _out/cozyreport/snapshots/worker-upgrade/actions-before.jsonl || return 1
  cozy_worker_upgrade_platform_before "$COZY_UPGRADE_CONTEXT" || return 1
  cozy_worker_upgrade_platform_history_before "$COZY_UPGRADE_CONTEXT" || return 1
  date +%s > _out/worker-upgrade-before-epoch
}

cozy_worker_upgrade_release_current() {
  jq --exit-status --argjson before "$1" '.status.observedGeneration == .metadata.generation and any(.status.conditions[]?; .type == "Ready" and .status == "True") and ([.status.history[]? | select(.status == "deployed") | .version] | max >= $before)' >/dev/null
}

# Match source-watcher's source-state hash, not the output chart digest:
# https://github.com/fluxcd/source-watcher/blob/789dbb933ea43fc12f55d0a05e13e23f3feac5f6/api/v1beta1/observed_source.go
# source-watcher does not set a controller ownerReference. Its sourceRef and
# generator UID label carry output provenance instead.
cozy_worker_upgrade_artifacts_current() {
  local list source observed repository hashes='{}'
  list=$(cat) || return 1
  [ -n "$1" ] || return 1
  for repository in cozystack-platform cozystack-packages; do
    if source=$(jq --exit-status --raw-output --arg revision "$1" --arg repository "$repository" '
      [.items[] | select(.kind == "OCIRepository" and .metadata.namespace == "cozy-system" and .metadata.name == $repository)]
      | select(length == 1) | .[0]
      | select(.status.observedGeneration == .metadata.generation and any(.status.conditions[]?; .type == "Ready" and .status == "True"))
      | .status.artifact | select(.revision | endswith($revision))
      | select((.digest | type == "string" and length > 0) and (.url | type == "string" and length > 0))
      | "\($repository)=[digest=\(.digest),revision=\(.revision),url=\(.url)]"' <<< "$list"); then
      observed=$(printf '%s' "$source" | sha256sum) || return 1
      hashes=$(jq --compact-output --arg repository "$repository" --arg observed "sha256:${observed%% *}" '. + {($repository):$observed}' <<< "$hashes") || return 1
    fi
  done
  jq --exit-status --argjson hashes "$hashes" --argjson refs "$2" '
    def one: if length == 1 then .[0] else null end;
    .items as $items
    | all($refs[];
      . as $ref
      | ([$items[] | select(.kind == "ExternalArtifact" and .metadata.namespace == $ref.namespace and .metadata.name == $ref.name)] | one) as $ea
      | $ea.spec.sourceRef as $producer
      | ([$items[] | select(.kind == "ArtifactGenerator" and .metadata.namespace == $producer.namespace and .metadata.name == $producer.name)] | one) as $ag
      | ($ag.spec.sources[0].name // "") as $repository
      | $ag != null and $ea != null and ($ag.metadata.uid | type == "string" and length > 0)
        and $producer.apiVersion == "source.extensions.fluxcd.io/v1beta1" and $producer.kind == "ArtifactGenerator" and $producer.namespace == $ref.namespace
        and $ea.metadata.labels["source.extensions.fluxcd.io/generator"] == $ag.metadata.uid
        and ($ref.producer == null or $producer.name == $ref.producer)
        and ($ref.source == null or $repository == $ref.source)
        and $ag.spec.sources == [{alias:$repository,kind:"OCIRepository",name:$repository,namespace:"cozy-system"}]
        and ($hashes[$repository] | type == "string") and $ag.status.observedSourcesDigest == $hashes[$repository]
        and any($ag.status.conditions[]?; .type == "Ready" and .status == "True" and .observedGeneration == $ag.metadata.generation)
        and ($ea.status.artifact.digest | type == "string" and length > 0)
        and any($ag.status.inventory[]?; .name == $ref.name and .namespace == $ref.namespace and .digest == $ea.status.artifact.digest))' <<< "$list" >/dev/null
}

cozy_worker_upgrade_app_artifacts_current() {
  cozy_worker_upgrade_artifacts_current "$1" '[
    {"name":"cozystack-kubernetes-application-kubevirt-kubernetes","namespace":"cozy-system","producer":"cozystack.kubernetes-application","source":"cozystack-packages"},
    {"name":"cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes","namespace":"cozy-system","producer":"cozystack.kubernetes-nodes-application","source":"cozystack-packages"}]'
}

# A stale Ready=True from the baseline satisfies `kubectl wait`, so a release
# counts only once it reconciled the artifact its source holds now. For a
# digest-bearing source helm-controller strips a semantic-version tag, but
# retains a non-semver revision token in lastAttemptedRevisionDigest. A
# HelmChart's version lands in lastAttemptedRevision. Suspended releases never
# reconcile. Tag classification follows helm-controller v1.5.0 and its
# Masterminds/semver v3.4.0 NewVersion parser with coercion enabled.
cozy_worker_upgrade_unconverged() {
  jq --raw-output '
    def uint64:
      sub("^0+"; "") | if . == "" then "0" else . end
      | length < 20 or (length == 20 and . <= "18446744073709551615");
    def semver_tag:
      ((gsub("_"; "+") | try capture("^v?(?<major>[0-9]+)(?:\\.(?<minor>[0-9]+))?(?:\\.(?<patch>[0-9]+))?(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$") catch null) // null) as $version
      | $version != null and ([$version.major, $version.minor // "0", $version.patch // "0"] | all(.[]; uint64));
    def digest:
      if contains(":") then
        if contains("@") and (split("@")[0] | semver_tag) then split("@")[1] else . end
      else null end;
    (.items | map(select(.kind != "HelmRelease") | {key: "\(.kind)/\(.metadata.namespace)/\(.metadata.name)", value: .status.artifact.revision}) | from_entries) as $sources
    | [.items[] | select(.kind == "HelmRelease" and .spec.suspend != true)
      | .metadata.namespace as $ns
      | (if .spec.chartRef then "\(.spec.chartRef.kind)/\(.spec.chartRef.namespace // $ns)/\(.spec.chartRef.name)" else "HelmChart/\(.status.helmChart // "")" end) as $key
      | $sources[$key] as $revision
      | select($revision == null
          or .status.observedGeneration != .metadata.generation
          or (any(.status.conditions[]?; .type == "Ready" and .status == "True") | not)
          or (if ($key | startswith("HelmChart/")) then .status.lastAttemptedRevision != ($revision | split("@")[0])
              else .status.lastAttemptedRevisionDigest != ($revision | digest) end))
      | "\($ns)/\(.metadata.name)"] | sort[]'
}

# Ceilings of the stages cozy_worker_upgrade_apply runs, in seconds. The
# operation's bound is their sum, and the test "the upgrade stages wait only on
# the ceilings the bound sums" holds the stages to them. The tenant ceiling
# prices the waits inside cozy_worker_upgrade_tenant, which "the tenant
# connection waits the bound prices" pins. The convergence ceiling is an
# estimate: the platform converged in about 11 minutes on one run of this lane.
_cozy_worker_upgrade_installer_secs=120
_cozy_worker_upgrade_operator_secs=300
_cozy_worker_upgrade_sources_secs=360
_cozy_worker_upgrade_converge_secs=900
_cozy_worker_upgrade_releases_secs=300
_cozy_worker_upgrade_migration_secs=300
_cozy_worker_upgrade_tenant_secs=270
_cozy_worker_upgrade_stable_gap_secs=30
_cozy_worker_upgrade_snapshot_secs=60

cozy_worker_upgrade_apply_bound() {
  echo $(( _cozy_worker_upgrade_installer_secs + _cozy_worker_upgrade_operator_secs + _cozy_worker_upgrade_sources_secs + _cozy_worker_upgrade_converge_secs + _cozy_worker_upgrade_releases_secs + _cozy_worker_upgrade_migration_secs + _cozy_worker_upgrade_tenant_secs + _cozy_worker_upgrade_stable_gap_secs + 3 * _cozy_worker_upgrade_snapshot_secs ))
}

# Ceilings of the rollback's own stages, in seconds; its bound also counts the
# upgrade stages it calls, once per call. The restore ceiling covers the
# restore tool's per-pool timeout (poolTimeout in cmd/workerclass-restore) for
# the lane's pools.
_cozy_worker_rollback_restore_secs=300
_cozy_worker_rollback_restored_secs=300
_cozy_worker_rollback_refusal_secs=20
_cozy_worker_rollback_package_secs=120
_cozy_worker_rollback_pool_secs=300

cozy_worker_upgrade_rollback_bound() {
  echo $(( _cozy_worker_rollback_restore_secs + _cozy_worker_rollback_restored_secs + _cozy_worker_upgrade_installer_secs + _cozy_worker_upgrade_operator_secs + _cozy_worker_upgrade_sources_secs + _cozy_worker_upgrade_converge_secs + 2 * _cozy_worker_upgrade_tenant_secs + _cozy_worker_rollback_refusal_secs + _cozy_worker_rollback_package_secs + _cozy_worker_rollback_pool_secs + 3 * _cozy_worker_upgrade_snapshot_secs ))
}

# Stalled is terminal: Flux does not retry the release, so waiting out a
# deadline only delays the failure.
cozy_worker_upgrade_stalled() {
  jq --raw-output '(.items // [.])[] | select(.kind == "HelmRelease" and .spec.suspend != true) | . as $hr | .status.conditions[]? | select(.type == "Stalled" and .status == "True") | "HelmRelease \($hr.metadata.namespace)/\($hr.metadata.name) stalled while applying generation \($hr.metadata.generation // "<unknown>"): \(.reason // ""): \(.message // "")"'
}

# cozy_worker_upgrade_platform_converged CONTEXT DIGEST [LEFT_OUT]. LEFT_OUT
# is a JSON list of namespace/name of HelmReleases not judged.
cozy_worker_upgrade_platform_converged() {
  local context=$1 candidate=${2:-} left_out=${3:-[]} list pending stalled settled refs deadline=$(( $(date +%s) + _cozy_worker_upgrade_converge_secs ))
  while :; do
    list=$(kubectl --request-timeout=20s --context "$context" get helmreleases,externalartifacts,ocirepositories,helmcharts,artifactgenerators --all-namespaces --output json) || return 1
    list=$(jq --argjson out "$left_out" '.items |= map(select(.kind != "HelmRelease" or ("\(.metadata.namespace)/\(.metadata.name)" as $key | $out | index($key) | not)))' <<< "$list") || return 1
    stalled=$(cozy_worker_upgrade_stalled <<< "$list") || return 1
    [ -z "$stalled" ] || { printf '%s\n' "$stalled" >&2; return 1; }
    settled=$(cozy_worker_upgrade_settled_failures <<< "$list") || return 1
    [ -z "$settled" ] || { printf '%s\n' "$settled" >&2; return 1; }
    refs=$(jq --compact-output '[.items[] | select(.kind == "HelmRelease" and .spec.suspend != true and .spec.chartRef.kind == "ExternalArtifact") | {name:.spec.chartRef.name,namespace:(.spec.chartRef.namespace // .metadata.namespace)}] | unique' <<< "$list") || return 1
    if cozy_worker_upgrade_artifacts_current "$candidate" "$refs" <<< "$list"; then
      pending=$(cozy_worker_upgrade_unconverged <<< "$list") || return 1
    else
      pending="platform artifact producers have not consumed the candidate bundle"
    fi
    if [ -z "$pending" ]; then
      cozy_worker_upgrade_platform_histories <<< "$list"
      return
    fi
    [ "$(date +%s)" -lt "$deadline" ] || { printf 'HelmReleases not reconciled against their current source artifact:\n%s\n' "$pending" >&2; return 1; }
    sleep 5
  done
}

# A release that failed an action and recovered under RetryOnFailure is current
# and Ready; only its history shows the failure. Actions older than the upgrade
# belong to the baseline and are not judged.
cozy_worker_upgrade_platform_histories() {
  local found
  found=$(jq --raw-output --slurpfile before _out/worker-upgrade-platform-history-before.json '
    .items[] | select(.kind == "HelmRelease" and .spec.suspend != true)
    | "\(.metadata.namespace)/\(.metadata.name)" as $key
    | ($before[0][$key] // []) as $known
    | [.status.history[]? | select((.digest as $d | $known | index($d) | not) and (.status == "failed" or .status == "uninstalled"))] as $bad
    | select($bad | length > 0)
    | "\(if .spec.install.strategy.name == "RetryOnFailure" then "FAIL" else "NOTE" end) HelmRelease \($key) (install strategy \(.spec.install.strategy.name // "<unset>")) recorded \($bad | map("v\(.version) \(.status)") | join(", ")) after the upgrade began"') || return 1
  [ -z "$found" ] || printf '%s\n' "$found" >&2
  ! grep --quiet '^FAIL ' <<< "$found"
}

# The part of the history verdict that cannot change any more: a failed or
# uninstalled action with a later one above it. One still at the head of the
# history may be a first install that a retry rewrites to superseded.
cozy_worker_upgrade_settled_failures() {
  jq --raw-output --slurpfile before _out/worker-upgrade-platform-history-before.json '
    .items[] | select(.kind == "HelmRelease" and .spec.suspend != true and .spec.install.strategy.name == "RetryOnFailure")
    | "\(.metadata.namespace)/\(.metadata.name)" as $key
    | ($before[0][$key] // []) as $known
    | [(.status.history // [])[1:][] | select((.digest as $d | $known | index($d) | not) and (.status == "failed" or .status == "uninstalled"))] as $bad
    | select($bad | length > 0)
    | "FAIL HelmRelease \($key) (install strategy RetryOnFailure) recorded \($bad | map("v\(.version) \(.status)") | join(", ")) after the upgrade began"'
}

cozy_worker_upgrade_releases_ready() {
  local parent=$1 hr previous object stalled deadline=$(( $(date +%s) + _cozy_worker_upgrade_releases_secs ))
  : > _out/cozyreport/snapshots/worker-upgrade/actions-after.jsonl
  for hr in "kubernetes-$parent" "kubernetes-nodes-$parent-md0" "kubernetes-nodes-$parent-custom"; do
    previous=$(jq --slurp --exit-status --raw-output --arg name "$hr" '[.[] | select(.name == $name)] | select(length == 1) | .[0].version' _out/worker-upgrade-release-revisions.jsonl) || return 1
    while :; do
      object=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --output json) || return 1
      stalled=$(cozy_worker_upgrade_stalled <<< "$object") || return 1
      [ -z "$stalled" ] || { printf '%s\n' "$stalled" >&2; return 1; }
      cozy_guard_helmrelease tenant-test "$hr" required || return 1
      if cozy_worker_upgrade_release_current "$previous" <<< "$object"; then
        jq --compact-output --sort-keys '{name:.metadata.name,lastAttemptedRevision:.status.lastAttemptedRevision,history:[.status.history[] | {version,status,chartVersion}]}' <<< "$object" >> _out/cozyreport/snapshots/worker-upgrade/actions-after.jsonl || return 1
        break
      fi
      [ "$(date +%s)" -lt "$deadline" ] || { echo "HelmRelease $hr has not completed an upgrade after baseline revision $previous" >&2; return 1; }
      sleep 2
    done
  done
}

# cozy_worker_upgrade_roots_valid BEFORE_JSON < ROOTS_JSON. Without the
# snapshot taken before the upgrade the roots are no record.
cozy_worker_upgrade_roots_valid() {
  jq --exit-status --slurpfile before "$1" '($before[0] | if type == "array" then . else error("snapshot is not a list") end) as $old | type == "array" and all(.[]; .uid | type == "string" and length > 0) and ([.[].uid] | unique | length) == length' >/dev/null
}

cozy_worker_upgrade_platform_workloads() {
  local list
  list=$(kubectl --request-timeout=20s --context "$1" get deployments,statefulsets,daemonsets --all-namespaces --output json) || return 1
  jq --exit-status '[.items[] | select(.metadata.namespace | startswith("cozy-")) | {kind, name:.metadata.name, namespace:.metadata.namespace, uid:.metadata.uid}]' <<< "$list"
}

cozy_worker_upgrade_platform_before() {
  cozy_worker_upgrade_platform_workloads "$1" > _out/worker-upgrade-platform-before.json
}

# The Helm actions every platform release had before the upgrade, by Snapshot
# digest, so the history check judges only actions the candidate caused.
# Versions cannot mark the boundary: a reinstall clears the history and starts
# again from version 1.
cozy_worker_upgrade_platform_history_before() {
  local list
  list=$(kubectl --request-timeout=20s --context "$1" get helmreleases --all-namespaces --output json) || return 1
  jq --exit-status '[.items[] | {key:"\(.metadata.namespace)/\(.metadata.name)", value:[.status.history[]?.digest | select(. != null)]}] | from_entries' <<< "$list" > _out/worker-upgrade-platform-history-before.json
}

# The baseline is pinned while main moves, so the upgrade creates platform
# workloads this lane is not about; they are the installation's, not the
# suite's.
cozy_worker_upgrade_platform_roots() {
  local after roots recorded=_out/cozyreport/snapshots/worker-upgrade/platform-roots.json
  after=$(cozy_worker_upgrade_platform_workloads "$1") || return 1
  roots=$(jq --exit-status --slurpfile before _out/worker-upgrade-platform-before.json '($before[0] | map(.uid)) as $old | map(select(.uid as $uid | $old | index($uid) | not))' <<< "$after") || return 1
  if [ -f "$recorded" ]; then
    roots=$(jq --exit-status --slurpfile recorded "$recorded" '$recorded[0] + . | unique_by(.uid)' <<< "$roots") || return 1
  fi
  cozy_worker_upgrade_roots_valid _out/worker-upgrade-platform-before.json <<< "$roots" || {
    printf 'the platform workloads the run created are not a valid record:\n%s\n' "$roots" >&2
    return 1
  }
  printf '%s\n' "$roots" > "$recorded"
}

cozy_worker_upgrade_candidate_ready() {
  local context=$1 digest=$2 deadline=$(( $(date +%s) + _cozy_worker_upgrade_sources_secs )) source object
  for source in cozystack-platform cozystack-packages; do
    while :; do
      object=$(kubectl --request-timeout=20s --context "$context" --namespace cozy-system get ocirepository "$source" --output json) || return 1
      if jq --exit-status --arg digest "$digest" '.status.observedGeneration == .metadata.generation and (.status.artifact.revision | endswith($digest)) and any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<< "$object" >/dev/null; then
        break
      fi
      [ "$(date +%s)" -lt "$deadline" ] || { echo "candidate source $source did not converge" >&2; return 1; }
      sleep 2
    done
  done
  while :; do
    object=$(kubectl --request-timeout=20s --context "$context" get ocirepositories,artifactgenerators,externalartifacts --all-namespaces --output json) || return 1
    if cozy_worker_upgrade_app_artifacts_current "$digest" <<< "$object"; then break; fi
    [ "$(date +%s)" -lt "$deadline" ] || { echo "candidate app artifacts did not converge" >&2; return 1; }
    sleep 2
  done
}

# The Job of the pool chart's post-upgrade hook: the release name with the
# hook's suffix, cut to 63 characters as the chart cuts it.
cozy_worker_upgrade_hook_job() {
  local name
  name=$(printf '%s-workerclass-migration' "$1" | cut --characters=1-63) || return 1
  printf '%s\n' "${name%-}"
}

# cozy_worker_upgrade_classes_valid MOVED TALOS_VERSION SCHEMATIC < REPORT,
# where REPORT is what cozy_worker_upgrade_migrated writes to migration.json.
# md0 stores no OS setting, so it lands on talos or, when the chart defaults
# moved, stays without a class; the custom pool stores Talos settings talos
# does not carry, so it lands on a legacy class.
cozy_worker_upgrade_classes_valid() {
  local report found
  report=$(cat) || return 1
  # jq reads no document from empty input and reports nothing wrong.
  [ -n "$report" ] || { echo "no migration report to judge" >&2; return 1; }
  found=$(jq --raw-output --arg moved "$1" --arg version "$2" --arg schematic "$3" '
    . as $r
    | ([$r.classes[] | select(.metadata.name == $r.custom.class)] | first) as $legacy
    | (if $moved != "" then
        (if $r.md0.class != null then "md0 is on \($r.md0.class), want no class while the moved chart defaults hold its templates" else empty end),
        (if $r.md0.held == null then "md0 records no held templates although the chart defaults moved; its hook said: \($r.md0.hook)" else empty end),
        (if ($r.md0.hook // "" | contains("references other templates than the chart renders now")) | not then "md0 was not left for its held templates; its hook said: \($r.md0.hook)" else empty end)
      elif $r.md0.class != "talos" then "md0 is on \($r.md0.class // "no class"), not the platform class talos; its hook said: \($r.md0.hook)"
      else empty end),
      (if ($r.custom.class // "" | test("^legacy-[0-9a-f]{40}$")) | not then "the custom pool is on \($r.custom.class // "no class"), not a legacy class; its hook said: \($r.custom.hook)" else empty end),
      (if $r.custom.class != null and $legacy == null then "the custom pool class \($r.custom.class) does not exist" else empty end),
      (if $legacy != null and ($legacy.spec.bootstrapProvider != "talos" or $legacy.spec.bootstrapConfig.version != $version or $legacy.spec.bootstrapConfig.schematicID != $schematic or $legacy.spec.bootstrapConfig.kernelModules != [] or $legacy.spec.infrastructureProvider != "kubevirt") then "class \($legacy.metadata.name) does not carry the custom pool settings: \($legacy.spec | tojson)" else empty end),
      ($r | to_entries[] | select(.key != "classes") | .key as $pool | .value
        | (if .recorded != .class then "pool \($pool) is on \(.class // "no class"), its MachineDeployment records \(.recorded // "none")" else empty end),
          (if .class != null and .held != null then "pool \($pool) is on \(.class) with held templates: \(.held)" else empty end),
          (if .changed != [] then "pool \($pool) changed values besides its class and OS keys: \(.changed | join(", "))" else empty end))' <<< "$report") || return 1
  [ -z "$found" ] || { printf '%s\n' "$found" >&2; return 1; }
}

# cozy_worker_upgrade_migrated PARENT MOVED. The hook succeeds whatever it
# finds, so its Job completing proves nothing; the judgement after the wait
# names what it did.
cozy_worker_upgrade_migrated() {
  local parent=$1 moved=$2 pool hr job object state stalled md said before report='{}' classes version schematic deadline=$(( $(date +%s) + _cozy_worker_upgrade_migration_secs ))
  local baseline=_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml
  version=$(yq --exit-status --unwrapScalar '.talos.version | select(tag == "!!str" and . != "")' "$baseline") || return 1
  schematic=$(yq --exit-status --unwrapScalar '.talos.schematicID | select(tag == "!!str" and . != "")' "$baseline") || return 1
  for pool in md0 custom; do
    hr="kubernetes-nodes-${parent}-${pool}"
    job=$(cozy_worker_upgrade_hook_job "$hr") || return 1
    while :; do
      object=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --output json) || return 1
      stalled=$(cozy_worker_upgrade_stalled <<< "$object") || return 1
      [ -z "$stalled" ] || { printf '%s\n' "$stalled" >&2; return 1; }
      state=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get jobs.batch "$job" --ignore-not-found --output json) || return 1
      if [ -n "$state" ] && jq --exit-status 'any(.status.conditions[]?; .type == "Failed" and .status == "True")' <<< "$state" >/dev/null; then
        echo "the migration hook Job $job of pool $pool failed: $(jq --raw-output '[.status.conditions[] | select(.type == "Failed") | .message // .reason] | join("; ")' <<< "$state")" >&2
        return 1
      fi
      if [ -n "$state" ] && jq --exit-status 'any(.status.conditions[]?; .type == "Complete" and .status == "True")' <<< "$state" >/dev/null \
        && jq --exit-status '.status.observedGeneration == .metadata.generation and any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<< "$object" >/dev/null; then
        break
      fi
      [ "$(date +%s)" -lt "$deadline" ] || { echo "pool $pool: its migration hook Job $job did not complete, or its release did not reconcile after it, within ${_cozy_worker_upgrade_migration_secs}s" >&2; return 1; }
      sleep 2
    done
    cozy_guard_helmrelease tenant-test "$hr" required || return 1
    md=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machinedeployments.v1beta1.cluster.x-k8s.io "kubernetes-${parent}-${pool}" --output json) || return 1
    # The hook's last line says what it did.
    said=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test logs "job/$job" --tail=1 2>&1) || said="its output cannot be read: $said"
    before=$(jq --exit-status --compact-output --arg pool "$pool" '.[$pool] | select(type == "object")' _out/worker-upgrade-values-before.json) || return 1
    report=$(jq --compact-output --arg pool "$pool" --arg said "$said" --arg job "$(jq --raw-output '.metadata.uid // ""' <<< "$state")" --argjson hr "$object" --argjson md "$md" --argjson before "$before" '
      ($hr.spec.values.workerClassName // null) as $class
      | (if $class == null then $before
         else ($before | del(.talos, .kernelModules, .osImage) | if (.proxmox | type) == "object" then .proxmox |= del(.templateTags) else . end) + {workerClassName: $class} end) as $want
      | $hr.spec.values as $got
      | . + {($pool): {class: $class, recorded: ($md.metadata.annotations["workerclasses.cozystack.io/class"] // null), held: ($md.metadata.annotations["workerclasses.cozystack.io/held"] // null), hook: $said, job: $job, changed: [($want + $got | keys[]) as $k | select($want[$k] != $got[$k]) | $k]}}' <<< "$report") || return 1
  done
  classes=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" get workerclasses.cozystack.io --output json) || return 1
  report=$(jq --compact-output --argjson classes "$classes" '. + {classes: [$classes.items[] | {metadata: {name: .metadata.name}, spec}]}' <<< "$report") || return 1
  printf '%s\n' "$report" > _out/cozyreport/snapshots/worker-upgrade/migration.json || return 1
  cozy_worker_upgrade_classes_valid "$moved" "$version" "$schematic" <<< "$report"
}

# The stage a bounded operation is in, so a run stopped by its bound names
# the wait it was in rather than ending on a bare exit status.
cozy_worker_upgrade_stage() {
  mkdir --parents _out/cozyreport/snapshots/worker-upgrade || return 1
  printf '%s\n' "$1" > _out/cozyreport/snapshots/worker-upgrade/apply-stage || return 1
  echo "» worker upgrade: $1" >&2
}

cozy_worker_upgrade_run_bounded() {
  local bound=$1 rc=0 stage
  shift
  cozy_worker_upgrade_timeout "${bound}s" "$@" || rc=$?
  if [ "$rc" -eq 124 ]; then
    stage=$(cat _out/cozyreport/snapshots/worker-upgrade/apply-stage 2>/dev/null) || stage="before its first stage"
    echo "::error title=worker-upgrade::the operation ran out of its ${bound}s bound during: ${stage}"
  fi
  return "$rc"
}

cozy_worker_upgrade_apply() {
  local parent=$1 context candidate
  context=$(yq --unwrapScalar '.current-context' "${KUBECONFIG:?}") || return 1
  COZY_UPGRADE_CONTEXT=$context
  export COZY_UPGRADE_CONTEXT
  candidate=_out/worker-upgrade-candidate-values.json
  yq --output-format=json '.cozystackOperator' packages/core/installer/values.yaml | jq '{cozystackOperator:{image,platformSourceUrl,platformSourceRef}}' > "$candidate" || return 1
  jq --exit-status '.cozystackOperator | (.image | test("@sha256:[0-9a-f]{64}$")) and (.platformSourceRef | test("^digest=sha256:[0-9a-f]{64}$"))' "$candidate" >/dev/null || return 1
  cozy_worker_upgrade_stage "installer upgrade" || return 1
  helm --kube-context "$context" upgrade installer packages/core/installer --namespace cozy-system --reset-then-reuse-values --values "$candidate" --timeout "${_cozy_worker_upgrade_installer_secs}s" || return 1
  cozy_worker_upgrade_stage "operator rollout" || return 1
  kubectl --request-timeout=20s --context "$context" --namespace cozy-system rollout status deployment/cozystack-operator --timeout="${_cozy_worker_upgrade_operator_secs}s" || return 1
  local digest
  digest=$(yq --unwrapScalar '.cozystackOperator.platformSourceRef' "$candidate") || return 1
  cozy_worker_upgrade_stage "candidate sources" || return 1
  cozy_worker_upgrade_candidate_ready "$context" "${digest#digest=}" || return 1
  cozy_worker_upgrade_stage "every HelmRelease on its current artifact" || return 1
  cozy_worker_upgrade_platform_converged "$context" "${digest#digest=}" || return 1
  cozy_worker_upgrade_stage "platform roots" || return 1
  cozy_worker_upgrade_platform_roots "$context" || return 1
  cozy_worker_upgrade_stage "tenant Helm actions" || return 1
  cozy_worker_upgrade_releases_ready "$parent" || return 1
  local moved dir=_out/cozyreport/snapshots/worker-upgrade
  cozy_worker_upgrade_stage "tenant connection" || return 1
  cozy_worker_upgrade_tenant "$parent" || return 1
  cozy_worker_upgrade_stage "converged snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/converged" || return 1
  cozy_worker_upgrade_compare converged || return 1
  moved=$(cozy_worker_upgrade_talos_defaults_moved) || return 1
  if [ -n "$moved" ]; then
    printf 'chart defaults changed between baseline and candidate: %s\n' "${moved//$'\n'/, }" > "$dir/talos-defaults-moved.txt" || return 1
    cat "$dir/talos-defaults-moved.txt" >&2
  fi
  cozy_worker_upgrade_stage "class migration" || return 1
  cozy_worker_upgrade_migrated "$parent" "$moved" || return 1
  cozy_worker_upgrade_stage "after snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/after" || return 1
  cozy_worker_upgrade_compare after || return 1
  sleep "$_cozy_worker_upgrade_stable_gap_secs"
  cozy_worker_upgrade_stage "stable snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/stable" || return 1
  cozy_worker_upgrade_compare stable || return 1
  local before_epoch
  before_epoch=$(cat _out/worker-upgrade-before-epoch) || return 1
  jq --null-input --argjson before "$before_epoch" --argjson after "$(date +%s)" --argjson gap "$_cozy_worker_upgrade_stable_gap_secs" '{beforeEpochUTC:$before,afterEpochUTC:$after,observationSeconds:($after-$before),stableSampleGapSeconds:$gap}' > _out/cozyreport/snapshots/worker-upgrade/window.json
  cozy_worker_upgrade_rolls_back || cozy_worker_upgrade_verified
}

cozy_worker_upgrade_verified() {
  printf '%s\n' verified > _out/cozyreport/snapshots/worker-upgrade/verified
}

# The restore tool, which the job builds before the sandbox takes the tree,
# and the baseline's pool chart it proves the restored values against.
COZY_WORKER_RESTORE_BIN=_out/bin/workerclass-restore
COZY_WORKER_RESTORE_CHART=_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes

# Takes the upgraded cluster back to the baseline the way the Upgrade and
# rollback compatibility section of the design in cozystack/community has an
# operator do it, and requires that no worker rolls and that the baseline
# creates pools again.
cozy_worker_upgrade_rollback() {
  local parent=$1 context baseline digest dir=_out/cozyreport/snapshots/worker-upgrade
  context=$(yq --unwrapScalar '.current-context' "${KUBECONFIG:?}") || return 1
  COZY_UPGRADE_CONTEXT=$context
  export COZY_UPGRADE_CONTEXT
  cozy_worker_upgrade_stage "restore" || return 1
  cozy_worker_upgrade_restore "$parent" || return 1
  cozy_worker_upgrade_stage "restored pools" || return 1
  cozy_worker_upgrade_restored "$parent" || return 1
  cozy_worker_upgrade_stage "tenant connection" || return 1
  cozy_worker_upgrade_tenant "$parent" || return 1
  cozy_worker_upgrade_stage "restored snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/restored" || return 1
  cozy_worker_upgrade_compare restored || return 1
  baseline=_out/worker-upgrade-baseline-values.json
  bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json > "$baseline" || return 1
  cozy_worker_upgrade_stage "installer rollback" || return 1
  helm --kube-context "$context" upgrade installer _out/worker-upgrade-baseline/packages/core/installer --namespace cozy-system --reset-then-reuse-values --values "$baseline" --timeout "${_cozy_worker_upgrade_installer_secs}s" || return 1
  cozy_worker_upgrade_stage "operator rollout" || return 1
  kubectl --request-timeout=20s --context "$context" --namespace cozy-system rollout status deployment/cozystack-operator --timeout="${_cozy_worker_upgrade_operator_secs}s" || return 1
  digest=$(jq --exit-status --raw-output '.cozystackOperator.platformSourceRef' "$baseline") || return 1
  cozy_worker_upgrade_stage "baseline sources" || return 1
  cozy_worker_upgrade_candidate_ready "$context" "${digest#digest=}" || return 1
  cozy_worker_upgrade_stage "every HelmRelease on its current artifact" || return 1
  # The baseline drops the PackageSource of the worker classes Package, so its
  # releases have no chart until they are deleted below.
  cozy_worker_upgrade_platform_converged "$context" "${digest#digest=}" '["cozy-system/kubernetes-worker-classes","cozy-system/kubernetes-worker-classes-crds"]' || return 1
  cozy_worker_upgrade_stage "platform roots" || return 1
  cozy_worker_upgrade_platform_roots "$context" || return 1
  cozy_worker_upgrade_stage "tenant connection" || return 1
  cozy_worker_upgrade_tenant "$parent" || return 1
  cozy_worker_upgrade_stage "rolled-back snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/rolled-back" || return 1
  cozy_worker_upgrade_compare rolled-back || return 1
  cozy_worker_upgrade_stage "refused pool" || return 1
  cozy_worker_upgrade_pool_refused "$parent" || return 1
  cozy_worker_upgrade_stage "worker classes package" || return 1
  cozy_worker_upgrade_package_released || return 1
  cozy_worker_upgrade_stage "pool on the baseline" || return 1
  cozy_worker_upgrade_baseline_pool "$parent" || return 1
  cozy_worker_upgrade_stage "final snapshot" || return 1
  cozy_worker_upgrade_snapshot "$parent" "$dir/final" || return 1
  cozy_worker_upgrade_compare final || return 1
  cozy_worker_upgrade_verified
}

cozy_worker_upgrade_restore() {
  local parent=$1 out=_out/cozyreport/snapshots/worker-upgrade/restore.txt pool rc=0
  timeout "${_cozy_worker_rollback_restore_secs}s" "$COZY_WORKER_RESTORE_BIN" --kubeconfig "${KUBECONFIG:?}" --context "$COZY_UPGRADE_CONTEXT" --old-chart "$COZY_WORKER_RESTORE_CHART" --all --apply > "$out" 2>&1 || rc=$?
  [ "$rc" -eq 0 ] || { echo "the restore tool failed with status $rc:" >&2; cat "$out" >&2; return 1; }
  for pool in md0 custom; do
    grep --quiet --line-regexp --fixed-strings "tenant-test/kubernetes-nodes-${parent}-${pool}: restored" "$out" || {
      echo "the restore tool did not restore pool $pool:" >&2
      cat "$out" >&2
      return 1
    }
  done
}

# cozy_worker_upgrade_restored PARENT. The hook Job the restore's upgrade runs
# has the migration Job's name, so it is told apart by UID.
cozy_worker_upgrade_restored() {
  local parent=$1 pool hr job migrated object stalled state said before report='{}' deadline=$(( $(date +%s) + _cozy_worker_rollback_restored_secs ))
  for pool in md0 custom; do
    hr="kubernetes-nodes-${parent}-${pool}"
    job=$(cozy_worker_upgrade_hook_job "$hr") || return 1
    migrated=$(jq --exit-status --raw-output --arg pool "$pool" '.[$pool].job | select(type == "string" and . != "")' _out/cozyreport/snapshots/worker-upgrade/migration.json) || {
      echo "the migration recorded no hook Job of pool $pool" >&2
      return 1
    }
    while :; do
      object=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --output json) || return 1
      stalled=$(cozy_worker_upgrade_stalled <<< "$object") || return 1
      [ -z "$stalled" ] || { printf '%s\n' "$stalled" >&2; return 1; }
      state=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get jobs.batch "$job" --ignore-not-found --output json) || return 1
      if [ -n "$state" ] && jq --exit-status --arg uid "$migrated" '.metadata.uid != $uid and any(.status.conditions[]?; .type == "Failed" and .status == "True")' <<< "$state" >/dev/null; then
        echo "the hook Job $job the restore of pool $pool ran failed: $(jq --raw-output '[.status.conditions[] | select(.type == "Failed") | .message // .reason] | join("; ")' <<< "$state")" >&2
        return 1
      fi
      if [ -n "$state" ] && jq --exit-status --arg uid "$migrated" '.metadata.uid != $uid and any(.status.conditions[]?; .type == "Complete" and .status == "True")' <<< "$state" >/dev/null \
        && jq --exit-status '.status.observedGeneration == .metadata.generation and any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<< "$object" >/dev/null; then
        break
      fi
      [ "$(date +%s)" -lt "$deadline" ] || { echo "pool $pool: its release did not reconcile the restore, or the hook Job that upgrade ran did not complete, within ${_cozy_worker_rollback_restored_secs}s" >&2; return 1; }
      sleep 2
    done
    cozy_guard_helmrelease tenant-test "$hr" required || return 1
    said=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test logs "job/$job" --tail=1 2>&1) || said="its output cannot be read: $said"
    before=$(jq --exit-status --compact-output --arg pool "$pool" '.[$pool] | select(type == "object")' _out/worker-upgrade-values-before.json) || return 1
    report=$(jq --compact-output --arg pool "$pool" --arg said "$said" --argjson hr "$object" --argjson before "$before" '
      def os: del(.talos, .kernelModules, .osImage) | if (.proxmox | type) == "object" then .proxmox |= del(.templateTags) else . end;
      ($before | os) as $want
      | ($hr.spec.values | os | del(.workerClassName)) as $got
      | . + {($pool): {class: ($hr.spec.values.workerClassName // null), hold: ($hr.metadata.annotations["workerclasses.cozystack.io/migration-hold"] // null), hook: $said, changed: [($want + $got | keys[]) as $k | select($want[$k] != $got[$k]) | $k]}}' <<< "$report") || return 1
  done
  printf '%s\n' "$report" > _out/cozyreport/snapshots/worker-upgrade/restored.json || return 1
  cozy_worker_upgrade_restored_valid <<< "$report"
}

# cozy_worker_upgrade_restored_valid < REPORT, where REPORT is what
# cozy_worker_upgrade_restored writes to restored.json.
cozy_worker_upgrade_restored_valid() {
  local report found
  report=$(cat) || return 1
  [ -n "$report" ] || { echo "no restore report to judge" >&2; return 1; }
  found=$(jq --raw-output 'to_entries[] | .key as $pool | .value
    | (if .class != null then "pool \($pool) is on \(.class) after the restore" else empty end),
      (if .hold == null then "pool \($pool) carries no migration hold after the restore" else empty end),
      (if (.hook // "" | contains("it carries the migration hold")) | not then "the hook did not leave pool \($pool) for its migration hold; its hook said: \(.hook)" else empty end),
      (if .changed != [] then "the restore changed values of pool \($pool) besides its class and OS keys: \(.changed | join(", "))" else empty end)' <<< "$report") || return 1
  [ -z "$found" ] || { printf '%s\n' "$found" >&2; return 1; }
}

# The pool the baseline creates after the rollback: md0's shape with no
# worker, so the run proves that the API admits it and its release renders
# without waiting for a node.
_cozy_worker_upgrade_rollback_pool() {
  local storage minor
  storage=$(cozy_e2e_storage_class) || return 1
  minor=$(cozy_worker_upgrade_minor) || return 1
  cat <<EOF
apiVersion: apps.cozystack.io/v1alpha1
kind: KubernetesNodes
metadata:
  name: ${1}-rollback
  namespace: tenant-test
spec:
  cluster: ${1}
  version: ${minor}
  instanceType: ""
  minReplicas: 0
  maxReplicas: 1
  diskSize: 20Gi
  storageClass: ${storage}
  resources: {cpu: 1, memory: 4Gi}
EOF
}

# While the worker classes package is installed, its pool policy refuses the
# pool the baseline creates without a class.
cozy_worker_upgrade_pool_refused() {
  local manifest out rc=0
  manifest=$(_cozy_worker_upgrade_rollback_pool "$1") || return 1
  out=$(kubectl --request-timeout="${_cozy_worker_rollback_refusal_secs}s" --context "$COZY_UPGRADE_CONTEXT" create --filename - <<< "$manifest" 2>&1) || rc=$?
  [ "$rc" -ne 0 ] || { echo "the baseline created pool $1-rollback while the worker classes package was installed" >&2; return 1; }
  case "$out" in
    *cozystack-kubernetesnodes-os-settings*) ;;
    *) echo "creating pool $1-rollback failed for another reason than the pool policy: $out" >&2; return 1 ;;
  esac
}

# The baseline does not know the worker classes Package and keeps it, so an
# operator deletes its HelmReleases. The Package, which holds the
# operator's values for the next upgrade, the WorkerClass CRD and the classes
# stay; the pool policy goes with its release.
cozy_worker_upgrade_package_released() {
  local legacy classes policy
  kubectl --context "$COZY_UPGRADE_CONTEXT" --namespace cozy-system delete helmreleases.helm.toolkit.fluxcd.io kubernetes-worker-classes kubernetes-worker-classes-crds --wait=true --timeout="${_cozy_worker_rollback_package_secs}s" || return 1
  kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" get packages.cozystack.io cozystack.kubernetes-worker-classes >/dev/null || { echo "the worker classes Package did not stay" >&2; return 1; }
  kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" get customresourcedefinitions.apiextensions.k8s.io workerclasses.cozystack.io >/dev/null || { echo "the WorkerClass CRD did not stay" >&2; return 1; }
  legacy=$(jq --exit-status --raw-output '.custom.class | select(type == "string")' _out/cozyreport/snapshots/worker-upgrade/migration.json) || return 1
  classes=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" get workerclasses.cozystack.io --output json) || return 1
  jq --exit-status --arg legacy "$legacy" '[.items[].metadata.name] | index("talos") != null and index($legacy) != null' <<< "$classes" >/dev/null || {
    echo "the classes talos and $legacy did not both stay: $(jq --compact-output '[.items[].metadata.name]' <<< "$classes")" >&2
    return 1
  }
  policy=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" get validatingadmissionpolicies.admissionregistration.k8s.io cozystack-kubernetesnodes-os-settings --ignore-not-found --output name) || {
    echo "could not read whether the pool policy outlived the worker classes package" >&2
    return 1
  }
  [ -z "$policy" ] || {
    echo "the pool policy outlived the worker classes package" >&2
    return 1
  }
}

# With the package's policies gone, the baseline creates the pool through its
# application API. An API server learns of a deleted policy through a watch,
# so a refusal by that policy is tried again until the stage's ceiling; any
# other refusal fails at once.
cozy_worker_upgrade_baseline_pool() {
  local parent=$1 manifest out rc object stalled md hr="kubernetes-nodes-${1}-rollback" deadline=$(( $(date +%s) + _cozy_worker_rollback_pool_secs ))
  manifest=$(_cozy_worker_upgrade_rollback_pool "$parent") || return 1
  while :; do
    rc=0
    out=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" create --filename - <<< "$manifest" 2>&1) || rc=$?
    [ "$rc" -ne 0 ] || break
    case "$out" in
      *cozystack-kubernetesnodes-os-settings*) ;;
      *) echo "the baseline could not create pool ${parent}-rollback: $out" >&2; return 1 ;;
    esac
    [ "$(date +%s)" -lt "$deadline" ] || { echo "the pool policy still refused pool ${parent}-rollback ${_cozy_worker_rollback_pool_secs}s after the worker classes package was released: $out" >&2; return 1; }
    sleep 2
  done
  while :; do
    object=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get helmrelease "$hr" --ignore-not-found --output json) || return 1
    if [ -n "$object" ]; then
      stalled=$(cozy_worker_upgrade_stalled <<< "$object") || return 1
      [ -z "$stalled" ] || { printf '%s\n' "$stalled" >&2; return 1; }
      if jq --exit-status '.status.observedGeneration == .metadata.generation and any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<< "$object" >/dev/null; then
        md=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace tenant-test get machinedeployments.v1beta1.cluster.x-k8s.io "kubernetes-${parent}-rollback" --ignore-not-found --output name) || {
          echo "could not read the MachineDeployment of pool ${parent}-rollback" >&2
          return 1
        }
        [ -z "$md" ] || break
      fi
    fi
    [ "$(date +%s)" -lt "$deadline" ] || { echo "the release of pool ${parent}-rollback was not Ready with a MachineDeployment within ${_cozy_worker_rollback_pool_secs}s" >&2; return 1; }
    sleep 2
  done
  cozy_guard_helmrelease tenant-test "$hr" required || return 1
  out=$(kubectl --request-timeout=20s --context "$COZY_UPGRADE_CONTEXT" --namespace cozy-system get helmreleases.helm.toolkit.fluxcd.io kubernetes-worker-classes kubernetes-worker-classes-crds --ignore-not-found --output name) || {
    echo "could not read whether the HelmReleases of the worker classes Package came back on the baseline" >&2
    return 1
  }
  [ -z "$out" ] || {
    echo "the HelmReleases of the worker classes Package came back on the baseline" >&2
    return 1
  }
}
