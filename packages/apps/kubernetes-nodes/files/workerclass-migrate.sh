# Moves this pool onto a WorkerClass after the class-aware chart has rendered
# it: the class whose spec the chart recorded on the MachineDeployment, talos
# when that spec is the platform class's, otherwise legacy-<digest of the
# spec>, created if missing. One write conditional on the resourceVersion read
# names the class and removes the OS keys; nothing else changes, so the next
# render keeps the pool's templates. A pool that cannot move now keeps its
# templates, and its hook runs again on each upgrade of its release while it
# has no class, so the script exits 0 whatever it finds: a failing hook would
# fail the pool's own Helm action. The recorded spec is data and never passes
# through the shell.
#
# Reads NS, HELMRELEASE, MACHINEDEPLOYMENT, OS_SETTINGS_FILE,
# REQUEST_TIMEOUT_SECONDS, WAIT_SECONDS and DEADLINE_SECONDS.
set -u

# A call through this function ends within REQUEST_TIMEOUT_SECONDS, so an API
# server that stops answering leaves the pool with a reason instead of running
# into the Job's deadline, which would fail the pool's Helm action. timeout
# bounds it from outside, as kubectl given its own request timeout in a pod
# calls localhost:8080 (hack/check-hook-request-timeout.bats).
kubectl() { timeout "$REQUEST_TIMEOUT_SECONDS" kubectl "$@"; }

# fetch [--wait] ARGS: reads with kubectl ARGS and prints what it read, or why
# it could not. A failure that may pass, as while an API server stalls for a few
# seconds, is tried again after a pause until the hook has spent WAIT_SECONDS
# since it started; with --wait every failure is. The API server's refusals of
# the request itself fail at once otherwise, told by the line kubectl starts its
# error with, since another error can quote one; any other error counts as one
# that may pass: a broken connection has no fixed wording, the refusals do.
started="$(date +%s)"

# DEADLINE_SECONDS is how long the script may run before the Job's deadline
# kills it, which would fail the pool's Helm action. It stops before a write or
# another try of a read when less time is left than the longest stretch it runs
# without looking at the clock: eight calls, through pick, the write, its
# read-back and check, and ten seconds for the pause before the next write and
# its own work.
margin=$((8 * REQUEST_TIMEOUT_SECONDS + 10))
near() { [ $((started + DEADLINE_SECONDS - $(date +%s))) -lt "$1" ]; }

fetch() {
  wait=false
  [ "$1" != --wait ] || { wait=true; shift; }
  until out="$(kubectl "$@" 2>"$HOME/fetch-error")"; do
    status=$?
    cat "$HOME/fetch-error" >&2
    if [ "$status" != 1 ]; then
      reason="the call did not finish within ${REQUEST_TIMEOUT_SECONDS}s"
    else
      reason="$(grep . "$HOME/fetch-error" | tail -n 1)"
      if ! $wait && printf '%s\n' "$reason" | grep -q -E "^(Error from server \((NotFound|Forbidden|Unauthorized|Invalid|BadRequest)\)|error: You must be logged in to the server|error: the server doesn't have a resource type)"; then
        printf '%s\n' "$reason"
        return 1
      fi
    fi
    if [ $(($(date +%s) - started)) -ge "$WAIT_SECONDS" ]; then
      printf '%s, and the wait of %ss ran out\n' "$reason" "$WAIT_SECONDS"
      return 1
    fi
    if near $((5 + REQUEST_TIMEOUT_SECONDS + margin)); then
      printf "%s, and the Job's deadline is near\n" "$reason"
      return 1
    fi
    sleep 5
  done
  printf '%s\n' "$out"
}

stay() {
  echo "pool ${NS}/${HELMRELEASE} stays without a WorkerClass: $*"
  exit 0
}

field() { printf '%s' "$hr" | jq --raw-output "$1"; }

# One form of the OS keys for the chart's toJson and kubectl's JSON: keys
# sorted, a key that is null dropped, as the chart reads it as unset, and
# numbers rewritten by arithmetic, since jq keeps a literal such as 1.0 as is.
# A null below the top level stays: osImage.builtin: null selects an image.
canonical() {
  jq --sort-keys --compact-output 'with_entries(select(.value != null)) | walk(if type == "number" then . + 0 else . end)'
}
rendered="$(canonical < "$OS_SETTINGS_FILE")" || stay "the OS settings the chart passed cannot be read"

# Reads the pool's HelmRelease and MachineDeployment and stays on each check
# that needs no class.
check() {
  hr="$(fetch -n "$NS" get helmreleases.helm.toolkit.fluxcd.io "$HELMRELEASE" -o json)" || stay "its HelmRelease cannot be read: $hr"
  # A parent HelmRelease writes this one back on its next reconcile.
  [ -z "$(field '.metadata.labels["helm.toolkit.fluxcd.io/name"] // empty')" ] || stay "another HelmRelease renders it"
  # Another writer, a GitOps tool for one, would put the OS keys back and drop
  # the class on its next sync, which runs this hook again.
  [ "$(field '.metadata.labels["apps.cozystack.io/application.kind"] // empty')" = KubernetesNodes ] || stay "the application API does not write it"
  [ -z "$(field '.metadata.annotations["workerclasses.cozystack.io/migration-hold"] // empty')" ] || stay "it carries the migration hold"
  [ -z "$(field '.spec.values.workerClassName // empty')" ] || stay "it has a class"

  refs="$(field '[.spec.valuesFrom[]? | select(.kind != "Secret" or .name != "cozystack-values" or (.targetPath // "") != "" or (.valuesKey // "values.yaml") != "values.yaml")] | length')"
  [ "$refs" = 0 ] || stay "values reach it from a valuesFrom reference other than the cozystack-values Secret"
  if [ "$(field '[.spec.valuesFrom[]?] | length')" != 0 ]; then
    values="$(fetch -n "$NS" get secret cozystack-values -o jsonpath='{.data.values\.yaml}')" || stay "the cozystack-values Secret cannot be read: $values"
    [ -n "$values" ] || stay "the cozystack-values Secret has no values.yaml"
    os="$(printf '%s' "$values" | base64 -d | yq --output-format=json '[.talos, .kernelModules, .osImage, .proxmox.templateTags] | map(select(. != null)) | length')" || stay "the cozystack-values Secret cannot be parsed"
    [ "$os" = 0 ] || stay "the cozystack-values Secret carries an OS setting"
  fi
  # With no OS key from valuesFrom, the render read the four keys from
  # spec.values, and the recorded spec is the class of what it read there; a
  # pool whose keys changed since would get the class of its old keys.
  stored="$(field '.spec.values | {talos, kernelModules, osImage, "proxmox.templateTags": (.proxmox.templateTags? // null)}' | canonical)"
  [ "$stored" = "$rendered" ] || stay "its OS settings changed after the render"

  md="$(fetch -n "$NS" get machinedeployments.cluster.x-k8s.io "$MACHINEDEPLOYMENT" -o json)" || stay "its MachineDeployment cannot be read: $md"
  held="$(printf '%s' "$md" | jq --raw-output '.metadata.annotations as $a | .spec.template.spec |
    [($a["workerclasses.cozystack.io/bootstrap-template"] // "") != .bootstrap.configRef.name,
     ($a["workerclasses.cozystack.io/infrastructure-template"] // "") != .infrastructureRef.name] | any')"
  [ "$held" = false ] || stay "its MachineDeployment references other templates than the chart renders now"
  spec="$(printf '%s' "$md" | jq --compact-output --sort-keys '.metadata.annotations["workerclasses.cozystack.io/class-spec"] // empty | fromjson')" \
    || stay "the class spec its MachineDeployment records cannot be parsed"
  [ -n "$spec" ] || stay "its MachineDeployment records no class spec"
}

# Sets class to the WorkerClass with the recorded spec, creating a missing
# legacy- class.
pick() {
  if [ "$(printf '%s' "$talos" | jq --compact-output --sort-keys '.spec')" = "$spec" ]; then
    class=talos
    return
  fi
  class="legacy-$(printf '%s' "$spec" | sha256sum | cut -c1-40)"
  if ! live="$(fetch get workerclasses.cozystack.io "$class" --ignore-not-found -o json)"; then
    stay "the WorkerClass $class cannot be read: $live"
  fi
  if [ -z "$live" ]; then
    printf '%s' "$spec" | jq --arg name "$class" '{apiVersion: "cozystack.io/v1alpha1", kind: "WorkerClass", metadata: {name: $name}, spec: .}' \
      | kubectl create -f - >/dev/null || true
    live="$(fetch get workerclasses.cozystack.io "$class" --ignore-not-found -o json)" || stay "the WorkerClass $class cannot be read: $live"
    [ -n "$live" ] || stay "the WorkerClass $class cannot be created"
  fi
  [ "$(printf '%s' "$live" | jq --compact-output --sort-keys '.spec')" = "$spec" ] \
    || stay "the WorkerClass $class has another spec than the one its MachineDeployment records"
}

check

# Nothing orders a pool's upgrade after the worker classes package, so the
# WorkerClass API, the ClusterRole this Job is bound to and the class talos may
# all come after the Job starts; until they do, the read of talos fails, a
# refused one included, and fetch --wait tries it again. It comes after the checks
# above, so a pool they skip does not wait. The wait is bounded because it holds
# a worker of the pool's helm-controller shard: where the package is not
# installed, the hook of every pool that gets this far does so until the bound
# on each upgrade.
talos="$(fetch --wait get workerclasses.cozystack.io talos -o json)" || stay "the WorkerClass talos cannot be read: $talos"

# A JSON patch whose test fails gets a 422 Invalid with the generic "the server
# rejected our request", naming neither the test nor the path, and an admission
# policy's refusal gets the same code and reason by default, so a failed write
# is taken for a conflict only when the HelmRelease's resourceVersion has moved
# since it was read. Writers of its metadata alone, the shard operator during
# an upgrade among them, cause such conflicts, so the Job reads the pool again,
# makes every check again and retries a few times.
attempt=1
while :; do
  ! near "$margin" || stay "the Job's deadline is too near for a write"
  pick
  patch="$(printf '%s' "$hr" | jq --compact-output --arg class "$class" '
    [{op: "test", path: "/metadata/resourceVersion", value: .metadata.resourceVersion},
     {op: "add", path: "/spec/values/workerClassName", value: $class}] +
    [.spec.values | to_entries[] | select(.key == "talos" or .key == "kernelModules" or .key == "osImage") | {op: "remove", path: "/spec/values/\(.key)"}] +
    (if (.spec.values.proxmox | type) == "object" and (.spec.values.proxmox | has("templateTags")) then [{op: "remove", path: "/spec/values/proxmox/templateTags"}] else [] end)')"
  refusal="$(kubectl -n "$NS" patch helmreleases.helm.toolkit.fluxcd.io "$HELMRELEASE" --type=json --patch "$patch" 2>&1 >/dev/null)"
  wrote=$?
  if [ "$wrote" = 0 ]; then
    echo "pool ${NS}/${HELMRELEASE} moved onto the WorkerClass $class"
    exit 0
  fi
  after="$(fetch -n "$NS" get helmreleases.helm.toolkit.fluxcd.io "$HELMRELEASE" -o json)" || after=""
  moved="$(printf '%s' "$after" | jq --raw-output --arg rv "$(field '.metadata.resourceVersion')" '.metadata.resourceVersion != $rv')"
  # kubectl exits 1 on an error it reports, a conflict or a refusal among them.
  # Any other status, timeout's among them, is a call that did not finish: the
  # write may have landed, or land yet while the resourceVersion it tests holds.
  if [ "$wrote" != 1 ]; then
    if [ "$(printf '%s' "$after" | jq --raw-output '.spec.values.workerClassName // empty')" = "$class" ]; then
      echo "pool ${NS}/${HELMRELEASE} moved onto the WorkerClass $class, though its write did not finish"
      exit 0
    fi
    if [ "$moved" != true ]; then
      echo "whether pool ${NS}/${HELMRELEASE} moves onto the WorkerClass $class is unknown: its write did not finish"
      exit 0
    fi
  fi
  [ -n "$after" ] || stay "its HelmRelease cannot be read"
  [ "$moved" = true ] || stay "the write was refused: $refusal"
  [ "$attempt" -lt 5 ] || stay "its HelmRelease kept changing while it was read"
  echo "pool ${NS}/${HELMRELEASE} changed while it was read; reading it again"
  sleep "$attempt"
  attempt=$((attempt + 1))
  check
done
