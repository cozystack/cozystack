#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for platform migration 73 --> 74 (move the values that name a
# VPC or an additional network to primaryInterface, additionalInterfaces and
# vpc).
#
# A chart that reads the old keys ignores the new ones, and would render a
# workload outside its VPC, so the values may move only under the new charts.
# These drive the real migration script against a fake kubectl
# (hack/testdata/migration-73-vpc-values/) and pin that:
#   - the hook patches no release: it creates the Job when a release sets an
#     old key, and only then, and removes what migration 72 left;
#   - the Job moves the values of a release the new chart has refused, through
#     a JSON patch that tests the values it read, and fails at its deadline
#     naming the releases it left;
#   - every earlier shape lands in the right key: the v1.8 shape, the
#     primaryNetwork shape, and the NetworkAttachmentDefinitions of a cluster
#     without cozyplane;
#   - a release that sets an old key next to a new one, and releases of other
#     kinds, are never touched;
#   - a failed discovery or scan aborts the hook before the stamp;
#   - revert deletes the Job and writes the values back the way v1.8 reads them.
#
# Run with: bats hack/migration-73-vpc-values.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-73-vpc-values"
MIG="$PWD/packages/core/platform/images/migrations/migrations/73"

# The condition helm-controller leaves on a release the new chart refused.
REFUSED='[{"type":"Ready","status":"False","reason":"UpgradeFailed","message":"Helm upgrade failed for release tenant/app: execution error at (vm-instance/templates/vm.yaml:1:4): the release sets networks: values this chart no longer reads. The VM'"'"'s pod interface is primaryInterface"}]'

prep() {
  WORK=$(mktemp -d)
  export FAKE_CMDLOG="$WORK/cmdlog"
  export FAKE_HR_LIST="$WORK/hrlist.json"
  export FAKE_CLAIM_LIST="$WORK/claims.json"
  : > "$FAKE_CMDLOG"
  export PATH="$FAKEBIN:$PATH"
  export NAMESPACE=cozy-system
  unset FAKE_SDN FAKE_LIST_FAIL FAKE_CLAIMS_FAIL FAKE_PATCH_FAIL FAKE_REQUIRE_CONTEXT KUBECTL_CONTEXT
  jq -n --argjson r "$REFUSED" '
  def app($k): {"apps.cozystack.io/application.kind": $k};
  {items:[
    {metadata:{namespace:"tenant-a",name:"vm-instance-v18",labels:app("VMInstance")},
     spec:{values:{networks:[{name:"vpc-a"}],subnets:[],routeTable:"to-internet",runStrategy:"Always"}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-a",name:"vm-instance-subnets",labels:app("VMInstance")},
     spec:{values:{networks:[],subnets:[{name:"vpc-b"}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-a",name:"vm-instance-main",labels:app("VMInstance")},
     spec:{values:{primaryNetwork:{name:"vpc-a",ip:"10.0.0.5",securityGroups:["web"],extraAddresses:[{name:"vip",ip:"10.0.0.6"}]},
                   networks:[{name:"vpc-c",ip:"10.2.0.5"},{name:"vpc-d",securityGroups:["ssh"]}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-a",name:"vm-instance-extra",labels:app("VMInstance")},
     spec:{values:{primaryNetwork:{name:"",ip:""},networks:[{name:"vpc-e"}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-unlabelled"},
     spec:{chartRef:{kind:"ExternalArtifact",name:"cozystack-vm-instance-application-kubevirt-vm-instance",namespace:"cozy-system"},
           values:{networks:[{name:"vpc-f"}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-a",name:"kubernetes-prod",labels:app("Kubernetes")},
     spec:{values:{network:{name:"vpc-a",securityGroups:["cluster"]},host:""}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-a",name:"kubernetes-nodes-prod-md0",labels:app("KubernetesNodes")},
     spec:{values:{network:{name:"vpc-a",securityGroups:[]},routeTable:"to-internet",cluster:"prod"}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-waiting",labels:app("VMInstance")},
     spec:{values:{networks:[{name:"vpc-c"}]}},
     status:{conditions:[{type:"Ready",status:"False",message:"Helm upgrade failed: timed out waiting for the condition"}]}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-paused",labels:app("VMInstance")},
     spec:{suspend:true,values:{networks:[{name:"vpc-d"}]}}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-unclaimed",labels:app("VMInstance")},
     spec:{values:{networks:[{name:"vpc-d"}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-b",name:"vm-instance-both",labels:app("VMInstance")},
     spec:{values:{networks:[{name:"vpc-d"}],additionalInterfaces:[{vpc:{name:"vpc-e"}}]}},status:{conditions:$r}},
    {metadata:{namespace:"tenant-c",name:"vm-instance-done",labels:app("VMInstance")},
     spec:{values:{primaryInterface:{vpc:{name:"vpc-a"}},networks:[],subnets:[],routeTable:"",primaryNetwork:{}}}},
    {metadata:{namespace:"tenant-c",name:"kubernetes-plain",labels:app("Kubernetes")},
     spec:{values:{network:{},host:""}}},
    {metadata:{namespace:"tenant-c",name:"postgres-db",labels:app("Postgres")},
     spec:{values:{networks:[{name:"vpc-a"}],network:{name:"vpc-a"}}},status:{conditions:$r}}
  ]}' > "$FAKE_HR_LIST"
  jq -n '
  def claim($ns; $name; $vpc): {metadata:{namespace:$ns,name:$name},spec:{vpcRef:{namespace:$ns,name:"virtualprivatecloud-\($vpc)"}}};
  {items:[
    claim("tenant-a";"vm-instance-v18";"vpc-a"), claim("tenant-a";"vm-instance-subnets";"vpc-b"),
    claim("tenant-a";"vm-instance-main";"vpc-a"), claim("tenant-a";"vm-instance-main.vpc-c";"vpc-c"),
    {metadata:{namespace:"tenant-a",name:"vm-instance-extra"},spec:{}},
    claim("tenant-c";"vm-instance-unlabelled";"vpc-q")
  ]}' > "$FAKE_CLAIM_LIST"
}

values_of() {
  jq -cS --arg name "$1" '.items[] | select(.metadata.name == $name) | .spec.values' "$FAKE_HR_LIST"
}

all_values() {
  jq -cS '[.items[] | {key: .metadata.name, value: .spec.values}] | from_entries' "$FAKE_HR_LIST"
}

expect() {
  want=$(printf '%s' "$2" | jq -cS .)
  got=$(values_of "$1")
  if [ "$got" != "$want" ]; then
    echo "$1: got  $got"
    echo "$1: want $want"
    return 1
  fi
}

finish_once() {
  rc=0
  FINISH_TIMEOUT_SECONDS=0 FINISH_POLL_SECONDS=0 bash "$MIG" finish >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
}

@test "the hook moves nothing, removes what migration 72 left and creates the Job" {
  prep
  before=$(all_values)
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  if grep -q '^PATCH ' "$FAKE_CMDLOG"; then echo "the hook patched a release under the old chart"; exit 1; fi
  [ "$(all_values)" = "$before" ]
  for waiting in "VMInstance tenant-a/vm-instance-v18" "VMInstance tenant-a/vm-instance-subnets" \
    "VMInstance tenant-a/vm-instance-main" "VMInstance tenant-c/vm-instance-unlabelled" \
    "Kubernetes tenant-a/kubernetes-prod" "KubernetesNodes tenant-a/kubernetes-nodes-prod-md0" \
    "VMInstance tenant-b/vm-instance-waiting" "VMInstance tenant-b/vm-instance-both"; do
    grep -qxF "$waiting" "$WORK/out"
  done
  for quiet in vm-instance-done kubernetes-plain postgres-db; do
    if grep -qF "$quiet" "$WORK/out"; then echo "listed $quiet"; exit 1; fi
  done

  for stale in job serviceaccount clusterrolebinding clusterrole; do
    grep -qx "DELETE-STALE $stale" "$FAKE_CMDLOG"
  done
  grep -qx 'APPLY-JOB' "$FAKE_CMDLOG"
  grep -qx 'PATCH-SA-OWNER' "$FAKE_CMDLOG"
  grep -qF 'image: registry.example.org/cozystack/platform-migrations:test' "$WORK/job.yaml"
  grep -qF 'command: ["bash", "/migrations/73", "finish"]' "$WORK/job.yaml"
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 74" ]
  if grep -q '^UNHANDLED' "$FAKE_CMDLOG"; then echo "unmodelled kubectl call"; exit 1; fi
  rm -rf "$WORK"
}

@test "the hook creates no Job when no release sets an old key" {
  prep
  jq '.items |= map(select(.metadata.name | IN("vm-instance-done","kubernetes-plain","postgres-db")))' \
    "$FAKE_HR_LIST" > "$FAKE_HR_LIST.tmp"
  mv "$FAKE_HR_LIST.tmp" "$FAKE_HR_LIST"
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  if grep -qx 'APPLY-JOB' "$FAKE_CMDLOG"; then echo "created a Job with nothing to move"; exit 1; fi
  [ "$(tail -n1 "$FAKE_CMDLOG")" = "STAMP 74" ]
  rm -rf "$WORK"
}

@test "the Job moves every earlier shape of a refused release on cozyplane" {
  prep
  finish_once
  # Releases the chart has not refused, and one with both spellings, are left.
  [ "$rc" -eq 1 ]

  expect vm-instance-v18 '{"runStrategy":"Always","primaryInterface":{"vpc":{"name":"vpc-a","routeTable":"to-internet"}}}'
  expect vm-instance-subnets '{"primaryInterface":{"vpc":{"name":"vpc-b"}}}'
  expect vm-instance-main '{"primaryInterface":{"vpc":{"name":"vpc-a","securityGroups":["web"]},"ip":"10.0.0.5","extraAddresses":[{"name":"vip","ip":"10.0.0.6"}]},
    "additionalInterfaces":[{"vpc":{"name":"vpc-c"},"ip":"10.2.0.5"},{"vpc":{"name":"vpc-d","securityGroups":["ssh"]}}]}'
  # Its own claim pins no VPC: the pod interface is on the default network.
  expect vm-instance-extra '{"additionalInterfaces":[{"vpc":{"name":"vpc-e"}}]}'
  # Its claim pins another VPC than the first entry names.
  expect vm-instance-unlabelled '{"additionalInterfaces":[{"vpc":{"name":"vpc-f"}}]}'
  expect kubernetes-prod '{"host":"","vpc":{"name":"vpc-a","securityGroups":["cluster"]}}'
  # The empty list stays: dropping it would change the pool's input digest.
  expect kubernetes-nodes-prod-md0 '{"cluster":"prod","vpc":{"name":"vpc-a","securityGroups":[],"routeTable":"to-internet"}}'

  expect vm-instance-waiting '{"networks":[{"name":"vpc-c"}]}'
  expect vm-instance-paused '{"networks":[{"name":"vpc-d"}]}'
  # Without a claim nothing tells the pod interface's VPC from a further one.
  expect vm-instance-unclaimed '{"networks":[{"name":"vpc-d"}]}'
  expect vm-instance-both '{"networks":[{"name":"vpc-d"}],"additionalInterfaces":[{"vpc":{"name":"vpc-e"}}]}'
  expect postgres-db '{"networks":[{"name":"vpc-a"}],"network":{"name":"vpc-a"}}'

  grep -qF 'VMInstance tenant-b/vm-instance-waiting' "$WORK/out"
  grep -qF 'VMInstance tenant-b/vm-instance-paused (suspended)' "$WORK/out"
  grep -qF 'VMInstance tenant-b/vm-instance-unclaimed (has no PortClaim' "$WORK/out"
  grep -qF 'VMInstance tenant-b/vm-instance-both (sets networks, additionalInterfaces together)' "$WORK/out"
  grep -q '"op":"test","path":"/spec/values"' "$FAKE_CMDLOG"
  if grep -q '^UNHANDLED' "$FAKE_CMDLOG"; then echo "unmodelled kubectl call"; exit 1; fi
  rm -rf "$WORK"
}

@test "the Job names NetworkAttachmentDefinitions on a cluster without cozyplane" {
  prep
  export FAKE_SDN=absent
  jq '.items |= map(select(.metadata.name | IN("vm-instance-v18","vm-instance-subnets")))
      | (.items[] | select(.metadata.name == "vm-instance-v18") | .spec.values) |= {networks:[{name:"subnet-84dbec17"},{name:"vlan100"}]}' \
    "$FAKE_HR_LIST" > "$FAKE_HR_LIST.tmp"
  mv "$FAKE_HR_LIST.tmp" "$FAKE_HR_LIST"
  finish_once
  [ "$rc" -eq 0 ]
  expect vm-instance-v18 '{"additionalInterfaces":[{"networkAttachment":"subnet-84dbec17"},{"networkAttachment":"vlan100"}]}'
  expect vm-instance-subnets '{"additionalInterfaces":[{"networkAttachment":"vpc-b"}]}'
  if grep -q 'portclaims' "$FAKE_CMDLOG"; then echo "read PortClaims on a cluster without them"; exit 1; fi
  rm -rf "$WORK"
}

@test "the Job leaves a release alone when the patch is refused" {
  prep
  export FAKE_PATCH_FAIL=1
  before=$(all_values)
  finish_once
  [ "$rc" -eq 1 ]
  [ "$(all_values)" = "$before" ]
  grep -qF 'not moved after 0s' "$WORK/out"
  rm -rf "$WORK"
}

# A release list jq cannot read is not a list without candidates.
@test "the Job and revert fail when the releases cannot be read as JSON" {
  prep
  echo '{"items":[' > "$FAKE_HR_LIST"
  finish_once
  [ "$rc" -eq 1 ]
  rc=0
  bash "$MIG" revert >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  rm -rf "$WORK"
}

# finish leaves a release with both spellings to its owner, and revert may not
# overwrite the old one either.
@test "revert moves nothing while a release sets old and new values together" {
  prep
  finish_once
  before=$(all_values)
  : > "$FAKE_CMDLOG"
  rc=0
  bash "$MIG" revert >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -ne 0 ]
  grep -qxF "VMInstance tenant-b/vm-instance-both sets networks, additionalInterfaces together" "$WORK/out"
  if grep -q '^PATCH ' "$FAKE_CMDLOG"; then echo "revert patched a release"; exit 1; fi
  [ "$(all_values)" = "$before" ]
  rm -rf "$WORK"
}

@test "revert writes the moved values back the way v1.8 reads them" {
  prep
  jq 'del(.items[] | select(.metadata.name == "vm-instance-both"))' "$FAKE_HR_LIST" > "$WORK/hr"
  mv "$WORK/hr" "$FAKE_HR_LIST"
  finish_once
  : > "$FAKE_CMDLOG"
  rc=0
  bash "$MIG" revert >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"
  [ "$rc" -eq 0 ]
  grep -qx 'DELETE-JOB' "$FAKE_CMDLOG"
  expect vm-instance-v18 '{"runStrategy":"Always","networks":[{"name":"vpc-a"}],"routeTable":"to-internet"}'
  expect vm-instance-main '{"networks":[{"name":"vpc-a","securityGroups":["web"],"ip":"10.0.0.5","extraAddresses":[{"name":"vip","ip":"10.0.0.6"}]},
    {"name":"vpc-c","ip":"10.2.0.5"},{"name":"vpc-d","securityGroups":["ssh"]}]}'
  expect kubernetes-prod '{"host":"","network":{"name":"vpc-a","securityGroups":["cluster"]}}'
  expect kubernetes-nodes-prod-md0 '{"cluster":"prod","network":{"name":"vpc-a","securityGroups":[]},"routeTable":"to-internet"}'
  rm -rf "$WORK"
}

@test "a failed discovery or scan aborts the hook before the stamp" {
  prep
  export FAKE_SDN=down
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  [ "$rc" -ne 0 ]
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "stamped after a failed discovery"; exit 1; fi

  prep
  export FAKE_LIST_FAIL=1
  rc=0
  bash "$MIG" >"$WORK/out" 2>&1 || rc=$?
  [ "$rc" -ne 0 ]
  if grep -q '^STAMP' "$FAKE_CMDLOG"; then echo "stamped after a failed scan"; exit 1; fi
  rm -rf "$WORK"
}

@test "finish and revert reach the cluster KUBECTL_CONTEXT names" {
  prep
  export FAKE_REQUIRE_CONTEXT=mgmt KUBECTL_CONTEXT=mgmt
  finish_once
  if grep -q '^NO-CONTEXT' "$FAKE_CMDLOG"; then echo "a call went to the ambient context"; exit 1; fi
  rm -rf "$WORK"
}
