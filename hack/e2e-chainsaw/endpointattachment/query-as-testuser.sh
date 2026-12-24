#!/usr/bin/env bash
# Usage: query-as-testuser.sh <release> <pod> <ready-host> <host> <query>
#
# Mints a password for testuser of <release>, waits until <ready-host> accepts
# it, then runs <query> once against <host> from <pod> and prints the answer.
#
# The chart keeps no password a tenant can read back, so each probe mints its
# own. A mint replaces the previous password, and CloudNativePG applies it
# live, on a replica once replay reaches it; the wait is on the application's
# own Service, so the address under test is queried exactly once and a wrong
# answer from it is never retried away. The wait carries its own deadline: the
# step's ceiling kills only the calling shell, which would leave this loop
# running and holding the step's output open.
set -euo pipefail

release=$1 pod=$2 ready=$3 host=$4 query=$5

pw=$(kubectl create --raw "/apis/core.cozystack.io/v1alpha1/namespaces/$NAMESPACE/credentials/$release.testuser/mint" \
  --filename <(printf '{"apiVersion":"core.cozystack.io/v1alpha1","kind":"CredentialRequest"}') \
  | jq --raw-output '.status.password')
[ "${#pw}" -eq 32 ] || { echo "minted password has ${#pw} characters, want 32" >&2; exit 1; }

# The password goes to psql on stdin: exec arguments travel in the request
# URI, which the audit log records at any level.
psql_on() {
  printf '%s\n' "$pw" | kubectl --namespace "$NAMESPACE" exec --stdin "$pod" --container postgres -- \
    sh -c 'IFS= read -r PGPASSWORD; export PGPASSWORD; exec psql "$@"' sh \
    -h "$1" -U testuser -d testdb -tAc "$2"
}

deadline=$((SECONDS + 180))
until [ "$(psql_on "$ready" 'SELECT 1' 2>/dev/null | tr -d '[:space:]')" = 1 ]; do
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "$ready did not accept the password minted for $release.testuser within 180s" >&2
    exit 1
  fi
  sleep 5
done

psql_on "$host" "$query"
