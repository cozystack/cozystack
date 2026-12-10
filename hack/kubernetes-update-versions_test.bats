#!/usr/bin/env bats
# Unit test: packages/apps/kubernetes/hack/update-versions.sh, run by
# `make update` in the tenant Kubernetes chart.
#
# Which minors the chart offers is decided by hand: removing one needs a
# platform migration, adding one needs images and a Talos support-matrix row.
# The script only refreshes the patch of each minor already listed, so it must
# not bring back a removed minor, move the default, or rewrite values.yaml.
#
# It runs against a copy of the chart's files in a scratch tree, with skopeo
# and curl stubbed, so no registry or GitHub is reached. One case checks the
# shipped catalog instead: with the version enums written by hand, nothing
# else ties them to the version maps.

load test_helper

setup() {
  strict_setup
  ROOT="$(cd "${BATS_TEST_DIRNAME}/.." && pwd)"
  TREE="${BATS_TEST_TMPDIR}/repo"
  PKG="${TREE}/packages/apps/kubernetes"
  mkdir -p "${PKG}/hack" "${PKG}/files" "${TREE}/packages/system/kamaji/images/kamaji" "${BATS_TEST_TMPDIR}/bin"
  cp "${ROOT}/packages/apps/kubernetes/hack/update-versions.sh" "${PKG}/hack/"
  cp "${ROOT}/packages/apps/kubernetes/values.yaml" "${ROOT}/packages/apps/kubernetes/Makefile" "${PKG}/"
  printf 'FROM scratch\nARG VERSION=26.9.4-edge\n' > "${TREE}/packages/system/kamaji/images/kamaji/Dockerfile"

  export FAKE_TAGS="${BATS_TEST_TMPDIR}/tags.json"
  export FAKE_KUBEADM_GO="${BATS_TEST_TMPDIR}/kubeadm_version.go"
  printf 'package upgrade\n\nconst (\n\tKubeadmVersion = "v1.37.0"\n)\n' > "${FAKE_KUBEADM_GO}"
  cat > "${FAKE_TAGS}" <<'JSON'
{"Repository":"registry.k8s.io/kube-apiserver","Tags":[
 "v1.31.13","v1.31.14","v1.32.12","v1.32.13","v1.33.13","v1.34.13",
 "v1.35.11","v1.35.12","v1.36.8","v1.37.3","v1.37.4","v1.37.5-rc.0","v1.38.0","v1.38.1","v1.32.9"]}
JSON
  cat > "${BATS_TEST_TMPDIR}/bin/skopeo" <<'SH'
#!/bin/sh
[ "$*" = "list-tags docker://registry.k8s.io/kube-apiserver" ] || { echo "unexpected skopeo call: $*" >&2; exit 1; }
[ -z "${FAKE_SKOPEO_FAIL:-}" ] || { echo 'unauthorized' >&2; exit 1; }
cat "$FAKE_TAGS"
SH
  cat > "${BATS_TEST_TMPDIR}/bin/curl" <<'SH'
#!/bin/sh
[ -z "${FAKE_CURL_FAIL:-}" ] || { echo "curl: (22) The requested URL returned error: 404" >&2; exit 22; }
for a in "$@"; do last="$a"; done
[ "$last" = "https://raw.githubusercontent.com/clastix/kamaji/26.9.4-edge/internal/upgrade/kubeadm_version.go" ] \
  || { echo "unexpected curl call: $*" >&2; exit 22; }
cat "$FAKE_KUBEADM_GO"
SH
  chmod +x "${BATS_TEST_TMPDIR}/bin/skopeo" "${BATS_TEST_TMPDIR}/bin/curl"
  export PATH="${BATS_TEST_TMPDIR}/bin:${PATH}"
  unset FAKE_SKOPEO_FAIL FAKE_CURL_FAIL
}

seed_versions() {
  printf '%s\n' "$@" > "${PKG}/files/versions.yaml"
  cp "${PKG}/files/versions.yaml" "${BATS_TEST_TMPDIR}/versions.before"
}

@test "refreshes each listed minor to its newest patch, in place" {
  seed_versions '"v1.37": "v1.37.3"' '"v1.36": "v1.36.8"' '"v1.32": "v1.32.12"'
  "${PKG}/hack/update-versions.sh"
  printf '%s\n' '"v1.37": "v1.37.4"' '"v1.36": "v1.36.8"' '"v1.32": "v1.32.13"' > "${BATS_TEST_TMPDIR}/expected"
  diff "${BATS_TEST_TMPDIR}/expected" "${PKG}/files/versions.yaml"
}

@test "does not bring back a minor that is no longer listed" {
  seed_versions '"v1.37": "v1.37.4"' '"v1.33": "v1.33.13"' '"v1.32": "v1.32.13"'
  "${PKG}/hack/update-versions.sh"
  if grep -q '"v1.31"\|"v1.34"\|"v1.35"' "${PKG}/files/versions.yaml"; then
    cat "${PKG}/files/versions.yaml"
    echo "a minor that was not listed came back"
    false
  fi
}

@test "leaves values.yaml and the Makefile alone" {
  seed_versions '"v1.37": "v1.37.3"' '"v1.35": "v1.35.11"'
  "${PKG}/hack/update-versions.sh"
  cmp "${ROOT}/packages/apps/kubernetes/values.yaml" "${PKG}/values.yaml"
  cmp "${ROOT}/packages/apps/kubernetes/Makefile" "${PKG}/Makefile"
}

@test "caps by the minor of KubeadmVersion, not by its patch" {
  seed_versions '"v1.37": "v1.37.3"'
  "${PKG}/hack/update-versions.sh"
  grep -qxF '"v1.37": "v1.37.4"' "${PKG}/files/versions.yaml"
}

@test "refuses a listed minor above the one Kamaji builds, and keeps the file" {
  seed_versions '"v1.38": "v1.38.0"' '"v1.37": "v1.37.3"'
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"v1.38 is above v1.37"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "refuses a listed minor with no published patch, and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"' '"v1.30": "v1.30.14"'
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"no release of v1.30"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "a failed tag listing fails the run and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"'
  export FAKE_SKOPEO_FAIL=1
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"unauthorized"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "keeps the last listed minor when the file has no final newline" {
  printf '"v1.37": "v1.37.3"\n"v1.32": "v1.32.12"' > "${PKG}/files/versions.yaml"
  "${PKG}/hack/update-versions.sh"
  printf '%s\n' '"v1.37": "v1.37.4"' '"v1.32": "v1.32.13"' > "${BATS_TEST_TMPDIR}/expected"
  diff "${BATS_TEST_TMPDIR}/expected" "${PKG}/files/versions.yaml"
}

@test "a failed Kamaji read fails the run and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"'
  export FAKE_CURL_FAIL=1
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"returned error: 404"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "refuses a line it cannot read, and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"' 'v1.36: v1.36.8'
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"cannot read a minor from 'v1.36: v1.36.8'"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "refuses Kamaji sources without a KubeadmVersion, and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"'
  printf 'package upgrade\n' > "${FAKE_KUBEADM_GO}"
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"no KubeadmVersion in Kamaji 26.9.4-edge"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "both charts offer exactly the minors of one shared version map" {
  cmp "${ROOT}/packages/apps/kubernetes/files/versions.yaml" "${ROOT}/packages/apps/kubernetes-nodes/files/versions.yaml"
  keys=$(yq 'keys | .[]' "${ROOT}/packages/apps/kubernetes/files/versions.yaml" | sort)
  [ -n "${keys}" ]
  for chart in kubernetes kubernetes-nodes; do
    enum=$(yq -r '.properties.version.enum[]' "${ROOT}/packages/apps/${chart}/values.schema.json" | sort)
    [ "${enum}" = "${keys}" ] || { echo "${chart} offers [${enum//$'\n'/ }], files/versions.yaml lists [${keys//$'\n'/ }]"; false; }
  done
}

@test "refuses a Kamaji Dockerfile without its version, and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"'
  printf 'FROM scratch\n' > "${TREE}/packages/system/kamaji/images/kamaji/Dockerfile"
  run "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"no ARG VERSION in"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}

@test "refuses to run without the tools it needs, and keeps the file" {
  seed_versions '"v1.37": "v1.37.3"'
  mkdir -p "${BATS_TEST_TMPDIR}/bare"
  ln -s "$(command -v dirname)" "${BATS_TEST_TMPDIR}/bare/dirname"
  run env PATH="${BATS_TEST_TMPDIR}/bare" /bin/bash "${PKG}/hack/update-versions.sh"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"Error: curl is not installed"* ]]
  cmp "${BATS_TEST_TMPDIR}/versions.before" "${PKG}/files/versions.yaml"
}
