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

# kept_pool <talos> <osImage> <annotations> <asserts> runs helm unittest on the
# copy for a pool on Kubernetes v1.30, templateRevision "2", whose live
# MachineDeployment carries the given annotations. Without annotations it is a
# MachineDeployment an earlier chart rendered, which the pool keeps.
kept_pool() {
  chart_copy
  cat > "$copy/tests/kept_matrix_test.yaml" <<EOF
suite: a pool whose Kubernetes version is outside the row of its Talos release
templates: [templates/nodegroup.yaml]
release: {name: kubernetes-nodes-myk8s-md0, namespace: tenant-test}
set:
  cluster: myk8s
  _cluster: {cluster-domain: cozy.local}
  version: v1.30
  minReplicas: 1
  maxReplicas: 3
  instanceType: ""
  resources: {cpu: 2, memory: 4Gi}
  storageClass: replicated
  templateRevision: "2"
  talos: $1
  osImage: $2
kubernetesProvider:
  scheme:
    "cluster.x-k8s.io/v1beta1/MachineDeployment":
      gvr: {group: cluster.x-k8s.io, version: v1beta1, resource: machinedeployments}
      namespaced: true
    "cluster.x-k8s.io/v1beta1/MachineSet":
      gvr: {group: cluster.x-k8s.io, version: v1beta1, resource: machinesets}
      namespaced: true
    "infrastructure.cluster.x-k8s.io/v1alpha1/KubevirtMachineTemplate":
      gvr: {group: infrastructure.cluster.x-k8s.io, version: v1alpha1, resource: kubevirtmachinetemplates}
      namespaced: true
  objects:
    - kind: MachineSet
      apiVersion: cluster.x-k8s.io/v1beta1
      metadata: {name: ignored-ms, namespace: tenant-test}
      spec: {template: {spec: {infrastructureRef: {kind: Other, name: ignored}}}}
    - kind: KubevirtMachineTemplate
      apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
      metadata:
        name: kubernetes-myk8s-md0-bbbbbb
        namespace: tenant-test
        annotations: {meta.helm.sh/release-name: kubernetes-nodes-myk8s-md0}
      spec: {template: {spec: {live: "true"}}}
    - kind: MachineDeployment
      apiVersion: cluster.x-k8s.io/v1beta1
      metadata:
        name: kubernetes-myk8s-md0
        namespace: tenant-test
        annotations: $3
      spec:
        template:
          spec:
            bootstrap: {configRef: {kind: TalosConfigTemplate, name: kubernetes-myk8s-md0-aaaaaa}}
            infrastructureRef: {kind: KubevirtMachineTemplate, name: kubernetes-myk8s-md0-bbbbbb}
            version: v1.30.14
tests:
  - it: renders as asserted
    asserts: $4
EOF
  helm unittest --skip-schema-validation --file tests/kept_matrix_test.yaml "$copy" 2>&1
}

@test "a pool that keeps its templates is not refused for the pairing it runs" {
  out=$(kept_pool '{version: v1.13.6}' '{}' '{}' \
    '[{equal: {path: spec.template.spec.bootstrap.configRef.name, value: kubernetes-myk8s-md0-aaaaaa}, documentSelector: {path: kind, value: MachineDeployment}}]') \
    || { echo "$out" >&2; return 1; }
}

@test "a pool that keeps its templates is not refused for the release its osImage names" {
  out=$(kept_pool '{version: v1.12.0}' '{factory: {version: v1.13.0}}' '{}' \
    '[{equal: {path: spec.template.spec.infrastructureRef.name, value: kubernetes-myk8s-md0-bbbbbb}, documentSelector: {path: kind, value: MachineDeployment}}]') \
    || { echo "$out" >&2; return 1; }
}

@test "the same pool is refused once it asks for new templates" {
  out=$(kept_pool '{version: v1.13.6}' '{}' '{workerclasses.cozystack.io/template-revision: "1", workerclasses.cozystack.io/input-digest: recorded}' \
    "[{failedTemplate: {errorPattern: 'Kubernetes v1\\.30 is not supported by Talos v1\\.13\\.6\\.'}}]") \
    || { echo "$out" >&2; return 1; }
}
