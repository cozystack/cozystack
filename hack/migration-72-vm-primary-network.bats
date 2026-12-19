#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for platform migration 72 --> 73 (move the VPC of a cozyplane VM's
# pod interface from networks to primaryNetwork).
#
# On cozyplane the vm-instance chart used to take the pod interface's VPC from
# the first entry of networks (or of the deprecated subnets); it now takes it
# from primaryNetwork, and networks lists only additional interfaces. These
# drive the real migration script against a fake kubectl
# (hack/testdata/migration-72-vm-primary-network/) and pin that:
#   - on cozyplane, the first entry moves whole into primaryNetwork, through a
#     JSON patch that tests the values it read, from networks, or from subnets
#     when networks is empty;
#   - the patch suspends the release and records the chart artifact's revision,
#     unless someone else suspended it or the artifact has no revision, and the
#     finish Job is created only when a release is held;
#   - releases with primaryNetwork set, without networks, or of another kind
#     are not touched, and an unlabelled release is still found by its chart;
#   - kube-ovn clusters, with or without the SecurityGroup part of the group,
#     are not touched; a failed discovery, scan or patch aborts before the stamp;
#   - the finish mode resumes a held release once its artifact changes, and
#     leaves it held, failing, while the artifact stays as recorded.
#
# Run with: bats hack/migration-72-vm-primary-network.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-72-vm-primary-network"
MIG="$PWD/packages/core/platform/images/migrations/migrations/72"

prep() {
  WORK=$(mktemp -d)
  export FAKE_CMDLOG="$WORK/cmdlog"
  export FAKE_HR_LIST="$WORK/hrlist.json"
  : > "$FAKE_CMDLOG"
  export PATH="$FAKEBIN:$PATH"
  export NAMESPACE=cozy-system
  unset FAKE_SDN FAKE_REVISION FAKE_LIST_FAIL FAKE_PATCH_FAIL
  cat > "$FAKE_HR_LIST" <<'JSON'
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-web","annotations":{"note":"x"},"labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"chartRef":{"kind":"ExternalArtifact","name":"cozystack-vm-instance-application-kubevirt-vm-instance","namespace":"cozy-system"},
           "values":{"networks":[{"name":"vpc-a","ip":"10.0.0.5"}],"runStrategy":"Always"}}},
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-legacy","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"networks":[],"subnets":[{"name":"vpc-b"}]}}},
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-done","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"primaryNetwork":{"name":"vpc-a"},"networks":[{"name":"vpc-e"}]}}},
  {"metadata":{"namespace":"tenant-b","name":"vm-instance-plain","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"networks":[],"primaryNetwork":{}}}},
  {"metadata":{"namespace":"tenant-b","name":"vm-instance-paused","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"suspend":true,"values":{"networks":[{"name":"vpc-c"}]}}},
  {"metadata":{"namespace":"tenant-b","name":"vm-instance-blankprimary","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"primaryNetwork":{"name":"","ip":""},"networks":[{"name":"vpc-d","extraAddresses":["10.1.0.9"]}]}}},
  {"metadata":{"namespace":"tenant-c","name":"vm-instance-unlabelled"},
   "spec":{"chartRef":{"kind":"ExternalArtifact","name":"cozystack-vm-instance-application-kubevirt-vm-instance","namespace":"cozy-system"},
           "values":{"networks":[{"name":"vpc-f"}]}}},
  {"metadata":{"namespace":"tenant-c","name":"postgres-db","labels":{"apps.cozystack.io/application.kind":"Postgres"}},
   "spec":{"values":{"networks":[{"name":"vpc-g"}]}}},
  {"metadata":{"namespace":"tenant-c","name":"vm-instance-noname","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"networks":[{"ip":"10.0.0.7"}]}}},
  {"metadata":{"namespace":"tenant-d","name":"vm-instance-two","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"values":{"networks":[{"name":"vpc-h"},{"name":"vpc-i"}]}}}
]}
JSON
}

# The JSON patch the fake logged for a release.
patch_of() {
  sed -n "s|^PATCH $1 $2 json ||p" "$FAKE_CMDLOG"
}

@test "on cozyplane moves the first network into primaryNetwork and holds the release" {
  prep
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  p=$(patch_of tenant-a vm-instance-web)
  [ "$(printf '%s' "$p" | jq -c '.[0]')" = '{"op":"test","path":"/spec/values","value":{"networks":[{"name":"vpc-a","ip":"10.0.0.5"}],"runStrategy":"Always"}}' ]
  [ "$(printf '%s' "$p" | jq -c '.[1]')" = '{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-a","ip":"10.0.0.5"}}' ]
  [ "$(printf '%s' "$p" | jq -c '.[2]')" = '{"op":"replace","path":"/spec/values/networks","value":[]}' ]
  [ "$(printf '%s' "$p" | jq -c '.[3:]')" = '[{"op":"add","path":"/metadata/annotations/cozystack.io~1held-by-migration","value":"72"},{"op":"add","path":"/metadata/annotations/cozystack.io~1held-at-revision","value":"latest@sha256:old"},{"op":"add","path":"/spec/suspend","value":true}]' ]

  # From subnets when networks is empty; annotations created when absent.
  p=$(patch_of tenant-a vm-instance-legacy)
  [ "$(printf '%s' "$p" | jq -c '.[1:3]')" = '[{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-b"}},{"op":"replace","path":"/spec/values/subnets","value":[]}]' ]
  [ "$(printf '%s' "$p" | jq -c '.[3]')" = '{"op":"add","path":"/metadata/annotations","value":{}}' ]
  printf '%s' "$p" | jq -e 'any(.[]; .path == "/spec/suspend" and .value == true)' >/dev/null

  # Suspended by someone else: moved, not held.
  p=$(patch_of tenant-b vm-instance-paused)
  [ "$(printf '%s' "$p" | jq -c '.[1:]')" = '[{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-c"}},{"op":"replace","path":"/spec/values/networks","value":[]}]' ]

  # A primaryNetwork holding only empty strings counts as empty; every key moves.
  p=$(patch_of tenant-b vm-instance-blankprimary)
  [ "$(printf '%s' "$p" | jq -c '.[1]')" = '{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-d","extraAddresses":["10.1.0.9"]}}' ]

  # The rest stays as additional interfaces.
  p=$(patch_of tenant-d vm-instance-two)
  [ "$(printf '%s' "$p" | jq -c '.[1:3]')" = '[{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-h"}},{"op":"replace","path":"/spec/values/networks","value":[{"name":"vpc-i"}]}]' ]

  [ -n "$(patch_of tenant-c vm-instance-unlabelled)" ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 6 ]
  for quiet in vm-instance-done vm-instance-plain postgres-db vm-instance-noname; do
    if grep -q "^PATCH [^ ]* $quiet " "$FAKE_CMDLOG"; then echo "patched $quiet"; exit 1; fi
  done
  grep -qF 'WARN: the first entry of networks of VMInstance tenant-c/vm-instance-noname names no network' "$WORK/out"
  grep -qxF '==> Summary: moved=6 held=5' "$WORK/out"

  grep -qx 'APPLY-JOB' "$FAKE_CMDLOG"
  grep -qx 'PATCH-SA-OWNER' "$FAKE_CMDLOG"
  grep -qF 'image: registry.example.org/cozystack/platform-migrations:test' "$WORK/job.yaml"
  grep -qF 'command: ["bash", "/migrations/72", "finish"]' "$WORK/job.yaml"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 73" ]
  if grep -q '^UNHANDLED' "$FAKE_CMDLOG"; then echo "unmodelled kubectl call"; exit 1; fi
  rm -rf "$WORK"
}

@test "an artifact without a revision moves the release without holding it" {
  prep
  export FAKE_REVISION=""
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 6 ]
  if grep -q 'suspend\|held-by' "$FAKE_CMDLOG"; then echo "held a release whose chart has no artifact"; exit 1; fi
  if grep -q '^APPLY-JOB' "$FAKE_CMDLOG"; then echo "created the finish Job with nothing held"; exit 1; fi
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 73" ]
  rm -rf "$WORK"
}

@test "a rerun over moved releases patches nothing and recreates the Job for the held ones" {
  prep
  cat > "$FAKE_HR_LIST" <<'JSON'
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-web","labels":{"apps.cozystack.io/application.kind":"VMInstance"},
               "annotations":{"cozystack.io/held-by-migration":"72","cozystack.io/held-at-revision":"latest@sha256:old"}},
   "spec":{"suspend":true,"values":{"primaryNetwork":{"name":"vpc-a","ip":"10.0.0.5"},"networks":[]}}},
  {"metadata":{"namespace":"tenant-b","name":"vm-instance-paused","labels":{"apps.cozystack.io/application.kind":"VMInstance"}},
   "spec":{"suspend":true,"values":{"primaryNetwork":{"name":"vpc-c"},"networks":[]}}}
]}
JSON
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  if grep -q '^PATCH ' "$FAKE_CMDLOG"; then echo "patched an already moved release"; exit 1; fi
  grep -qxF '==> Summary: moved=0 held=1' "$WORK/out"
  grep -qx 'APPLY-JOB' "$FAKE_CMDLOG"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 73" ]
  rm -rf "$WORK"
}

@test "kube-ovn clusters are left alone" {
  for sdn in absent securitygroup; do
    prep
    export FAKE_SDN=$sdn
    rc=0
    bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
    cat "$WORK/out"
    [ "$rc" -eq 0 ]
    if grep -q '^PATCH\|^APPLY-JOB' "$FAKE_CMDLOG"; then echo "touched a release on $sdn"; exit 1; fi
    [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 73" ]
    rm -rf "$WORK"
  done
}

@test "a failed discovery, scan or patch aborts before the stamp" {
  for fault in FAKE_SDN=down FAKE_LIST_FAIL=1 FAKE_PATCH_FAIL=1; do
    prep
    export "${fault?}"
    rc=0
    bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
    cat "$WORK/out"
    [ "$rc" -ne 0 ]
    if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "stamped after $fault"; exit 1; fi
    unset FAKE_SDN FAKE_LIST_FAIL FAKE_PATCH_FAIL
    rm -rf "$WORK"
  done
}

@test "finish resumes a held release once its artifact changes" {
  prep
  cat > "$FAKE_HR_LIST" <<'JSON'
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-web",
               "annotations":{"cozystack.io/held-by-migration":"72","cozystack.io/held-at-revision":"latest@sha256:old"}},
   "spec":{"suspend":true,"chartRef":{"kind":"ExternalArtifact","name":"custom-artifact","namespace":"tenant-a"},"values":{}}},
  {"metadata":{"namespace":"tenant-b","name":"vm-instance-other","annotations":{"cozystack.io/held-by-migration":"71"}},
   "spec":{"suspend":true,"values":{}}}
]}
JSON
  export FAKE_REVISION="latest@sha256:new"
  rc=0
  FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]
  grep -qx 'ARTIFACT tenant-a/custom-artifact' "$FAKE_CMDLOG"
  [ "$(patch_of tenant-a vm-instance-web)" = '[{"op":"test","path":"/metadata/annotations/cozystack.io~1held-by-migration","value":"72"},{"op":"replace","path":"/spec/suspend","value":false},{"op":"remove","path":"/metadata/annotations/cozystack.io~1held-by-migration"},{"op":"remove","path":"/metadata/annotations/cozystack.io~1held-at-revision"}]' ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 1 ]
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "finish stamped the version"; exit 1; fi
  rm -rf "$WORK"
}

@test "finish keeps a release held while its artifact is unchanged and fails at the deadline" {
  prep
  cat > "$FAKE_HR_LIST" <<'JSON'
{"items":[
  {"metadata":{"namespace":"tenant-a","name":"vm-instance-web",
               "annotations":{"cozystack.io/held-by-migration":"72","cozystack.io/held-at-revision":"latest@sha256:old"}},
   "spec":{"suspend":true,"values":{}}}
]}
JSON
  rc=0
  FINISH_POLL_SECONDS=0 FINISH_TIMEOUT_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  grep -qx 'ARTIFACT cozy-system/cozystack-vm-instance-application-kubevirt-vm-instance' "$FAKE_CMDLOG"
  if grep -q '^PATCH' "$FAKE_CMDLOG"; then echo "resumed a release on the old chart"; exit 1; fi
  grep -qF 'still suspended after 0s, their chart has not changed: tenant-a/vm-instance-web' "$WORK/out"
  rm -rf "$WORK"
}
