#!/usr/bin/env bats
# Executes the S3 TLS selection of the shipped RabbitMQ strategy script,
# extracted from the rendered cozy-default-rabbitmq Strategy CR, with a curl
# stub that records its argv. helm-unittest pins what the chart mounts and
# passes; which curl flag the script derives from that is checked here.
#
# The cleanup mode is the shortest path to an S3 request: it deletes the
# object and exits before any management-API call. To retain compatibility
# with cozytest, assertions precede inline cleanup.

CHART=packages/system/backupstrategy-controller

# render_script OUT SANDBOX: the in-Pod script with /etc/s3-ca rebound into
# SANDBOX so a test can place a CA bundle there.
render_script() {
  out=$1; sandbox=$2
  mkdir -p "$sandbox/s3-ca"
  helm template t "$CHART" -n cozy-backup-controller \
    --set backupStorage.bucketNameOverride=test-bucket 2>/dev/null \
    | yq eval 'select(.kind == "Rabbitmq") | .spec.template.spec.containers[0].args[0]' - \
    | sed -e "s#/etc/s3-ca#${sandbox}/s3-ca#g" > "$out"
  [ -s "$out" ] || return 1
  if grep -q '/etc/s3-ca' "$out"; then
    echo "rendered script still references /etc/s3-ca after rebinding" >&2
    return 1
  fi
}

# run_cleanup SANDBOX [ENV...]: run the cleanup mode against an https endpoint
# with a curl stub that answers 204 and logs its argv to SANDBOX/curl.log.
run_cleanup() {
  sandbox=$1; shift
  mkdir -p "$sandbox/bin"
  cat > "$sandbox/bin/curl" <<STUB
#!/bin/sh
echo "\$*" >> "$sandbox/curl.log"
echo 204
STUB
  chmod +x "$sandbox/bin/curl"
  env PATH="$sandbox/bin:$PATH" MODE=cleanup \
    S3_ENDPOINT=https://s3.example.org ARTIFACT_URI=s3://test-bucket/ns/app/definitions.json \
    S3_FORCE_PATH_STYLE=true S3_REGION=us-east-1 \
    AWS_ACCESS_KEY_ID=id AWS_SECRET_ACCESS_KEY=secret "$@" \
    sh "$sandbox/script.sh"
}

@test "a mounted ca.crt makes the S3 request pass --cacert, not -k" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/ca.crt"
  run_cleanup "$sb"
  grep -qF -- "--cacert $sb/s3-ca/ca.crt" "$sb/curl.log"
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent while a CA is mounted" >&2; false; fi
  rm -rf "$sb"
}

@test "a Secret carrying only tls.crt is used as the CA" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/tls.crt"
  run_cleanup "$sb"
  grep -qF -- "--cacert $sb/s3-ca/tls.crt" "$sb/curl.log"
  rm -rf "$sb"
}

@test "a mounted CA wins over insecureSkipTLSVerify" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/ca.crt"
  run_cleanup "$sb" S3_INSECURE_SKIP_VERIFY=true
  grep -qF -- "--cacert $sb/s3-ca/ca.crt" "$sb/curl.log"
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent while a CA is mounted" >&2; false; fi
  rm -rf "$sb"
}

@test "insecureSkipTLSVerify sends -k when no CA is mounted" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  run_cleanup "$sb" S3_INSECURE_SKIP_VERIFY=true
  grep -qE -- '(^| )-k( |$)' "$sb/curl.log"
  rm -rf "$sb"
}

@test "verification is on by default: neither -k nor --cacert" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  run_cleanup "$sb"
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent by default" >&2; false; fi
  if grep -qF -- '--cacert' "$sb/curl.log"; then echo "FAIL: --cacert sent with no CA mounted" >&2; false; fi
  rm -rf "$sb"
}
