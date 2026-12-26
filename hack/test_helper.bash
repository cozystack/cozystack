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
# ARG... is what `docker create` takes. The copies keep the host's owner and
# modes, as a bind mount shows them: a container that writes to one runs as the
# host's user or as root, and any other user gets what the modes give it.
# Ancestors of DST the image already has take that owner and the mode mkdir -p
# gives under the umask. Not docker cp --archive: it hands the copies to the
# container's user, and a daemon with moby/moby#34142, such as 27.x, looks that
# user up in its own passwd, where a UID:GID pair never matches. Unless :ro,
# SRC must be a directory, and the regular files the container added, changed
# or deleted under DST are applied to it once the container stops, compared by
# content: a mode change alone, a symlink, a new empty directory and a removed
# directory itself do not come back. The rest of SRC stays as the host has it,
# since a caller may be writing there meanwhile, as `> "$WORK/out"` does. :ro
# only skips that copy back: unlike a read-only mount, the copy stays writable
# inside the container. --detach prints the ID of the started container and
# copies nothing back. Otherwise the container is removed and its exit status
# returned, with these exceptions. Under --timeout, a 124 from timeout is
# returned whatever docker reports afterwards: timeout gives it when the limit
# runs out, whether or not the container had started or could be killed, and
# passes on a container's own 124. A run that succeeded returns 1 when copying
# back failed, or removing the container, whose ID then goes to stderr. Any
# other failure before the container starts returns 125, the status docker run
# gives its own errors, and so does any other failed run that docker does not
# report as exited afterwards. A command that cannot run is such a failure,
# although docker run reports it as 126 or 127. A usage error returns 2, and an
# INT or a TERM 130 or 143.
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
  # that, and copying back afterwards rules --rm out. Under set -e a failing
  # command aborts an EXIT trap, even in a subshell run with -e ignored, and
  # its status replaces the run's. rm cannot empty a read-only directory.
  (
    id= stage= after= keep= rc=0 back=0
    trap 'st=$?
          set +e
          if [ -z "$keep" ] && [ -n "$id" ] && ! docker rm --force "$id" >/dev/null; then
            echo "docker_run_copied: could not remove container $id" >&2
            [ "$st" -ne 0 ] || st=1
          fi
          for d in "$stage" "$after"; do
            [ -z "$d" ] || { chmod -R u+rwx "$d"; rm -rf "$d"; }
          done
          exit "$st"' EXIT
    trap 'exit 143' TERM
    trap 'exit 130' INT

    stage=$(mktemp -d "${TMPDIR:-/tmp}/docker-run-copied.XXXXXX") || exit 125
    while IFS= read -r spec; do
      [ -n "$spec" ] || continue
      dst=${spec#*:}
      dst=${dst%:ro}
      mkdir -p "$stage${dst%/*}" && cp -Rp "${spec%%:*}" "$stage$dst" || exit 125
    done <<EOF
$copies
EOF
    id=$(docker create "$@") || exit 125
    while IFS= read -r top; do
      [ -n "$top" ] || continue
      docker cp "$top" "$id:/" || exit 125
    done <<EOF
$(find "$stage" -mindepth 1 -maxdepth 1)
EOF

    if [ -n "$detach" ]; then
      docker start "$id" >/dev/null || exit 125
      keep=1
      printf '%s\n' "$id"
      exit 0
    fi
    # `command`: some suites stub timeout as a shell function. timeout's TERM
    # reaches the container too, but a PID 1 without a TERM handler, such as
    # sleep or sh, ignores it, so the container itself is killed before
    # copying back. The kill fails on a container that has already exited,
    # such as one that exited 124 by itself.
    if [ -n "$limit" ]; then
      command timeout "$limit" docker start --attach "$id" || rc=$?
      [ "$rc" -ne 124 ] || docker kill "$id" >/dev/null 2>&1 ||
        [ "$(docker inspect --format '{{.State.Status}}' "$id" 2>/dev/null)" = exited ] || exit "$rc"
    else
      docker start --attach "$id" || rc=$?
    fi
    # A command that cannot be run, such as a missing entrypoint, fails the
    # start and leaves the container created rather than exited, and an
    # attach that breaks can leave it running.
    [ "$rc" -eq 0 ] || { [ -n "$limit" ] && [ "$rc" -eq 124 ]; } ||
      [ "$(docker inspect --format '{{.State.Status}}' "$id" 2>/dev/null)" = exited ] || exit 125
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
  local before=$1 after=$2 dest=$3 f after_files before_files
  # Not inside the heredocs, which drop the status: a find that fails on one
  # directory still lists the rest.
  after_files=$(cd "$after" && find . -type f) || return 1
  before_files=$(cd "$before" && find . -type f) || return 1
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    cmp -s "$before/$f" "$after/$f" && continue
    mkdir -p "$dest/${f%/*}" && cp -p "$after/$f" "$dest/$f" || return 1
  done <<EOF
$after_files
EOF
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    [ -e "$after/$f" ] || rm -f "$dest/$f" || return 1
  done <<EOF
$before_files
EOF
  return 0
}
