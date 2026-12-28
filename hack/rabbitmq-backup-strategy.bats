#!/usr/bin/env bats
# Executes the S3 TLS selection of the shipped RabbitMQ strategy script,
# extracted from the rendered cozy-default-rabbitmq Strategy CR, with a curl
# stub that records its argv. helm-unittest pins what the chart mounts and
# passes; which curl flag the script derives from that is checked here, on the
# cleanup DELETE and on the backup PUT, which go through separate curl calls.
#
# To retain compatibility with cozytest, assertions precede inline cleanup.

load test_helper

CHART=packages/system/backupstrategy-controller

# render_script OUT SANDBOX: the in-Pod script with /etc/s3-ca and
# /tmp/definitions.json rebound into SANDBOX.
render_script() {
  out=$1; sandbox=$2
  mkdir -p "$sandbox/s3-ca"
  helm template t "$CHART" -n cozy-backup-controller \
    --set backupStorage.bucketNameOverride=test-bucket \
    | yq eval 'select(.kind == "Rabbitmq" and .metadata.name == "cozy-default-rabbitmq") | .spec.template.spec.containers[0].args[0]' - \
    | sed -e "s#/etc/s3-ca#${sandbox}/s3-ca#g" \
          -e "s#/tmp/definitions.json#${sandbox}/definitions.json#g" > "$out"
  [ -s "$out" ] || return 1
  if grep -qE '/etc/s3-ca|/tmp/definitions\.json' "$out"; then
    echo "rendered script still references a real /etc or /tmp path after rebinding" >&2
    return 1
  fi
}

# run_mode SANDBOX MODE [ENV...]: run the script against an https endpoint
# with a curl stub that answers 204, writes any -o target, and logs its argv
# to SANDBOX/curl.log.
run_mode() {
  sandbox=$1; mode=$2; shift 2
  mkdir -p "$sandbox/bin"
  cat > "$sandbox/bin/curl" <<STUB
#!/bin/sh
echo "\$*" >> "$sandbox/curl.log"
while [ \$# -gt 0 ]; do
  if [ "\$1" = -o ] && [ "\$2" != /dev/null ]; then echo '{}' > "\$2"; fi
  shift
done
echo 204
STUB
  chmod +x "$sandbox/bin/curl"
  env PATH="$sandbox/bin:$PATH" MODE="$mode" RABBITMQ_HOST=rabbitmq RABBITMQ_USER=u RABBITMQ_PASSWORD=p \
    S3_ENDPOINT=https://s3.example.org ARTIFACT_URI=s3://test-bucket/ns/app/definitions.json \
    S3_FORCE_PATH_STYLE=true S3_REGION=us-east-1 \
    AWS_ACCESS_KEY_ID=id AWS_SECRET_ACCESS_KEY=secret "$@" \
    sh "$sandbox/script.sh"
}

@test "a mounted ca.crt makes the S3 DELETE pass --cacert, not -k" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/ca.crt"
  run_mode "$sb" cleanup
  grep -qF -- "--cacert $sb/s3-ca/ca.crt" "$sb/curl.log"
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent while a CA is mounted" >&2; false; fi
  rm -rf "$sb"
}

@test "a mounted ca.crt makes the backup PUT pass --cacert" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/ca.crt"
  run_mode "$sb" backup
  grep -F -- '-X PUT' "$sb/curl.log" | grep -qF -- "--cacert $sb/s3-ca/ca.crt"
  rm -rf "$sb"
}

@test "a Secret carrying only tls.crt is used as the CA" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/tls.crt"
  run_mode "$sb" cleanup
  grep -qF -- "--cacert $sb/s3-ca/tls.crt" "$sb/curl.log"
  rm -rf "$sb"
}

@test "a mounted CA wins over insecureSkipTLSVerify" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  printf 'ca\n' > "$sb/s3-ca/ca.crt"
  run_mode "$sb" cleanup S3_INSECURE_SKIP_VERIFY=true
  grep -qF -- "--cacert $sb/s3-ca/ca.crt" "$sb/curl.log"
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent while a CA is mounted" >&2; false; fi
  rm -rf "$sb"
}

@test "insecureSkipTLSVerify sends -k when no CA is mounted" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  run_mode "$sb" cleanup S3_INSECURE_SKIP_VERIFY=true
  grep -qE -- '(^| )-k( |$)' "$sb/curl.log"
  rm -rf "$sb"
}

@test "verification is on by default: neither -k nor --cacert" {
  sb=$(mktemp -d)
  render_script "$sb/script.sh" "$sb"
  run_mode "$sb" cleanup
  if grep -qE -- '(^| )-k( |$)' "$sb/curl.log"; then echo "FAIL: -k sent by default" >&2; false; fi
  if grep -qF -- '--cacert' "$sb/curl.log"; then echo "FAIL: --cacert sent with no CA mounted" >&2; false; fi
  rm -rf "$sb"
}
