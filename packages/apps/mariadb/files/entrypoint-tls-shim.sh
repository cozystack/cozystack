#!/bin/sh
# Installed by entrypoint-tls-bootstrap.sh ahead of the image's binaries on
# PATH as both `mariadbd` and `mariadb`. The image's docker-entrypoint.sh
# starts its temporary server with
# `--skip-ssl --ssl-cert='' --ssl-key='' --ssl-ca=''`, and every --ssl-* option
# turns TLS back on, so from 11.4 on that server generates a 4096-bit RSA key
# before it listens. Under a small CPU limit that outlasts the entrypoint's
# fixed 30-second wait; the entrypoint exits before setting the root password,
# and every later start skips initialisation because the datadir exists.
# Making --skip-ssl the last option fixes the server; the entrypoint's own
# socket client then has to stop insisting on TLS too. The entrypoint's
# mariadb-dump and mariadb-upgrade are not shimmed: they only run under
# MARIADB_AUTO_UPGRADE, which neither the chart nor the operator sets, and
# would fail against this server without TLS if it were set.
# Drop this file, entrypoint-tls-bootstrap.sh and the command and env that
# carry them once every image in versions.yaml carries
# MariaDB/mariadb-docker#723 (issue MariaDB/mariadb-docker#722); the tags
# pinned today are no longer rebuilt, so that takes a version bump.
name=${0##*/}
case $name in
  mariadbd) trigger=--skip-ssl ;;
  mariadb) trigger=--protocol=socket ;;
  *)
    echo "entrypoint-tls-shim: installed under unexpected name $name" >&2
    exit 127
    ;;
esac

real=
oldifs=$IFS
IFS=:
for dir in $PATH; do
  if [ -x "$dir/$name" ] && [ ! "$dir/$name" -ef "$0" ]; then
    real=$dir/$name
    break
  fi
done
IFS=$oldifs
if [ -z "$real" ]; then
  echo "entrypoint-tls-shim: $name not found on PATH" >&2
  exit 127
fi

for arg in "$@"; do
  if [ "$arg" = "$trigger" ]; then
    exec "$real" "$@" --skip-ssl
  fi
done
exec "$real" "$@"
