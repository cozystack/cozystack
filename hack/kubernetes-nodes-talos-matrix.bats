#!/usr/bin/env bats
# Kubernetes v1.30 is added only to this chart copy so the matrix refusal is
# exercised independently of the shipped schema and version-map bounds.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
CHART="$REPO_ROOT/packages/apps/kubernetes-nodes"

# render_pool <args...> renders the pool chart copy with the given --set flags and
# prints helm's output, errors included. The copy lives in the test's own tmpdir.
render_pool() {
  copy="$BATS_TEST_TMPDIR/chart"
  if [ ! -d "$copy" ]; then
    cp -RL "$CHART" "$copy"
    printf '"v1.30": "v1.30.14"\n' >> "$copy/files/versions.yaml"
  fi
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
  printf '%s\n' "$out" | grep -qF "Kubernetes v1.30 is not supported by Talos v1.13.6. Supported versions: [v1.31 v1.32 v1.33 v1.34 v1.35 v1.36]. Choose a Kubernetes version this Talos release supports, or set talos.version to a Talos release that supports it." \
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

@test "a Kubernetes version outside the row of osImage.factory.version is refused" {
  if out=$(render_pool --set version=v1.30 --set talos.version=v1.12.0 --set osImage.factory.version=v1.13.0); then
    echo "render succeeded with Kubernetes v1.30 on Talos v1.13.0 reached through osImage.factory" >&2
    return 1
  fi
  printf '%s\n' "$out" | grep -qF 'Kubernetes v1.30 is not supported by Talos v1.13.0.' \
    && printf '%s\n' "$out" | grep -qF 'nodeGroup md0 reaches this Talos release through its osImage override' \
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

@test "every catalog minor boots the kubelet patch its MachineDeployment declares" {
  versions=$(yq 'keys | .[]' "$CHART/files/versions.yaml")
  [ -n "$versions" ]
  for version in $versions; do
    out=$(render_pool --set version="$version") \
      || out=$(render_pool --set version="$version" --set talos.version=v1.14.0) \
      || { echo "$out" >&2; return 1; }
    md=$(printf '%s\n' "$out" | yq 'select(.kind == "MachineDeployment") | .spec.template.spec.version')
    kubelet=$(printf '%s\n' "$out" | yq 'select(.kind == "Job") | .spec.template.spec.containers[].command[]' \
      | grep -oE '/kubelet:v[0-9]+\.[0-9]+\.[0-9]+' | sort -u)
    [ "$kubelet" = "/kubelet:$md" ] || { echo "$version: MachineDeployment $md, kubelet [$kubelet]" >&2; return 1; }
  done
}
