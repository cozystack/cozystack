#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for the platform migration that moves tenant Kubernetes clusters
# and node pools off v1.31, which the charts stopped offering, one minor up.
#
# These drive the real migration script against a fake kubectl
# (hack/testdata/migration-kubernetes-v131/) and pin that:
#   - only Kubernetes and KubernetesNodes releases on the removed minor are
#     patched, found by the application label or by the chart they install;
#   - every cluster is patched before any pool, whatever the list order;
#   - a cluster moves when it has no TenantControlPlane, or one that is Ready
#     on the removed minor or a later one; any other phase, no version, an
#     unreadable one or an older minor stops the run before any patch;
#   - a cluster listed in KUBERNETES_VERSION_SKIP, matched as a whole
#     "<namespace>/<release>", stays on the removed minor with its pools, and
#     its control plane is not read; a pool belongs to the cluster release its
#     chart attaches it to, clusterReleaseName included;
#   - the patch tests the version it read before replacing it;
#   - a failed scan, control plane read or patch aborts before the stamp;
#   - the minor it moves to is offered by both charts.
#
# The migration is found by the minor it moves from, so its number appears
# only in the script's own name and stamp.
#
# Run with: bats hack/migration-kubernetes-v131.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-kubernetes-v131"
MIG=$(grep -l -x 'OLD_VERSION="v1.31"' "$PWD"/packages/core/platform/images/migrations/migrations/[0-9]* || true)
STAMP="STAMP $((${MIG##*/} + 1))"

K8S_CHART='{"kind":"ExternalArtifact","name":"cozystack-kubernetes-application-kubevirt-kubernetes","namespace":"cozy-system"}'
NODES_CHART='{"kind":"ExternalArtifact","name":"cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes","namespace":"cozy-system"}'

prep() {
  WORK="$BATS_TEST_TMPDIR"
  export FAKE_CMDLOG="$WORK/cmdlog"
  export FAKE_HR_LIST="$WORK/hrlist.json"
  export FAKE_TCP="$WORK/tcp"
  : > "$FAKE_CMDLOG"
  export PATH="$FAKEBIN:$PATH"
  export NAMESPACE=cozy-system
  unset FAKE_LIST_FAIL FAKE_TCP_FAIL FAKE_PATCH_FAIL MIGRATION_DRY_RUN KUBERNETES_VERSION_SKIP
  # kubernetes-unlabelled has no TenantControlPlane: nothing runs to skip from.
  printf '%s\n' \
    'tenant-a/kubernetes-old v1.31.14 Ready' \
    'tenant-d/kubernetes-inline v1.31.13 Ready' \
    'tenant-g/kubernetes-relabelled v1.31.14 Ready' \
    'tenant-b/kubernetes-current v1.35.12 Ready' > "$FAKE_TCP"
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-nodes-old-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"old","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-old","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31","host":""}}},
  {"metadata":{"namespace":"tenant-b","name":"kubernetes-current","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.35"}}},
  {"metadata":{"namespace":"tenant-b","name":"kubernetes-defaults","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"host":""}}},
  {"metadata":{"namespace":"tenant-c","name":"kubernetes-nodes-unlabelled-md1"},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"unlabelled","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-c","name":"kubernetes-unlabelled"},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-d","name":"kubernetes-inline"},
   "spec":{"chart":{"spec":{"chart":"kubernetes"}},"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-d","name":"kubernetes-nodes-inline-md0"},
   "spec":{"chart":{"spec":{"chart":"kubernetes-nodes"}},"values":{"cluster":"inline","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-d","name":"kubernetes-inline-cilium"},
   "spec":{"chartRef":{"kind":"ExternalArtifact","name":"cozystack-kubernetes-application-kubevirt-kubernetes-cilium"},"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-e","name":"postgres-db","labels":{"apps.cozystack.io/application.kind":"Postgres"}},
   "spec":{"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-e","name":"kubernetes-nodes-lagging-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"lagging","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-e","name":"kubernetes-lagging","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.34"}}},
  {"metadata":{"namespace":"tenant-f","name":"kubernetes-scalar-values","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":"broken"}},
  {"metadata":{"namespace":"tenant-f","name":"kubernetes-numeric","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":1.31}}},
  {"metadata":{"namespace":"tenant-f","name":"kubernetes-deprecated","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.32"}}},
  {"metadata":{"namespace":"tenant-g","name":"kubernetes-nodes-relabelled-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":{"kind":"ExternalArtifact","name":"a-chart-renamed-since"},"values":{"cluster":"relabelled","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-g","name":"kubernetes-relabelled","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":{"kind":"ExternalArtifact","name":"a-chart-renamed-since"},"values":{"version":"v1.31"}}}
]}
JSON
}

patch_line() {
  printf 'PATCH %s %s json [{"op":"test","path":"/spec/values/version","value":"v1.31"},{"op":"replace","path":"/spec/values/version","value":"v1.32"}]' "$1" "$2"
}

@test "exactly one migration moves releases off v1.31" {
  [ -n "$MIG" ]
  [ "$(printf '%s\n' "$MIG" | wc -l | tr -d ' ')" -eq 1 ]
}

@test "moves every cluster and pool on the removed minor one minor up, and nothing else" {
  prep
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  for release in tenant-a/kubernetes-old tenant-c/kubernetes-unlabelled tenant-d/kubernetes-inline tenant-g/kubernetes-relabelled \
      tenant-a/kubernetes-nodes-old-md0 tenant-c/kubernetes-nodes-unlabelled-md1 tenant-e/kubernetes-nodes-lagging-md0 \
      tenant-d/kubernetes-nodes-inline-md0 tenant-g/kubernetes-nodes-relabelled-md0; do
    grep -qxF "$(patch_line "${release%%/*}" "${release#*/}")" "$FAKE_CMDLOG" || { echo "did not move $release"; exit 1; }
  done
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 9 ]

  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
  if grep -q '^UNHANDLED' "$FAKE_CMDLOG"; then echo "unexpected line matching '^UNHANDLED'"; exit 1; fi
}

@test "patches every cluster before any pool, whatever order the list returns them in" {
  prep
  bash "$MIG" >"$WORK/out" 2>&1
  last_cluster=$(grep -n '^PATCH ' "$FAKE_CMDLOG" | grep -v ' kubernetes-nodes-' | tail -n1 | cut -d: -f1)
  first_pool=$(grep -n '^PATCH [^ ]* kubernetes-nodes-' "$FAKE_CMDLOG" | head -n1 | cut -d: -f1)
  echo "last cluster patch: line $last_cluster, first pool patch: line $first_pool"
  [ -n "$last_cluster" ]
  [ -n "$first_pool" ]
  [ "$last_cluster" -lt "$first_pool" ]
}

@test "a rerun after a partial pass patches only what is still on the removed minor" {
  prep
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-old","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.32"}}},
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-nodes-old-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"old","version":"v1.31"}}}
]}
JSON
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$FAKE_CMDLOG"
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 1 ]
  grep -qxF "$(patch_line tenant-a kubernetes-nodes-old-md0)" "$FAKE_CMDLOG"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "a failed patch aborts before the stamp" {
  prep
  export FAKE_PATCH_FAIL=1
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  grep -q '^PATCHFAIL ' "$FAKE_CMDLOG"
  grep -qF 'The request is invalid' "$WORK/out"
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "unexpected line matching '^STAMP'"; exit 1; fi
}

@test "a failed fleet scan aborts before the stamp" {
  prep
  export FAKE_LIST_FAIL=1
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  grep -qF 'unable to return a response' "$WORK/out"
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "unexpected line matching '^PATCH'"; exit 1; fi
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "unexpected line matching '^STAMP'"; exit 1; fi
}

refuses_before_any_patch() {
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "patched before every control plane was checked"; exit 1; fi
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "unexpected line matching '^STAMP'"; exit 1; fi
}

@test "stops before any patch while a control plane still runs the minor below" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.30.14 Ready' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs v1.30.14 (Ready)' "$WORK/out"
}

@test "stops before any patch while a control plane is upgrading" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Ready' 'tenant-d/kubernetes-inline v1.31.13 Upgrading' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-d/kubernetes-inline runs v1.31.13 (Upgrading)' "$WORK/out"
}

@test "stops before any patch while a control plane is migrating its datastore" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Migrating' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs v1.31.14 (Migrating)' "$WORK/out"
}

@test "stops before any patch while a control plane is asleep" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Sleeping' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs v1.31.14 (Sleeping)' "$WORK/out"
}

@test "stops before any patch when a control plane reports a version it cannot read" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old 1.31.14 Ready' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs 1.31.14 (Ready)' "$WORK/out"
}

@test "stops before any patch while a control plane on the removed minor is not Ready" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Ready' 'tenant-d/kubernetes-inline v1.31.13 NotReady' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-d/kubernetes-inline runs v1.31.13 (NotReady)' "$WORK/out"
}

@test "stops before any patch while a control plane reports no version yet" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old - Ready' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs no version (Ready)' "$WORK/out"
}

@test "a control plane already past the removed minor does not hold its release back" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.32.13 Ready' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  bash "$MIG" >"$WORK/out" 2>&1
  grep -qxF "$(patch_line tenant-a kubernetes-old)" "$FAKE_CMDLOG"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "moves a cluster whose TenantControlPlane does not exist" {
  prep
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-c","name":"kubernetes-unlabelled"},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31"}}}
]}
JSON
  : > "$FAKE_TCP"
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$FAKE_CMDLOG"
  grep -qxF 'TCPGET tenant-c kubernetes-unlabelled' "$FAKE_CMDLOG"
  grep -qxF "$(patch_line tenant-c kubernetes-unlabelled)" "$FAKE_CMDLOG"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "a cluster listed to skip stays with its pools on the removed minor, and the rest still moves" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Sleeping' 'tenant-d/kubernetes-inline v1.31.13 Ready' \
    'tenant-g/kubernetes-relabelled v1.31.14 Ready' > "$FAKE_TCP"
  export KUBERNETES_VERSION_SKIP='tenant-x/kubernetes-other,tenant-a/kubernetes-old'
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$WORK/out"
  if grep -q 'PATCH tenant-a ' "$FAKE_CMDLOG"; then echo "moved a skipped cluster or its pool"; exit 1; fi
  if grep -q 'TCPGET tenant-a kubernetes-old' "$FAKE_CMDLOG"; then echo "checked a skipped cluster"; exit 1; fi
  grep -qF 'Leaving Kubernetes tenant-a/kubernetes-old on v1.31' "$WORK/out"
  grep -qF 'Leaving KubernetesNodes tenant-a/kubernetes-nodes-old-md0 on v1.31' "$WORK/out"
  grep -qxF "$(patch_line tenant-d kubernetes-inline)" "$FAKE_CMDLOG"
  grep -qxF "$(patch_line tenant-e kubernetes-nodes-lagging-md0)" "$FAKE_CMDLOG"
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 7 ]
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "a pool on another minor under a skipped cluster is left as it is" {
  prep
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-old","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-nodes-old-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"old","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-nodes-old-md1","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"old","version":"v1.30"}}}
]}
JSON
  export KUBERNETES_VERSION_SKIP='tenant-a/kubernetes-old'
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$WORK/out"
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "moved a release under a skipped cluster"; exit 1; fi
  grep -qF 'Leaving KubernetesNodes tenant-a/kubernetes-nodes-old-md0 on v1.31' "$WORK/out"
  if grep -q 'kubernetes-nodes-old-md1' "$WORK/out"; then echo "acted on a pool that is not on v1.31"; exit 1; fi
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "a skip entry that only resembles a cluster leaves it held" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Sleeping' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  export KUBERNETES_VERSION_SKIP='tenant-b/kubernetes-old,tenant-a/kubernetes-ol,tenant-a/kubernetes-old-2,xtenant-a/kubernetes-old,enant-a/kubernetes-old,*'
  refuses_before_any_patch
  grep -qF 'tenant-a/kubernetes-old runs v1.31.14 (Sleeping)' "$WORK/out"
}

# kubernetes-nodes.clusterName: clusterReleaseName when it is set and not
# empty, kubernetes-<cluster> otherwise.
@test "a pool belongs to the cluster release its clusterReleaseName names" {
  prep
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-h","name":"wrapper-cluster","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-h","name":"kubernetes-nodes-wrap-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"wrap","clusterReleaseName":"wrapper-cluster","version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-h","name":"kubernetes-nodes-plain-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"wrapper-cluster","version":"v1.31"}}}
]}
JSON
  : > "$FAKE_TCP"
  export KUBERNETES_VERSION_SKIP='tenant-h/wrapper-cluster'
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$WORK/out"
  grep -qF 'Leaving KubernetesNodes tenant-h/kubernetes-nodes-wrap-md0 on v1.31' "$WORK/out"
  grep -qxF "$(patch_line tenant-h kubernetes-nodes-plain-md0)" "$FAKE_CMDLOG"
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 1 ]
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "$STAMP" ]
}

@test "a pool with an empty clusterReleaseName belongs to kubernetes-<cluster>" {
  prep
  cat > "$FAKE_HR_LIST" <<JSON
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-old","labels":{"apps.cozystack.io/application.kind":"Kubernetes"}},
   "spec":{"chartRef":$K8S_CHART,"values":{"version":"v1.31"}}},
  {"metadata":{"namespace":"tenant-a","name":"kubernetes-nodes-old-md0","labels":{"apps.cozystack.io/application.kind":"KubernetesNodes"}},
   "spec":{"chartRef":$NODES_CHART,"values":{"cluster":"old","clusterReleaseName":"","version":"v1.31"}}}
]}
JSON
  export KUBERNETES_VERSION_SKIP='tenant-a/kubernetes-old'
  bash "$MIG" >"$WORK/out" 2>&1
  cat "$WORK/out"
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "moved a pool of a skipped cluster"; exit 1; fi
  grep -qF 'Leaving KubernetesNodes tenant-a/kubernetes-nodes-old-md0 on v1.31' "$WORK/out"
}

@test "the refusal names the key that leaves a cluster behind" {
  prep
  printf '%s\n' 'tenant-a/kubernetes-old v1.31.14 Sleeping' 'tenant-d/kubernetes-inline v1.31.13 Ready' > "$FAKE_TCP"
  refuses_before_any_patch
  grep -qF 'kubectl edit package.cozystack.io cozystack.cozystack-platform' "$WORK/out"
  grep -qF '              kubernetesVersionSkip:' "$WORK/out"
}

@test "a failed control plane read stops before any patch" {
  prep
  export FAKE_TCP_FAIL=1
  refuses_before_any_patch
  grep -qF 'tenantcontrolplanes.kamaji.clastix.io is forbidden' "$WORK/out"
}

@test "dry run reports what it would move without writing anything" {
  prep
  export MIGRATION_DRY_RUN=1
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  grep -qF '[dry-run] would move Kubernetes tenant-a/kubernetes-old from v1.31 to v1.32' "$WORK/out"
  grep -qF '[dry-run] would move KubernetesNodes tenant-e/kubernetes-nodes-lagging-md0 from v1.31 to v1.32' "$WORK/out"
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "unexpected line matching '^PATCH'"; exit 1; fi
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "unexpected line matching '^STAMP'"; exit 1; fi
}

# True for the release that ships this migration only. When the removal of
# v1.32 turns it red, delete it: that removal's migration moves v1.32 on, and its
# own suite checks its target.
@test "both charts offer the minor the migration moves to" {
  to=$(sed -n 's/^NEW_VERSION="\(v[0-9.]*\)"$/\1/p' "$MIG")
  [ -n "$to" ]
  for chart in kubernetes kubernetes-nodes; do
    yq --exit-status "has(\"$to\")" "packages/apps/$chart/files/versions.yaml" >/dev/null \
      || { echo "packages/apps/$chart does not offer $to"; exit 1; }
  done
}
