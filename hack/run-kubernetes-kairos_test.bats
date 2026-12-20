#!/usr/bin/env bats
# Unit tests for run_kairos_pool_test in
# hack/e2e-chainsaw/_lib/run-kubernetes-kairos.sh, the Kairos worker pool case
# of the kubernetes-latest suite. A stub kubectl on PATH plays the cluster, so
# the waits that shell out through `timeout sh -ec` reach it too.
#
# What these pin: a failing wait on the pool (its release, MachineDeployment,
# Machines or Node) leaves the pool's disk import, machines, health check and
# events in the log before the run ends, and the pool is held to the identity
# a Machine-linked Node carries.

load test_helper

REPO_ROOT="$(pwd)"

# Called at the top of every test rather than from setup(): the POSIX lane runs
# this file through hack/cozytest.sh, which knows no setup directive.
kairos_setup() {
  stub_dir="$(mktemp -d)"
  export KSTUB_LOG="${stub_dir}/calls"
  export KSTUB_HR=True\|ReconciliationSucceeded\|
  export KSTUB_HISTORY=deployed
  export KSTUB_KIND=KairosConfigTemplate
  export KAIROS_PKG="${REPO_ROOT}/packages/apps/kubernetes-nodes"
  class_ref="$(cat "${KAIROS_PKG}/images/kairos-worker-v1.35.tag")"
  export KSTUB_CLASS="e2e-kairos-$(printf '%s' "${class_ref##*@sha256:}" | cut -c1-12)"
  export KSTUB_MACHINE_RC=0
  export KSTUB_MD_RC=0
  export KSTUB_NODE_RC=0
  export KSTUB_PROVIDER_ID=kubevirt://kubernetes-t-kairos-abcde
  export KSTUB_CLUSTER_NS=tenant-test
  export KSTUB_HOSTNAME=kairos-host-identity
  export KSTUB_POD_NODE=kairos-node-0
  export KSTUB_POD_RC=0
  : >"${KSTUB_LOG}"
  cat >"${stub_dir}/kubectl" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >>"${KSTUB_LOG}"
case "$*" in
  *" apply "* | apply\ *)
    [ -z "${KSTUB_APPLY_FAIL:-}" ] || exit 1
    payload=$(cat)
    if [ -n "${KSTUB_APPLY_FAIL_KIND:-}" ] && [ "$(printf '%s\n' "$payload" | yq --unwrapScalar '.kind')" = "${KSTUB_APPLY_FAIL_KIND}" ]; then
      exit 1
    fi
    printf '%s\n---\n' "$payload" >>"${KSTUB_LOG}.applied"
    if [ "$(printf '%s\n' "$payload" | yq --unwrapScalar '.kind')" = Pod ]; then
      printf '%s\n' "$payload" >"${KSTUB_LOG}.probe"
    fi
    ;;
  *"get kuberneteses"*) [ -z "${KSTUB_K8S_FAIL:-}" ] || exit 1; printf '%s' "${KSTUB_K8S_VERSION-v1.35}" ;;
  *"get hr "*"strategy.name"*) printf 'RetryOnFailure@True' ;;
  *"get hr "*"history"*) printf '%s\n' "${KSTUB_HISTORY}" ;;
  *"get helmreleases"*"jsonpath"*"Ready"*"message"*) printf '%s\n' "${KSTUB_HR_MESSAGE:-}" ;;
  *"get helmreleases"*"jsonpath"*"Ready"*)
    # KSTUB_HR_FIRST is answered once, on the first read, then KSTUB_HR.
    if [ -n "${KSTUB_HR_FIRST:-}" ] && [ ! -e "${KSTUB_LOG}.hr-first" ]; then
      : >"${KSTUB_LOG}.hr-first"; printf '%s' "${KSTUB_HR_FIRST}"
    else
      printf '%s' "${KSTUB_HR}"
    fi
    ;;
  *"wait workerclass/"*"--for=create"*) [ "${KSTUB_CLASS_WAIT_FAIL:-}" != create ] || exit 1 ;;
  *"wait workerclass/"*) [ "${KSTUB_CLASS_WAIT_FAIL:-}" != finalizer ] || exit 1 ;;
  *"wait"*"machines"*) exit "${KSTUB_MACHINE_RC}" ;;
  *"wait machinedeployment"*) exit "${KSTUB_MD_RC}" ;;
  *"wait"*" node "*) exit "${KSTUB_NODE_RC}" ;;
  *"wait"*" pod kairos-probe"*) exit "${KSTUB_POD_RC}" ;;
  *"get machinedeployment"*"configRef.kind"*) printf '%s' "${KSTUB_KIND}" ;;
  *"get machinedeployment"*"workerclasses"*) printf '%s' "${KSTUB_CLASS}" ;;
  *"get machines"*"nodeRef"*) printf '%s' "${KSTUB_NODEREF-kairos-node-0}" ;;
  *"get machines"*"-o name"*) printf 'machine.cluster.x-k8s.io/m0\n' ;;
  *"get svc"*"loadBalancer"*) printf '192.0.2.200' ;;
  *"get secret"*) [ -z "${KSTUB_SECRET_FAIL:-}" ] || exit 1; printf '%s' "$(printf 'clusters:\n- cluster:\n    server: https://x\ncurrent-context: tenant-integration\n' | base64)" ;;
  *"get node"*"providerID"*) [ "${KSTUB_NODE_READ_FAIL:-}" != providerID ] || { echo "Error from server: etcdserver: request timed out" >&2; exit 1; }; printf '%s' "${KSTUB_PROVIDER_ID}" ;;
  *"get node"*"cluster-namespace"*) [ "${KSTUB_NODE_READ_FAIL:-}" != cluster-namespace ] || { echo "Error from server: etcdserver: request timed out" >&2; exit 1; }; printf '%s' "${KSTUB_CLUSTER_NS}" ;;
  *"get node"*"hostname"*) printf '%s' "${KSTUB_HOSTNAME}" ;;
  *"get pod kairos-probe"*"nodeName"*) printf '%s' "${KSTUB_POD_NODE}" ;;
  *"get pods -l kubevirt.io=virt-launcher"*"phase="*) ;;
  *"get pods -l kubevirt.io=virt-launcher"*) printf '%s\n' "${KSTUB_LAUNCHERS:-}" ;;
  *"logs virt-launcher-"*) printf 'console of %s\n' "$4" ;;
esac
exit 0
STUB
  chmod +x "${stub_dir}/kubectl"
  export PATH="${stub_dir}:${PATH}"
  workdir="$(mktemp -d)"
  export COZY_REPORT_DIR="${workdir}/report"
  # The library sources its siblings by repo-root-relative path.
  cd "${REPO_ROOT}"
  . hack/e2e-chainsaw/_lib/run-kubernetes.sh
  . hack/e2e-chainsaw/_lib/run-kubernetes-kairos.sh
  cd "${workdir}"
}

diagnostics_collected() {
  for want in datavolumes.cdi.kubevirt.io kubevirtmachines.infrastructure.cluster.x-k8s.io \
      machines.cluster.x-k8s.io machinehealthchecks.cluster.x-k8s.io "get events" "-c guest-console-log" \
      "get pods -l kubevirt.io=virt-launcher"; do
    grep -qF -- "${want}" "${KSTUB_LOG}" || { echo "diagnostics did not read ${want}" >&2; return 1; }
  done
  # A KairosConfig spec can carry the join token, and this goes to a public log.
  grep -qF -- "get kairosconfigs.bootstrap.cluster.x-k8s.io -o wide" "${KSTUB_LOG}" || { echo "diagnostics did not list KairosConfigs" >&2; return 1; }
  if grep -q -- "kairosconfigs.* -o yaml" "${KSTUB_LOG}"; then echo "diagnostics printed a KairosConfig spec" >&2; return 1; fi
}

@test "a pool that joins lets the scheduler place a Ready pod on the Kairos node" {
  kairos_setup
  run_kairos_pool_test t
  grep -qxF "  workerClassName: \"${KSTUB_CLASS}\"" "${KSTUB_LOG}.applied"
  yq --exit-status '.spec | has("nodeName") == false' "${KSTUB_LOG}.probe"
  [ "$(yq --unwrapScalar '.spec.nodeSelector."kubernetes.io/hostname"' "${KSTUB_LOG}.probe")" = kairos-host-identity ]
  grep --quiet --fixed-strings 'get pod kairos-probe' "${KSTUB_LOG}"
  grep -qF 'wait machines -n tenant-test -l cluster.x-k8s.io/deployment-name=kubernetes-t-kairos' "${KSTUB_LOG}"
  grep --quiet --fixed-strings 'wait --kubeconfig tenantkubeconfig-t-kairos --context tenant-integration --namespace default pod kairos-probe' "${KSTUB_LOG}"
  if grep -qF 'get datavolumes' "${KSTUB_LOG}"; then echo "FAIL: diagnostics ran on a passing pool"; false; fi
  if grep -qF 'kubevirt.io=virt-launcher' "${KSTUB_LOG}"; then echo "FAIL: serial consoles captured on a passing pool"; false; fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a parent cluster without a readable version applies no Kairos pool" {
  for failure in read empty; do
    kairos_setup
    if [ "${failure}" = read ]; then export KSTUB_K8S_FAIL=1; else export KSTUB_K8S_VERSION=; fi
    rc=0
    run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
    [ "${rc}" -ne 0 ]
    [ ! -e "${KSTUB_LOG}.applied" ]
    unset KSTUB_K8S_FAIL KSTUB_K8S_VERSION
    cd "${REPO_ROOT}"
    rm --recursive --force "${stub_dir}" "${workdir}"
  done
}

@test "a Running Kairos machine without a nodeRef fails before reaching the tenant" {
  kairos_setup
  export KSTUB_NODEREF=
  rc=0
  run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
  [ "${rc}" -ne 0 ]
  grep --quiet --fixed-strings 'has no nodeRef' "${workdir}/output"
  if grep -qF 'get secret' "${KSTUB_LOG}"; then echo "FAIL: read the tenant kubeconfig without a node"; false; fi
  unset KSTUB_NODEREF
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "the Kairos node wait addresses the tenant context" {
  kairos_setup
  rc=0
  run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
  [ "${rc}" -eq 0 ]
  grep --quiet --fixed-strings -- '--context tenant-integration node kairos-node-0' "${KSTUB_LOG}"
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "a Ready probe placed on another node cannot prove the Kairos worker" {
  kairos_setup
  export KSTUB_POD_NODE=another-node
  rc=0
  run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
  [ "${rc}" -ne 0 ]
  grep --quiet --fixed-strings 'Kairos probe was scheduled on another-node, want kairos-node-0' "${workdir}/output"
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "an unassigned probe cannot prove Kairos scheduling even if the Ready wait succeeds" {
  kairos_setup
  export KSTUB_POD_NODE=
  rc=0
  run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
  [ "${rc}" -ne 0 ]
  grep --quiet --fixed-strings 'Kairos probe was not scheduled' "${workdir}/output"
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "a Kairos node without a hostname fails before probe creation" {
  kairos_setup
  export KSTUB_HOSTNAME=
  rc=0
  run_kairos_pool_test t >"${workdir}/output" 2>&1 || rc=$?
  [ "${rc}" -ne 0 ]
  grep --quiet --fixed-strings 'Kairos node kairos-node-0 has no hostname label' "${workdir}/output"
  [ ! -f "${KSTUB_LOG}.probe" ]
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "a probe that does not become Ready cannot prove the Kairos worker" {
  kairos_setup
  export KSTUB_POD_RC=1
  rc=0
  run_kairos_pool_test t 2>/dev/null || rc=$?
  [ "${rc}" -ne 0 ]
  grep --quiet --fixed-strings 'describe pod kairos-probe' "${KSTUB_LOG}"
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "a machine that never joins fails with the disk import and machine state collected" {
  kairos_setup
  export KSTUB_MACHINE_RC=1
  rc=0
  run_kairos_pool_test t 2>/dev/null || rc=$?
  [ "${rc}" -ne 0 ]
  diagnostics_collected
  if grep -qF 'kairos-probe' "${KSTUB_LOG}"; then echo "FAIL: the run went on past a failed join"; false; fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a MachineDeployment that never scales fails with state collected" {
  kairos_setup
  export KSTUB_MD_RC=1
  rc=0
  run_kairos_pool_test t 2>/dev/null || rc=$?
  [ "${rc}" -ne 0 ]
  diagnostics_collected
  if grep -qF 'wait machines' "${KSTUB_LOG}"; then echo "FAIL: the run waited on machines of a MachineDeployment that never scaled"; false; fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a node that never turns Ready fails with state collected" {
  kairos_setup
  export KSTUB_NODE_RC=1
  rc=0
  run_kairos_pool_test t 2>/dev/null || rc=$?
  [ "${rc}" -ne 0 ]
  diagnostics_collected
  grep -qF 'describe node kairos-node-0' "${KSTUB_LOG}"
  if grep -qF 'kairos-probe' "${KSTUB_LOG}"; then echo "FAIL: the run went on past a node that never turned Ready"; false; fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a stalled release fails at once, with state collected" {
  kairos_setup
  export KSTUB_HR='Unknown|Progressing|True'
  rc=0
  started=$(date +%s)
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  [ $(( $(date +%s) - started )) -lt 30 ]
  grep -qF 'failed: Unknown|Progressing|True' "${workdir}/err"
  diagnostics_collected
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a release that failed an action it retries is waited on until Ready" {
  kairos_setup
  # helm-controller retries an install that failed on a transient error.
  export KSTUB_HR_FIRST='False|InstallFailed|'
  run_kairos_pool_test t 2>"${workdir}/err"
  grep -qF 'wait machinedeployment' "${KSTUB_LOG}"
  if grep -qF 'failed: False|InstallFailed' "${workdir}/err"; then echo "FAIL: a retried failure ended the wait"; false; fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a release that never turns Ready fails at the bound with its last reason" {
  kairos_setup
  KAIROS_RELEASE_WAIT=3
  export KSTUB_HR='False|InstallFailed|'
  export KSTUB_HR_MESSAGE='values don'"'"'t meet the specifications of the schema'
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF 'did not become Ready within 3s; last: False|InstallFailed|' "${workdir}/err"
  grep -qF "values don't meet the specifications of the schema" "${workdir}/err"
  diagnostics_collected
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a release whose history keeps a failed install fails the passing path" {
  kairos_setup
  # The release wait passes once a retry recovered the install.
  export KSTUB_HR_FIRST='False|InstallFailed|'
  export KSTUB_HISTORY='deployed
failed'
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF 'kairos-probe' "${KSTUB_LOG}"
  grep -qF 'history' "${KSTUB_LOG}"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a failing pool prints its release history" {
  kairos_setup
  export KSTUB_MACHINE_RC=1
  export KSTUB_HISTORY=failed
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -q 'get hr .*tenant-test .*kubernetes-nodes-t-kairos .*history' "${KSTUB_LOG}"
  grep -qx 'failed' "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a failing pool's report outlives a failed release history and reads only the pool's own console" {
  kairos_setup
  export KSTUB_MD_RC=1
  export KSTUB_HISTORY=failed
  # Name-sorted, the way kubectl lists them: a VM of another test comes first.
  export KSTUB_LAUNCHERS='virt-launcher-a-foreign-vm-x1
virt-launcher-kubernetes-t-kairos-abcde-z2'
  # The step runs the pool test at top level under set -eu, where a guard that
  # fails without its `|| true` would end the report before the console read.
  rc=0
  sh -c 'set -eu; cd "$1"; . hack/e2e-chainsaw/_lib/run-kubernetes.sh; . hack/e2e-chainsaw/_lib/run-kubernetes-kairos.sh; cd "$2"; run_kairos_pool_test t' \
    sh "${REPO_ROOT}" "${workdir}" >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qx 'failed' "${workdir}/err"
  grep -qF 'logs virt-launcher-kubernetes-t-kairos-abcde-z2 -c guest-console-log' "${KSTUB_LOG}"
  if grep -qF 'logs virt-launcher-a-foreign-vm-x1' "${KSTUB_LOG}"; then echo "FAIL: read the console of a VM outside the pool"; false; fi
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "a pool that failed before its VM existed reads no other VM's console" {
  kairos_setup
  export KSTUB_MD_RC=1
  # Another pool whose name starts with the Kairos pool's, as well as md0.
  export KSTUB_LAUNCHERS='virt-launcher-kubernetes-t-kairos2-abcde-q1
virt-launcher-kubernetes-t-md0-abcde-x1'
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  if grep -qF 'logs virt-launcher-' "${KSTUB_LOG}"; then echo "FAIL: read the console of a VM outside the pool"; false; fi
  grep -qF 'no virt-launcher Pod matching kubernetes-t-kairos' "${COZY_REPORT_DIR}/snapshots/${COZY_SNAPSHOT_NAME:-kubernetes}/tenant-serial-console/setup-error.log"
  cd "${REPO_ROOT}"
  rm --recursive --force "${stub_dir}" "${workdir}"
}

@test "the Kairos pool is applied with logSerialConsole: true" {
  kairos_setup
  run_kairos_pool_test t
  grep -qxF '  logSerialConsole: true' "${KSTUB_LOG}.applied"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a pool bootstrapped by anything but Kairos fails" {
  kairos_setup
  export KSTUB_KIND=TalosConfigTemplate
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "bootstraps from a TalosConfigTemplate, want KairosConfigTemplate" "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a Ready node without a KubeVirt providerID fails" {
  kairos_setup
  export KSTUB_PROVIDER_ID=
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "want kubevirt://<vm>" "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a Ready node without the cluster-namespace annotation fails" {
  kairos_setup
  export KSTUB_CLUSTER_NS=
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "has cluster-namespace annotation '', want tenant-test" "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

# A failed read is reported as the API error, not as a node with an empty
# providerID or annotation.
@test "a failed read of the Kairos node's identity fails with the read error" {
  for field in providerID cluster-namespace; do
    kairos_setup
    export KSTUB_NODE_READ_FAIL="${field}"
    rc=0
    run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
    [ "${rc}" -ne 0 ] || { echo "the run passed with the ${field} read failing" >&2; false; }
    grep -qF "etcdserver: request timed out" "${workdir}/err"
    if grep -qE "has providerID ''|has cluster-namespace annotation ''" "${workdir}/err"; then
      echo "the ${field} read failure was reported as an empty value" >&2; false
    fi
    rm -rf "${stub_dir}" "${workdir}"
  done
}

@test "the class's worker disk ref is printed in full" {
  kairos_setup
  run_kairos_pool_test t >"${workdir}/out" 2>&1
  ref="$(cat "${KAIROS_PKG}/images/kairos-worker-v1.35.tag")"
  grep -qxF "» Kairos class ${KSTUB_CLASS} publishes the worker disk ${ref}" "${workdir}/out"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "the tenant kubeconfig step stops at the first command that fails" {
  for knob in KSTUB_APPLY_FAIL KSTUB_SECRET_FAIL; do
    kairos_setup
    export KAIROS_LB=kairos-lb KAIROS_KC="${workdir}/kc"
    export "${knob}=1"
    rc=0
    cozy_kairos_tenant_kubeconfig t >/dev/null 2>&1 || rc=$?
    [ "${rc}" -ne 0 ] || { echo "the step succeeded with ${knob}" >&2; false; }
    if grep -qF -- '--kubeconfig' "${KSTUB_LOG}"; then echo "the step used a kubeconfig after ${knob}" >&2; false; fi
    unset "${knob}"
    rm -rf "${stub_dir}" "${workdir}"
  done
}


@test "the pool's class is published from the disk this tree pins, before the pool" {
  kairos_setup
  run_kairos_pool_test t
  ref="$(cat "${KAIROS_PKG}/images/kairos-worker-v1.35.tag")"
  release="$(yq --unwrapScalar '."v1.35"' "${KAIROS_PKG}/files/versions.yaml")"
  class="$(yq --unwrapScalar 'select(.kind == "WorkerClass") | [.metadata.name, .spec.bootstrap, .spec.image.reference, .spec.image.kubernetesVersion] | join(" ")' "${KSTUB_LOG}.applied")"
  [ "${class}" = "${KSTUB_CLASS} kairos ${ref} ${release}" ] || { echo "published ${class}" >&2; false; }
  first="$(grep -nE '^kind: (WorkerClass|KubernetesNodes)$' "${KSTUB_LOG}.applied" | head -n 1)"
  [ "${first#*:}" = "kind: WorkerClass" ] || { echo "the pool was applied before its class" >&2; false; }
  grep -qF "wait workerclass/${KSTUB_CLASS} --for=jsonpath={.metadata.finalizers" "${KSTUB_LOG}"
  rm -rf "${stub_dir}" "${workdir}"
}

# A pool admission moved onto another class, the platform's Talos class among
# them, must not pass for the Kairos pool.
@test "a pool rendered from any other class fails" {
  kairos_setup
  want="${KSTUB_CLASS}"
  export KSTUB_CLASS=talos-71937a93be3b81b60ff6658bbf1fe66af40c833d
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "renders WorkerClass 'talos-71937a93be3b81b60ff6658bbf1fe66af40c833d', want ${want}" "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a disk pinned without a digest publishes no class" {
  kairos_setup
  pkg="${workdir}/pkg"
  mkdir -p "${pkg}/images" "${pkg}/files"
  printf 'registry.example.com/kairos-worker-v1.35:v1\n' >"${pkg}/images/kairos-worker-v1.35.tag"
  printf '"v1.35": "v1.35.6"\n' >"${pkg}/files/versions.yaml"
  export KAIROS_PKG="${pkg}"
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "pins no digest" "${workdir}/err"
  [ ! -e "${KSTUB_LOG}.applied" ]
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a minor without a pinned disk publishes no class" {
  kairos_setup
  pkg="${workdir}/pkg"
  mkdir -p "${pkg}/images" "${pkg}/files"
  printf '"v1.35": "v1.35.6"\n' >"${pkg}/files/versions.yaml"
  export KAIROS_PKG="${pkg}"
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "kairos-worker-v1.35.tag" "${workdir}/err"
  [ ! -e "${KSTUB_LOG}.applied" ]
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a minor without a release publishes no class" {
  kairos_setup
  pkg="${workdir}/pkg"
  mkdir -p "${pkg}/images" "${pkg}/files"
  printf 'registry.example.com/kairos-worker-v1.35:v1@sha256:%064d\n' 0 >"${pkg}/images/kairos-worker-v1.35.tag"
  printf '"v1.34": "v1.34.9"\n' >"${pkg}/files/versions.yaml"
  export KAIROS_PKG="${pkg}"
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "files/versions.yaml has no release of v1.35" "${workdir}/err"
  [ ! -e "${KSTUB_LOG}.applied" ]
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a pool that cannot be applied fails at once" {
  kairos_setup
  export KSTUB_APPLY_FAIL_KIND=KubernetesNodes
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qF "wait workerclass/${KSTUB_CLASS} --for=jsonpath" "${KSTUB_LOG}"
  if grep -qE 'helmreleases|machinedeployment' "${KSTUB_LOG}"; then
    echo "the pool was waited on after its apply failed" >&2
    false
  fi
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a class that cannot be applied applies no pool" {
  kairos_setup
  export KSTUB_APPLY_FAIL_KIND=WorkerClass
  rc=0
  run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  if grep -qF "wait workerclass" "${KSTUB_LOG}"; then echo "the class was waited on after its apply failed" >&2; false; fi
  [ ! -e "${KSTUB_LOG}.applied" ]
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a class that never appears or is never protected applies no pool" {
  for wait in create finalizer; do
    kairos_setup
    export KSTUB_CLASS_WAIT_FAIL="${wait}"
    rc=0
    run_kairos_pool_test t 2>"${workdir}/err" || rc=$?
    [ "${rc}" -ne 0 ] || { echo "the pool test passed when the class ${wait} wait failed" >&2; false; }
    if grep -qx 'kind: KubernetesNodes' "${KSTUB_LOG}.applied"; then echo "a pool was applied after the class ${wait} wait failed" >&2; false; fi
    unset KSTUB_CLASS_WAIT_FAIL
    rm -rf "${stub_dir}" "${workdir}"
  done
}

# Past the release wait every failing check prints the release history, the
# record of a failed attempt a retry recovered (e2e-testing.md §8).
@test "a probe that never gets Ready prints the release history" {
  kairos_setup
  export KSTUB_POD_RC=1
  export KSTUB_HISTORY=failed
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -q 'get hr .*tenant-test .*kubernetes-nodes-t-kairos .*history' "${KSTUB_LOG}"
  grep -qx 'failed' "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a pool on another class prints the release history" {
  kairos_setup
  export KSTUB_CLASS=talos-71937a93be3b81b60ff6658bbf1fe66af40c833d
  export KSTUB_HISTORY=failed
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  grep -qx 'failed' "${workdir}/err"
  rm -rf "${stub_dir}" "${workdir}"
}

@test "a pool whose own report read the release history does not read it again" {
  kairos_setup
  export KSTUB_NODE_RC=1
  rc=0
  run_kairos_pool_test t >"${workdir}/out" 2>"${workdir}/err" || rc=$?
  [ "${rc}" -ne 0 ]
  reads="$(grep -c 'get hr .*tenant-test .*kubernetes-nodes-t-kairos .*history' "${KSTUB_LOG}")"
  [ "${reads}" -eq 1 ] || { echo "the release history was read ${reads} times" >&2; false; }
  rm -rf "${stub_dir}" "${workdir}"
}
