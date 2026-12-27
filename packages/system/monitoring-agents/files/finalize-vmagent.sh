#!/bin/sh
set -eu

: "${NAMESPACE:?}" "${VMAGENT:?}" "${DEADLINE_SECONDS:?}"
POLL_INTERVAL="${POLL_INTERVAL:-5}"
deadline=$(( $(date +%s) + DEADLINE_SECONDS ))
expected_uid=""

kube() {
  timeout 10s kubectl --context "${KUBE_CONTEXT:-}" --namespace "$NAMESPACE" "$@"
}

while :; do
  uid=$(kube get vmagents.operator.victoriametrics.com "$VMAGENT" --ignore-not-found --output 'jsonpath={.metadata.uid}')
  if [ -z "$uid" ]; then
    echo "VMAgent $NAMESPACE/$VMAGENT is finalized"
    exit 0
  fi
  if [ -n "$expected_uid" ] && [ "$uid" != "$expected_uid" ]; then
    echo "VMAgent $NAMESPACE/$VMAGENT was replaced; refusing to remove its replacement" >&2
    exit 1
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "VMAgent $NAMESPACE/$VMAGENT not finalized after ${DEADLINE_SECONDS}s" >&2
    exit 1
  fi
  if [ -z "$expected_uid" ]; then
    expected_uid=$uid
    printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s"}}\n' "$uid" |
      kube delete --raw "/apis/operator.victoriametrics.com/v1beta1/namespaces/$NAMESPACE/vmagents/$VMAGENT" --filename -
  fi
  sleep "$POLL_INTERVAL"
done
