#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# The values schema refuses a taint without a key or an effect, with an effect
# outside the three Kubernetes knows or a key outside the label key format, and
# a label without a value, before the chart renders. helm-unittest validates
# the schema, so the chart's own refusals of these render a copy of the chart
# without it, on the values of tests/labels_taints_test.yaml.
#
# Run with: bats hack/kubernetes-nodes-labels-taints_test.bats
# -----------------------------------------------------------------------------

load test_helper

CHART=packages/apps/kubernetes-nodes

@test "a pool refuses the taints and labels its values schema refuses" {
    copy="$BATS_TEST_TMPDIR/chart"
    cp -RL "$CHART" "$copy"
    yq '.tests = [
      {"it": "refuses a taint with an unknown effect", "template": "templates/talos-reconcile-job.yaml",
       "set": {"taints": [{"key": "example.com/x", "effect": "Sometimes"}]},
       "asserts": [{"failedTemplate": {"errorMessage": "taint \"example.com/x\" has effect \"Sometimes\"; use NoSchedule, PreferNoSchedule or NoExecute"}}]},
      {"it": "refuses a taint without an effect", "template": "templates/talos-reconcile-job.yaml",
       "set": {"taints": [{"key": "example.com/x"}]},
       "asserts": [{"failedTemplate": {"errorMessage": "taint \"example.com/x\" has effect \"\"; use NoSchedule, PreferNoSchedule or NoExecute"}}]},
      {"it": "refuses a taint without a key", "template": "templates/talos-reconcile-job.yaml",
       "set": {"taints": [{"effect": "NoSchedule"}]},
       "asserts": [{"failedTemplate": {"errorMessage": "taint \"\" is not a valid taint key"}}]},
      {"it": "refuses a taint key outside the label key format", "template": "templates/talos-reconcile-job.yaml",
       "set": {"taints": [{"key": "bad key", "effect": "NoSchedule"}]},
       "asserts": [{"failedTemplate": {"errorMessage": "taint \"bad key\" is not a valid taint key"}}]},
      {"it": "refuses a label without a value", "template": "templates/talos-reconcile-job.yaml",
       "set": {"labels": {"example.com/x": null}},
       "asserts": [{"failedTemplate": {"errorMessage": "label \"example.com/x\" has no value; use \"\" for an empty one"}}]}]' \
        "$CHART/tests/labels_taints_test.yaml" > "$copy/tests/labels_taints_schemaless_test.yaml"
    run helm unittest --skip-schema-validation --file tests/labels_taints_schemaless_test.yaml "$copy"
    [ "$status" -eq 0 ] || { echo "$output" >&2; return 1; }
}
