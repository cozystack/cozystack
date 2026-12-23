#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for platform migration 72 --> 73 (move the VPC of a cozyplane VM's
# pod interface from networks to primaryNetwork).
#
# On cozyplane the vm-instance chart used to take the pod interface's VPC from
# the first entry of networks (or of the deprecated subnets); it now takes it
# from primaryNetwork, and networks lists only additional interfaces. The chart
# before the change deletes the PortClaim of a VM whose values were moved, so
# the values may move only under the new chart. These drive the real migration
# script against a fake kubectl (hack/testdata/migration-72-vm-primary-network/)
# and pin that:
#   - the hook patches no release: it creates the Job when a release has the
#     old shape and a claim pinned to its first network, and only then;
#   - the Job moves the first entry whole, through a JSON patch that tests the
#     values it read, only for a release the new chart has refused over that
#     network, and fails at its deadline naming the releases it left;
#   - releases with primaryNetwork set, without a claim, with a claim in
#     another network, or of another kind are never touched;
#   - kube-ovn clusters are not touched, and a failed discovery or scan aborts
#     the hook before the stamp;
#   - revert deletes the Job and restores the values the Job moved.
#
# Run with: bats hack/migration-72-vm-primary-network.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-72-vm-primary-network"
MIG="$PWD/packages/core/platform/images/migrations/migrations/72"

# The condition helm-controller leaves on a release whose render the new
# chart refused over network $1.
refusal() {
  printf '%s' '[{"type":"Ready","status":"False","reason":"UpgradeFailed","message":"Helm upgrade failed for release tenant/vm with chart vm-instance@0.0.0: execution error at (vm-instance/templates/vm.yaml:25:4): the VM'"'"'s pod interface cannot change network on the cozyplane networking variant: its PortClaim vm pins it to network '"$1"', and primaryNetwork now asks for the default network. networks lists only the VM'"'"'s additional interfaces now: move network '"$1"' from networks to primaryNetwork to keep the VM'"'"'s pod interface in it"}]'
}

prep() {
  WORK=$(mktemp -d)
  export FAKE_CMDLOG="$WORK/cmdlog"
  export FAKE_HR_LIST="$WORK/hrlist.json"
  export FAKE_CLAIM_LIST="$WORK/claims.json"
  : > "$FAKE_CMDLOG"
  export PATH="$FAKEBIN:$PATH"
  export NAMESPACE=cozy-system
  unset FAKE_SDN FAKE_LIST_FAIL FAKE_CLAIMS_FAIL FAKE_PATCH_FAIL FAKE_REQUIRE_CONTEXT KUBECTL_CONTEXT
  jq -n --argjson a "$(refusal vpc-a)" --argjson b "$(refusal vpc-b)" --argjson h "$(refusal vpc-h)" \
    --argjson f "$(refusal vpc-f)" --argjson x "$(refusal vpc-x)" '
  def vm: {"apps.cozystack.io/application.kind":"VMInstance"};
  {items:[
    {metadata:{namespace:"tenant-a",name:"vm-instance-web",labels:vm},
     spec:{values:{networks:[{name:"vpc-a",ip:"10.0.0.5"}],runStrategy:"Always"}},status:{conditions:$a}},
    {metadata:{namespace:"tenant-a",name:"vm-instance-legacy",labels:vm},
     spec:{values:{networks:[],subnets:[{name:"vpc-b"}]}},status:{conditions:$b}},
    {metadata:{namespace:"tenant-d",name:"vm-instance-two",labels:vm},
     spec:{values:{primaryNetwork:{name:"",ip:""},networks:[{name:"vpc-h"},{name:"vpc-i"}]}},status:{conditions:$h}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-unlabelled"},
     spec:{chartRef:{kind:"ExternalArtifact",name:"cozystack-vm-instance-application-kubevirt-vm-instance",namespace:"cozy-system"},
           values:{networks:[{name:"vpc-f"}]}},status:{conditions:$f}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-waiting",labels:vm},
     spec:{values:{networks:[{name:"vpc-c"}]}},
     status:{conditions:[{type:"Ready",status:"True",message:"Helm upgrade succeeded"}]}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-paused",labels:vm},
     spec:{suspend:true,values:{networks:[{name:"vpc-d"}]}}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-othernet",labels:vm},
     spec:{values:{networks:[{name:"vpc-e"}]}},status:{conditions:$x}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-noclaim",labels:vm},
     spec:{values:{networks:[{name:"vpc-g"}]}},status:{conditions:$a}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-elsewhere",labels:vm},
     spec:{values:{networks:[{name:"vpc-g"}]}},status:{conditions:$a}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-done",labels:vm},
     spec:{values:{primaryNetwork:{name:"vpc-a"},networks:[{name:"vpc-e"}]}}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-plain",labels:vm},
     spec:{values:{networks:[],primaryNetwork:{}}}},
    {metadata:{namespace:"tenant-c",name:"postgres-db",labels:{"apps.cozystack.io/application.kind":"Postgres"}},
     spec:{values:{networks:[{name:"vpc-a"}]}},status:{conditions:$a}}
  ]}' > "$FAKE_HR_LIST"
  jq -n '
  def claim($ns; $name; $vpc): {metadata:{namespace:$ns,name:$name},spec:{vpcRef:{namespace:$ns,name:"virtualprivatecloud-\($vpc)"}}};
  {items:[
    claim("tenant-a";"vm-instance-web";"vpc-a"), claim("tenant-a";"vm-instance-legacy";"vpc-b"),
    claim("tenant-d";"vm-instance-two";"vpc-h"), claim("tenant-c";"vm-instance-unlabelled";"vpc-f"),
    claim("tenant-b";"vm-instance-waiting";"vpc-c"), claim("tenant-b";"vm-instance-paused";"vpc-d"),
    claim("tenant-b";"vm-instance-othernet";"vpc-e"), claim("tenant-c";"vm-instance-elsewhere";"vpc-q"),
    claim("tenant-c";"vm-instance-done";"vpc-a"), claim("tenant-c";"postgres-db";"vpc-a"),
    claim("tenant-d";"vm-instance-two.vpc-i";"vpc-i")
  ]}' > "$FAKE_CLAIM_LIST"
}

# Only the releases the new chart refused over their own first network.
keep_refused() {
  jq '.items |= map(select(.metadata.name | IN("vm-instance-web","vm-instance-legacy","vm-instance-two","vm-instance-unlabelled")))' \
    "$FAKE_HR_LIST" > "$FAKE_HR_LIST.tmp"
  mv "$FAKE_HR_LIST.tmp" "$FAKE_HR_LIST"
}

# The JSON patch the fake logged for a release.
patch_of() {
  sed -n "s|^PATCH $1 $2 json ||p" "$FAKE_CMDLOG"
}

values_of() {
  jq -cS '[.items[] | {key: .metadata.name, value: .spec.values}] | from_entries' "$FAKE_HR_LIST"
}

@test "the hook moves nothing and creates the Job for the releases still to move" {
  prep
  before=$(values_of)
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  if grep -q '^PATCH ' "$FAKE_CMDLOG"; then echo "the hook patched a release under the old chart"; exit 1; fi
  [ "$(values_of)" = "$before" ]
  for waiting in tenant-a/vm-instance-web tenant-a/vm-instance-legacy tenant-d/vm-instance-two \
    tenant-c/vm-instance-unlabelled tenant-b/vm-instance-waiting tenant-b/vm-instance-paused tenant-b/vm-instance-othernet; do
    grep -qxF "$waiting" "$WORK/out"
  done
  for quiet in vm-instance-noclaim vm-instance-elsewhere vm-instance-done vm-instance-plain postgres-db; do
    if grep -qF "$quiet" "$WORK/out"; then echo "listed $quiet"; exit 1; fi
  done

  grep -qx 'APPLY-JOB' "$FAKE_CMDLOG"
  grep -qx 'PATCH-SA-OWNER' "$FAKE_CMDLOG"
  grep -qF 'image: registry.example.org/cozystack/platform-migrations:test' "$WORK/job.yaml"
  grep -qF 'command: ["bash", "/migrations/72", "finish"]' "$WORK/job.yaml"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 73" ]
  if grep -q '^UNHANDLED' "$FAKE_CMDLOG"; then echo "unmodelled kubectl call"; exit 1; fi
  rm -rf "$WORK"
}

@test "the hook creates no Job when no release is left to move" {
  prep
  jq '.items |= map(select(.metadata.name | IN("vm-instance-noclaim","vm-instance-elsewhere","vm-instance-done","vm-instance-plain","postgres-db")))' \
    "$FAKE_HR_LIST" > "$FAKE_HR_LIST.tmp"
  mv "$FAKE_HR_LIST.tmp" "$FAKE_HR_LIST"
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  if grep -q '^PATCH\|^APPLY-JOB\|^DELETE' "$FAKE_CMDLOG"; then echo "acted with nothing to move"; exit 1; fi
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

@test "a failed discovery or scan aborts the hook before the stamp" {
  for fault in FAKE_SDN=down FAKE_LIST_FAIL=1 FAKE_CLAIMS_FAIL=1; do
    prep
    export "${fault?}"
    rc=0
    bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
    cat "$WORK/out"
    [ "$rc" -ne 0 ]
    if grep -q '^STAMP\|^APPLY-JOB' "$FAKE_CMDLOG"; then echo "went on after $fault"; exit 1; fi
    unset FAKE_SDN FAKE_LIST_FAIL FAKE_CLAIMS_FAIL
    rm -rf "$WORK"
  done
}

@test "the Job moves the releases the new chart refused and names the ones it left" {
  prep
  rc=0
  FINISH_POLL_SECONDS=0 FINISH_TIMEOUT_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]

  [ "$(patch_of tenant-a vm-instance-web)" = '[{"op":"test","path":"/spec/values","value":{"networks":[{"name":"vpc-a","ip":"10.0.0.5"}],"runStrategy":"Always"}},{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-a","ip":"10.0.0.5"}},{"op":"replace","path":"/spec/values/networks","value":[]}]' ]
  # From subnets when networks is empty.
  [ "$(patch_of tenant-a vm-instance-legacy | jq -c '.[1:]')" = '[{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-b"}},{"op":"replace","path":"/spec/values/subnets","value":[]}]' ]
  # A primaryNetwork holding only empty strings counts as unset; the rest
  # stays as additional interfaces.
  [ "$(patch_of tenant-d vm-instance-two | jq -c '.[1:]')" = '[{"op":"add","path":"/spec/values/primaryNetwork","value":{"name":"vpc-h"}},{"op":"replace","path":"/spec/values/networks","value":[{"name":"vpc-i"}]}]' ]
  [ -n "$(patch_of tenant-c vm-instance-unlabelled)" ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 4 ]

  # Not refused, suspended, or refused over a network that is not its first
  # entry: left, and named.
  grep -qF 'the new chart has not refused them: tenant-b/vm-instance-waiting, tenant-b/vm-instance-paused (suspended), tenant-b/vm-instance-othernet.' "$WORK/out"
  if grep -q '^STAMP\|^UNHANDLED' "$FAKE_CMDLOG"; then echo "the Job stamped the version or made an unmodelled call"; exit 1; fi
  rm -rf "$WORK"
}

@test "the Job ends cleanly once nothing is left, and a second run changes nothing" {
  prep
  keep_refused
  rc=0
  FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 4 ]
  after=$(values_of)

  rc=0
  FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  [ "$(grep -c '^PATCH ' "$FAKE_CMDLOG")" -eq 4 ]
  [ "$(values_of)" = "$after" ]
  rm -rf "$WORK"
}

@test "the Job leaves a release whose patch fails, and fails at its deadline" {
  for fault in FAKE_PATCH_FAIL=1 FAKE_CLAIMS_FAIL=1; do
    prep
    keep_refused
    before=$(values_of)
    export "${fault?}"
    rc=0
    FINISH_POLL_SECONDS=0 FINISH_TIMEOUT_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
    cat "$WORK/out"
    [ "$rc" -ne 0 ]
    [ "$(values_of)" = "$before" ]
    unset FAKE_PATCH_FAIL FAKE_CLAIMS_FAIL
    rm -rf "$WORK"
  done
}

@test "revert deletes the Job and restores the values the Job moved" {
  prep
  keep_refused
  # An unset primaryNetwork comes back as an absent one.
  before=$(jq -cS 'del(.[].primaryNetwork)' <<<"$(values_of)")
  FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1
  [ "$(values_of)" != "$before" ]
  : > "$FAKE_CMDLOG"

  rc=0
  bash "$MIG" revert >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]
  [ "$(head -n1 "$FAKE_CMDLOG")" = "DELETE-JOB" ]
  # Back into subnets for a release that still uses it.
  [ "$(patch_of tenant-a vm-instance-legacy | jq -c '.[1]')" = '{"op":"add","path":"/spec/values/subnets","value":[{"name":"vpc-b"}]}' ]
  [ "$(patch_of tenant-d vm-instance-two | jq -c '.[1:]')" = '[{"op":"add","path":"/spec/values/networks","value":[{"name":"vpc-h"},{"name":"vpc-i"}]},{"op":"remove","path":"/spec/values/primaryNetwork"}]' ]
  [ "$(values_of)" = "$before" ]
  grep -qF '==> Summary: reverted=4.' "$WORK/out"
  if grep -q '^STAMP\|^UNHANDLED' "$FAKE_CMDLOG"; then echo "revert stamped the version or made an unmodelled call"; exit 1; fi
  rm -rf "$WORK"
}

@test "a run from a workstation names the cluster on every call" {
  prep
  keep_refused
  export FAKE_REQUIRE_CONTEXT=management
  rc=0
  KUBECTL_CONTEXT=management FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  rc=0
  KUBECTL_CONTEXT=management bash "$MIG" revert >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  if grep -q '^NO-CONTEXT' "$FAKE_CMDLOG"; then echo "a call without --context"; exit 1; fi
  rm -rf "$WORK"
}
