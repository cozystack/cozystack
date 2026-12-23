#!/usr/bin/env bats
# Unit test: the refusals of the Talos to Kubernetes support-matrix guard in
# packages/apps/kubernetes-nodes (kubernetes-nodes.assertTalosSupportsKubernetes,
# called from templates/nodegroup.yaml for talos.version and again for the
# release osImage resolves to).
#
# On the shipped chart a refusal is unreachable: the values schema offers only
# Kubernetes versions the v1.13 row lists, and files/versions.yaml, which another
# template fails on first, holds the same set. The guard is there for the day a
# Talos row stops listing a version the chart still offers. So this renders a
# copy of the chart with --skip-schema-validation and one extra versions.yaml row
# for a version the matrix does not list. The pairings the guard lets through
# are in the chart's own tests/talos_k8s_support_matrix_test.yaml.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
CHART="$REPO_ROOT/packages/apps/kubernetes-nodes"

chart_copy() {
  copy="$BATS_TEST_TMPDIR/chart"
  if [ ! -d "$copy" ]; then
    cp -RL "$CHART" "$copy"
    printf '"v1.30": "v1.30.14"\n' >> "$copy/files/versions.yaml"
  fi
}

# render_pool <args...> renders the pool chart copy with the given --set flags and
# prints helm's output, errors included. The copy lives in the test's own tmpdir.
render_pool() {
  chart_copy
  helm template kubernetes-nodes-myk8s-md0 "$copy" --namespace tenant-test \
    --skip-schema-validation \
    --set talos.version=v1.13.6 \
    --set cluster=myk8s \
    --set _cluster.cluster-domain=cozy.local \
    --set minReplicas=1 --set maxReplicas=3 \
    --set instanceType= --set resources.cpu=2 --set resources.memory=4Gi \
    --set diskSize=20Gi --set storageClass=replicated \
    "$@" 2>&1
}

@test "an in-window pairing renders on the same copy, so the refusals below are the guard's" {
  out=$(render_pool --set version=v1.31) || { echo "$out" >&2; return 1; }
  printf '%s\n' "$out" | grep -q '^kind: KubevirtMachineTemplate$'
}

@test "a Kubernetes version outside the row of talos.version is refused" {
  if out=$(render_pool --set version=v1.30); then
    echo "render succeeded with Kubernetes v1.30 on Talos v1.13.6" >&2
    return 1
  fi
  printf '%s\n' "$out" | grep -qF "Kubernetes v1.30 is not supported by Talos v1.13.6. Supported versions: [v1.31 v1.32 v1.33 v1.34 v1.35 v1.36]. Set 'version' to one of those, or name a WorkerClass whose Talos release supports v1.30." \
    || { echo "$out" >&2; return 1; }
}

@test "an older patch release of a listed Talos minor is checked against the same row" {
  if out=$(render_pool --set version=v1.30 --set talos.version=v1.13.0); then
    echo "render succeeded with Kubernetes v1.30 on Talos v1.13.0: the guard is not keyed on the minor" >&2
    return 1
  fi
  printf '%s\n' "$out" | grep -qF 'Kubernetes v1.30 is not supported by Talos v1.13.0.' \
    || { echo "$out" >&2; return 1; }
}

# talos.version names a minor the matrix does not list, so the first call lets the
# pool through and only the call fed the osImage release can refuse it.
@test "a Kubernetes version outside the row of osImage.factory.version is refused" {
  if out=$(render_pool --set version=v1.30 --set talos.version=v1.12.0 --set osImage.factory.version=v1.13.0); then
    echo "render succeeded with Kubernetes v1.30 on Talos v1.13.0 reached through osImage.factory" >&2
    return 1
  fi
  printf '%s\n' "$out" | grep -qF 'Kubernetes v1.30 is not supported by Talos v1.13.0.' \
    && printf '%s\n' "$out" | grep -qF "nodeGroup md0 reaches this Talos release through its osImage override, not through talos.version. Set 'version' to one of those, or name a WorkerClass whose Talos release supports v1.30." \
    || { echo "$out" >&2; return 1; }
}

@test "a Kubernetes version outside the row of osImage.builtin.version is refused" {
  if out=$(render_pool --set version=v1.30 --set talos.version=v1.12.0 --set osImage.builtin.version=v1.13.0); then
    echo "render succeeded with Kubernetes v1.30 on Talos v1.13.0 reached through osImage.builtin" >&2
    return 1
  fi
  printf '%s\n' "$out" | grep -qF 'Kubernetes v1.30 is not supported by Talos v1.13.0.' \
    && printf '%s\n' "$out" | grep -qF 'nodeGroup md0 reaches this Talos release through its osImage override' \
    || { echo "$out" >&2; return 1; }
}

# class_pool <bootstrapConfig> <infrastructureConfig> <pattern> runs helm unittest
# on the copy for a pool on Kubernetes v1.30 whose WorkerClass "old" carries the
# given configuration, and fails unless the render fails with a message matching
# the pattern. helm template has no cluster to look the class up in.
class_pool() {
  chart_copy
  cat > "$copy/tests/class_matrix_test.yaml" <<EOF
suite: a WorkerClass whose Talos release does not list the pool's Kubernetes version
templates: [templates/nodegroup.yaml]
release: {name: kubernetes-nodes-myk8s-md0, namespace: tenant-test}
capabilities: {apiVersions: [cozystack.io/v1alpha1/WorkerClass]}
set:
  cluster: myk8s
  _cluster: {cluster-domain: cozy.local}
  version: v1.30
  minReplicas: 1
  maxReplicas: 3
  instanceType: ""
  resources: {cpu: 2, memory: 4Gi}
  storageClass: replicated
  workerClassName: old
kubernetesProvider:
  scheme:
    "cozystack.io/v1alpha1/WorkerClass":
      gvr: {group: cozystack.io, version: v1alpha1, resource: workerclasses}
      namespaced: false
  objects:
    - kind: WorkerClass
      apiVersion: cozystack.io/v1alpha1
      metadata: {name: old}
      spec:
        bootstrapProvider: talos
        bootstrapConfig: $1
        infrastructureProvider: kubevirt
        infrastructureConfig: $2
tests:
  - it: refuses the pool
    asserts:
      - failedTemplate:
          errorPattern: '$3'
EOF
  helm unittest --skip-schema-validation --file tests/class_matrix_test.yaml "$copy" 2>&1
}

@test "a Kubernetes version outside the row of the class's Talos release names the class and the release" {
  out=$(class_pool '{version: v1.13.0, schematicID: class123, imageFactoryURL: "https://factory.example.com", installerRepository: registry.example.com/installer}' '{}' \
    "Kubernetes v1\\.30 is not supported by Talos v1\\.13\\.0\\..* Set .version. to one of those, or name a WorkerClass whose Talos release supports v1\\.30; WorkerClass \"old\" has v1\\.13\\.0\\.") \
    || { echo "$out" >&2; return 1; }
}

@test "a Kubernetes version outside the row of the release the class's osImage names names the class" {
  out=$(class_pool '{version: v1.12.0, schematicID: class123, imageFactoryURL: "https://factory.example.com", installerRepository: registry.example.com/installer}' '{osImage: {factory: {version: v1.13.0}}}' \
    "Kubernetes v1\\.30 is not supported by Talos v1\\.13\\.0\\..*nodeGroup md0 reaches this Talos release through the osImage of WorkerClass \"old\"\\. Set .version. to one of those, or name a class whose image release supports v1\\.30\\.") \
    || { echo "$out" >&2; return 1; }
}
