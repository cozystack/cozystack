#!/usr/bin/env bats
# hack/check-schema-defaults.sh must refuse a chart whose ApplicationDefinition
# schema defaults a field differently from its values.yaml, and accept one in
# step with it.

load test_helper

setup() {
  strict_setup
  ROOT=$(git rev-parse --show-toplevel)
  WORK=$(mktemp -d)
  mkdir -p "$WORK/chart"
  cat >"$WORK/chart/Chart.yaml" <<'EOF'
name: probe
EOF
  cat >"$WORK/chart/Makefile" <<EOF
generate:
	OUT=$WORK/rd.yaml ../../../hack/update-crd.sh
EOF
  cat >"$WORK/chart/values.yaml" <<'EOF'
replicas: 2
storage:
  size: 10Gi
  cpu: "1"
items:
- name: a
  interval: 15s
EOF
}

teardown() {
  rm -rf "$WORK"
}

rd() {
  local schema=$1
  jq -n --arg s "$schema" '{kind: "ApplicationDefinition", spec: {application: {kind: "Probe", openAPISchema: $s}}}' >"$WORK/rd.yaml"
}

@test "a schema in step with values.yaml passes" {
  rd '{"type":"object","properties":{"replicas":{"type":"integer","default":2},"storage":{"type":"object","default":{},"properties":{"size":{"type":"string","default":"10Gi"},"cpu":{"x-kubernetes-int-or-string":true,"default":1}}},"items":{"type":"array","default":[{"name":"a"}],"items":{"type":"object","properties":{"name":{"type":"string"},"interval":{"type":"string","default":"15s"}}}}}}'
  run "$ROOT/hack/check-schema-defaults.sh" "$WORK/chart"
  echo "$output"
  [ "$status" -eq 0 ]
}

@test "a schema default that differs from values.yaml fails, naming the path" {
  rd '{"type":"object","properties":{"replicas":{"type":"integer","default":3},"storage":{"type":"object","default":{},"properties":{"size":{"type":"string","default":"20Gi"}}}}}'
  run "$ROOT/hack/check-schema-defaults.sh" "$WORK/chart"
  echo "$output"
  [ "$status" -ne 0 ]
  [[ "$output" == *'replicas: schema default 3, values.yaml 2'* ]]
  [[ "$output" == *'storage.size: schema default "20Gi", values.yaml "10Gi"'* ]]
}

@test "a schema default for a key values.yaml does not set fails" {
  rd '{"type":"object","properties":{"storage":{"type":"object","default":{},"properties":{"class":{"type":"string","default":"fast"}}}}}'
  run "$ROOT/hack/check-schema-defaults.sh" "$WORK/chart"
  echo "$output"
  [ "$status" -ne 0 ]
  [[ "$output" == *'storage.class: schema default "fast", values.yaml null'* ]]
}

@test "a default inside array items is checked against each item" {
  rd '{"type":"object","properties":{"items":{"type":"array","default":[{"name":"a"}],"items":{"type":"object","properties":{"name":{"type":"string"},"interval":{"type":"string","default":"5m"}}}}}}'
  run "$ROOT/hack/check-schema-defaults.sh" "$WORK/chart"
  echo "$output"
  [ "$status" -ne 0 ]
  [[ "$output" == *'items: schema default'* ]]
}

@test "every tenant module with an ApplicationDefinition is in step" {
  run "$ROOT/hack/check-schema-defaults.sh"
  echo "$output"
  [ "$status" -eq 0 ]
}
