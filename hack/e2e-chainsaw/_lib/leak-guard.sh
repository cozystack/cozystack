# shellcheck shell=bash
# Sourced by hack/e2e-chainsaw-run.sh, which runs one `chainsaw test` per suite
# directory and calls lg_check_suite after each. Defines functions only.
#
# Why this exists. A suite can pass while the workloads it created outlive it.
# Nothing then fails until a later suite cannot schedule, hours after the cause
# and under the wrong name (a harbor `Insufficient memory` whose memory was held
# by brokers of four Kafka releases from suites that had already passed). This
# fails the suite that leaked, and names what it left behind.
#
# Attribution. A pod is charged to a suite when all three hold after the suite's
# own cleanup:
#   - it is not terminal (phase is neither Succeeded nor Failed), so it still
#     holds its requests on a node;
#   - its UID was not in the pod list taken before the suite started;
#   - the root of its ownerReferences chain was created at or after the suite
#     started, read on the apiserver's clock.
# A platform pod fails the third condition even when a rollout, an eviction or
# a crash replaced it mid-suite, because its root (the Deployment, DaemonSet,
# StatefulSet or operator CR the install created) is older than the suite. The
# second condition covers what the third cannot: a pre-existing pod adopted by
# a controller recreated mid-suite has a new root, but it is not the suite's
# pod. A leak is charged once, to its own suite: the next suite sees an old
# root. The worker upgrade lane passes the platform workloads it recorded
# (cozy_worker_upgrade_platform_roots) in LG_BASELINE_ROOT_UIDS: they belong to
# its installation baseline, and other roots and tenant pods are still checked.
#
# A Secret that cert-manager wrote is charged too. It holds no requests, but
# cert-manager runs here without --enable-certificate-owner-ref, so nothing
# deletes it with its Certificate, and a later release of the same name would
# find and reuse the private key it holds (cozystack/cozystack#4704). It is
# charged to a suite when all three of these hold after the suite's own cleanup.
#   - It carries the cert-manager.io/certificate-name annotation, which
#     cert-manager puts on every Secret it issues a Certificate into.
#   - It was created at or after the suite started. This does for a Secret
#     what the pod baseline does, as one older than the suite is not its own.
#   - The root of its chain was too. A Secret without ownerReferences is walked
#     as though the Certificate the annotation names owned it, so a platform
#     Secret re-issued mid-suite traces back to a Certificate the install
#     created, and one whose Certificate is gone ends the walk at itself. A
#     Secret with owners of its own, which an operator can patch on, is walked
#     through them like a pod.
# Charged Secrets get the same budget and wait as pods, and are reported apart
# from them, under LEAKED-SECRETS.
#
# The start instant comes from an apiserver rather than from this machine. With
# several control-plane nodes the reading and a root's creationTimestamp may be
# stamped by different apiservers, so the comparison is across node clocks.
# No skew margin is added; the rule assumes those clocks agree more closely
# than the gap between the reading and the suite's first object, which is at
# least a chainsaw process start plus an API round trip. A node whose clock ran
# behind the reading's by more than that would make a suite's first objects
# look older than the suite and clear their pods; one running ahead only errs
# toward charging.
#
# The reading is the creationTimestamp on a server-side dry-run create: the
# generic registry's Store.create stamps it through
# rest.FillObjectMetaSystemFields before it hands the object to
# DryRunnableStorage.Create, which on a dry run copies it back without
# persisting anything (staging/src/k8s.io/apiserver/pkg/registry/generic/
# registry/store.go and dryrun.go, Kubernetes v1.33.0).
# creationTimestamp has one-second resolution; the comparison is `>=`, so an
# object created in the second the suite started counts as the suite's, which
# is the direction that errs toward reporting.

# How far the ownerReferences walk may go; the cap exists so an odd or cyclic
# chain costs a bounded number of reads. The longest chains here belong to
# tenant Kubernetes clusters. A tenant's apiserver pods run Pod -> ReplicaSet ->
# Deployment -> TenantControlPlane -> KamajiControlPlane -> Cluster, five links
# as the providers set them, which six walks whole. A worker VM's virt-launcher
# pod climbs through the Cluster API Machine objects and can run past six;
# there the walk stops at a MachineDeployment from a release the suite created,
# which gives the same verdict as the Cluster. A walk that hits the cap stops at
# the object it reached and says `depth-cap`. An owner normally exists before
# what it owns, so that object is usually no older than the real root, and a
# cut walk errs toward charging a pod rather than clearing it.
LG_DEPTH_CAP=${LG_DEPTH_CAP:-6}

# How long after a suite's chainsaw run returns its pods may still exist: the
# default `timeouts.cleanup` in hack/e2e-chainsaw/.chainsaw.yaml, five minutes
# (hack/chainsaw-leak-guard_test.bats keeps the two equal). A suite that
# overrides its own cleanup timeout (kafka sets 8m) is covered all the same:
# the runner calls the check only after `chainsaw test` has returned, and that
# happens once every cleanup in the suite has finished under whatever timeout
# it had, so the budget starts after the override has been spent rather than
# competing with it. What remains after chainsaw's own cleanup is the tail it does
# not wait for: garbage collection of the workloads under the deleted release,
# then each pod's termination grace. The leaks this exists for sat about 110
# minutes (Kafka brokers) and 30 minutes and more (a TenantControlPlane on its
# finalizer) past the end of their suites, so the budget is not what separates
# them from a slow teardown. The clear time of every suite is logged, so later
# runs can check the number against measurements.
LG_BUDGET=${COZY_LEAK_BUDGET:-300}

# lg_apiserver_now — the apiserver's current time as RFC 3339, second resolution.
lg_apiserver_now() {
    local ts
    ts=$(kubectl create configmap cozy-leak-guard-clock --namespace default \
        --dry-run=server --output 'jsonpath={.metadata.creationTimestamp}') || return 1
    [ -n "$ts" ] || { echo "leak-guard: the apiserver returned no creationTimestamp" >&2; return 1; }
    printf '%s\n' "$ts"
}

# lg_pods — every pod in the cluster as JSON. A failed read is an error, never
# an empty list: an empty list would read as a clean suite.
lg_pods() {
    kubectl get pods --all-namespaces --output json
}

# lg_baseline — the UIDs of every pod now, as a JSON array.
lg_baseline() {
    local pods
    pods=$(lg_pods) || return 1
    jq -c '[.items[].metadata.uid]' <<<"$pods"
}

# lg_tls_secrets prints every kubernetes.io/tls Secret in the cluster as JSON,
# cut to the metadata the check reads. cert-manager creates every Secret it issues into
# with that type, and selecting on it keeps the read from carrying every stored
# Helm release revision in the cluster with it. The cut is made in the pipe, so the
# keys these Secrets hold never reach a shell variable, nor the temporary file
# bash can back a here-string with. A failed read is an error, as for pods.
lg_tls_secrets() {
    (
        set -o pipefail
        kubectl get secrets --all-namespaces --field-selector type=kubernetes.io/tls --output json \
            | jq --compact-output '{items: [.items[] | {kind: "Secret", metadata: (.metadata | {
                namespace, name, creationTimestamp, deletionTimestamp, ownerReferences,
                annotations: ((.annotations // {}) | with_entries(select(.key == "cert-manager.io/certificate-name")))
            })}]}'
    )
}

# lg_resource APIVERSION KIND — the kubectl resource argument for an owner.
lg_resource() {
    case $1 in
        */*) printf '%s.%s.%s\n' "$2" "${1#*/}" "${1%%/*}" ;;
        *) printf '%s\n' "$2" ;;
    esac
}

# lg_root NAMESPACE OBJECT_JSON — prints "<creationTimestamp> <Kind>/<ns>/<name>"
# of the root of OBJECT's ownerReferences chain, with a note when the walk
# stopped early. The controller reference is followed when there is one, the
# first reference otherwise. An owner the apiserver reports NotFound ends the
# walk there; any other failed read is an error, because treating it as a
# missing owner would charge a platform pod whose lookup merely timed out.
#
# The owner is named as Kind.version.group, which kubectl resolves by kind:
# cli-runtime's Builder.mappingFor (staging/src/k8s.io/cli-runtime/pkg/resource/
# builder.go, Kubernetes v1.33.0) falls back from a resource name to
# schema.ParseKindArg and RESTMapping when no resource matches.
lg_root() {
    local ns=$1 obj=$2 depth=0 note="" ref api kind name next errf
    local baseline_roots=${LG_BASELINE_ROOT_UIDS:-[]}
    while :; do
        if [ "$baseline_roots" != '[]' ] && jq --exit-status --arg uid "$(jq --raw-output '.metadata.uid // empty' <<<"$obj")" 'index($uid) != null' <<<"$baseline_roots" >/dev/null; then
            note=" (upgrade-platform-baseline)"
            break
        fi
        ref=$(jq -r '[.metadata.ownerReferences[]?] | ((map(select(.controller == true)) + .)[0]) // empty
            | "\(.apiVersion) \(.kind) \(.name)"' <<<"$obj")
        [ -n "$ref" ] || break
        if [ "$depth" -ge "$LG_DEPTH_CAP" ]; then
            note=" (depth-cap)"
            break
        fi
        read -r api kind name <<<"$ref"
        errf=$(mktemp)
        if ! next=$(kubectl get "$(lg_resource "$api" "$kind")" --namespace "$ns" "$name" --output json 2>"$errf"); then
            if grep -q '(NotFound)' "$errf"; then
                rm -f "$errf"
                note=" (owner $kind/$name missing)"
                break
            fi
            echo "leak-guard: could not read owner $kind/$name in $ns: $(cat "$errf")" >&2
            rm -f "$errf"
            return 1
        fi
        rm -f "$errf"
        obj=$next
        depth=$((depth + 1))
    done
    jq -r --arg note "$note" \
        '"\(.metadata.creationTimestamp) \(.kind)/\(.metadata.namespace // "-")/\(.metadata.name)\($note)"' <<<"$obj"
}

# lg_leaks START BASELINE_JSON — prints one line per pod charged to the suite
# that started at START. Returns 1 when the pod list or an owner cannot be read.
lg_leaks() {
    local start=$1 baseline=$2 pods cands pod ns root root_ts
    pods=$(lg_pods) || { echo "leak-guard: could not list pods" >&2; return 1; }
    # Filtered into a variable rather than piped into the loop, so a pod list
    # jq cannot parse is an error here instead of an empty loop that reads as
    # a clean suite.
    cands=$(jq -c --argjson base "$baseline" '
        ($base | map({(.): true}) | add // {}) as $seen
        | .items[]
        | select(.status.phase != "Succeeded" and .status.phase != "Failed")
        | select($seen[.metadata.uid] | not)' <<<"$pods") || {
        echo "leak-guard: the pod list could not be parsed" >&2
        return 1
    }
    while IFS= read -r pod; do
        [ -n "$pod" ] || continue
        ns=$(jq -r '.metadata.namespace' <<<"$pod")
        root=$(lg_root "$ns" "$pod") || return 1
        case "$root" in *' (upgrade-platform-baseline)') continue ;; esac
        root_ts=${root%% *}
        [[ ! "$root_ts" < "$start" ]] || continue
        jq -r --arg root "${root#* }" --arg rts "$root_ts" \
            '"  \(.metadata.namespace)/\(.metadata.name) phase=\(.status.phase) deleting=\(.metadata.deletionTimestamp // "no") root=\($root) rootCreated=\($rts) instance=\(.metadata.labels["app.kubernetes.io/instance"] // "-")"' <<<"$pod"
    done <<<"$cands"
}

# lg_secret_leaks START prints one line per cert-manager Secret charged to the
# suite that started at START. Returns 1 when the Secret list or a link of a
# chain cannot be read.
lg_secret_leaks() {
    local start=$1 secrets cands secret ns root root_ts
    secrets=$(lg_tls_secrets) || { echo "leak-guard: could not list Secrets" >&2; return 1; }
    cands=$(jq --compact-output --arg start "$start" '
        .items[]
        | select((.metadata.annotations["cert-manager.io/certificate-name"] // "") != "")
        | select(.metadata.creationTimestamp >= $start)
        | if (.metadata.ownerReferences // []) == [] then
            .metadata.ownerReferences = [{apiVersion: "cert-manager.io/v1", kind: "Certificate",
                name: .metadata.annotations["cert-manager.io/certificate-name"]}]
          else . end' <<<"$secrets") || {
        echo "leak-guard: the Secret list could not be parsed" >&2
        return 1
    }
    while IFS= read -r secret; do
        [ -n "$secret" ] || continue
        ns=$(jq --raw-output '.metadata.namespace' <<<"$secret")
        root=$(lg_root "$ns" "$secret") || return 1
        case "$root" in *' (upgrade-platform-baseline)') continue ;; esac
        root_ts=${root%% *}
        [[ ! "$root_ts" < "$start" ]] || continue
        jq --raw-output --arg root "${root#* }" --arg rts "$root_ts" \
            '"  secret/\(.metadata.namespace)/\(.metadata.name) certificate=\(.metadata.annotations["cert-manager.io/certificate-name"]) deleting=\(.metadata.deletionTimestamp // "no") root=\($root) rootCreated=\($rts)"' <<<"$secret"
    done <<<"$cands"
}

# lg_all_leaks START BASELINE_JSON prints the pods, then the Secrets, charged to
# the suite that started at START. Returns 1 when either cannot be read.
lg_all_leaks() {
    local pods secrets
    pods=$(lg_leaks "$1" "$2") || return 1
    secrets=$(lg_secret_leaks "$1") || return 1
    [ -z "$pods" ] || printf '%s\n' "$pods"
    [ -z "$secrets" ] || printf '%s\n' "$secrets"
}

# lg_allowlisted SUITE ALLOWLIST — prints the issue ref when SUITE is listed.
lg_allowlisted() {
    awk -v s="$1" '$1 !~ /^#/ && $1 == s { print $2; exit }' "$2"
}

# lg_suite_has_test ROOT SUITE — true when ROOT/SUITE is a directory in or
# below which Chainsaw would find a Test: a chainsaw-test.yaml, a
# chainsaw-test.yml, or a numbered step file such as 01-install.yaml. This is
# the rule hack/select-e2e.sh enumerates the suites with (the find and sed that
# build all_apps there), spelled the same way on purpose: a layout one side
# accepts and the other refuses would run a suite the selector never selects,
# or make a suite that runs impossible to allowlist. Change both together. A
# parked chainsaw-test.yaml.disabled matches none of the names. The type test
# is the selector's too: a step-file name counts unless it is a directory, and
# a chainsaw-test.y*ml counts whatever its type, so Chainsaw reports a
# directory by that name instead of this validation stopping the run first.
lg_suite_has_test() {
    local root=$1 suite=$2 path
    [ -d "$root/$suite" ] || return 1
    while IFS= read -r path; do
        case ${path##*/} in
            chainsaw-test.yaml|chainsaw-test.yml) return 0 ;;
        esac
        [[ ${path##*/} =~ ^[0-9]+-[^/]*\.ya?ml$ ]] && return 0
    done < <(find "$root/$suite" -mindepth 1 \( ! -type d -o -name chainsaw-test.yaml -o -name chainsaw-test.yml \) \( -name chainsaw-test.yaml -o -name chainsaw-test.yml -o -name '[0-9]*-*.yaml' -o -name '[0-9]*-*.yml' \) 2>/dev/null)
    return 1
}

# lg_allowlist_validate ALLOWLIST ROOT — every entry must name an existing suite
# directory under ROOT and carry an issue ref, so a renamed or removed suite
# cannot keep an exemption nobody reads. A suite directory is one Chainsaw
# would find a Test in, whatever its layout (lg_suite_has_test).
lg_allowlist_validate() {
    local list=$1 root=$2 bad=0 suite ref rest
    # `|| [ -n "$suite" ]` keeps a last line with no newline, which `read`
    # drops and lg_allowlisted's awk does not: without it that entry would
    # exempt its suite without ever being validated.
    while read -r suite ref rest || [ -n "$suite" ]; do
        case $suite in ''|'#'*) continue ;; esac
        if [ -z "$ref" ] || [ -n "$rest" ]; then
            echo "leak-guard: allowlist line for '$suite' must be '<suite-dir> <issue-ref>'" >&2
            bad=1
        fi
        if ! lg_suite_has_test "$root" "$suite"; then
            echo "leak-guard: allowlist names '$suite', which is not a suite directory under $root (no chainsaw-test.yaml, chainsaw-test.yml or numbered step file in or below it)" >&2
            bad=1
        fi
    done <"$list"
    return "$bad"
}

# lg_print_leaks SUITE KIND STATE DETAIL LINES prints the annotation and the
# marker line for one kind of leftover, then the leftovers. Pods and Secrets keep
# separate titles and markers, so a log search for LEAKED-PODS finds only pods.
lg_print_leaks() {
    local suite=$1 kind=$2 state=$3 detail=$4 lines=$5 title marker noun count
    [ -n "$lines" ] || return 0
    case $kind in
        pods) title=leaked-pods marker=LEAKED-PODS noun=pods ;;
        secrets) title=leaked-secrets marker=LEAKED-SECRETS noun="cert-manager Secrets" ;;
    esac
    count=$(grep --count . <<<"$lines")
    case $state in
        allowlisted)
            echo "::warning title=$title (allowlisted $detail)::suite=$suite count=$count, exempt by hack/e2e-chainsaw/_lib/leak-allowlist.txt"
            echo "$marker suite=$suite count=$count allowlisted=$detail"
            ;;
        inconclusive)
            # The error goes last and quoted, since it carries spaces.
            echo "::warning title=$title (inconclusive)::suite=$suite count=$count stopped waiting on a failed read: $detail"
            echo "$marker suite=$suite count=$count inconclusive=\"$detail\""
            ;;
        checked-once)
            echo "::warning title=$title (suite already failed)::suite=$suite count=$count $noun of this failed suite were present right after its cleanup; checked once, without the ${LG_BUDGET}s wait"
            echo "$marker suite=$suite checked-once=chainsaw-failed count=$count"
            ;;
        leaked)
            echo "::error title=$title::suite=$suite count=$count $noun created by this suite outlived its cleanup by more than ${LG_BUDGET}s"
            echo "$marker suite=$suite budget=${LG_BUDGET}s count=$count"
            ;;
    esac
    printf '%s\n' "$lines"
}

# lg_check_suite SUITE START BASELINE_JSON CHAINSAW_RC ALLOWLIST
#
# Returns 1 when SUITE leaked and is not allowlisted, and 2 when the first
# reading after the suite could not be taken. That one fails loudly rather than
# going inconclusive: without it nothing about the suite was checked at all,
# whereas a read failing later in the wait follows a reading that did succeed.
# A suite whose chainsaw run failed is checked once without the wait and its
# leftovers are reported as a warning: it is red already, and its cleanup may be
# what failed.
lg_check_suite() {
    local suite=$1 start=$2 baseline=$3 crc=$4 allow=$5 ref leaks relist t0 deadline remaining line target kind out began werr="" timedout=0
    ref=$(lg_allowlisted "$suite" "$allow")
    t0=$(date +%s)
    deadline=$((t0 + LG_BUDGET))
    leaks=$(lg_all_leaks "$start" "$baseline") || {
        echo "::error title=leak-guard::suite=$suite the leak check could not read the cluster"
        return 2
    }
    # One wait per pod or Secret inside what is left of the budget, then a fresh
    # list. One that is already gone returns at once: kubectl's delete condition
    # reports done on NotFound, and a wait that runs out while watching reports
    # wait.ErrWaitTimeout, "timed out waiting for the condition"
    # (staging/src/k8s.io/kubectl/pkg/cmd/wait/delete.go and
    # staging/src/k8s.io/apimachinery/pkg/util/wait/error.go, Kubernetes
    # v1.33.0). That text is not the only way a timeout ends: RunWait puts the
    # whole --timeout on one context (wait.go, ContextWithOptionalTimeout), and
    # only the watch in IsDeleted maps its expiry to ErrWaitTimeout. If the
    # deadline passes during the resource lookup or the initial GET, which is
    # likeliest when little of the budget is left, kubectl reports the client's
    # "context deadline exceeded" instead. So a wait that fails after running
    # for its whole --timeout counts as a timeout whatever it printed; one that
    # fails sooner is an error. --timeout=0 would mean "check once, do not
    # wait" and fail with "condition not met", which is why a spent budget is
    # caught before calling kubectl rather than passed to it.
    # Three outcomes, nothing retried:
    #   - a timeout or a spent budget: what it waited on outlived the budget, and
    #     the last good list is the verdict, including when the re-list after it
    #     fails;
    #   - any other failure of a wait or of the re-list, before the budget is
    #     spent and before any timeout: the apiserver or the connection rather
    #     than what it waited on, so waiting stops and the result is
    #     inconclusive, because charging a leak on it would make the guard a
    #     source of the flaky reds it exists to attribute;
    #   - a failed first reading after the suite is handled above: unchecked,
    #     and the suite fails.
    if [ -n "$leaks" ] && [ -z "$ref" ] && [ "$crc" -eq 0 ]; then
        while [ -n "$leaks" ] && [ "$timedout" -eq 0 ] && [ -z "$werr" ]; do
            while IFS= read -r line; do
                target=${line#  }
                target=${target%% *}
                case $target in
                    secret/*) kind=secret target=${target#secret/} ;;
                    *) kind=pod ;;
                esac
                remaining=$((deadline - $(date +%s)))
                if [ "$remaining" -le 0 ]; then
                    timedout=1
                    break
                fi
                began=$(date +%s)
                if out=$(kubectl wait --for=delete "$kind/${target#*/}" --namespace "${target%%/*}" \
                    --timeout="${remaining}s" 2>&1); then
                    continue
                fi
                if grep -q 'timed out waiting for the condition' <<<"$out" \
                    || [ $(($(date +%s) - began)) -ge "$remaining" ]; then
                    timedout=1
                else
                    # kubectl prints warnings ahead of the error on the same
                    # streams; the error is the last line that is not one.
                    werr=$(grep -v '^Warning:' <<<"$out" | tail -n 1)
                    [ -n "$werr" ] || werr="kubectl wait failed without a message"
                fi
                break
            done <<<"$leaks"
            [ -z "$werr" ] || break
            if relist=$(lg_all_leaks "$start" "$baseline"); then
                leaks=$relist
            elif [ "$timedout" -eq 0 ]; then
                werr="the re-list after the waits failed because a pod or Secret list or an owner could not be read"
            fi
        done
    fi
    if [ -z "$leaks" ]; then
        echo "leak-guard: suite=$suite clear after $(($(date +%s) - t0))s"
        return 0
    fi
    local state detail="" rc=0
    if [ -n "$ref" ]; then
        state=allowlisted detail=$ref
    elif [ -n "$werr" ]; then
        # Waiting stopped on a failed read, so whether these would have gone
        # inside the budget is unknown. Report it, do not charge it.
        state=inconclusive detail=$werr
    elif [ "$crc" -ne 0 ]; then
        # Checked once with no wait, so these may still be tearing down; the
        # suite is red on its own failure and this adds evidence, not a verdict.
        state=checked-once
    else
        state=leaked rc=1
    fi
    lg_print_leaks "$suite" pods "$state" "$detail" "$(grep --invert-match '^  secret/' <<<"$leaks")"
    lg_print_leaks "$suite" secrets "$state" "$detail" "$(grep '^  secret/' <<<"$leaks")"
    return "$rc"
}

# lg_merge_reports DIR SUITE... — one JUnit document from the per-suite reports
# in DIR, in the shape chainsaw writes for a single run: a <testsuites> root
# carrying the summed counts, one <testsuite> per suite directory. A suite with
# no report of its own (chainsaw exited before writing one) and a suite that
# leaked each get a failed test case, so the report says what the job log says.
lg_merge_reports() {
    local dir=$1 suite key
    local -a files=()
    shift
    for suite in "$@"; do
        key=${suite//\//_}
        if [ ! -f "$dir/$key.xml" ]; then
            lg_synthetic_suite "$suite" "$suite" "chainsaw wrote no report for this suite" >"$dir/$key.xml"
        fi
        files+=("$dir/$key.xml")
        if [ -f "$dir/$key.unchecked" ]; then
            local reason="the leak guard could not read the cluster after this suite; see the leak-guard annotation for suite=$suite in the job log"
            [ ! -s "$dir/$key.unchecked" ] || reason=$(cat "$dir/$key.unchecked")
            lg_synthetic_suite "$suite" leak-guard "$reason" >"$dir/$key.unchecked.xml"
            files+=("$dir/$key.unchecked.xml")
        fi
        if [ -f "$dir/$key.leaked" ]; then
            lg_synthetic_suite "$suite" leak-guard \
                "the leak guard failed this suite. See the leaked-pods or leaked-secrets lines for suite=$suite in the job log" >"$dir/$key.leaked.xml"
            files+=("$dir/$key.leaked.xml")
        fi
    done
    [ "${#files[@]}" -gt 0 ] || files=(/dev/null)
    # The root line is read for its counts and replaced by one summed root;
    # everything between it and the closing tag is carried through verbatim.
    awk '
        function attr(s, k) {
            if (match(s, " " k "=\"[^\"]*\"")) return substr(s, RSTART + length(k) + 3, RLENGTH - length(k) - 4)
            return 0
        }
        FNR == 1 {
            tests += attr($0, "tests"); errors += attr($0, "errors"); failures += attr($0, "failures")
            skipped += attr($0, "skipped"); time += attr($0, "time")
            next
        }
        /^<\/testsuites>$/ { next }
        { body = body $0 "\n" }
        END {
            printf "<testsuites name=\"chainsaw-report\" time=\"%.6f\"", time
            if (tests) printf " tests=\"%d\"", tests
            if (errors) printf " errors=\"%d\"", errors
            if (failures) printf " failures=\"%d\"", failures
            if (skipped) printf " skipped=\"%d\"", skipped
            printf ">\n%s</testsuites>\n", body
        }' "${files[@]}"
}

# lg_synthetic_suite SUITE CASE MESSAGE — a one-case failed report in chainsaw's shape.
lg_synthetic_suite() {
    printf '<testsuites name="chainsaw-report" time="0" tests="1" failures="1">\n'
    printf '  <testsuite name="%s" tests="1" failures="1" errors="0" id="0" time="">\n' "$1"
    printf '    <testcase name="%s" classname="" time="">\n' "$2"
    printf '      <failure message="%s"></failure>\n' "$3"
    printf '    </testcase>\n'
    printf '  </testsuite>\n'
    printf '</testsuites>\n'
}
