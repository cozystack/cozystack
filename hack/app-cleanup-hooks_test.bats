#!/usr/bin/env bats
# Behavioural tests for the post-delete cleanup hooks that reclaim storage,
# TLS Secrets and ACME objects when an app release is uninstalled:
#
#   packages/apps/qdrant/templates/hooks/cleanup-pvc.yaml
#   packages/apps/harbor/templates/hooks/cleanup.yaml
#   packages/apps/bucket/templates/hooks/cleanup-acme.yaml
#   packages/extra/bootbox/templates/hooks/cleanup-secrets.yaml
#   packages/apps/mongodb/templates/hooks/cleanup-secrets.yaml
#
# The scripts are extracted from the rendered charts and RUN against a fake
# kubectl, because the property under test is the container's exit code and no
# amount of matching against the manifest text establishes it. The helm-unittest
# suites in packages/apps/*/tests/ match the source text instead.
#
# What is pinned here:
#   * a delete that failed makes the hook exit non-zero. Without that, Helm
#     records the hook as succeeded and the hook-succeeded delete policy removes
#     the Job together with the pod that held the only account of the failure;
#   * one failed delete does not skip the deletes that follow it;
#   * an object that is already gone stays a success, so a re-run over an
#     already-clean namespace exits 0;
#   * a listing that FAILED is distinguishable from one that returned nothing;
#   * an ingress TLS Secret goes only after its Certificate, and stays when the
#     Certificate delete failed, because cert-manager issues the Secret of a
#     live Certificate again.
#
# Run from the repo root through `make bats-unit-tests`; relative paths resolve
# against that cwd. The file also remains compatible with the legacy
# `hack/cozytest.sh` translator, so each @test builds and removes its fixture
# inline instead of relying on setup()/teardown(). No EXIT
# trap: docs/agents/e2e-testing.md bans them in hack/*.bats, and under the bats
# binary a test that installs one and then fails prints no TAP line at all.

load test_helper

QDRANT_CHART=packages/apps/qdrant
HARBOR_CHART=packages/apps/harbor
BUCKET_CHART=packages/apps/bucket
BOOTBOX_CHART=packages/extra/bootbox
MONGODB_CHART=packages/apps/mongodb

# render_hook <chart> <release> <namespace> <job-name> <out> [extra helm args…]
# Extract the named Job's shell script from the rendered chart into <out>,
# preceded by an export of every literal env value of its container: the hooks
# take release data such as harbor's host from the environment rather than
# from the script text, so a script run without them is not the one the Job
# runs. The non-empty check must be an early `return 1`: hack/cozytest.sh
# rewrites every line matching ^}$ into `return 0` plus `}`, helpers included,
# so a check left in last-command position has its status discarded.
render_hook() {
  chart=$1 release=$2 namespace=$3 job=$4 out=$5
  shift 5
  container="select(.kind == \"Job\" and .metadata.name == \"$job\") | .spec.template.spec.containers[0]"
  helm template "$release" "$chart" --namespace "$namespace" "$@" > "$out.yaml" || return 1
  yq eval "$container | .command[2]" "$out.yaml" > "$out.script"
  [ -s "$out.script" ] || return 1
  yq eval "$container | .env[] | select(has(\"value\")) | \"export \" + .name + \"=\" + (.value | @sh)" "$out.yaml" > "$out"
  cat "$out.script" >> "$out"
}

# write_fake_kubectl <dir>
# Emit a fake `kubectl` that logs every call to $KLOG and models the three
# kubectl behaviours these hooks depend on:
#   * a listing prints the fixture held in $PVC_LIST / $CHALLENGE_LIST /
#     $SOLVER_LIST and exits 0 — or, when its kind is named in $FAIL_GET, prints
#     an error and exits 1 having printed nothing, which is what makes "the
#     listing failed" and "the listing was empty" different events;
#   * a get of a Certificate or Secret named in $EXISTING prints the fields
#     the hooks read: spec.secretName ($CERT_TARGET), or the Secret type
#     ($SECRET_TYPE), certificate-name ($SECRET_CERT) and, only when asked
#     for, alt-names ($SECRET_ALT). Each defaults to a match for that name;
#   * a delete whose kind is named in $FAIL_DELETE exits 1;
#   * a delete of an object absent from $EXISTING is a NotFound: exit 0 under
#     --ignore-not-found, exit 1 without it. Dropping that flag from a hook
#     therefore turns the already-gone cases red rather than passing silently.
# A label-selector delete matches whatever is present and always exits 0, as
# kubectl's does. No line below is a bare column-0 `}`, so cozytest.sh's parser
# leaves the fixture intact.
write_fake_kubectl() {
  cat > "$1/kubectl" <<'KEOF'
#!/bin/sh
echo "$*" >> "$KLOG"
verb=$1
kind=${2:-}

# The by-name calls put the object name last or right after the kind. Flags
# and the value that follows -n / -l / -o and their long forms are skipped, so
# what survives is the last positional.
obj=""
skip=0
for a in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  case "$a" in
    -n|--namespace|-l|-o|--output) skip=1 ;;
    -*) ;;
    *) obj=$a ;;
  esac
done

if [ "$verb" = get ]; then
  case " ${FAIL_GET:-} " in
    *" $kind "*) echo "error: the server could not list $kind" >&2; exit 1 ;;
  esac
  case "$kind" in
    pvc) printf '%s' "${PVC_LIST:-}" ;;
    challenge) printf '%s' "${CHALLENGE_LIST:-}" ;;
    ingress) printf '%s' "${SOLVER_LIST:-}" ;;
    certificate)
      case " ${EXISTING:-} " in *" $obj "*) printf '%s' "${CERT_TARGET:-$obj}" ;; esac ;;
    secret)
      case " ${EXISTING:-} " in *" $obj "*)
        printf '%s|%s' "${SECRET_TYPE:-kubernetes.io/tls}" "${SECRET_CERT:-$obj}"
        case "$*" in *alt-names*)
          host=${obj%-ingress-tls}; host=${host%-ui-tls}
          printf '|%s' "${SECRET_ALT:-$host.example.org}" ;;
        esac ;;
      esac ;;
    *) echo "fake kubectl: unexpected get kind $kind" >&2; exit 64 ;;
  esac
  exit 0
fi

if [ "$verb" != delete ]; then
  echo "fake kubectl: unexpected verb $verb" >&2
  exit 64
fi

# qdrant deletes through xargs as `delete -n NS --ignore-not-found <name>…`, so
# there is no kind argument on that call; it is always a PVC delete.
case "$kind" in -*) kind=pvc ;; esac

case " ${FAIL_DELETE:-} " in
  *" $kind "*) echo "Error from server: failed to delete $kind $obj" >&2; exit 1 ;;
esac
case "$*" in *" -l "*) exit 0 ;; esac
case " ${EXISTING:-} " in
  *" $obj "*) exit 0 ;;
esac
case "$*" in
  *--ignore-not-found*) exit 0 ;;
esac
echo "Error from server (NotFound): $obj not found" >&2
exit 1
KEOF
  chmod 0755 "$1/kubectl"
}

@test "a render that produces no script fails instead of passing as a no-op" {
  # Guards the guard: every test below runs whatever render_hook produced, so an
  # empty render would satisfy the exit-0 assertions without exercising a line
  # of the hook. This also fails if the emptiness check is ever moved into
  # last-command position, where cozytest.sh's `return 0` rewrite swallows it.
  tmp=$(mktemp -d)
  if render_hook "$tmp/no-such-chart" r ns r-cleanup "$tmp/hook.sh" 2>/dev/null; then
    echo "FAIL: render_hook reported success with no chart to render"
    false
  fi
  if render_hook "$QDRANT_CHART" qdrant-test tenant-test no-such-job "$tmp/hook.sh"; then
    echo "FAIL: render_hook reported success for a Job name the chart never emits"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook exits 0 and deletes exactly the release's data PVCs" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" qdrant-test tenant-test qdrant-test-qdrant-cleanup "$tmp/hook.sh"

  export KLOG="$tmp/calls"
  # Two of this release's data PVCs, one belonging to the sibling release
  # "qdrant-test-2", and one unrelated claim.
  export PVC_LIST='persistentvolumeclaim/qdrant-storage-qdrant-test-0
persistentvolumeclaim/qdrant-storage-qdrant-test-1
persistentvolumeclaim/qdrant-storage-qdrant-test-2-0
persistentvolumeclaim/db-qdrant-test-0'
  export EXISTING='persistentvolumeclaim/qdrant-storage-qdrant-test-0 persistentvolumeclaim/qdrant-storage-qdrant-test-1'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook did not report completion"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'delete .*qdrant-storage-qdrant-test-0' "$tmp/calls"; then
    echo "FAIL: the release's data PVCs were never deleted"
    cat "$tmp/calls"
    false
  fi
  if grep -q 'qdrant-storage-qdrant-test-2-0' "$tmp/calls"; then
    echo "FAIL: the sibling release's PVC was included in the delete"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook exits 0 when the data PVCs are already gone" {
  # The idempotent re-run: uninstalling twice, or uninstalling a release whose
  # storage was reclaimed by hand, must not be reported as a failed cleanup.
  # Covered in both shapes it takes — nothing matched the selector at all, and
  # the delete itself came back NotFound.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" qdrant-test tenant-test qdrant-test-qdrant-cleanup "$tmp/hook.sh"

  export KLOG="$tmp/calls"
  export PVC_LIST=''
  export EXISTING=''

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc with no matching PVCs in the namespace"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'nothing to delete' "$tmp/out"; then
    echo "FAIL: hook did not report an empty namespace"
    cat "$tmp/out"
    false
  fi

  # Same release, but the PVCs are listed and disappear before the delete lands.
  : > "$tmp/calls"
  export PVC_LIST='persistentvolumeclaim/qdrant-storage-qdrant-test-0'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out2" 2> "$tmp/err2" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc on a NotFound delete, which --ignore-not-found makes a success"
    cat "$tmp/out2" "$tmp/err2"
    false
  fi
  if ! grep -q 'delete .*qdrant-storage-qdrant-test-0' "$tmp/calls"; then
    echo "FAIL: the delete was never attempted, so the NotFound path was not exercised"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook exits non-zero and names the PVCs when the delete fails" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" qdrant-test tenant-test qdrant-test-qdrant-cleanup "$tmp/hook.sh"

  export KLOG="$tmp/calls"
  export PVC_LIST='persistentvolumeclaim/qdrant-storage-qdrant-test-0'
  export EXISTING="$PVC_LIST"
  export FAIL_DELETE='pvc'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the PVC delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  # The message must name what was left behind, not merely that something was.
  # Anchored on the hook's own `ERROR: ` prefix: the fake kubectl names the
  # object in its own diagnostic too, so an unanchored match is satisfied by
  # the fake and stays green even when the hook stops naming anything.
  if ! grep -q '^ERROR: .*qdrant-storage-qdrant-test-0' "$tmp/err"; then
    echo "FAIL: the failure was not attributed to a named PVC"
    cat "$tmp/err"
    false
  fi
  if grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after a failed delete"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook exits non-zero when the PVC listing fails instead of reporting nothing to delete" {
  # A failed listing used to reach the filter as an empty string, so the hook
  # announced an empty namespace and exited 0 without having looked.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" qdrant-test tenant-test qdrant-test-qdrant-cleanup "$tmp/hook.sh"

  export KLOG="$tmp/calls"
  export PVC_LIST=''
  export EXISTING=''
  export FAIL_GET='pvc'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although it never managed to list the PVCs"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q 'nothing to delete' "$tmp/out"; then
    echo "FAIL: a failed listing was reported as an empty namespace"
    cat "$tmp/out"
    false
  fi
  if ! grep -q 'failed to list PVCs' "$tmp/err"; then
    echo "FAIL: the failed listing was not named"
    cat "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook deletes the release's TLS Secrets and fails when that delete fails" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" qdrant-test tenant-test qdrant-test-qdrant-cleanup "$tmp/hook.sh"

  export KLOG="$tmp/calls"
  export PVC_LIST=''
  export EXISTING='qdrant-test-ca qdrant-test-tls'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'delete secret .* qdrant-test-ca qdrant-test-tls$' "$tmp/calls"; then
    echo "FAIL: the TLS Secrets of the release were never deleted"
    cat "$tmp/calls"
    false
  fi

  # The PVC listing fails first, so this also shows that one failure does not
  # skip the Secret delete after it.
  : > "$tmp/calls"
  export FAIL_GET='pvc' FAIL_DELETE='secret'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the Secret delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q '^ERROR: failed to delete TLS Secrets of qdrant-test in tenant-test (qdrant-test-ca qdrant-test-tls)' "$tmp/err"; then
    echo "FAIL: the failed Secret delete was not reported by name"
    cat "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}

@test "qdrant hook leaves a configured wildcard Secret of the same name alone" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$QDRANT_CHART" myapp tenant-root myapp-qdrant-cleanup "$tmp/hook.sh" \
    --set 'tls.enabled=false' --set '_cluster.wildcard-secret-name=myapp-tls'

  export KLOG="$tmp/calls" PVC_LIST='' EXISTING='myapp-ca myapp-tls'
  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'delete secret .* myapp-ca' "$tmp/calls"; then
    echo "FAIL: the app's own CA Secret was not deleted"
    cat "$tmp/calls"
    false
  fi
  if grep -q 'delete secret .*myapp-tls' "$tmp/calls"; then
    echo "FAIL: the shared wildcard Secret was deleted"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook exits 0 and sweeps PVCs, Certificate and ACME solvers" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST='harbor-test-cert-1 '
  export SOLVER_LIST='cm-acme-http-solver-abcde '
  export EXISTING='harbor-test-ingress-tls harbor-test-cert-1 cm-acme-http-solver-abcde'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook did not report completion"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  for expected in 'delete pvc' 'delete certificate' 'delete challenge' 'delete ingress'; do
    if ! grep -q "$expected" "$tmp/calls"; then
      echo "FAIL: the hook never issued: $expected"
      cat "$tmp/calls"
      false
    fi
  done
  rm -rf "$tmp"
}

@test "harbor hook passes a host holding shell syntax to kubectl verbatim" {
  # The host reaches the script only through HOST, so the script text is
  # static and a substitution in the host stays text, reaching kubectl's
  # filters verbatim. The chart's own host field is held to a DNS name by the
  # schema; the _namespace.host it falls back to is not in the schema.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set "_namespace.host=example.org\$(touch $tmp/marker)" --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST=''
  export SOLVER_LIST=''
  export EXISTING=''

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc on an already-clean namespace"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if [ -e "$tmp/marker" ]; then
    echo "FAIL: the substitution in the host was expanded"
    false
  fi
  if ! grep -qF "dnsName=='harbor-test.example.org\$(touch $tmp/marker)'" "$tmp/calls"; then
    echo "FAIL: the host did not reach the Challenge filter literally"
    cat "$tmp/calls"
    false
  fi
  if helm template harbor-test "$HARBOR_CHART" --namespace tenant-test \
      --set "host=example.org\$(touch $tmp/marker)" > /dev/null 2> "$tmp/schema"; then
    echo "FAIL: the schema accepted a host that is not a DNS name"
    false
  fi
  if ! grep -q "at '/host'" "$tmp/schema"; then
    echo "FAIL: the host was refused for some other reason"
    cat "$tmp/schema"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook exits 0 when every object is already gone" {
  # No in-flight ACME challenge and no solver Ingress is the ordinary case, and
  # the Certificate is usually collected with the release before the hook runs.
  # All of it must stay a success.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST=''
  export SOLVER_LIST=''
  export EXISTING=''

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc on an already-clean namespace"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  # The Certificate delete is the one that actually reaches a NotFound here, so
  # it has to have been attempted for this test to mean anything.
  if ! grep -q 'delete certificate .*harbor-test-ingress-tls' "$tmp/calls"; then
    echo "FAIL: the Certificate delete was never attempted"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook reports a failed delete, names the object and still runs the later sweeps" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST='harbor-test-cert-1 '
  export SOLVER_LIST='cm-acme-http-solver-abcde '
  export EXISTING='harbor-test-ingress-tls harbor-test-cert-1 cm-acme-http-solver-abcde'
  export FAIL_DELETE='pvc'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the PVC delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q '^ERROR: .*release=harbor-test-system' "$tmp/err"; then
    echo "FAIL: the failure was not attributed to the objects it left behind"
    cat "$tmp/err"
    false
  fi
  # The first failure must not cost the release its Certificate and solver
  # cleanup: those run to completion and the exit code is decided at the end.
  for expected in 'delete certificate' 'delete challenge' 'delete ingress'; do
    if ! grep -q "$expected" "$tmp/calls"; then
      echo "FAIL: the sweep stopped at the first failure, skipping: $expected"
      cat "$tmp/calls"
      false
    fi
  done
  if grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after a failed delete"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook reports every ACME delete that failed, each by name" {
  # The PVC sweep is only one of harbor's failure paths; the Certificate and the
  # two per-object ACME deletes are three more, and #3566 names each of them
  # separately. Covered together, with the PVC delete deliberately succeeding,
  # so this test fails if ANY of the three stops reporting — reverting one of
  # them to `|| echo "WARNING …"` is the exact defect being fixed.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST='harbor-test-cert-1 '
  export SOLVER_LIST='cm-acme-http-solver-abcde '
  export EXISTING='harbor-test-ingress-tls harbor-test-cert-1 cm-acme-http-solver-abcde'
  export FAIL_DELETE='certificate challenge ingress'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although three ACME deletes failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  # Anchored on the hook's own ERROR: prefix — the fake kubectl names the object
  # in its own diagnostic too, so an unanchored match would be satisfied by the
  # fixture and stay green with the hook reporting nothing.
  for object in 'Certificate tenant-test/harbor-test-ingress-tls' \
                'Challenge tenant-test/harbor-test-cert-1' \
                'solver Ingress tenant-test/cm-acme-http-solver-abcde'; do
    if ! grep -q "^ERROR: .*$object" "$tmp/err"; then
      echo "FAIL: the hook did not report the failed delete of: $object"
      cat "$tmp/err"
      false
    fi
  done
  if grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after three failed deletes"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook reports a failed solver Ingress listing, the second of its two loops" {
  # The Challenge listing is covered below; this is the other loop. Both have
  # the same shape and each needs its own case, because a revert of one is
  # invisible to a test that only exercises the other.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST='harbor-test-cert-1 '
  export SOLVER_LIST=''
  export EXISTING='harbor-test-ingress-tls harbor-test-cert-1'
  export FAIL_GET='ingress'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although it never managed to list the solver Ingresses"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q '^ERROR: .*failed to list solver Ingresses' "$tmp/err"; then
    echo "FAIL: the failed solver Ingress listing was not reported by the hook"
    cat "$tmp/err"
    false
  fi
  # The Challenge sweep runs before it and must have completed normally: this
  # failure is counted, not fatal.
  if ! grep -q 'delete challenge .*harbor-test-cert-1' "$tmp/calls"; then
    echo "FAIL: the Challenge sweep preceding the failed listing did not run"
    cat "$tmp/calls"
    false
  fi
  if grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after a failed listing"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook exits non-zero when a listing fails instead of sweeping nothing" {
  # Iterating $(kubectl get …) directly cannot tell a failed listing from an
  # empty one: both leave the loop body unexecuted, so the sweep reported
  # success without having looked.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$tmp/hook.sh" \
    --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01'

  export KLOG="$tmp/calls"
  export CHALLENGE_LIST=''
  export SOLVER_LIST='cm-acme-http-solver-abcde '
  export EXISTING='harbor-test-ingress-tls cm-acme-http-solver-abcde'
  export FAIL_GET='challenge'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although it never managed to list the Challenges"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'failed to list Challenges' "$tmp/err"; then
    echo "FAIL: the failed listing was not named"
    cat "$tmp/err"
    false
  fi
  # A failed listing is counted, not fatal: the solver Ingress sweep after it
  # still runs and still deletes what it finds.
  if ! grep -q 'delete ingress .*cm-acme-http-solver-abcde' "$tmp/calls"; then
    echo "FAIL: the failed listing aborted the solver Ingress sweep that follows it"
    cat "$tmp/calls"
    false
  fi
  if grep -q 'Cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after a failed listing"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

# line_of <file> <pattern> prints the number of the first line matching
# <pattern>, or nothing. Used to compare the order of two calls in $KLOG.
line_of() {
  grep -n -e "$2" "$1" | head -n 1 | cut -d: -f1
} # line_of

# tls_hook <app> <dir> [extra helm args…] renders the cleanup hook of harbor,
# bucket or bootbox into <dir>/hook.sh and sets $key to the name of its
# ingress TLS Certificate and Secret.
tls_hook() {
  app=$1 dir=$2
  shift 2
  case "$app" in
    harbor)
      key=harbor-test-ingress-tls
      render_hook "$HARBOR_CHART" harbor-test tenant-test harbor-test-cleanup "$dir/hook.sh" \
        --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' --set '_cluster.solver=http01' "$@" ;;
    bucket)
      key=bucket-test-ui-tls
      render_hook "$BUCKET_CHART" bucket-test tenant-root bucket-test-cleanup-acme "$dir/hook.sh" \
        --set '_namespace.host=example.org' --set '_namespace.seaweedfs=tenant-root' "$@" ;;
    bootbox)
      key=bootbox-tls
      render_hook "$BOOTBOX_CHART" bootbox tenant-root bootbox-cleanup "$dir/hook.sh" \
        --set '_namespace.host=example.org' --set '_namespace.ingress=tenant-root' --set '_cluster.solver=http01' "$@" ;;
  esac
} # tls_hook

@test "harbor hook deletes the TLS Secret of the Ingress Certificate, after that Certificate" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook harbor "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key"

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  cert=$(line_of "$tmp/calls" "delete certificate $key")
  secret=$(line_of "$tmp/calls" "delete secret $key")
  if [ -z "$secret" ]; then
    echo "FAIL: the TLS Secret of the Ingress Certificate was never deleted"
    cat "$tmp/calls"
    false
  fi
  if [ -z "$cert" ] || [ "$secret" -lt "$cert" ]; then
    echo "FAIL: the Secret was deleted before its Certificate"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook leaves the TLS Secret and fails when its Certificate could not be deleted" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook harbor "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key" FAIL_DELETE='certificate'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the Certificate delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q 'delete secret' "$tmp/calls"; then
    echo "FAIL: the Secret was deleted while its Certificate may still exist"
    cat "$tmp/calls"
    false
  fi
  if ! grep -q "^ERROR: .*Certificate tenant-test/$key, so its Secret is left as well" "$tmp/err"; then
    echo "FAIL: the hook did not say the Secret was left with the Certificate"
    cat "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor hook reports a failed TLS Secret delete by name and still runs the later sweeps" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook harbor "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='harbor-test-cert-1 ' SOLVER_LIST=''
  export EXISTING="$key harbor-test-cert-1" FAIL_DELETE='secret'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the Secret delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q "^ERROR: failed to delete Secret tenant-test/$key" "$tmp/err"; then
    echo "FAIL: the failed Secret delete was not reported by name"
    cat "$tmp/err"
    false
  fi
  if ! grep -q 'delete challenge .*harbor-test-cert-1' "$tmp/calls"; then
    echo "FAIL: the failed Secret delete stopped the ACME sweep after it"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "bucket hook deletes the UI TLS Secret after its Certificate and exits 0" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bucket "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key"

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when every delete succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  cert=$(line_of "$tmp/calls" "delete certificate $key")
  secret=$(line_of "$tmp/calls" "delete secret $key")
  if [ -z "$cert" ] || [ -z "$secret" ] || [ "$secret" -lt "$cert" ]; then
    echo "FAIL: the Certificate and then the Secret were not both deleted, in that order"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "bucket hook keeps the UI TLS Secret and fails when its Certificate could not be deleted" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bucket "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key" FAIL_DELETE='certificate'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the private key may remain"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q 'delete secret' "$tmp/calls"; then
    echo "FAIL: the Secret was deleted while its Certificate may still exist"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "bucket hook fails when the UI TLS Secret delete fails and still sweeps the ACME solvers" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bucket "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='bucket-test-cert-1 ' SOLVER_LIST=''
  export EXISTING="$key bucket-test-cert-1" FAIL_DELETE='secret'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the Secret delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q "^ERROR: failed to delete Secret tenant-root/$key" "$tmp/err"; then
    echo "FAIL: the failed Secret delete was not reported by name"
    cat "$tmp/err"
    false
  fi
  if ! grep -q 'delete challenge .*bucket-test-cert-1' "$tmp/calls"; then
    echo "FAIL: the failed Secret delete stopped the ACME sweep after it"
    cat "$tmp/calls"
    false
  fi
  if grep -q 'ACME cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion although the private key may remain"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "bucket hook still only warns about an ACME object it could not delete" {
  # Leftover ACME objects are clutter rather than key material, so they keep
  # the warning they always had and the hook still succeeds.
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bucket "$tmp"
  export KLOG="$tmp/calls" CHALLENGE_LIST='bucket-test-cert-1 ' SOLVER_LIST=''
  export EXISTING="$key bucket-test-cert-1" FAIL_DELETE='challenge'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc for a leftover Challenge alone"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q '^WARNING: failed to delete challenge bucket-test-cert-1' "$tmp/err"; then
    echo "FAIL: the failed Challenge delete was not reported"
    cat "$tmp/err"
    false
  fi
  if ! grep -q "delete secret $key" "$tmp/calls"; then
    echo "FAIL: the Secret delete did not run"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "bootbox hook deletes its Certificate before its Secret and exits 0" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bootbox "$tmp"
  export KLOG="$tmp/calls" EXISTING="$key"

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when both deletes succeeded"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  cert=$(line_of "$tmp/calls" "delete certificate $key")
  secret=$(line_of "$tmp/calls" "delete secret $key")
  if [ -z "$cert" ] || [ -z "$secret" ] || [ "$secret" -lt "$cert" ]; then
    echo "FAIL: the Certificate and then the Secret were not both deleted, in that order"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "bootbox hook exits 0 when the Certificate and the Secret are already gone" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bootbox "$tmp"
  export KLOG="$tmp/calls" EXISTING=''

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc on an already-clean namespace"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q 'Secret cleanup complete' "$tmp/out"; then
    echo "FAIL: hook did not report completion"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}

@test "bootbox hook fails and says so when the Secret delete fails" {
  tmp=$(mktemp -d)
  write_fake_kubectl "$tmp"
  tls_hook bootbox "$tmp"
  export KLOG="$tmp/calls" EXISTING="$key" FAIL_DELETE='secret'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: hook exited 0 although the Secret delete failed"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if ! grep -q "^ERROR: failed to delete Secret tenant-root/$key" "$tmp/err"; then
    echo "FAIL: the failed Secret delete was not reported"
    cat "$tmp/err"
    false
  fi
  if grep -q 'Secret cleanup complete' "$tmp/out"; then
    echo "FAIL: hook reported completion after a failed delete"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "harbor and bucket preserve a colliding wildcard key and still clean their solvers" {
  for app in harbor bucket; do
    tmp=$(mktemp -d)
    write_fake_kubectl "$tmp"
    key=$app-test-ingress-tls
    [ "$app" = harbor ] || key=$app-test-ui-tls
    tls_hook "$app" "$tmp" --set "_cluster.wildcard-secret-name=$key"
    export KLOG="$tmp/calls" CHALLENGE_LIST='old-challenge' SOLVER_LIST='old-solver'
    export EXISTING="$key old-challenge old-solver"
    PATH="$tmp:$PATH" sh "$tmp/hook.sh"
    if grep -Eq 'delete (certificate|secret) ' "$tmp/calls"; then
      echo "FAIL: $app attempted to delete the shared wildcard key"
      cat "$tmp/calls"
      false
    fi
    grep -q 'delete challenge .*old-challenge' "$tmp/calls"
    grep -q 'delete ingress .*old-solver' "$tmp/calls"
    rm -rf "$tmp"
  done
}

@test "harbor, bucket and bootbox still remove old app keys with a different wildcard name" {
  for app in harbor bucket bootbox; do
    tmp=$(mktemp -d)
    write_fake_kubectl "$tmp"
    tls_hook "$app" "$tmp" --set '_cluster.wildcard-secret-name=shared-tls'
    export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key shared-tls"
    PATH="$tmp:$PATH" sh "$tmp/hook.sh"
    grep -q "delete certificate $key" "$tmp/calls"
    grep -q "delete secret $key" "$tmp/calls"
    if grep -q 'shared-tls' "$tmp/calls"; then
      echo "FAIL: $app touched the shared wildcard key"
      cat "$tmp/calls"
      false
    fi
    rm -rf "$tmp"
  done
}

@test "ingress TLS cleanup leaves a Certificate or Secret that is not the release's and fails" {
  for app in harbor bucket bootbox; do
    tmp=$(mktemp -d)
    write_fake_kubectl "$tmp"
    tls_hook "$app" "$tmp"
    export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key"
    for bad in CERT_TARGET=shared-tls SECRET_TYPE=Opaque SECRET_CERT=other-certificate; do
      : > "$KLOG"
      export "$bad"
      if PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err"; then
        echo "FAIL: $app exited 0 with $bad"
        cat "$tmp/out" "$tmp/err"
        false
      fi
      if grep -q 'delete secret' "$KLOG"; then
        echo "FAIL: $app deleted a Secret with $bad"
        cat "$KLOG"
        false
      fi
      if [ "$bad" = CERT_TARGET=shared-tls ] && grep -q 'delete certificate' "$KLOG"; then
        echo "FAIL: $app deleted a Certificate that writes another Secret"
        cat "$KLOG"
        false
      fi
      unset "${bad%%=*}"
    done
    rm -rf "$tmp"
  done
}

@test "ingress TLS cleanup deletes a Secret whose alt-names still name an old host" {
  # cert-manager fills the alt-names annotation from the last certificate it
  # issued, so after a host change it names the old host until a reissue.
  for app in harbor bucket bootbox; do
    tmp=$(mktemp -d)
    write_fake_kubectl "$tmp"
    tls_hook "$app" "$tmp"
    export KLOG="$tmp/calls" CHALLENGE_LIST='' SOLVER_LIST='' EXISTING="$key" SECRET_ALT=old.example.net

    rc=0
    PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
    if [ "$rc" -ne 0 ]; then
      echo "FAIL: $app exited $rc for its own Secret with stale alt-names"
      cat "$tmp/out" "$tmp/err"
      false
    fi
    if ! grep -q "delete secret $key" "$tmp/calls"; then
      echo "FAIL: $app left its own Secret with stale alt-names"
      cat "$tmp/calls"
      false
    fi
    unset SECRET_ALT
    rm -rf "$tmp"
  done
}

# mongodb_hook <dir> renders the MongoDB cleanup hook into <dir>/hook.sh, next
# to a fake kubectl and a `sleep` that only logs its call.
mongodb_hook() {
  write_fake_kubectl "$1"
  printf '#!/bin/sh\necho "sleep $*" >> "$KLOG"\n' > "$1/sleep"
  chmod +x "$1/sleep"
  render_hook "$MONGODB_CHART" mongodb-test tenant-test mongodb-test-cleanup "$1/hook.sh" \
    --set '_cluster.cluster-domain=cozy.local'
} # mongodb_hook

@test "mongodb hook deletes the Certificates, waits, then deletes their Secrets" {
  tmp=$(mktemp -d)
  mongodb_hook "$tmp"
  export KLOG="$tmp/calls" EXISTING=''

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: hook exited $rc when nothing was left to delete"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  names='mongodb-test-ca-cert mongodb-test-ssl mongodb-test-ssl-internal'
  cert=$(line_of "$tmp/calls" "^delete certificate .*--wait=true .*$names\$")
  pause=$(line_of "$tmp/calls" '^sleep ')
  secret=$(line_of "$tmp/calls" "^delete secret .*$names\$")
  if [ "$cert $pause $secret" != "1 2 3" ]; then
    echo "FAIL: expected the Certificates, a pause and the Secrets, in that order"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "mongodb hook keeps the Secrets and fails when a Certificate could not be deleted" {
  tmp=$(mktemp -d)
  mongodb_hook "$tmp"
  export KLOG="$tmp/calls" EXISTING='' FAIL_DELETE='certificate'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ] || ! grep -q '^ERROR: failed to delete Certificates of mongodb-test' "$tmp/err"; then
    echo "FAIL: hook exited $rc without reporting the failed Certificate delete"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  if grep -q '^delete secret' "$tmp/calls"; then
    echo "FAIL: a Secret was deleted while cert-manager could issue it again"
    cat "$tmp/calls"
    false
  fi
  rm -rf "$tmp"
}

@test "mongodb hook fails and says so when the Secret delete fails" {
  tmp=$(mktemp -d)
  mongodb_hook "$tmp"
  export KLOG="$tmp/calls" EXISTING='' FAIL_DELETE='secret'

  rc=0
  PATH="$tmp:$PATH" sh "$tmp/hook.sh" > "$tmp/out" 2> "$tmp/err" || rc=$?
  if [ "$rc" -eq 0 ] || ! grep -q '^ERROR: failed to delete TLS Secrets of mongodb-test' "$tmp/err"; then
    echo "FAIL: hook exited $rc without reporting the failed Secret delete"
    cat "$tmp/out" "$tmp/err"
    false
  fi
  rm -rf "$tmp"
}
