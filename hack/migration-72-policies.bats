#!/usr/bin/env bats
# Migration 72 hands every admission policy and binding cozystack-basics
# rendered to the cozystack-policies release. A policy the migration does not
# name stays owned by cozystack-basics: that release's upgrade deletes it and
# cozystack-policies then fails to install it over a resource Helm does not
# own. The list in the migration and the policies the chart renders must
# match, name for name.
#
# Run with: bats hack/migration-72-policies.bats

load test_helper

MIGRATION=packages/core/platform/images/migrations/migrations/72
POLICIES_CHART=packages/system/cozystack-policies

chart_policies() {
  helm template cozystack-policies "$POLICIES_CHART" \
    --set _cluster.root-host=example.org \
    --api-versions "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy" \
    | yq eval-all -N 'select(.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") | .metadata.name' - \
    | sort -u
}

migration_policies() {
  sed -n '/^POLICIES="/,/"$/p' "$MIGRATION" | tr -d '"' | sed 's/^POLICIES=//' | sort -u
}

@test "migration 72 hands over exactly the policies the chart renders" {
  chart=$(chart_policies)
  migration=$(migration_policies)
  [ -n "$chart" ]
  if [ "$chart" != "$migration" ]; then
    echo "chart renders:" >&2; echo "$chart" >&2
    echo "migration names:" >&2; echo "$migration" >&2
    false
  fi
}
