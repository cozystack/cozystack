#!/usr/bin/env bats
# Behavioural tests for the two scripts the mariadb chart uses to keep the
# image entrypoint's temporary server off TLS; why they exist is in the header
# of packages/apps/mariadb/files/entrypoint-tls-shim.sh.
#
#   entrypoint-tls-bootstrap.sh is the container command. It writes the shim
#   from the environment into a directory, puts that directory first on PATH
#   and execs the image's docker-entrypoint.sh.
#   entrypoint-tls-shim.sh then stands in for `mariadbd` and `mariadb`.
#
# Both run against fake binaries that record their argv, stdin and resolved
# path, because what matters is the command line the real program receives.
# Fixtures live in BATS_TEST_TMPDIR, which bats removes when the run ends,
# whether the tests passed or not. The file uses bats-only syntax and runs
# under the bats binary only.

load test_helper

bats_require_minimum_version 1.5.0

SHIM_SRC=packages/apps/mariadb/files/entrypoint-tls-shim.sh
BOOTSTRAP_SRC=packages/apps/mariadb/files/entrypoint-tls-bootstrap.sh

# make_fixture <dir>
# <dir>/shims holds the shim under both names, as the bootstrap installs
# it; <dir>/real holds fake binaries that log one argument per line
# to <dir>/<name>.args, their stdin to <dir>/<name>.stdin, and their own path
# to <dir>/<name>.path.
make_fixture() {
  mkdir -p "$1/shims" "$1/real" || return 1
  cp "$SHIM_SRC" "$1/shims/mariadbd" || return 1
  cp "$SHIM_SRC" "$1/shims/mariadb" || return 1
  for name in mariadbd mariadb; do
    printf '#!/bin/sh\necho "$0" > "%s/%s.path"\nfor a in "$@"; do printf "%%s\\n" "$a"; done > "%s/%s.args"\ncat > "%s/%s.stdin"\n' \
      "$1" "$name" "$1" "$name" "$1" "$name" > "$1/real/$name" || return 1
  done
  chmod +x "$1/shims/mariadbd" "$1/shims/mariadb" "$1/real/mariadbd" "$1/real/mariadb" || return 1
  return 0
}

@test "server shim makes skip-ssl the last option of the entrypoint temporary server" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"

  PATH="$F/shims:$F/real:$PATH" mariadbd --skip-networking --socket=/run/mysqld/mysqld.sock --skip-ssl --ssl-cert= --ssl-key= --ssl-ca= < /dev/null

  [ "$(cat "$F/mariadbd.path")" = "$F/real/mariadbd" ]
  printf '%s\n' --skip-networking --socket=/run/mysqld/mysqld.sock --skip-ssl --ssl-cert= --ssl-key= --ssl-ca= --skip-ssl > "$F/expected"
  diff "$F/expected" "$F/mariadbd.args"
}

@test "server shim leaves the main server command line untouched" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"

  PATH="$F/shims:$F/real:$PATH" mariadbd --port=3306 --ssl-cert=/etc/pki/server.crt < /dev/null

  printf '%s\n' --port=3306 --ssl-cert=/etc/pki/server.crt > "$F/expected"
  diff "$F/expected" "$F/mariadbd.args"
}

@test "client shim turns TLS off for the entrypoint socket client and keeps its stdin" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"

  printf 'SELECT 1\n' | PATH="$F/shims:$F/real:$PATH" mariadb --protocol=socket -uroot -hlocalhost --socket=/run/mysqld/mysqld.sock --database=mysql

  [ "$(cat "$F/mariadb.path")" = "$F/real/mariadb" ]
  printf '%s\n' --protocol=socket -uroot -hlocalhost --socket=/run/mysqld/mysqld.sock --database=mysql --skip-ssl > "$F/expected"
  diff "$F/expected" "$F/mariadb.args"
  [ "$(cat "$F/mariadb.stdin")" = "SELECT 1" ]
}

@test "client shim leaves other client invocations untouched" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"

  PATH="$F/shims:$F/real:$PATH" mariadb -u root -psecret -e "SELECT 1;" < /dev/null

  printf '%s\n' -u root -psecret -e "SELECT 1;" > "$F/expected"
  diff "$F/expected" "$F/mariadb.args"
}

# A shim that picks itself as the real binary execs itself forever, so the
# call is bounded rather than left to hang the suite.
@test "shim skips itself on PATH however its directory is spelled" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"

  run -0 timeout 20 env PATH="$F/shims/:$F//shims:$F/shims:$F/real:$PATH" mariadbd --skip-ssl < /dev/null

  [ "$(cat "$F/mariadbd.path")" = "$F/real/mariadbd" ]
}

@test "shim fails with a message when no real binary is on PATH" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"
  # A mariadbd that is not executable must not count as the real one.
  mkdir "$F/noexec"
  : > "$F/noexec/mariadbd"

  # The shim needs nothing from PATH but the real binary, so leaving the
  # host's directories out keeps a host-installed mariadbd from answering.
  run -127 env PATH="$F/shims:$F/noexec" "$F/shims/mariadbd" --skip-ssl < /dev/null

  [[ "$output" == *"mariadbd not found"* ]]
}

@test "shim refuses to run under a name it does not stand in for" {
  F=$BATS_TEST_TMPDIR
  make_fixture "$F"
  cp "$F/shims/mariadbd" "$F/shims/mysqld"
  cp "$F/real/mariadbd" "$F/real/mysqld"

  run -127 env PATH="$F/shims:$F/real:$PATH" mysqld --skip-ssl < /dev/null

  [[ "$output" == *"installed under unexpected name mysqld"* ]]
  [ ! -e "$F/mariadbd.args" ]
}

# make_entrypoint <dir>
# A fake docker-entrypoint.sh in <dir>/real that records its argv and where
# `mariadbd` and `mariadb` resolve on the PATH it was started with. The image's
# own binaries sit beside it, so the shim wins only if it comes first on PATH.
make_entrypoint() {
  make_fixture "$1" || return 1
  printf '#!/bin/sh\nfor a in "$@"; do printf "%%s\\n" "$a"; done > "%s/ep.args"\ncommand -v mariadbd > "%s/ep.mariadbd"\ncommand -v mariadb > "%s/ep.mariadb"\n' \
    "$1" "$1" "$1" > "$1/real/docker-entrypoint.sh" || return 1
  chmod +x "$1/real/docker-entrypoint.sh" || return 1
  return 0
}

@test "bootstrap installs the shim ahead of the image binaries and starts mariadbd" {
  F=$BATS_TEST_TMPDIR
  make_entrypoint "$F"
  mkdir "$F/tmp"

  TMPDIR="$F/tmp" PATH="$F/real:$PATH" COZYSTACK_ENTRYPOINT_TLS_SHIM="$(cat "$SHIM_SRC")" \
    bash -c "$(cat "$BOOTSTRAP_SRC")" entrypoint-tls-bootstrap < /dev/null

  [ "$(cat "$F/ep.args")" = mariadbd ]
  server=$(cat "$F/ep.mariadbd")
  client=$(cat "$F/ep.mariadb")
  [[ "$server" == "$F/tmp/"*/mariadbd ]]
  [ "${client%/*}" = "${server%/*}" ]
  cmp "$SHIM_SRC" "$server"
  cmp "$SHIM_SRC" "$client"
}

@test "bootstrap hands the container args to the entrypoint unchanged" {
  F=$BATS_TEST_TMPDIR
  make_entrypoint "$F"
  mkdir "$F/tmp"

  TMPDIR="$F/tmp" PATH="$F/real:$PATH" COZYSTACK_ENTRYPOINT_TLS_SHIM="$(cat "$SHIM_SRC")" \
    bash -c "$(cat "$BOOTSTRAP_SRC")" entrypoint-tls-bootstrap --log-bin "--init-file=/a b" < /dev/null

  printf '%s\n' --log-bin "--init-file=/a b" > "$F/expected"
  diff "$F/expected" "$F/ep.args"
}

@test "bootstrap refuses to start the entrypoint without the shim text" {
  F=$BATS_TEST_TMPDIR
  make_entrypoint "$F"
  mkdir "$F/tmp"

  run -1 env COZYSTACK_ENTRYPOINT_TLS_SHIM= TMPDIR="$F/tmp" PATH="$F/real:$PATH" \
    bash -c "$(cat "$BOOTSTRAP_SRC")" entrypoint-tls-bootstrap < /dev/null

  [[ "$output" == *"COZYSTACK_ENTRYPOINT_TLS_SHIM is empty"* ]]
  [ ! -e "$F/ep.args" ]
}
