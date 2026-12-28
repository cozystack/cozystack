#!/usr/bin/env bats

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
VMALERT_TOOL_IMAGE="victoriametrics/vmalert-tool:v1.136.0@sha256:417346d7b6fdb66d8e3984887c2ad114535ec7d983eeef53381b56c776f333f1"

# The rules live in the charts of the applications: render one and run its cases.
check_app() {
  docker info >/dev/null 2>&1 || {
    echo "docker is required to run the cases in $VMALERT_TOOL_IMAGE" >&2
    return 1
  }
  work=$(mktemp -d)
  rc=0
  helm template "$1-orders" "$REPO_ROOT/packages/apps/$1" --namespace tenant-a --set replicas=2 \
    --set _cluster.cluster-domain=cozy.local --set-json _cluster.scheduling={} \
    --show-only templates/prometheus-rules.yaml > "$work/rendered.yaml" || rc=$?
  yq '.spec' "$work/rendered.yaml" > "$work/rules.yaml" || rc=$?
  cp "$REPO_ROOT/hack/testdata/replication-alerts/$1.yaml" "$work/unittest.yaml" || rc=$?
  if [ "$rc" -eq 0 ]; then
    docker run --rm --network none -v "$work:/w:ro" "$VMALERT_TOOL_IMAGE" \
      unittest --files /w/unittest.yaml > "$work/out" 2>&1 || rc=$?
    cat "$work/out"
  fi
  passed=$(grep -cx 'SUCCESS' "$work/out" 2>/dev/null || true)
  rm -rf "$work"
  [ "$rc" -eq 0 ] && [ "$passed" -eq 1 ]
}

@test "MariaDB replication alerts pass their vmalert-tool cases" {
  check_app mariadb
}

@test "Postgres replication alerts pass their vmalert-tool cases" {
  check_app postgres
}
