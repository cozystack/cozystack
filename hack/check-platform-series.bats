#!/usr/bin/env bats

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"

setup() {
    strict_setup
    tmp=$(mktemp -d)
    cd "$tmp"
    git init -q
    mkdir -p packages/system/monitoring-agents packages/system/example/alerts
    # The families the check lists by hand, plus the one the fixtures read.
    cat > packages/system/monitoring-agents/values.yaml <<'EOF'
platformSeries:
  - kube_.*
  # a comment inside the list
  - container_.*
  - SeaweedFS_.*
  - cnpg_.*
  - capi_machine_.*
  - gotk_resource_info
  - pod_pvc_allocation
  - kubecost_load_balancer_cost
  - service_selector_labels
  - deployment_match_labels
  - statefulSet_match_labels

other: true
EOF
}

teardown() {
    cd "$REPO_ROOT"
    rm -rf "$tmp"
}

write_rule() {
    cat > packages/system/example/alerts/rules.yaml
    git add .
}

run_check() {
    python3 "$REPO_ROOT/hack/check-platform-series.py" > output 2>&1
}

@test "every family the in-tree rules read is kept in tenant-root" {
    cd "$REPO_ROOT"
    python3 hack/check-platform-series.py
}

@test "a rule on a family outside platformSeries fails" {
    write_rule <<'EOF'
      rules:
        - alert: Broken
          expr: sum by (namespace) (rate(example_errors_total{job="kube_x"}[5m])) > 0
          for: 5m
EOF
    if run_check; then
        cat output
        return 1
    fi
    grep -q '^example_errors_total: read by packages/system/example/alerts/rules.yaml$' output
}

@test "a rule that only a tenant's VMAlert evaluates may read any family" {
    write_rule <<'EOF'
kind: PrometheusRule
metadata:
  name: example
  labels:
    monitoring.cozystack.io/scope: tenant
spec:
  groups:
  - rules:
    - alert: Tenant
      expr: example_errors_total > 0
EOF
    run_check || { cat output; return 1; }

    # One more rule object without the label is read by the platform.
    sed '/scope: tenant/d; /labels:/d' packages/system/example/alerts/rules.yaml > second
    { echo ---; cat second; } >> packages/system/example/alerts/rules.yaml
    git add .
    if run_check; then
        cat output
        return 1
    fi
}

@test "families in block, quoted and __name__ expressions are found" {
    write_rule <<'EOF'
      rules:
        - alert: Block
          expr: |-
            kube_pod_info * on (pod) group_left (node)
              block_errors_total offset 5m > 1e3
          for: 5m
        - alert: Quoted
          expr: "kube_pod_info{a=\"b\"} unless quoted_errors_total"
        - record: example:recorded
          expr: count({__name__=~"named_.*"})
EOF
    if run_check; then
        cat output
        return 1
    fi
    [ "$(grep -c ': read by packages/' output)" -eq 3 ]
    grep -q '^block_errors_total: ' output
    grep -q '^quoted_errors_total: ' output
    grep -q '^named_x: ' output
}

@test "kept, recorded and cluster-scoped families pass" {
    write_rule <<'EOF'
      rules:
        - record: example:recorded
          expr: sum by (pod) (kube_pod_info{x="other_total"})
        - alert: Fine
          expr: example:recorded > 0 and on (node) node_load1{namespace={{ .Release.Namespace | quote }}} > {{ $limit }}
EOF
    run_check || { cat output; return 1; }
}

@test "dropping a family that OpenCost reads fails" {
    sed -i.bak '/pod_pvc_allocation/d' packages/system/monitoring-agents/values.yaml
    write_rule <<'EOF'
        - alert: Fine
          expr: kube_pod_info > 0
EOF
    if run_check; then
        cat output
        return 1
    fi
    grep -q '^pod_pvc_allocation: read by OpenCost' output
}

@test "apiserver and scheduler families pass with the job of the management cluster" {
    write_rule <<'EOF'
      rules:
        - alert: ApiServer
          expr: sum(rate(apiserver_request_total{job="kube-apiserver",code=~"5.."}[5m])) > 1
        - alert: Scheduler
          expr: |-
            histogram_quantile(0.99, sum by (le) (rate(scheduler_e2e_seconds_bucket{le!="1", job="kube-scheduler"}[5m]))) > 1
EOF
    run_check || { cat output; return 1; }
}

@test "an apiserver family without the job of the management cluster fails" {
    write_rule <<'EOF'
        - alert: Tenants
          expr: rate(apiserver_request_total{namespace=~"tenant-.*",code=~"5.."}[5m]) > 0
        - alert: OneSideOnly
          expr: apiserver_objects{job="kube-apiserver"} > on (resource) apiserver_objects
        - alert: AnotherJob
          expr: apiserver_inflight{job="kube-scheduler"} > 0 and apiserver_storage{exported_job="kube-apiserver"}
        - alert: OtherApiserverFamilies
          expr: aggregator_unavailable_apiservice > 0 or rate(rest_client_requests_total[5m]) > 0
EOF
    if run_check; then
        cat output
        return 1
    fi
    grep -q '^apiserver_request_total: ' output
    grep -q '^apiserver_objects: ' output
    grep -q '^apiserver_inflight: ' output
    grep -q '^apiserver_storage: ' output
    grep -q '^aggregator_unavailable_apiservice: ' output
    grep -q '^rest_client_requests_total: ' output
}

@test "a scheduler family without the job of the management cluster fails" {
    write_rule <<'EOF'
        - alert: Tenants
          expr: rate(scheduler_schedule_attempts_total{result="error"}[5m]) > 0
EOF
    if run_check; then
        cat output
        return 1
    fi
    grep -q '^scheduler_schedule_attempts_total: ' output
}

@test "dropping the nodes of tenant clusters fails" {
    sed -i.bak '/capi_machine_/d' packages/system/monitoring-agents/values.yaml
    write_rule <<'EOF'
        - alert: Fine
          expr: kube_pod_info > 0
EOF
    if run_check; then
        cat output
        return 1
    fi
    grep -q '^capi_machine_info: read by tenants' output
}
