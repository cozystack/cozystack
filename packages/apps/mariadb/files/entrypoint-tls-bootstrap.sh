# Container command of the MariaDB pod: installs entrypoint-tls-shim.sh, which
# arrives in COZYSTACK_ENTRYPOINT_TLS_SHIM, as `mariadbd` and `mariadb` ahead
# of the image's binaries on PATH, then runs the image's own entrypoint. The
# shim travels in the environment rather than in a volume because
# mariadb-operator's webhook refuses any change to spec.volumes of an existing
# MariaDB, while spec.env and spec.command may change.
set -eu
if [ -z "${COZYSTACK_ENTRYPOINT_TLS_SHIM:-}" ]; then
  echo "entrypoint-tls-bootstrap: COZYSTACK_ENTRYPOINT_TLS_SHIM is empty" >&2
  exit 1
fi
dir=$(mktemp -d "${TMPDIR:-/tmp}/cozystack-entrypoint-tls-shim.XXXXXX")
printf '%s\n' "$COZYSTACK_ENTRYPOINT_TLS_SHIM" > "$dir/mariadbd"
cp "$dir/mariadbd" "$dir/mariadb"
chmod 0555 "$dir/mariadbd" "$dir/mariadb"
chmod 0755 "$dir"
export PATH="$dir:$PATH"
# Setting the container command drops the image's CMD, so supply it when the
# operator passes no args.
if [ "$#" -eq 0 ]; then
  set -- mariadbd
fi
exec docker-entrypoint.sh "$@"
