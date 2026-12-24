#!/usr/bin/env bats

load test_helper

@test "GPU release watch skips stale Ready, fails fast on unreadable history or a failed release and requires the retry strategy" {
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'case "$*" in *"range .status.history"*) if [ "$GPU_HR_ERROR" = true ]; then exit 1; fi; jq --raw-output "(.items // [.])[] | .status.history[]?.status // empty" "$GPU_HR_HISTORY" ;; *) cat "$GPU_HR_EVENT" ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    good='{"metadata":{"generation":1},"spec":{"install":{"strategy":{"name":"RetryOnFailure"}}},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"True"}],"history":[{"status":"deployed"}]}}'
    for state in ready superseded pending initial-list stalled failed upgrade-failed transient-failed stale-unreadable stale history-failed history-uninstalled missing-history empty-history object-history missing-status null-status empty-status null-reason missing-strategy wrong-strategy read-error malformed; do
        event="$good"
        read_error=false
        case "$state" in
            superseded) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history += [{status: "superseded"}]') ;;
            pending) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Ready", status: "False", reason: "Progressing"}] | .status.history = []') ;;
            initial-list) event='{"items":[]}' ;;
            stale) event=$(printf '%s\n' "$good" | jq --compact-output '.status.observedGeneration = 0') ;;
            stale-unreadable) event=$(printf '%s\n' "$good" | jq --compact-output '.status.observedGeneration = 0 | del(.status.history)') ;;
            history-*) event=$(printf '%s\n' "$good" | jq --compact-output --arg state "${state#history-}" '.status.history = [{status: $state}]') ;;
            stalled) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Stalled", status: "True", message: "broken chart"}]') ;;
            failed) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Ready", status: "False", reason: "InstallFailed", message: "broken chart"}]') ;;
            upgrade-failed) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Ready", status: "False", reason: "UpgradeFailed", message: "broken chart"}]') ;;
            transient-failed) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Ready", status: "False", reason: "ArtifactFailed", message: "source not reachable"}] | .status.history = []') ;;
            missing-history) event=$(printf '%s\n' "$good" | jq --compact-output 'del(.status.history)') ;;
            null-reason) event=$(printf '%s\n' "$good" | jq --compact-output '.status.conditions = [{type: "Ready", status: "False"}]') ;;
            empty-history) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history = []') ;;
            object-history) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history = {snapshot: {status: "deployed"}}') ;;
            missing-status) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history = [{}]') ;;
            null-status) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history = [{status: null}]') ;;
            empty-status) event=$(printf '%s\n' "$good" | jq --compact-output '.status.history = [{status: ""}]') ;;
            missing-strategy) event=$(printf '%s\n' "$good" | jq --compact-output 'del(.spec.install.strategy)') ;;
            wrong-strategy) event=$(printf '%s\n' "$good" | jq --compact-output '.spec.install.strategy.name = "RemediateOnFailure"') ;;
            read-error) read_error=true ;;
            malformed) event='{' ;;
        esac
        printf '%s\n' "$event" > "$tmp/event"
        case "$state" in
            pending|initial-list|stalled|failed|upgrade-failed|transient-failed|*-history|missing-status|null-status|empty-status|stale-unreadable|null-reason) printf '%s\n' "$good" >> "$tmp/event" ;;
        esac
        cp "$tmp/event" "$tmp/history"
        if [ "$state" = malformed ]; then
            printf '%s\n' "$good" > "$tmp/history"
        fi
        if PATH="$tmp:$PATH" GPU_HR_EVENT="$tmp/event" GPU_HR_HISTORY="$tmp/history" GPU_HR_ERROR="$read_error" KUBECONFIG=/dev/null bash hack/e2e-chainsaw/gpuclass/wait-release.sh test release 20 2> "$tmp/stderr"; then
            case "$state" in ready|superseded|pending|initial-list|transient-failed|stale-unreadable|null-reason) ;; *) echo "FAIL: $state was accepted"; false ;; esac
        else
            case "$state" in ready|superseded|pending|initial-list|transient-failed|stale-unreadable|null-reason) echo "FAIL: $state was refused"; false ;; esac
        fi
        case "$state" in
            read-error) grep --quiet 'cannot read the history of HelmRelease test/release' "$tmp/stderr" || { echo "FAIL: read-error was refused for another reason: $(cat "$tmp/stderr")"; false; } ;;
            malformed)
                if grep --quiet 'cannot read the history' "$tmp/stderr"; then echo "FAIL: the malformed event stopped at the history read: $(cat "$tmp/stderr")"; false; fi
                grep --quiet 'parse error' "$tmp/stderr" || { echo "FAIL: the malformed event did not reach the parser: $(cat "$tmp/stderr")"; false; }
                ;;
        esac
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/event"
    unlink "$tmp/history"
    unlink "$tmp/stderr"
    rmdir "$tmp"
}

@test "GPU suite cleanup keeps the fake-GPU label while it cannot read a node's capacity" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    content=$(yq --unwrapScalar '.spec.steps[].cleanup[]?.script.content // "" | select(contains("e2e.cozystack.io/fake-gpu-"))' "$suite/chainsaw-test.yaml")
    [ -n "$content" ]
    printf '%s\n' '#!/bin/bash' 'printf "%s\n" "$*" >> "$GPU_CALLS"' 'case " $* " in *" get nodes "*) printf node-a ;; *" get node node-a "*) if [ "$GPU_CAPACITY" = error ]; then exit 1; fi; printf "%s" "$GPU_CAPACITY" ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    for capacity in 2 error; do
        : > "$tmp/calls"
        if (cd "$suite" && PATH="$tmp:$PATH" GPU_CALLS="$tmp/calls" GPU_CAPACITY="$capacity" KUBECONFIG=/dev/null sh -c "$content"); then
            [ "$capacity" = 2 ]
            grep --quiet -- '--subresource=status' "$tmp/calls"
            grep --quiet -- 'e2e.cozystack.io/fake-gpu-' "$tmp/calls"
        else
            [ "$capacity" = error ]
            if grep --quiet -- 'e2e.cozystack.io/fake-gpu-' "$tmp/calls"; then
                echo "FAIL: the label went while the capacity may remain" >&2
                false
            fi
        fi
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/calls"
    rmdir "$tmp"
}

@test "GPU disk placement intersects every PV affinity term with ready nodes" {
    nodes='{"items":[{"metadata":{"name":"node-a","labels":{"topology.example.com/zone":"a"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},{"metadata":{"name":"node-b","labels":{"topology.example.com/zone":"b"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
    volumes='[{"spec":{"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"topology.example.com/zone","operator":"In","values":["b"]}]}]}}}}]'
    output=$(printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$volumes" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)
    [ "$output" = node-b ]
    incompatible=$(printf '%s\n' "$volumes" | jq '. + [{spec: {nodeAffinity: {required: {nodeSelectorTerms: [{matchFields: [{key: "metadata.name", operator: "In", values: ["node-a"]}]}]}}}}]')
    if printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$incompatible" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq; then
        echo "FAIL: disks on incompatible nodes were accepted" >&2
        false
    fi
}

@test "GPU disk placement refuses unschedulable or unready nodes" {
    [ -s hack/e2e-chainsaw/gpuclass/disk-node.jq ]
    for state in cordoned unready noschedule noexecute; do
        case "$state" in
            cordoned) spec='{"unschedulable":true}'; ready=True ;;
            unready) spec='{}'; ready=False ;;
            noschedule) spec='{"taints":[{"key":"node-role.kubernetes.io/control-plane","effect":"NoSchedule"}]}'; ready=True ;;
            noexecute) spec='{"taints":[{"key":"example.com/drain","effect":"NoExecute"}]}'; ready=True ;;
        esac
        node=$(jq --null-input --argjson spec "$spec" --arg ready "$ready" '{items: [{metadata: {name: "node-a"}, spec: $spec, status: {conditions: [{type: "Ready", status: $ready}]}}]}')
        if printf '%s\n' "$node" | jq --exit-status --raw-output --argjson volumes '[{}]' --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq; then
            echo "FAIL: an unusable GPU node was selected" >&2
            false
        fi
    done
}

@test "GPU disk placement keeps a node with only a PreferNoSchedule taint" {
    node='{"items":[{"metadata":{"name":"node-a"},"spec":{"taints":[{"key":"example.com/soft","effect":"PreferNoSchedule"}]},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
    [ "$(printf '%s\n' "$node" | jq --exit-status --raw-output --argjson volumes '[{}]' --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-a ]
}

@test "GPU disk placement evaluates PV selector operators and OR terms" {
    node='{"items":[{"metadata":{"name":"node-a","labels":{"size":"4"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
    for operator in In NotIn Exists DoesNotExist Gt Lt; do
        case "$operator" in
            In) yes=4; no=5; key=size ;;
            NotIn) yes=5; no=4; key=size ;;
            Exists) yes=4; no=4; key=size ;;
            DoesNotExist) yes=4; no=4; key=missing ;;
            Gt) yes=3; no=4; key=size ;;
            Lt) yes=5; no=4; key=size ;;
        esac
        volumes=$(jq --null-input --arg op "$operator" --arg key "$key" --arg value "$yes" '[{spec: {nodeAffinity: {required: {nodeSelectorTerms: [{matchExpressions: [{key: $key, operator: $op, values: [$value]}]}]}}}}]')
        [ "$(printf '%s\n' "$node" | jq --exit-status --raw-output --argjson volumes "$volumes" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-a ]
        case "$operator" in
            Exists) bad=$(printf '%s\n' "$volumes" | jq '.[0].spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].key = "missing"') ;;
            DoesNotExist) bad=$(printf '%s\n' "$volumes" | jq '.[0].spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].key = "size"') ;;
            *) bad=$(printf '%s\n' "$volumes" | jq --arg value "$no" '.[0].spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values = [$value]') ;;
        esac
        if printf '%s\n' "$node" | jq --exit-status --raw-output --argjson volumes "$bad" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq; then
            echo "FAIL: $operator mismatch was accepted" >&2
            false
        fi
        either=$(jq --null-input --argjson yes "$volumes" --argjson no "$bad" '$yes | .[0].spec.nodeAffinity.required.nodeSelectorTerms += $no[0].spec.nodeAffinity.required.nodeSelectorTerms')
        [ "$(printf '%s\n' "$node" | jq --exit-status --raw-output --argjson volumes "$either" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-a ]
    done
}

@test "GPU disk placement requires every expression and field within a term" {
    nodes='{"items":[{"metadata":{"name":"node-a","labels":{"zone":"a"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},{"metadata":{"name":"node-b","labels":{"zone":"b","gpu":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
    volumes='[{"spec":{"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"zone","operator":"In","values":["a","b"]},{"key":"gpu","operator":"Exists"}]}]}}}}]'
    [ "$(printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$volumes" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-b ]
    fields=$(printf '%s\n' "$volumes" | jq '.[0].spec.nodeAffinity.required.nodeSelectorTerms[0] = {matchFields: [{key: "metadata.name", operator: "In", values: ["node-a"]}, {key: "metadata.name", operator: "NotIn", values: ["node-a"]}]}')
    if printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$fields" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq; then
        echo "FAIL: conflicting PV matchFields were accepted" >&2
        false
    fi
}

@test "GPU disk placement skips nonnumeric labels in numeric comparisons" {
    nodes='{"items":[{"metadata":{"name":"node-a","labels":{"size":"large"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},{"metadata":{"name":"node-b","labels":{"size":"4"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
    volumes='[{"spec":{"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"size","operator":"Gt","values":["3"]}]}]}}}}]'
    [ "$(printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$volumes" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-b ]
}

@test "GPU disk numeric affinity uses exact signed int64 comparisons" {
    while IFS='|' read -r operator threshold rejected accepted; do
        nodes=$(jq --null-input --arg rejected "$rejected" --arg accepted "$accepted" '[[$rejected, "node-a"], [$accepted, "node-b"]] | map({metadata: {name: .[1], labels: {size: .[0]}}, status: {conditions: [{type: "Ready", status: "True"}]}}) | {items: .} | if $rejected == "<missing>" then del(.items[0].metadata.labels.size) else . end')
        volumes=$(jq --null-input --arg op "$operator" --arg threshold "$threshold" '[{spec: {nodeAffinity: {required: {nodeSelectorTerms: [{matchExpressions: [{key: "size", operator: $op, values: [$threshold]}]}]}}}}]')
        [ "$(printf '%s\n' "$nodes" | jq --exit-status --raw-output --argjson volumes "$volumes" --from-file hack/e2e-chainsaw/gpuclass/disk-node.jq)" = node-b ]
    done <<'CASES'
Gt|3|4.5|4
Lt|3|2.5|2
Gt|3|4e1|4
Gt|3|0x10|4
Gt|3|4_0|4
Gt|3|9223372036854775808|4
Lt|0|-9223372036854775809|-1
Gt|9007199254740992|9007199254740992|9007199254740993
Gt|9223372036854775806|9223372036854775806|9223372036854775807
Lt|9223372036854775807|9223372036854775807|9223372036854775806
Gt|0003|0003|0004
Gt|-2|-3|-1
Lt|-2|-1|-3
Gt|0|-0|1
Gt|-9223372036854775808|-9223372036854775808|-9223372036854775807
Lt|-9223372036854775807|-9223372036854775807|-9223372036854775808
Gt|+3|+3|+4
Gt|3|<missing>|4
Lt|0|-0|-1
Gt|3|0003|0004
Gt|0003|3|4
Gt|3|+3|+4
CASES
}

@test "GPU suite guards VM install and upgrade retry histories" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" --namespace tenant-test-gpu get helmrelease vm-instance-gpu "*) jq --raw-output ".status.history[]?.status // empty" "$GPU_HR_EVENT" ;; *" --namespace tenant-test-gpu get helmreleases --field-selector metadata.name=vm-instance-gpu --watch "*) cat "$GPU_HR_EVENT" ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    for step in stopped-vm-counts-its-gpus run-strategy-upgrade-settles; do
        count=$(STEP="$step" yq '[.spec.steps[] | select(.name == strenv(STEP)) | .try[].script.content // "" | select(contains("wait-release.sh"))] | length' "$suite/chainsaw-test.yaml")
        [ "$count" = 1 ]
        content=$(STEP="$step" yq --unwrapScalar '.spec.steps[] | select(.name == strenv(STEP)) | .try[].script.content // "" | select(contains("wait-release.sh"))' "$suite/chainsaw-test.yaml")
        for state in ready failed; do
            jq --null-input --compact-output --arg state "$state" '{metadata: {generation: 1}, spec: {install: {strategy: {name: "RetryOnFailure"}}}, status: {observedGeneration: 1, conditions: [{type: "Ready", status: "True"}], history: [{status: (if $state == "failed" then "failed" else "deployed" end)}]}}' > "$tmp/event"
            if (cd "$suite" && PATH="$tmp:$PATH" GPU_HR_EVENT="$tmp/event" KUBECONFIG=/dev/null sh -c "$content"); then
                [ "$state" = ready ]
            else
                [ "$state" = failed ]
            fi
        done
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/event"
    rmdir "$tmp"
}

@test "GPU suite takes the launcher's own Workload before reading its GPU units" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    content=$(yq --unwrapScalar '.spec.steps[] | select(.name == "launcher-workload-reports-the-gpu-units") | .try[].script.content // "" | select(contains("get workloads"))' "$suite/chainsaw-test.yaml")
    [ -n "$content" ]
    usage='[{"className":"e2e-fake","classUID":"class-fake","count":1,"resourceName":"nvidia.com/E2E_FAKE_GPU"},{"className":"e2e-shared","classUID":"class-shared","count":1,"resourceName":"nvidia.com/E2E_FAKE_GPU"}]'
    jq --null-input --arg usage "$usage" '{items: [{metadata: {uid: "launcher", annotations: {"cozystack.io/gpu-usage": $usage}, ownerReferences: [{kind: "VirtualMachineInstance", uid: "vmi"}]}, status: {phase: "Running"}}]}' > "$tmp/pods"
    jq --null-input --arg usage "$usage" '{metadata: {uid: "vmi", annotations: {"cozystack.io/gpu-usage": $usage}}}' > "$tmp/vmi"
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" get pods "*) cat "$GPU_FIXTURES/pods" ;; *" get configmap "*) printf launcher ;; *" get vmi "*) cat "$GPU_FIXTURES/vmi" ;; *" get gpuclass e2e-fake "*) printf class-fake ;; *" get gpuclass e2e-shared "*) printf class-shared ;; *" get workloads "*) cat "$GPU_FIXTURES/workloads" ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    gpu='{"e2e-fake.gpuclass.cozystack.io/devices": "1", "e2e-shared.gpuclass.cozystack.io/devices": "1"}'
    for layout in whole split; do
        jq --null-input --arg layout "$layout" --argjson usage "$usage" --argjson gpu "$gpu" '
          {metadata: {ownerReferences: [{kind: "Pod", uid: "launcher"}]}, status: {resources: $gpu, gpuUsage: $usage}} as $w |
          {items: (if $layout == "whole" then [$w] else [$w, {metadata: {ownerReferences: [{kind: "Pod", uid: "launcher"}]}, status: {resources: {cpu: "1"}}}] end)}' > "$tmp/workloads"
        if (cd "$suite" && PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" KUBECONFIG=/dev/null sh -c "$content"); then
            [ "$layout" = whole ]
        else
            [ "$layout" = split ]
        fi
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/pods"
    unlink "$tmp/vmi"
    unlink "$tmp/workloads"
    rmdir "$tmp"
}

@test "GPU suite takes the launcher's own Workload when it checks a recreated class" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    content=$(yq --unwrapScalar '.spec.steps[].try[].script.content // "" | select(contains("admitted_uid=") and contains("get workloads"))' "$suite/chainsaw-test.yaml")
    [ -n "$content" ]
    usage='[{"className":"e2e-fake","classUID":"class-admitted","count":1,"resourceName":"nvidia.com/E2E_FAKE_GPU"}]'
    jq --null-input '{items: [{metadata: {uid: "launcher", annotations: {}, ownerReferences: [{kind: "VirtualMachineInstance", uid: "vmi"}]}, status: {phase: "Running"}}]}' > "$tmp/pods"
    jq --null-input --arg usage "$usage" '{metadata: {uid: "vmi", annotations: {"cozystack.io/gpu-usage": $usage}}}' > "$tmp/vmi"
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" get pods "*) cat "$GPU_FIXTURES/pods" ;; *" get configmap "*) printf launcher ;; *" get vmi "*) cat "$GPU_FIXTURES/vmi" ;; *" get gpuclass e2e-fake "*) printf class-recreated ;; *" get workloads "*) cat "$GPU_FIXTURES/workloads" ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    for layout in whole split; do
        jq --null-input --arg layout "$layout" --argjson usage "$usage" '
          {metadata: {ownerReferences: [{kind: "Pod", uid: "launcher"}]}, status: {resources: {"e2e-fake.gpuclass.cozystack.io/devices": "1"}, gpuUsage: $usage}} as $w |
          {items: (if $layout == "whole" then [$w] else [$w, {metadata: {ownerReferences: [{kind: "Pod", uid: "launcher"}]}, status: {resources: {cpu: "123m"}}}] end)}' > "$tmp/workloads"
        if (cd "$suite" && PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" KUBECONFIG=/dev/null sh -c "$content"); then
            [ "$layout" = whole ]
        else
            [ "$layout" = split ]
        fi
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/pods"
    unlink "$tmp/vmi"
    unlink "$tmp/workloads"
    rmdir "$tmp"
}

@test "GPU suite launcher check reports what it observed and never a cause" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" get pods "*) [ "$GPU_FAIL" = pods ] && exit 1; cat "$GPU_FIXTURES/pods" ;; *" get configmap "*) [ "$GPU_FAIL" = configmap ] && exit 1; printf "%s" "$GPU_RECORDED" ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    running='{metadata: {uid: "launcher"}, status: {phase: "Running"}}'
    for state in same unknown-phase replaced failed succeeded deleting compute-terminated unrecorded read-error pods-error; do
        recorded=launcher
        fail=none
        case "$state" in
            same|unrecorded|read-error|pods-error) jq --null-input "{items: [$running]}" > "$tmp/pods" ;;
            unknown-phase) jq --null-input '{items: [{metadata: {uid: "launcher"}, status: {phase: "Unknown"}}]}' > "$tmp/pods" ;;
            replaced) jq --null-input '{items: [{metadata: {uid: "second"}, status: {phase: "Running"}}]}' > "$tmp/pods" ;;
            failed) jq --null-input '{items: [{metadata: {uid: "launcher"}, status: {phase: "Failed"}}]}' > "$tmp/pods" ;;
            succeeded) jq --null-input '{items: [{metadata: {uid: "launcher"}, status: {phase: "Succeeded"}}]}' > "$tmp/pods" ;;
            deleting) jq --null-input '{items: [{metadata: {uid: "launcher", deletionTimestamp: "2026-01-01T00:00:00Z"}, status: {phase: "Running"}}]}' > "$tmp/pods" ;;
            compute-terminated) jq --null-input '{items: [{metadata: {uid: "launcher"}, status: {phase: "Running", containerStatuses: [{name: "guest-console-log", state: {running: {}}}, {name: "compute", state: {terminated: {reason: "Error", exitCode: 2, message: "boom"}}}]}}]}' > "$tmp/pods" ;;
        esac
        case "$state" in
            unrecorded) recorded="" ;;
            read-error) fail=configmap ;;
            pods-error) fail=pods ;;
        esac
        if PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" GPU_RECORDED="$recorded" GPU_FAIL="$fail" KUBECONFIG=/dev/null bash "$suite/launcher.sh" check > "$tmp/stdout" 2> "$tmp/stderr"; then
            case "$state" in same|unknown-phase|compute-terminated) ;; *) echo "FAIL: $state was accepted"; false ;; esac
            jq --exit-status '.metadata.uid == "launcher"' "$tmp/stdout"
        else
            case "$state" in same|unknown-phase|compute-terminated) echo "FAIL: $state was refused: $(cat "$tmp/stderr")"; false ;; esac
            case "$state" in
                unrecorded) want='no launcher was recorded yet' ;;
                read-error) want='cannot read the recorded launcher: kubectl get configmap first-launcher failed with exit status 1(;|$)' ;;
                pods-error) want='cannot read the virt-launcher pods of tenant-test-gpu: failed with exit status 1(;|$)' ;;
                *) want="the recorded launcher launcher is gone" ;;
            esac
            grep --quiet --extended-regexp -- "$want" "$tmp/stderr" || { echo "FAIL: $state did not report '$want': $(cat "$tmp/stderr")"; false; }
        fi
        if grep --quiet -e 'qemu' -e 'deadline' -e 'timeout' "$tmp/stderr"; then echo "FAIL: $state reported a cause: $(cat "$tmp/stderr")"; false; fi
        if ! PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" GPU_RECORDED="$recorded" GPU_FAIL="$fail" KUBECONFIG=/dev/null bash "$suite/launcher.sh" diagnose 2> "$tmp/stderr"; then
            echo "FAIL: diagnose failed for $state" >&2
            false
        fi
        case "$state" in
            same|unknown-phase|compute-terminated) want='the recorded launcher launcher is not gone' ;;
            *) want='FAIL:' ;;
        esac
        grep --quiet --extended-regexp -- "$want" "$tmp/stderr" || { echo "FAIL: diagnose for $state did not report '$want': $(cat "$tmp/stderr")"; false; }
        case "$state" in
            same) want='recorded launcher: launcher' ;;
            unknown-phase) want='uid=launcher phase=Unknown deletionTimestamp=none' ;;
            replaced) want='uid=second phase=Running deletionTimestamp=none compute=unreported' ;;
            failed) want='uid=launcher phase=Failed' ;;
            succeeded) want='uid=launcher phase=Succeeded' ;;
            deleting) want='deletionTimestamp=2026-01-01T00:00:00Z' ;;
            compute-terminated) want='compute=terminated reason=Error exitCode=2 message=boom' ;;
            unrecorded) want='recorded launcher: none' ;;
            *) want='' ;;
        esac
        grep --quiet --extended-regexp -- "$want" "$tmp/stderr" || { echo "FAIL: diagnose for $state did not observe '$want': $(cat "$tmp/stderr")"; false; }
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/pods"
    unlink "$tmp/stdout"
    unlink "$tmp/stderr"
    rmdir "$tmp"
}

@test "GPU suite launcher reads are bounded by their own timeout" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'sleep 5' 'printf "%s" launcher' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    if PATH="$tmp:$PATH" LAUNCHER_READ_BUDGET=1 KUBECONFIG=/dev/null bash "$suite/launcher.sh" check 2> "$tmp/stderr"; then
        echo "FAIL: a read that outlived its budget was accepted" >&2
        false
    fi
    grep --quiet --extended-regexp 'cannot read the recorded launcher: kubectl get configmap first-launcher failed with exit status 124(;|$)' "$tmp/stderr" || { echo "FAIL: the slow read was not reported with the budget exit status: $(cat "$tmp/stderr")"; false; }
    PATH="$tmp:$PATH" LAUNCHER_READ_BUDGET=1 KUBECONFIG=/dev/null bash "$suite/launcher.sh" diagnose 2> "$tmp/stderr"
    grep --quiet 'recorded launcher: unreadable' "$tmp/stderr" || { echo "FAIL: the killed read was not reported unreadable: $(cat "$tmp/stderr")"; false; }
    grep --quiet --extended-regexp 'cannot read the virt-launcher pods of tenant-test-gpu: failed with exit status 124(;|$)' "$tmp/stderr" || { echo "FAIL: the killed pods read did not carry the budget exit status: $(cat "$tmp/stderr")"; false; }
    grep --quiet 'current virt-launcher pods: unreadable' "$tmp/stderr" || { echo "FAIL: the killed pods read was not reported unreadable: $(cat "$tmp/stderr")"; false; }
    if PATH="$tmp:$PATH" LAUNCHER_READ_BUDGET=1 KUBECONFIG=/dev/null bash "$suite/launcher.sh" record 2> "$tmp/stderr"; then
        echo "FAIL: record accepted a read that outlived its budget" >&2
        false
    fi
    grep --quiet --extended-regexp 'cannot read the virt-launcher pods of tenant-test-gpu: failed with exit status 124(;|$)' "$tmp/stderr" || { echo "FAIL: record did not report the budget exit status: $(cat "$tmp/stderr")"; false; }
    unlink "$tmp/kubectl"
    unlink "$tmp/stderr"
    rmdir "$tmp"
}

@test "GPU suite launcher record stores exactly one launcher and refuses anything else" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" get pods "*) [ "$GPU_FAIL" = pods ] && exit 1; cat "$GPU_FIXTURES/pods" ;; *" create configmap "*) [ "$GPU_FAIL" = create ] && exit 1; printf "%s\n" "$*" > "$GPU_FIXTURES/created" ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    for state in one zero none two create-error pods-error; do
        fail=none
        rm -f "$tmp/created"
        case "$state" in
            one|create-error|pods-error) jq --null-input '{items: [{metadata: {uid: "launcher"}}, {metadata: {uid: "disk", annotations: {"kubevirt.io/ephemeral-provisioning": "true"}}}]}' > "$tmp/pods" ;;
            zero) jq --null-input '{items: [{metadata: {uid: "disk", annotations: {"kubevirt.io/ephemeral-provisioning": "true"}}}]}' > "$tmp/pods" ;;
            none) jq --null-input '{items: []}' > "$tmp/pods" ;;
            two) jq --null-input '{items: [{metadata: {uid: "launcher"}}, {metadata: {uid: "second"}}]}' > "$tmp/pods" ;;
        esac
        [ "$state" = create-error ] && fail=create
        [ "$state" = pods-error ] && fail=pods
        if PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" GPU_FAIL="$fail" KUBECONFIG=/dev/null bash "$suite/launcher.sh" record 2> "$tmp/stderr"; then
            [ "$state" = one ] || { echo "FAIL: record accepted $state"; false; }
            grep --quiet -- 'create configmap first-launcher --from-literal=uid=launcher' "$tmp/created"
        else
            [ "$state" != one ] || { echo "FAIL: record refused one launcher: $(cat "$tmp/stderr")"; false; }
            case "$state" in
                zero|none) want='expected exactly one virt-launcher pod to record, found 0' ;;
                two) want='expected exactly one virt-launcher pod to record, found 2' ;;
                create-error) want='cannot record the launcher' ;;
                pods-error) want='cannot read the virt-launcher pods of tenant-test-gpu: failed with exit status 1(;|$)' ;;
            esac
            grep --quiet --extended-regexp -- "$want" "$tmp/stderr" || { echo "FAIL: $state did not report '$want': $(cat "$tmp/stderr")"; false; }
            if [ "$state" != create-error ] && [ -e "$tmp/created" ]; then echo "FAIL: $state still recorded a launcher"; false; fi
        fi
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/pods"
    unlink "$tmp/stderr"
    rm -f "$tmp/created"
    rmdir "$tmp"
}

@test "GPU suite recreated-class step tells a class UID rewritten in place from a replaced launcher or VMI" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    tmp=$(mktemp --directory)
    content=$(yq --unwrapScalar '.spec.steps[].try[].script.content // "" | select(contains("admitted_uid=") and contains("get workloads"))' "$suite/chainsaw-test.yaml")
    [ -n "$content" ]
    usage='[{"className":"e2e-fake","classUID":"class-admitted","count":1,"resourceName":"nvidia.com/E2E_FAKE_GPU"}]'
    printf '%s\n' '#!/bin/bash' 'case " $* " in *" get pods "*) cat "$GPU_FIXTURES/pods" ;; *" get configmap "*) printf launcher ;; *" get vmi "*) cat "$GPU_FIXTURES/vmi" ;; *" get gpuclass e2e-fake "*) printf class-recreated ;; *) exit 1 ;; esac' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    for state in rewritten replaced foreign-vmi; do
        vmi_uid=vmi
        admitted=class-recreated
        case "$state" in
            replaced) jq --null-input '{items: [{metadata: {uid: "second", ownerReferences: [{kind: "VirtualMachineInstance", uid: "vmi"}]}, status: {phase: "Running"}}]}' > "$tmp/pods" ;;
            *) jq --null-input '{items: [{metadata: {uid: "launcher", ownerReferences: [{kind: "VirtualMachineInstance", uid: "vmi"}]}, status: {phase: "Running"}}]}' > "$tmp/pods" ;;
        esac
        [ "$state" = foreign-vmi ] && vmi_uid=other-vmi
        [ "$state" = foreign-vmi ] && admitted=class-admitted
        jq --null-input --arg uid "$vmi_uid" --arg usage "$(printf '%s' "$usage" | sed "s/class-admitted/$admitted/")" '{metadata: {uid: $uid, annotations: {"cozystack.io/gpu-usage": $usage}}}' > "$tmp/vmi"
        if (cd "$suite" && PATH="$tmp:$PATH" GPU_FIXTURES="$tmp" KUBECONFIG=/dev/null sh -c "$content" 2> "$tmp/stderr"); then
            echo "FAIL: $state was accepted" >&2
            false
        fi
        case "$state" in
            rewritten) want='now carries the recreated class UID class-recreated' ;;
            replaced) want='the recorded launcher launcher is gone' ;;
            foreign-vmi) want='the recorded launcher is not owned by VMI other-vmi' ;;
        esac
        grep --quiet --extended-regexp -- "$want" "$tmp/stderr" || { echo "FAIL: $state did not report '$want': $(cat "$tmp/stderr")"; false; }
        if [ "$state" != rewritten ] && grep --quiet 'now carries the recreated class UID' "$tmp/stderr"; then echo "FAIL: $state was reported as a rewrite: $(cat "$tmp/stderr")"; false; fi
    done
    unlink "$tmp/kubectl"
    unlink "$tmp/pods"
    unlink "$tmp/vmi"
    unlink "$tmp/stderr"
    rmdir "$tmp"
}

@test "GPU suite release wait names the release and the budget it missed" {
    tmp=$(mktemp --directory)
    printf '%s\n' '#!/bin/bash' 'sleep 30' > "$tmp/kubectl"
    chmod +x "$tmp/kubectl"
    if PATH="$tmp:$PATH" KUBECONFIG=/dev/null bash hack/e2e-chainsaw/gpuclass/wait-release.sh test release 1 2> "$tmp/stderr"; then
        echo "FAIL: a watch that never reports Ready was accepted" >&2
        false
    fi
    grep --quiet 'HelmRelease test/release was not Ready within its 1s budget' "$tmp/stderr" || { echo "FAIL: the timeout was not named: $(cat "$tmp/stderr")"; false; }
    unlink "$tmp/kubectl"
    unlink "$tmp/stderr"
    rmdir "$tmp"
}

@test "GPU suite launcher steps carry explicit timeouts that fit KubeVirt's qemu-timeout" {
    suite="$PWD/hack/e2e-chainsaw/gpuclass"
    total=0
    first=$(yq '.spec.steps[] | select(.name == "launcher-schedules-with-class-tolerations") | key' "$suite/chainsaw-test.yaml")
    last=$(yq '.spec.steps[] | select(.name == "recreated-class-does-not-rewrite-the-admitted-uid") | key' "$suite/chainsaw-test.yaml")
    [ "$first" -lt "$last" ]
    for t in $(FIRST=$first LAST=$last yq --unwrapScalar '.spec.steps | to_entries | .[] | select(.key >= env(FIRST) and .key <= env(LAST)) | .value.try[] | to_entries | .[0].value.timeout // "none"' "$suite/chainsaw-test.yaml"); do
        case "$t" in
            *m) n=$((${t%m} * 60)) ;;
            *s) n=${t%s} ;;
            *) echo "FAIL: an operation in the launcher window has no explicit timeout" >&2; false ;;
        esac
        total=$((total + n))
    done
    [ "$total" -gt 0 ]
    [ "$total" -lt 240 ]
}
