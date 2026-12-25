#!/usr/bin/env bats
# Unit test: the clickhouse ResourceDefinition hands tenants the key-free trust
# anchor and no other Secret.
#
# The chart issues <release>.ca-tls (CA certificate and CA private key) and
# <release>.tls (server certificate and private key). A tenant that could read
# the first could issue certificates of its own, so the only grant is the label
# the CA-extraction controller puts on the <release>.tenant-ca projection.
#
# Asserted against the rendered chart, because templates/cozyrd.yaml emits
# every file under cozyrds/, and in bats because packages/system/clickhouse-rd
# has no `test:` target for helm-unittest to run under.
#
# spec.secrets is compared whole: an extra matchLabels entry could grant the
# key-bearing Secrets, which carry cert-manager's own labels, without naming
# them.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
CHART="$REPO_ROOT/packages/system/clickhouse-rd"

EXPECTED_SECRETS='{"exclude":[],"include":[{"matchLabels":{"internal.cozystack.io/tenant-ca":"true"}}]}'

# The matcher ORs across include entries, so their order means nothing.
NORMALIZE='{exclude: (.exclude // []), include: (.include | sort)}'

# yq eval-all, not eval: eval runs once per document, so a count taken with it
# is 1 for each document instead of their number.

@test "clickhouse-rd renders exactly one ApplicationDefinition" {
  rendered=$(helm template clickhouse-rd "$CHART") || return 1

  # yq counts an empty stream as one document.
  if [ -z "$rendered" ]; then
    echo "helm template produced no output for $CHART" >&2
    return 1
  fi

  count=$(printf '%s\n' "$rendered" | yq eval-all '[.] | length' -) || return 1

  if [ "$count" != "1" ]; then
    echo "Expected exactly 1 rendered document from $CHART, got: $count" >&2
    return 1
  fi
}

@test "clickhouse-rd exposes no Secret beyond the trust anchor" {
  rendered=$(helm template clickhouse-rd "$CHART") || return 1

  actual=$(printf '%s\n' "$rendered" \
    | yq eval-all --output-format=json '[.. | select(has("secrets")) | .secrets]' - \
    | jq --sort-keys --compact-output "if length == 1 then .[0] else . end | $NORMALIZE") || return 1

  expected=$(printf '%s' "$EXPECTED_SECRETS" \
    | jq --sort-keys --compact-output "$NORMALIZE") || return 1

  if [ -z "$actual" ] || [ "$actual" = "null" ]; then
    echo "spec.secrets is missing from the rendered ResourceDefinition" >&2
    return 1
  fi

  if [ "$actual" != "$expected" ]; then
    echo "Unexpected tenant Secret surface in the rendered clickhouse-rd:" >&2
    echo "  actual:   $actual" >&2
    echo "  expected: $expected" >&2
    return 1
  fi
}
