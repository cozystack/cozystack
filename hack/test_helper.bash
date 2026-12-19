# Bats supplies errexit but not nounset. Enable nounset in each test process
# without exporting shell options to production scripts launched by the tests.
# A file-local setup() must call strict_setup first; bats-strict-setup.bats
# audits that contract against the Makefile's discovered unit files.
strict_setup() {
  set -u
}

setup() {
  strict_setup
}

# Fixture repositories must not depend on who runs them: a global
# commit.gpgsign makes every fixture commit ask for a signing key.
export GIT_CONFIG_GLOBAL=/dev/null

# Only a successful matcher explicitly reporting no match passes; missing,
# non-regular or unreadable files and matcher errors fail closed.
assert_file_lacks_pattern() {
  local pattern="$1"
  local file="$2"
  local found

  if [ ! -f "${file}" ]; then
    printf 'expected %s to exist so it could be checked for: %s\n' "${file}" "${pattern}" >&2
    return 1
  fi
  # Validate even an empty file, and keep the match result separate from awk's
  # status: some implementations also use status 1 for evaluation errors.
  if ! found=$(awk -v pattern="${pattern}" '
    BEGIN { match("", pattern) }
    $0 ~ pattern { found = 1 }
    END { print found ? 1 : 0 }
  ' "${file}"); then
    printf 'awk could not evaluate pattern %s against %s\n' "${pattern}" "${file}" >&2
    return 1
  fi
  if [ "${found}" != 0 ]; then
    printf 'expected %s not to match: %s\n' "${file}" "${pattern}" >&2
    return 1
  fi
  return 0
}

# docker_run_copied [--detach] [--timeout SECONDS] SRC:DST[:ro]... -- ARG...
#
# `docker run ARG...` with each SRC copied to the absolute path DST rather than
# bind-mounted: a bind mount names a path on the daemon's side, and a daemon in
# a VM or on another machine that lacks it mounts an empty directory instead.
# ARG... is what `docker create` takes. docker cp --archive gives the copies
# the container's user: --user from ARG..., else the image's USER, and the host
# owner when neither names one; ancestors of DST the image already has take
# that owner and the mode mkdir -p gives under the umask. Unless :ro, SRC must
# be a directory, and the regular files the container added, changed or
# deleted under DST are applied to it once the container stops; the rest of
# SRC stays as the host has it, since a caller may be writing there meanwhile,
# as `> "$WORK/out"` does. :ro only skips that copy back: unlike a read-only
# mount, the copy stays writable inside the container. --detach prints the ID
# of the started container and copies nothing back. Otherwise the container is
# removed and its exit status returned: 124 when it outlived --timeout and was
# killed, and 1 when it succeeded but copying back failed. A failure before the
# container starts returns 1, a usage error 2, and an INT or a TERM 130 or 143.
docker_run_copied() {
  local detach= limit= copies=
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --detach) detach=1; shift ;;
      --timeout)
        if [ "$#" -lt 2 ]; then
          echo "docker_run_copied: --timeout needs SECONDS" >&2
          return 2
        fi
        limit=$2; shift 2 ;;
      *) break ;;
    esac
  done
  while [ "$#" -gt 0 ] && [ "$1" != -- ]; do
    case "${1#*:}" in
      /*) ;;
      *)
        echo "docker_run_copied: DST must be an absolute path: $1" >&2
        return 2
        ;;
    esac
    case "$1" in
      *:ro) ;;
      *)
        if [ ! -d "${1%%:*}" ]; then
          echo "docker_run_copied: a writable SRC must be a directory: ${1%%:*}" >&2
          return 2
        fi
        ;;
    esac
    copies="$copies$1
"
    shift
  done
  if [ "$#" -eq 0 ]; then
    echo "docker_run_copied: the SRC:DST copies must end with --" >&2
    return 2
  fi
  shift

  # A subshell, so that its EXIT trap removes the container and the copies
  # however the run ends, a TERM to the test included; `docker run --rm` did
  # that, and copying back afterwards rules --rm out.
  (
    id= stage= after= keep= rc=0 back=0
    trap '[ -n "$keep" ] || [ -z "$id" ] || docker rm --force "$id" >/dev/null 2>&1
          [ -z "$stage" ] || rm -rf "$stage"
          [ -z "$after" ] || rm -rf "$after"' EXIT
    trap 'exit 143' TERM
    trap 'exit 130' INT

    stage=$(mktemp -d "${TMPDIR:-/tmp}/docker-run-copied.XXXXXX") || exit 1
    while IFS= read -r spec; do
      [ -n "$spec" ] || continue
      dst=${spec#*:}
      dst=${dst%:ro}
      mkdir -p "$stage${dst%/*}" && cp -Rp "${spec%%:*}" "$stage$dst" || exit 1
    done <<EOF
$copies
EOF
    id=$(docker create "$@") || exit 1
    while IFS= read -r top; do
      [ -n "$top" ] || continue
      docker cp --archive "$top" "$id:/" || exit 1
    done <<EOF
$(find "$stage" -mindepth 1 -maxdepth 1)
EOF

    if [ -n "$detach" ]; then
      docker start "$id" >/dev/null || exit 1
      keep=1
      printf '%s\n' "$id"
      exit 0
    fi
    # `command`: some suites stub timeout as a shell function. timeout's TERM
    # reaches the container too, but a PID 1 without a TERM handler, such as
    # sleep or sh, ignores it, so the container itself is killed before
    # copying back. A kill that fails skips the copy-back unless the
    # container has already exited.
    if [ -n "$limit" ]; then
      command timeout "$limit" docker start --attach "$id" || rc=$?
      [ "$rc" -ne 124 ] || docker kill "$id" >/dev/null 2>&1 ||
        [ "$(docker inspect --format '{{.State.Status}}' "$id" 2>/dev/null)" = exited ] || exit "$rc"
    else
      docker start --attach "$id" || rc=$?
    fi
    after=$(mktemp -d "${TMPDIR:-/tmp}/docker-run-copied.XXXXXX") || { [ "$rc" -ne 0 ] || rc=1; exit "$rc"; }
    while IFS= read -r spec; do
      case "$spec" in '' | *:ro) continue ;; esac
      dst=${spec#*:}
      rm -rf "$after/copy"
      docker cp "$id:$dst" "$after/copy" &&
        docker_copied_apply "$stage$dst" "$after/copy" "${spec%%:*}" || back=1
    done <<EOF
$copies
EOF
    [ "$rc" -ne 0 ] || rc=$back
    exit "$rc"
  )
}

# docker_copied_apply BEFORE AFTER DEST: make in directory DEST the file changes
# that turned the BEFORE copy of a directory into the AFTER copy.
docker_copied_apply() {
  local before=$1 after=$2 dest=$3 f
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    cmp -s "$before/$f" "$after/$f" && continue
    mkdir -p "$dest/${f%/*}" && cp -p "$after/$f" "$dest/$f" || return 1
  done <<EOF
$(cd "$after" && find . -type f)
EOF
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    [ -e "$after/$f" ] || rm -f "$dest/$f" || return 1
  done <<EOF
$(cd "$before" && find . -type f)
EOF
  return 0
}
