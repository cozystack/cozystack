#!/usr/bin/env bats
# Behavioural tests for the MongoDB post-delete hook:
#
#   packages/apps/mongodb/templates/hooks/backup-finalizers.yaml
#
# The script is extracted from the rendered chart and RUN against a fake
# kubectl. What is pinned here:
#   * the listing selects backups by the release's own credentials Secret and
#     skips the ones the backup driver created;
#   * a warning kubectl prints on stderr reaches neither the names nor the uid;
#   * only percona.com/delete-backup and its deprecated spelling go, each
#     removal guarded by a test of the value, highest index first, and the
#     other finalizers stay;
#   * every patch first tests the uid and the Secret the read returned, and a
#     backup that points at another Secret, or carries the driver's label, by
#     the time it is read is left alone;
#   * a backup without the finalizer is not patched;
#   * an absent CRD is not a failure, a failed listing is;
#   * a failed read or patch fails the hook without skipping the backups after
#     it, and a backup that is already gone is a success.
#
# The label selector, the jsonpath filter and the JSON patches were also run
# against a real kube-apiserver with the operator's CRDs; a fake cannot
# evaluate them.
#
# Run from the repo root with make bats-unit-tests. No EXIT trap and no bare
# column-0 `}` inside heredocs, so the file stays compatible with cozytest.sh.

load test_helper

MONGODB_CHART=packages/apps/mongodb
JOB=test-mongodb-backup-finalizers
KIND=perconaservermongodbbackups.psmdb.percona.com

# render_hook <chart> <job> <out>
# Extract the named Job's script into <out>, preceded by an export of every literal
# env value of its container, since the script reads the namespace and the
# Secret name from there. The non-empty check is an early `return 1`, because
# cozytest.sh discards the status of a check in last-command position.
render_hook() {
  chart=$1 job=$2 out=$3
  container="select(.kind == \"Job\" and .metadata.name == \"$job\") | .spec.template.spec.containers[0]"
  helm template test-mongodb "$chart" --namespace tenant-test \
    --set _cluster.cluster-domain=cozy.local > "$out.yaml" || return 1
  yq eval "$container | .command[2]" "$out.yaml" > "$out.script"
  [ -s "$out.script" ] || return 1
  yq eval "$container | .env[] | select(has(\"value\")) | \"export \" + .name + \"=\" + (.value | @sh)" "$out.yaml" > "$out"
  cat "$out.script" >> "$out"
}

# write_fake_kubectl <dir>
# A fake kubectl that logs every call to $KLOG and, like the real one, writes
# its errors to stderr. The listing exits $LIST_RC, which has no default so a
# test cannot pass by leaving it unset, and prints $LIST_OUT, to stderr when
# LIST_RC is not 0. A read of one backup prints $FIXTURES/<name>, written by
# fixture, fails for a name in $FAIL_READ and is a NotFound when there is no
# fixture. Every get that succeeds first prints $WARN to stderr when it is set.
# A patch fails for a name in $FAIL_PATCH and is a NotFound for one in $GONE.
write_fake_kubectl() {
  cat > "$1/kubectl" <<'KEOF'
#!/bin/sh
echo "$*" >> "$KLOG"
verb=$3
name=$5
case "$verb" in
  get)
    case "$name" in
      -*)
        if [ -z "${LIST_RC:-}" ]; then
          echo "fake kubectl: LIST_RC unset; the test would assert nothing" >&2
          exit 64
        fi
        if [ "$LIST_RC" -ne 0 ]; then
          printf '%s' "${LIST_OUT:-}" >&2
          exit "$LIST_RC"
        fi
        [ -z "${WARN:-}" ] || echo "$WARN" >&2
        printf '%s' "${LIST_OUT:-}"
        exit 0 ;;
    esac
    case " ${FAIL_READ:-} " in
      *" $name "*) echo "Error from server (Forbidden): cannot get $name" >&2; exit 1 ;;
    esac
    if [ -f "$FIXTURES/$name" ]; then
      [ -z "${WARN:-}" ] || echo "$WARN" >&2
      cat "$FIXTURES/$name"
      exit 0
    fi
    echo "Error from server (NotFound): \"$name\" not found" >&2
    exit 1 ;;
  patch)
    case " ${FAIL_PATCH:-} " in
      *" $name "*) echo "Error from server (Invalid): the server rejected the patch of $name" >&2; exit 1 ;;
    esac
    case " ${GONE:-} " in
      *" $name "*) echo "Error from server (NotFound): \"$name\" not found" >&2; exit 1 ;;
    esac
    echo "$name patched"
    exit 0 ;;
esac
echo "fake kubectl: unexpected call $*" >&2
exit 64
KEOF
  chmod +x "$1/kubectl"
}

# fixture <dir> <name> <finalizers> [<secret>] [<driver BackupJob>]
# What the hook's read of one backup prints: its uid, the Secret in its status,
# the backup driver's owned-by label and its finalizers, separated by |. The
# Secret defaults to the release's own, the label to none.
fixture() {
  printf '%s|%s|%s|%s' "uid-$2" "${4:-test-mongodb-s3-creds}" "${5:-}" "$3" > "$1/$2"
}

@test "a render that produces no script fails instead of passing as a no-op" {
  tmp=$(mktemp -d)
  if render_hook "$tmp/no-such-chart" "$JOB" "$tmp/hook.sh" 2>/dev/null; then
    echo "FAIL: render_hook reported success with no chart to render"
    false
  fi
  if render_hook "$MONGODB_CHART" no-such-job "$tmp/hook.sh"; then
    echo "FAIL: render_hook reported success for a Job name the chart never emits"
    false
  fi
  rm -rf "$tmp"
}

@test "removes only the delete-backup finalizers of the release's backups" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  fixture "$tmp/fixtures" lone 'percona.com/delete-backup'
  fixture "$tmp/fixtures" mixed 'percona.com/release-lock percona.com/delete-backup example.com/keep'
  fixture "$tmp/fixtures" both 'delete-backup example.com/keep percona.com/delete-backup'
  fixture "$tmp/fixtures" none 'example.com/keep'

  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures"
  export LIST_RC=0 LIST_OUT='lone
mixed
both
none
'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every patch succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -qF -- "-n tenant-test get $KIND -l !backups.cozystack.io/owned-by.BackupJobName -o jsonpath={range .items[?(@.status.s3.credentialsSecret==\"test-mongodb-s3-creds\")]}" "$tmp/calls"; then
    echo "FAIL: the listing does not select the release's backups by its Secret, skipping the driver's"
    cat "$tmp/calls"
    false
  fi
  for want in \
    "patch $KIND lone --type=json -p [{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"uid-lone\"},{\"op\":\"test\",\"path\":\"/status/s3/credentialsSecret\",\"value\":\"test-mongodb-s3-creds\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers/0\",\"value\":\"percona.com/delete-backup\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/0\"}]" \
    "patch $KIND mixed --type=json -p [{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"uid-mixed\"},{\"op\":\"test\",\"path\":\"/status/s3/credentialsSecret\",\"value\":\"test-mongodb-s3-creds\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers/1\",\"value\":\"percona.com/delete-backup\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/1\"}]" \
    "patch $KIND both --type=json -p [{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"uid-both\"},{\"op\":\"test\",\"path\":\"/status/s3/credentialsSecret\",\"value\":\"test-mongodb-s3-creds\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers/2\",\"value\":\"percona.com/delete-backup\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/2\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers/0\",\"value\":\"delete-backup\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/0\"}]"; do
    if ! grep -qxF -- "-n tenant-test $want" "$tmp/calls"; then
      echo "FAIL: expected exactly: $want"
      cat "$tmp/calls"
      false
    fi
  done
  if grep -q " patch $KIND none " "$tmp/calls"; then
    echo "FAIL: a backup without the finalizer was patched"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "a warning kubectl prints on stderr reaches neither the names nor the uid" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  fixture "$tmp/fixtures" ok 'percona.com/delete-backup'
  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures" LIST_RC=0 LIST_OUT='ok
' WARN='Warning: psmdb.percona.com/v1 PerconaServerMongoDBBackup is deprecated'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every call succeeded with a warning"
    cat "$tmp/out" "$tmp/err" "$tmp/calls"
    false
  fi
  if grep -qF " get $KIND Warning:" "$tmp/calls"; then
    echo "FAIL: the warning was read as backup names"
    cat "$tmp/calls"
    false
  fi
  want="patch $KIND ok --type=json -p [{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"uid-ok\"},{\"op\":\"test\",\"path\":\"/status/s3/credentialsSecret\",\"value\":\"test-mongodb-s3-creds\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers/0\",\"value\":\"percona.com/delete-backup\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/0\"}]"
  if ! grep -qxF -- "-n tenant-test $want" "$tmp/calls"; then
    echo "FAIL: expected exactly: $want"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "an absent CRD exits 0 and patches nothing" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  export KLOG="$tmp/calls" FIXTURES="$tmp" LIST_RC=1
  for msg in \
    'error: the server doesn'"'"'t have a resource type "perconaservermongodbbackups"' \
    'error: resource mapping not found: no matches for kind "PerconaServerMongoDBBackup" in version "psmdb.percona.com/v1"'; do
    export LIST_OUT="$msg"
    rc=0
    PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
    if [ "$rc" -ne 0 ]; then
      echo "FAIL: hook exited $rc on: $msg"
      cat "$tmp/out" "$tmp/err"
      false
    fi
  done
  if grep -q ' patch ' "$tmp/calls"; then
    echo "FAIL: hook patched something without the CRD"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "a failed listing exits non-zero instead of reading as no backups" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  export KLOG="$tmp/calls" FIXTURES="$tmp" LIST_RC=1
  export LIST_OUT='Error from server (Forbidden): perconaservermongodbbackups.psmdb.percona.com is forbidden'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the listing failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q '^ERROR: listing backups failed' "$tmp/err"; then
    echo "FAIL: the failure was not reported"
    cat "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}

@test "a failed read or patch fails the hook without skipping the backups after it" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  for b in unreadable rejected ok; do
    fixture "$tmp/fixtures" "$b" 'percona.com/delete-backup'
  done
  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures" LIST_RC=0
  export LIST_OUT='unreadable
rejected
ok
' FAIL_READ=unreadable FAIL_PATCH=rejected
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although a read and a patch failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  for b in unreadable rejected; do
    if ! grep -q "^ERROR: .* $b failed" "$tmp/err"; then
      echo "FAIL: the failure of $b was not reported"
      cat "$tmp/err"
      false
    fi
  done
  if ! grep -q "^released ok " "$tmp/out"; then
    echo "FAIL: the backup after the failures was not released"
    cat "$tmp/out" "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "a backup that is gone before it is read or patched is a success" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  fixture "$tmp/fixtures" raced 'percona.com/delete-backup'
  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures" LIST_RC=0
  export LIST_OUT='vanished
raced
' GONE=raced
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc on backups that were already gone"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q " patch $KIND raced " "$tmp/calls"; then
    echo "FAIL: the patch was never attempted, so the NotFound path was not exercised"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "a backup pointed at another Secret since the listing keeps its finalizer" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  fixture "$tmp/fixtures" moved 'percona.com/delete-backup' other-s3-creds
  fixture "$tmp/fixtures" ok 'percona.com/delete-backup'
  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures" LIST_RC=0
  export LIST_OUT='moved
ok
'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when nothing failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q " patch $KIND moved " "$tmp/calls"; then
    echo "FAIL: a backup that points at another Secret now was patched"
    cat "$tmp/calls"
    false
  fi
  if ! grep -q "^released ok " "$tmp/out"; then
    echo "FAIL: the backup after the skipped one was not released"
    cat "$tmp/out" "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "a backup the driver created under a listed name since the listing keeps its finalizer" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$MONGODB_CHART" "$JOB" "$tmp/hook.sh"
  mkdir "$tmp/fixtures"
  fixture "$tmp/fixtures" taken 'percona.com/delete-backup' '' nightly-1
  fixture "$tmp/fixtures" ok 'percona.com/delete-backup'
  export KLOG="$tmp/calls" FIXTURES="$tmp/fixtures" LIST_RC=0
  export LIST_OUT='taken
ok
'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when nothing failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q " patch $KIND taken " "$tmp/calls"; then
    echo "FAIL: a backup carrying the driver's label was patched"
    cat "$tmp/calls"
    false
  fi
  if ! grep -q "^released ok " "$tmp/out"; then
    echo "FAIL: the backup after the skipped one was not released"
    cat "$tmp/out" "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}
