#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for the scoped tenant-drain helpers in run-kubernetes.sh.
#
# cozy_tenant_drained is the pure exit-condition of the inter-test drain loop
# (cozy_wait_tenant_drained). Each argument is one resource-probe capture: the
# stdout of a `kubectl get -o name` (empty once the resource is gone) or the
# literal "err" the loop substitutes when a probe itself fails, so an API blip
# is never misread as "the tenant has drained". The function returns 0 (drained)
# only when every capture is empty/whitespace, non-zero otherwise.
#
# CI runs this file under Bats through `make bats-unit-tests`. It also remains
# compatible with the legacy `hack/cozytest.sh` translator, whose awk parser
# recognizes only @test blocks and a bare `}` on its own line. The tests avoid
# `run` and `$status` for that compatibility path and use direct shell assertions.
#
# rm takes short options because BSD rm, the one macOS ships, rejects the long
# ones: -r recursive, -f force.
#
# Run with: bats hack/run-kubernetes-drain_test.bats
# -----------------------------------------------------------------------------

load test_helper

@test "all-empty captures report drained" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    if ! cozy_tenant_drained "" "" ""; then
        echo "expected drained when every capture is empty" >&2
        exit 1
    fi
}

@test "no arguments reports drained" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    if ! cozy_tenant_drained; then
        echo "expected drained when there are no captures" >&2
        exit 1
    fi
}

@test "a remaining VirtualMachine reports not-drained" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    if cozy_tenant_drained "virtualmachine.kubevirt.io/kubernetes-test-latest-version-md0-abcde" "" ""; then
        echo "expected not-drained while a VirtualMachine is still present" >&2
        exit 1
    fi
}

@test "a remaining PVC in the last capture reports not-drained" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    if cozy_tenant_drained "" "" "persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md0-abcde"; then
        echo "expected not-drained while a worker-disk PVC is still present" >&2
        exit 1
    fi
}

@test "a multi-line resource list reports not-drained" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    vms=$(printf 'virtualmachine.kubevirt.io/a\nvirtualmachine.kubevirt.io/b\n')
    if cozy_tenant_drained "$vms" "" ""; then
        echo "expected not-drained for a multi-line VirtualMachine list" >&2
        exit 1
    fi
}

@test "the err sentinel is never misread as drained" {
    # A failed probe (transient API error) substitutes the literal "err". Even
    # when every other capture is empty, an err capture MUST count as
    # not-drained so the loop keeps polling instead of declaring victory on a
    # blip and letting the next tenant schedule onto an un-vacated sandbox.
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    if cozy_tenant_drained "" "err" ""; then
        echo "expected not-drained when a probe returned the err sentinel" >&2
        exit 1
    fi
}

@test "whitespace-only captures are treated as drained" {
    # `kubectl get -o name` against an empty result set yields no resource
    # names; a stray newline must not be mistaken for a live resource.
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    blank=$(printf '\n')
    if ! cozy_tenant_drained "$blank" "" "  "; then
        echo "expected drained when captures hold only whitespace" >&2
        exit 1
    fi
}

@test "PVC filtering ignores leftovers from databases and other Kubernetes clusters" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    pvcs=$(printf '%s\n' \
        'persistentvolumeclaim/clickhouse-data-test' \
        'persistentvolumeclaim/disk-system-kubernetes-test-previous-version-md0-worker-a' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md0-worker-b')
    got=$(cozy_filter_cluster_pvcs test-latest-version "$pvcs")
    expected='persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md0-worker-b'
    [ "$got" = "$expected" ] || {
        echo "PVC filter crossed cluster ownership: [$got]" >&2
        exit 1
    }
}

# The custom and rollback pools of the worker upgrade and the Kairos pool of the
# kubernetes-latest suite run on the same cluster as md0; their disks must hold
# the barrier like md0's, a pool of another name must not, including one whose
# name only starts with a pool's.
@test "PVC filtering keeps the disks of every suite pool and drops other pools of the cluster" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    pvcs=$(printf '%s\n' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-custom-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-other-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-custom2-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-kairos2-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md01-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-rollback-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-kairos-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md0-abcde-xyz12')
    got=$(cozy_filter_cluster_pvcs test-latest-version "$pvcs")
    expected=$(printf '%s\n' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-custom-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-rollback-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-kairos-abcde-xyz12' \
        'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-md0-abcde-xyz12')
    [ "$got" = "$expected" ] || {
        echo "PVC filter did not keep exactly the pools of the cluster: [$got]" >&2
        exit 1
    }
    if cozy_tenant_drained "" "" "$(cozy_filter_cluster_pvcs test-latest-version 'persistentvolumeclaim/disk-system-kubernetes-test-latest-version-custom-abcde-xyz12')"; then
        echo "a remaining upgrade pool disk read as drained" >&2
        exit 1
    fi
    kairos_suffix=$(. hack/e2e-chainsaw/_lib/run-kubernetes-kairos.sh && printf '%s' "$KAIROS_POOL_SUFFIX")
    cozy_cluster_pools | grep -qxF "$kairos_suffix" || {
        echo "cozy_cluster_pools does not list the pool run-kubernetes-kairos.sh adds ($kairos_suffix)" >&2
        exit 1
    }
}

@test "scoped drain queries the CAPI label and ignores unrelated PVCs" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    calls=$(mktemp)
    kubectl() {
        printf '%s\n' "$*" >> "$calls"
        case "$*" in
            *" get pvc "*) printf 'persistentvolumeclaim/clickhouse-data-test\n' ;;
            *) printf '' ;;
        esac
    }

    cozy_wait_tenant_drained test-latest-version 0 >/dev/null
    [ "$(grep -c 'cluster.x-k8s.io/cluster-name=kubernetes-test-latest-version' "$calls")" -eq 2 ] || {
        echo "VM and VMI probes were not scoped to the current CAPI cluster" >&2
        cat "$calls" >&2
        exit 1
    }
}

@test "an etcd reclamation read past its deadline is not run and fails as timed out" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    tmp=$(mktemp --directory)
    rc=0
    _cozy_etcd_reaped_read "$(( $(date +%s) - 1 ))" touch "$tmp/ran" || rc=$?
    if [ "$rc" -ne 124 ]; then
        echo "expected status 124 past the deadline, got $rc" >&2
        exit 1
    fi
    if [ -e "$tmp/ran" ]; then
        echo "the read ran although its deadline had passed" >&2
        exit 1
    fi
    rm -rf "$tmp"
}

@test "an etcd reclamation read is cut off at the deadline, not at its own 20s" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    timeout() { printf '%s\n' "$*" > "$tmp/timeout.args"; }
    tmp=$(mktemp --directory)
    _cozy_etcd_reaped_read "$(( $(date +%s) + 3 ))" kubectl get pvc
    case "$(cat "$tmp/timeout.args")" in
        "--kill-after=5 "[1-3]" kubectl get pvc") ;;
        *)
            echo "expected a bound of at most 3s, got: $(cat "$tmp/timeout.args")" >&2
            exit 1
            ;;
    esac
    _cozy_etcd_reaped_read "$(( $(date +%s) + 600 ))" kubectl get pvc
    if [ "$(cat "$tmp/timeout.args")" != "--kill-after=5 20 kubectl get pvc" ]; then
        echo "expected the 20s cap far from the deadline, got: $(cat "$tmp/timeout.args")" >&2
        exit 1
    fi
    rm -rf "$tmp"
}

@test "a rerun deletes every pool of the cluster" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    log=$(mktemp)
    kubectl() { printf '%s\n' "$*" >> "$log"; }
    cozy_delete_stale_pools test-latest-version
    for pool in md0 custom rollback kairos; do
        if ! grep -q "delete kubernetesnodeses.apps.cozystack.io test-latest-version-${pool} " "$log"; then
            echo "pool ${pool} was not deleted" >&2
            cat "$log" >&2
            exit 1
        fi
    done
}

@test "a pool that does not delete stops the rerun" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    kubectl() { case "$*" in *-custom*) return 1 ;; esac; }
    if cozy_delete_stale_pools test-latest-version 2>/dev/null; then
        echo "expected a failed pool delete to fail the cleanup" >&2
        exit 1
    fi
}

@test "an etcd reclamation timeout still names the leftovers found before the deadline" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    tmp=$(mktemp --directory)
    now=1000
    date() { echo "$now"; }
    sleep() { now=$(( now + $1 )); }
    # Reads succeed until the last seconds, then fail as a read does once the
    # deadline has passed.
    _cozy_etcd_reaped_read() {
        [ "$now" -lt 1178 ] || return 124
        case "$*" in
            *etcdclusters*) echo "etcdcluster.etcd-operator.cozystack.io/kubernetes-test-etcd" ;;
        esac
    }
    rc=0
    cozy_wait_etcd_reaped test 180 >/dev/null 2>"$tmp/err" || rc=$?
    if [ "$rc" -ne 1 ]; then
        echo "expected the wait to fail after its deadline, got $rc" >&2
        exit 1
    fi
    if ! grep -q 'etcd-leftover: etcdcluster.etcd-operator.cozystack.io/kubernetes-test-etcd' "$tmp/err"; then
        echo "the timeout message does not name the leftover:" >&2
        cat "$tmp/err" >&2
        exit 1
    fi
    rm -rf "$tmp"
}
