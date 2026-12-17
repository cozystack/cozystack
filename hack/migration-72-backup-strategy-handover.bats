#!/usr/bin/env bats
# Platform migration 72 hands the objects of the single backupstrategy-controller
# Helm release over to the per-strategy releases before the charts change. A
# migration runs once and is never repeated, and what this one fails to protect
# is deleted by the upgrade that follows, so these cases run the real script
# against a kubectl that serves a cluster described as files
# (hack/testdata/migration-72/kubectl) and assert on the order of what it
# changes. The steps of the handover are tested where they are maintained, in
# github.com/cozystack/backup-strategies.
#
# CI runs this file under Bats through `make bats-unit-tests`. It stays
# compatible with the `hack/cozytest.sh` translator, so it avoids `run`,
# `$status` and setup().

load test_helper

MIG="$PWD/packages/core/platform/images/migrations/migrations/72"
GROUP=strategy.backups.cozystack.io

cluster() {
  FAKE_STATE=$(mktemp -d)
  export FAKE_STATE
  mkdir -p "$FAKE_STATE/bin" "$FAKE_STATE/owner" "$FAKE_STATE/objects"
  cp "$PWD/hack/testdata/migration-72/kubectl" "$FAKE_STATE/bin/kubectl"
  PATH="$FAKE_STATE/bin:$PATH"
  export PATH
  unset KUBECTL
  : > "$FAKE_STATE/calls"
  : > "$FAKE_STATE/release"
  echo '["--leader-elect"]' > "$FAKE_STATE/deployment-args"
  printf '%s\n' "cnpgs.$GROUP" backupclasses.backups.cozystack.io > "$FAKE_STATE/crds"
  echo backupstrategy-controller > "$FAKE_STATE/owner/customresourcedefinition__cnpgs.$GROUP"
  echo backupstrategy-controller > "$FAKE_STATE/owner/backupclasses.backups.cozystack.io__cozy-default"
  echo '[{"application":{"kind":"Postgres"},"strategyRef":{"kind":"CNPG","name":"cozy-default-cnpg"}}]' \
    > "$FAKE_STATE/class-strategies"
}

@test "migration 72 protects the strategy CRDs, then stamps version 73" {
  cluster
  sh "$MIG"
  grep -F "customresourcedefinition cnpgs.$GROUP" "$FAKE_STATE/calls" | grep -F -q "helm.sh/resource-policy=keep"
  [ "$(tail -n 1 "$FAKE_STATE/calls")" = stamp ]
  [ "$(yq '.data.version' "$FAKE_STATE/stamped")" = 73 ]
}

@test "migration 72 stamps version 73 on a cluster that never had the single release" {
  cluster
  rm "$FAKE_STATE/release"
  sh "$MIG"
  [ "$(cat "$FAKE_STATE/calls")" = stamp ]
}

@test "migration 72 does not stamp when the handover fails" {
  cluster
  : > "$FAKE_STATE/fail-annotate"
  if sh "$MIG"; then
    echo "FAIL: the migration reported success with a CRD left unprotected"
    false
  fi
  if grep -q stamp "$FAKE_STATE/calls"; then
    echo "FAIL: the version was stamped past a failed handover"
    false
  fi
}

@test "migration 72 does not stamp when a read of the cluster fails" {
  for read in "get secrets" "get customresourcedefinitions --output=name" "release-name}"; do
    cluster
    printf '%s' "$read" > "$FAKE_STATE/fail-read"
    if sh "$MIG"; then
      echo "FAIL: a failed '$read' ended the migration with success"
      false
    fi
    if grep -q stamp "$FAKE_STATE/calls"; then
      echo "FAIL: the version was stamped past a failed '$read'"
      false
    fi
  done
}

# A cluster that already ran this handover, under an earlier number of the
# migration, runs it again when its counter is reset to pick up the migrations
# numbered before it.
@test "migration 72 changes nothing on a cluster the handover already ran on" {
  cluster
  echo '["--leader-elect","--strategies=Job"]' > "$FAKE_STATE/deployment-args"
  echo backup-strategy-cnpg > "$FAKE_STATE/owner/customresourcedefinition__cnpgs.$GROUP"
  echo cozy-default-cnpg > "$FAKE_STATE/objects/cnpgs.$GROUP"
  echo backup-strategy-cnpg > "$FAKE_STATE/owner/cnpgs.${GROUP}__cozy-default-cnpg"
  echo '[]' > "$FAKE_STATE/class-strategies"
  sh "$MIG"
  [ "$(cat "$FAKE_STATE/calls")" = stamp ]
}
