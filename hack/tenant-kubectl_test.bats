#!/usr/bin/env bats

load test_helper

setup() {
  strict_setup
  ROOT="$(git -C "$(dirname "$BATS_TEST_FILENAME")" rev-parse --show-toplevel)"
  export KUBECONFIG=/dev/null
  CHART="$BATS_TEST_TMPDIR/kubernetes"
  python3 -I - "$ROOT/packages/apps/kubernetes" "$CHART" <<'PY'
import shutil
import sys
shutil.copytree(sys.argv[1], sys.argv[2])
PY
}

render_jobs() {
  helm template test "$CHART" --namespace tenant-test \
    --values "$CHART/tests/values/oidc-system.yaml" \
    --set-string "version=$1"
}

@test "every supported Kubernetes version has a tenant kubectl of its own minor" {
  versions=$(yq 'keys | .[]' "$CHART/files/versions.yaml")
  [ -n "$versions" ]
  for version in $versions; do
    minor=${version#v1.}
    [[ "$(cat "$CHART/images/kubectl-$version.tag")" =~ :1[.]${minor}[.][0-9]+ ]]
  done
}

@test "each tenant minor selects its bundled image in tenant jobs without replacing management kubectl" {
  versions=$(yq 'keys | .[]' "$CHART/files/versions.yaml")
  [ -n "$versions" ]
  for version in $versions; do
    render_jobs "$version" > "$BATS_TEST_TMPDIR/rendered.yaml"
    expected=$(cat "$CHART/images/kubectl-$version.tag")
    actual=$(yq 'select(.kind == "Job" and .metadata.name == "test-oidc-bootstrap") | .spec.template.spec.initContainers[0].image' "$BATS_TEST_TMPDIR/rendered.yaml")
    [ "$actual" = "$expected" ]
    actual=$(yq 'select(.kind == "Job" and .metadata.name == "test-oidc-bootstrap") | .spec.template.spec.containers[0].image' "$BATS_TEST_TMPDIR/rendered.yaml")
    [ "$actual" = "$(cat "$CHART/images/kubectl.tag")" ]
    actual=$(yq 'select(.kind == "Job" and .metadata.name == "test-oidc-cleanup") | .spec.template.spec.containers[0].image' "$BATS_TEST_TMPDIR/rendered.yaml")
    [ "$actual" = "$expected" ]
    actual=$(yq 'select(.kind == "Job" and (.metadata.name | test("^test-bootstrap-token-tenant-"))) | .spec.template.spec.containers[0].image' "$BATS_TEST_TMPDIR/rendered.yaml")
    [ "$actual" = "$expected" ]
  done
}

@test "OIDC lifecycle commands reach only their intended management or tenant client" {
  mkdir "$BATS_TEST_TMPDIR/bin" "$BATS_TEST_TMPDIR/bindings"
  printf 'fixture' > "$BATS_TEST_TMPDIR/kubeconfig"
  printf 'fixture' > "$BATS_TEST_TMPDIR/bindings/crbs.yaml"
  printf 'retained\n' > "$BATS_TEST_TMPDIR/bindings/desired.txt"
  cat > "$BATS_TEST_TMPDIR/bin/kubectl" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >> "$BATS_TEST_TMPDIR/management.log"
case "$*" in
  *--kubeconfig*"config view"*) echo Y2E= ;;
  *--kubeconfig*) exit 97 ;;
  api-resources*) printf 'keycloakclients.v1.edp.epam.com\nkeycloakclientscopes.v1.edp.epam.com\n' ;;
esac
SH
  cat > "$BATS_TEST_TMPDIR/bin/tenant-kubectl" <<'SH'
#!/bin/sh
case "$*" in
  --kubeconfig*) ;;
  *) exit 98 ;;
esac
printf '%s\n' "$*" >> "$BATS_TEST_TMPDIR/tenant.log"
case "$*" in
  *"get clusterrolebindings"*) echo 'retained stale' ;;
esac
SH
  chmod +x "$BATS_TEST_TMPDIR/bin/kubectl" "$BATS_TEST_TMPDIR/bin/tenant-kubectl"
  for mode in None System CustomConfig; do
    helm template test "$CHART" --namespace tenant-test \
      --values "$CHART/tests/values/oidc-system.yaml" --set-string "oidc.mode=$mode" \
      --set-string 'oidc.customConfig.config=apiVersion: apiserver.config.k8s.io/v1beta1' \
      > "$BATS_TEST_TMPDIR/rendered.yaml"
    yq 'select(.kind == "Job" and .metadata.name == "test-oidc-bootstrap") | .spec.template.spec.containers[0].command[2]' "$BATS_TEST_TMPDIR/rendered.yaml" \
      > "$BATS_TEST_TMPDIR/original.sh"
    [ "$(grep --count --fixed-strings '/tenant-bin/kubectl --kubeconfig' "$BATS_TEST_TMPDIR/original.sh")" -eq 3 ]
    sed "s|/tenant-bin/kubectl|$BATS_TEST_TMPDIR/bin/tenant-kubectl|g" "$BATS_TEST_TMPDIR/original.sh" > "$BATS_TEST_TMPDIR/script.sh"
    assert_file_lacks_pattern '/tenant-bin/kubectl' "$BATS_TEST_TMPDIR/script.sh"
    [ "$(grep --count --fixed-strings "$BATS_TEST_TMPDIR/bin/tenant-kubectl --kubeconfig" "$BATS_TEST_TMPDIR/script.sh")" -eq 3 ]
    : > "$BATS_TEST_TMPDIR/management.log"
    : > "$BATS_TEST_TMPDIR/tenant.log"
    run env PATH="$BATS_TEST_TMPDIR/bin:$PATH" KUBECONFIG_TENANT="$BATS_TEST_TMPDIR/kubeconfig" \
      RELEASE=test RELEASE_NAMESPACE=tenant-test OIDC_MODE="$mode" \
      OIDC_BINDINGS_DIR="$BATS_TEST_TMPDIR/bindings" KCP_PATCH='{}' OIDC_SERVER_URL=https://example.com \
      OIDC_ISSUER_URL=https://issuer.example.com OIDC_CLIENT_ID=test TMPDIR="$BATS_TEST_TMPDIR" \
      bash "$BATS_TEST_TMPDIR/script.sh"
    [ "$status" -eq 0 ]
    if [ "$mode" = None ]; then
      [ ! -s "$BATS_TEST_TMPDIR/tenant.log" ]
      grep --fixed-strings -- '--namespace tenant-test patch kamajicontrolplane test' "$BATS_TEST_TMPDIR/management.log"
      grep --fixed-strings -- 'delete secret test-oidc-kubeconfig test-oidc-authn-config' "$BATS_TEST_TMPDIR/management.log"
      grep --fixed-strings -- 'delete keycloakclient.v1.edp.epam.com' "$BATS_TEST_TMPDIR/management.log"
      grep --fixed-strings -- 'delete keycloakclientscope.v1.edp.epam.com' "$BATS_TEST_TMPDIR/management.log"
    else
      grep --fixed-strings -- 'apply --filename' "$BATS_TEST_TMPDIR/tenant.log"
      grep --fixed-strings -- 'get clusterrolebindings' "$BATS_TEST_TMPDIR/tenant.log"
      grep --fixed-strings -- 'delete clusterrolebinding stale' "$BATS_TEST_TMPDIR/tenant.log"
      assert_file_lacks_pattern 'delete clusterrolebinding retained' "$BATS_TEST_TMPDIR/tenant.log"
      if [ "$mode" = System ]; then
        grep --fixed-strings -- 'config view --raw' "$BATS_TEST_TMPDIR/management.log"
        grep --fixed-strings -- '--namespace tenant-test patch secret test-oidc-kubeconfig' "$BATS_TEST_TMPDIR/management.log"
      else
        [ ! -s "$BATS_TEST_TMPDIR/management.log" ]
      fi
    fi
  done
}

@test "a missing tenant image fails rendering instead of falling back to management kubectl" {
  python3 -I - "$CHART/images/kubectl-v1.35.tag" <<'PY'
import pathlib
import sys
pathlib.Path(sys.argv[1]).unlink()
PY
  run render_jobs v1.35
  [ "$status" -ne 0 ]
  [[ "$output" == *"No tenant kubectl image for Kubernetes v1.35: images/kubectl-v1.35.tag is missing or empty"* ]]
}

@test "a whitespace-only tenant image fails rendering instead of falling back" {
  printf ' \n\t' > "$CHART/images/kubectl-v1.35.tag"
  run render_jobs v1.35
  [ "$status" -ne 0 ]
  [[ "$output" == *"No tenant kubectl image for Kubernetes v1.35: images/kubectl-v1.35.tag is missing or empty"* ]]
}

@test "pre-delete Step 1b sends tenant calls to the tenant client and keeps management calls on kubectl" {
  cat > "$BATS_TEST_TMPDIR/proxmox.yaml" <<'VALS'
substrate: proxmox
_namespace:
  etcd: etcd-test
proxmox:
  dnsServers: ["192.0.2.53"]
  ipv4Config:
    addresses: ["192.0.2.160-192.0.2.170"]
    gateway: "192.0.2.1"
    prefix: 24
  ccm:
    credentialsSecretName: proxmox-ccm-creds
  csi:
    enabled: true
    credentialsSecretName: proxmox-csi-creds
VALS
  helm template test "$CHART" --namespace tenant-test \
    --values "$CHART/tests/values-ci.yaml" --values "$BATS_TEST_TMPDIR/proxmox.yaml" \
    --show-only templates/delete.yaml > "$BATS_TEST_TMPDIR/hook.yaml"
  yq 'select(.kind == "Job") | .spec.template.spec.containers[0].command[2]' "$BATS_TEST_TMPDIR/hook.yaml" \
    | awk '/echo "Step 1b:/ { grab = 1 } /echo "Step 2:/ { grab = 0 } grab' > "$BATS_TEST_TMPDIR/original.sh"
  [ -s "$BATS_TEST_TMPDIR/original.sh" ]
  # shellcheck disable=SC2016 # the literal script text, not an expansion
  [ "$(grep --count --fixed-strings '/tenant-bin/kubectl --kubeconfig "$kubeconfig"' "$BATS_TEST_TMPDIR/original.sh")" -eq 7 ]
  assert_file_lacks_pattern '(^|[ (])kubectl --kubeconfig' "$BATS_TEST_TMPDIR/original.sh"
  {
    # shellcheck disable=SC2016 # written into the script verbatim
    echo 'backstop() { echo "BACKSTOP $1" >&2; }'
    sed -e "s|/tenant-bin/kubectl|$BATS_TEST_TMPDIR/bin/tenant-kubectl|g" \
      -e "s|/tmp/tenant-kubeconfig|$BATS_TEST_TMPDIR/tenant-kubeconfig|g" "$BATS_TEST_TMPDIR/original.sh"
  } > "$BATS_TEST_TMPDIR/step1b.sh"
  assert_file_lacks_pattern '/tenant-bin/kubectl' "$BATS_TEST_TMPDIR/step1b.sh"

  mkdir "$BATS_TEST_TMPDIR/bin"
  cat > "$BATS_TEST_TMPDIR/bin/kubectl" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >> "$BATS_TEST_TMPDIR/management.log"
case "$*" in
  *--kubeconfig*) exit 97 ;;
  *"get secret test-admin-kubeconfig"*) printf 'fixture' | base64 ;;
esac
SH
  cat > "$BATS_TEST_TMPDIR/bin/tenant-kubectl" <<'SH'
#!/bin/sh
case "$*" in
  --kubeconfig*) ;;
  *) exit 98 ;;
esac
printf '%s\n' "$*" >> "$BATS_TEST_TMPDIR/tenant.log"
case "$*" in
  *"get pvc"*) echo 'app data-a pv-1' ;;
  *"get pods"*) echo 'web-0 data-a' ;;
esac
SH
  chmod +x "$BATS_TEST_TMPDIR/bin/kubectl" "$BATS_TEST_TMPDIR/bin/tenant-kubectl"
  : > "$BATS_TEST_TMPDIR/management.log"
  : > "$BATS_TEST_TMPDIR/tenant.log"
  run env PATH="$BATS_TEST_TMPDIR/bin:$PATH" sh -ec ". '$BATS_TEST_TMPDIR/step1b.sh'"
  [ "$status" -eq 0 ]
  printf '%s\n' "$output" > "$BATS_TEST_TMPDIR/out"
  assert_file_lacks_pattern 'BACKSTOP' "$BATS_TEST_TMPDIR/out"
  grep --fixed-strings -- '-n tenant-test get secret test-admin-kubeconfig' "$BATS_TEST_TMPDIR/management.log"
  [ "$(wc -l < "$BATS_TEST_TMPDIR/management.log")" -eq 1 ]
  grep --fixed-strings -- 'get --raw /readyz' "$BATS_TEST_TMPDIR/tenant.log"
  grep --fixed-strings -- 'get pvc -A' "$BATS_TEST_TMPDIR/tenant.log"
  grep --fixed-strings -- '-n app delete pvc data-a' "$BATS_TEST_TMPDIR/tenant.log"
  grep --fixed-strings -- '-n app get pods' "$BATS_TEST_TMPDIR/tenant.log"
  grep --fixed-strings -- '-n app delete pod web-0' "$BATS_TEST_TMPDIR/tenant.log"
  [ "$(grep --count --fixed-strings -- 'get pv -o' "$BATS_TEST_TMPDIR/tenant.log")" -eq 2 ]
}

@test "no tenant kubectl is pinned for a minor the catalog does not offer" {
  for tag in "$CHART"/images/kubectl-v*.tag; do
    version=${tag##*/kubectl-}
    version=${version%.tag}
    yq --exit-status "has(\"$version\")" "$CHART/files/versions.yaml" >/dev/null \
      || { echo "${tag##*/} pins a kubectl for $version, which the catalog does not offer" >&2; return 1; }
  done
}
