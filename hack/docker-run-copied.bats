#!/usr/bin/env bats
# docker_run_copied from hack/test_helper.bash: the docker-backed unit tests
# hand their files to a container through it rather than through bind mounts,
# so they pass wherever the daemon runs, including a VM or another machine that
# does not share this host's paths.

load test_helper

ALPINE=$(sed -n 's/^FROM \(alpine:[^ ]*\).*$/\1/p' \
  "$PWD/packages/core/platform/images/migrations/Dockerfile" | head -1)

drc_prep() {
  docker info >/dev/null 2>&1 || {
    echo "docker is required to run $ALPINE" >&2
    return 1
  }
  work=$(mktemp -d)
  mkdir "$work/rw" "$work/ro"
  echo keep > "$work/rw/kept"
  echo drop > "$work/rw/dropped"
  echo orig > "$work/ro/file"
  return 0
}

# drc_spy GLOB: log every docker command line to $work/calls and fail those
# that match GLOB; the empty GLOB matches none of them.
drc_spy() {
  drc_fail=$1
  docker() {
    printf '%s\n' "$*" >> "$work/calls"
    case "$*" in
      $drc_fail) [ -z "$drc_fail" ] || return 1 ;;
    esac
    command docker "$@"
  }
  return 0
}

drc_gone() {
  [ -z "$(docker ps --all --quiet --filter "name=^$1\$")" ]
}

@test "a writable copy comes back as the container left it, a read-only one does not" {
  drc_prep
  mkdir "$work/tmp"
  rc=0
  (
    export TMPDIR="$work/tmp"
    docker_run_copied "$work/rw:/rw" "$work/ro:/etc/deep/ro:ro" -- \
      --network none --user "$(id -u):$(id -g)" "$ALPINE" \
      sh -c 'cat /etc/deep/ro/file > /rw/seen; rm /rw/dropped; echo changed > /etc/deep/ro/file
             mkdir -p /rw/sub/deeper && echo nested > /rw/sub/deeper/file
             echo appended >> /rw/kept; exit 3'
  ) || rc=$?
  [ "$rc" -eq 3 ]
  [ -z "$(ls -A "$work/tmp")" ]
  [ "$(cat "$work/rw/seen")" = orig ]
  [ "$(cat "$work/rw/sub/deeper/file")" = nested ]
  [ "$(cat "$work/rw/kept")" = "$(printf 'keep\nappended')" ]
  [ ! -e "$work/rw/dropped" ]
  [ "$(cat "$work/ro/file")" = orig ]
  rm -rf "$work"
}

# Suites send the container's output into the very directory they copy, as in
# `run_migration 57 > "$WORK/out"`; copying back must not replace that file.
@test "a file the host writes into a writable copy during the run is kept" {
  drc_prep
  docker_run_copied "$work/rw:/rw" -- \
    --network none --user "$(id -u):$(id -g)" "$ALPINE" \
    sh -c 'echo from-the-container; echo new > /rw/new' > "$work/rw/out"
  [ "$(cat "$work/rw/out")" = from-the-container ]
  [ "$(cat "$work/rw/new")" = new ]
  [ "$(cat "$work/rw/kept")" = keep ]
  rm -rf "$work"
}

# A PID 1 without a TERM handler outlives timeout's TERM, so the files must
# come out of a container the helper has stopped; the logged order shows it did.
@test "a single file is copied to its path, and a timeout kills the container before copying back" {
  drc_prep
  printf '%s\n' '#!/bin/sh' 'echo started > /rw/started' 'sleep 30' > "$work/script.sh"
  chmod +x "$work/script.sh"
  name="docker-run-copied-timeout-$$"
  drc_spy ''
  rc=0
  docker_run_copied --timeout 3 "$work/script.sh:/usr/local/bin/script.sh:ro" "$work/rw:/rw" -- \
    --name "$name" --network none --user "$(id -u):$(id -g)" "$ALPINE" /usr/local/bin/script.sh || rc=$?
  unset -f docker
  [ "$rc" -eq 124 ]
  [ "$(cat "$work/rw/started")" = started ]
  killed_at=$(grep -n '^kill ' "$work/calls" | cut -d: -f1)
  copied_back_at=$(grep -n '^cp ' "$work/calls" | tail -n 1 | cut -d: -f1)
  [ -n "$killed_at" ]
  [ "$killed_at" -lt "$copied_back_at" ]
  drc_gone "$name"
  rm -rf "$work"
}

@test "a timeout whose kill fails copies nothing back and still removes the container" {
  drc_prep
  name="docker-run-copied-killfail-$$"
  drc_spy 'kill *'
  rc=0
  docker_run_copied --timeout 3 "$work/rw:/rw" -- --name "$name" --network none "$ALPINE" sleep 30 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 124 ]
  grep -q '^kill ' "$work/calls"
  if grep -q '^cp [^ ]*:/rw ' "$work/calls"; then echo "FAIL: copied back from a container the kill did not stop" >&2; false; fi
  drc_gone "$name"
  rm -rf "$work"
}

@test "a timeout whose kill and inspect both fail copies nothing back" {
  drc_prep
  name="docker-run-copied-inspectfail-$$"
  docker() {
    printf '%s\n' "$*" >> "$work/calls"
    case "$1" in kill | inspect) return 1 ;; esac
    command docker "$@"
  }
  rc=0
  docker_run_copied --timeout 2 "$work/rw:/rw" -- --name "$name" --network none "$ALPINE" sleep 30 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 124 ]
  grep -q '^inspect ' "$work/calls"
  if grep -q '^cp [^ ]*:/rw ' "$work/calls"; then echo "FAIL: copied back from a container not known to be stopped" >&2; false; fi
  drc_gone "$name"
  rm -rf "$work"
}

# A timeout on PATH that only exits 124 leaves the container created, never
# started: the kill fails on it, and it has not stopped either.
@test "a timeout that fires before the container starts copies nothing back" {
  drc_prep
  mkdir "$work/bin"
  printf '%s\n' '#!/bin/sh' 'exit 124' > "$work/bin/timeout"
  chmod +x "$work/bin/timeout"
  name="docker-run-copied-notstarted-$$"
  drc_spy ''
  rc=0
  PATH="$work/bin:$PATH" docker_run_copied --timeout 30 "$work/rw:/rw" -- --name "$name" --network none "$ALPINE" true 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 124 ]
  grep -q '^kill ' "$work/calls"
  if grep -q '^cp [^ ]*:/rw ' "$work/calls"; then echo "FAIL: copied back from a container that never ran" >&2; false; fi
  drc_gone "$name"
  rm -rf "$work"
}

# timeout passes on the status of what it runs, so a container that exits 124
# by itself looks like a timeout, and the kill then fails on a stopped one.
@test "a container that exits 124 by itself under --timeout still has its files copied back" {
  drc_prep
  name="docker-run-copied-own124-$$"
  rc=0
  docker_run_copied --timeout 30 "$work/rw:/rw" -- --name "$name" --network none --user "$(id -u):$(id -g)" "$ALPINE" \
    sh -c 'echo out > /rw/out; exit 124' || rc=$?
  [ "$rc" -eq 124 ]
  [ "$(cat "$work/rw/out")" = out ]
  drc_gone "$name"
  rm -rf "$work"
}

@test "a destination under a dot directory is copied, and no copies at all is a plain run" {
  drc_prep
  docker_run_copied "$work/rw:/.dot/rw" -- \
    --network none --user "$(id -u):$(id -g)" "$ALPINE" sh -c 'cat /.dot/rw/kept > /.dot/rw/seen'
  [ "$(cat "$work/rw/seen")" = keep ]
  [ "$(docker_run_copied -- --network none "$ALPINE" echo plain)" = plain ]
  rm -rf "$work"
}

@test "copies without the -- separator are refused before docker runs" {
  rc=0
  out=$(docker_run_copied "/tmp:/x" 2>&1) || rc=$?
  [ "$rc" -eq 2 ]
  printf '%s\n' "$out" | grep -Fq 'must end with --'
}

@test "options with nothing after them are usage errors, not unbound variables" {
  for args in "" --detach "--timeout 5"; do
    rc=0
    out=$(docker_run_copied $args 2>&1) || rc=$?
    [ "$rc" -eq 2 ]
    printf '%s\n' "$out" | grep -Fq 'must end with --'
  done
  rc=0
  out=$(docker_run_copied --timeout 2>&1) || rc=$?
  [ "$rc" -eq 2 ]
  printf '%s\n' "$out" | grep -Fq -- '--timeout needs SECONDS'
}

# Only directories are copied back; a writable single file would have no such
# path, so it is refused rather than silently left as it was.
@test "a writable single-file copy is refused before docker runs" {
  work=$(mktemp -d)
  : > "$work/file"
  drc_spy ''
  rc=0
  out=$(docker_run_copied "$work/file:/file" -- "$ALPINE" true 2>&1) || rc=$?
  unset -f docker
  [ "$rc" -eq 2 ]
  printf '%s\n' "$out" | grep -Fq 'a writable SRC must be a directory'
  [ ! -e "$work/calls" ]
  rm -rf "$work"
}

@test "a relative DST is refused before anything is staged or docker runs" {
  work=$(mktemp -d)
  mkdir "$work/rw" "$work/tmp"
  drc_spy ''
  rc=0
  out=$(TMPDIR="$work/tmp" docker_run_copied "$work/rw:rw" -- "$ALPINE" true 2>&1) || rc=$?
  unset -f docker
  [ "$rc" -eq 2 ]
  printf '%s\n' "$out" | grep -Fq 'DST must be an absolute path'
  [ ! -e "$work/calls" ]
  [ -z "$(ls -A "$work/tmp")" ]
  rm -rf "$work"
}

@test "a source that cannot be staged fails the run before docker is called" {
  drc_prep
  drc_spy ''
  rc=0
  docker_run_copied "$work/missing:/missing:ro" -- "$ALPINE" true 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 1 ]
  [ ! -e "$work/calls" ]
  rm -rf "$work"
}

@test "a failed create or copy-in fails the run and leaves no container" {
  drc_prep
  name="docker-run-copied-copyin-$$"
  drc_spy 'create *'
  rc=0
  docker_run_copied "$work/ro:/ro:ro" -- --name "$name" "$ALPINE" true 2>/dev/null || rc=$?
  [ "$rc" -eq 1 ]
  grep -q '^create ' "$work/calls"
  if grep -q '^cp ' "$work/calls"; then echo "FAIL: copied into a container create did not make" >&2; false; fi

  drc_spy 'cp --archive *'
  rc=0
  docker_run_copied "$work/ro:/ro:ro" -- --name "$name" "$ALPINE" true 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 1 ]
  grep -q '^cp --archive ' "$work/calls"
  if grep -q '^start ' "$work/calls"; then echo "FAIL: started a container whose copies failed" >&2; false; fi
  drc_gone "$name"
  rm -rf "$work"
}

@test "--detach prints the ID of a running container holding its copies, and a failed start removes it" {
  drc_prep
  name="docker-run-copied-detach-$$"
  id=$(docker_run_copied --detach "$work/ro:/ro:ro" -- --name "$name" --network none "$ALPINE" sleep 30)
  [ "$(docker inspect --format '{{.Id}} {{.State.Running}}' "$name")" = "$id true" ]
  [ "$(docker exec "$name" cat /ro/file)" = orig ]
  docker rm --force "$name" >/dev/null

  drc_spy 'start *'
  rc=0
  docker_run_copied --detach "$work/ro:/ro:ro" -- --name "$name" "$ALPINE" sleep 30 >/dev/null 2>&1 || rc=$?
  unset -f docker
  [ "$rc" -eq 1 ]
  grep -q '^start ' "$work/calls"
  drc_gone "$name"
  rm -rf "$work"
}

@test "a copy-back that fails turns a successful run into a failure" {
  drc_prep
  drc_spy 'cp *:/rw *'
  rc=0
  docker_run_copied "$work/rw:/rw" -- --network none "$ALPINE" true 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 1 ]
  grep -q '^cp [^ ]*:/rw ' "$work/calls"
  rm -rf "$work"
}

# drc_lose_tmpdir: log docker command lines to $work/calls as drc_spy does, and
# point TMPDIR at a missing directory once the container has started, so that
# only the copy-back's staging directory cannot be made.
drc_lose_tmpdir() {
  docker() {
    printf '%s\n' "$*" >> "$work/calls"
    [ "$1" != start ] || TMPDIR="$work/gone"
    command docker "$@"
  }
  return 0
}

@test "a copy-back with no staging directory keeps the run's failure status" {
  drc_prep
  mkdir "$work/tmp"
  drc_lose_tmpdir
  rc=0
  TMPDIR="$work/tmp" docker_run_copied "$work/rw:/rw" -- --network none "$ALPINE" sh -c 'exit 3' 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 3 ]
  grep -q '^start ' "$work/calls"
  if grep -q '^cp [^ ]*:/rw ' "$work/calls"; then echo "FAIL: copied back with no staging directory" >&2; false; fi
  [ -z "$(ls -A "$work/tmp")" ]
  rm -rf "$work"
}

@test "a copy-back with no staging directory fails a run that succeeded" {
  drc_prep
  mkdir "$work/tmp"
  drc_lose_tmpdir
  rc=0
  TMPDIR="$work/tmp" docker_run_copied "$work/rw:/rw" -- --network none "$ALPINE" true 2>/dev/null || rc=$?
  unset -f docker
  [ "$rc" -eq 1 ]
  grep -q '^start ' "$work/calls"
  if grep -q '^cp [^ ]*:/rw ' "$work/calls"; then echo "FAIL: copied back with no staging directory" >&2; false; fi
  [ -z "$(ls -A "$work/tmp")" ]
  rm -rf "$work"
}

# docker run --rm left nothing behind when a run was killed; the helper's own
# cleanup must hold to that. set -m puts the run in a process group of its own,
# which is what a TERM to a test run reaches. dash, unlike bash, skips an EXIT
# trap on a TERM it does not trap, and image-smoke.bats runs the helper under
# cozytest.sh, whose /bin/sh is dash on CI, so the run goes through both.
drc_term() {
  sh=$1
  drc_prep
  mkdir "$work/tmp"
  name="docker-run-copied-term-$sh-$$"
  set -m
  TMPDIR="$work/tmp" DRC_NAME="$name" DRC_WORK="$work" DRC_IMAGE="$ALPINE" "$sh" -c '
    . hack/test_helper.bash
    docker_run_copied "$DRC_WORK/rw:/rw" -- --name "$DRC_NAME" --network none "$DRC_IMAGE" sleep 5
  ' >/dev/null 2>&1 3>&- &
  pid=$!
  set +m
  i=0
  until [ -n "$(docker ps --quiet --filter "name=^$name\$")" ]; do
    i=$((i + 1))
    if [ "$i" -gt 100 ]; then echo "FAIL: $sh: the container never started" >&2; false; fi
    sleep 0.2
  done
  kill -TERM -- "-$pid"
  wait "$pid" || :
  i=0
  until drc_gone "$name" && [ -z "$(ls -A "$work/tmp")" ]; do
    i=$((i + 1))
    if [ "$i" -gt 100 ]; then echo "FAIL: $sh: the container or the copies survived the TERM" >&2; false; fi
    sleep 0.2
  done
  rm -rf "$work"
}

@test "a TERM to the run under bash still removes the container and the copies" {
  drc_term bash
}

@test "a TERM to the run under dash still removes the container and the copies" {
  command -v dash >/dev/null 2>&1 || skip "dash is not on PATH"
  drc_term dash
}
