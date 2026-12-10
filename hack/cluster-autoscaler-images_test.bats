#!/usr/bin/env bats

load test_helper

setup() {
  strict_setup
  ROOT="$(cd "${BATS_TEST_DIRNAME}/.." && pwd)"
  FIXTURE="${BATS_TEST_TMPDIR}/repo"
  PKG="${FIXTURE}/packages/apps/kubernetes"
  mkdir -p "${PKG}/images" "${FIXTURE}/hack" "${BATS_TEST_TMPDIR}/bin"
  cp "${ROOT}/hack/common-envs.mk" "${ROOT}/hack/package.mk" "${FIXTURE}/hack/"
  cp "${ROOT}/packages/apps/kubernetes/Makefile" "${ROOT}/packages/apps/kubernetes/Chart.yaml" "${PKG}/"
  export BUILD_LOG="${BATS_TEST_TMPDIR}/build.log"
  export METADATA='{"containerimage.digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'
  cat > "${BATS_TEST_TMPDIR}/bin/docker" <<'SH'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$BUILD_LOG"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --metadata-file)
      printf '%s\n' "$METADATA" > "$2"
      shift
      ;;
  esac
  shift
done
SH
  chmod +x "${BATS_TEST_TMPDIR}/bin/docker"
  export PATH="${BATS_TEST_TMPDIR}/bin:${PATH}"
  export KUBECONFIG=/dev/null
}

catalog_minors() {
  MINORS="$(yq 'keys | .[] | sub("^v"; "")' "${ROOT}/packages/apps/kubernetes/files/versions.yaml")"
  [ -n "${MINORS}" ]
}

# Under `make unit-tests -j` the inherited MAKEFLAGS names jobserver
# descriptors that bats has reused, and the nested make stops with "read jobs
# pipe: Bad file descriptor". The CI workflow also exports REGISTRY.
autoscaler_make() {
  env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u CACHE_REGISTRY \
    make --directory "${PKG}" image-cluster-autoscaler COZYSTACK_VERSION=0 REGISTRY=registry.example/cozystack IMAGE_TAG=test "$@"
}

@test "autoscaler builds and stamps a matching source for every retained tenant minor" {
  autoscaler_make PUSH=0 LOAD=0
  catalog_minors
  [ "$(wc -l < "${BUILD_LOG}" | tr -d ' ')" -eq "$(printf '%s\n' ${MINORS} | wc -l | tr -d ' ')" ]
  for minor in ${MINORS}; do
    image="cluster-autoscaler-v${minor}"
    [ "${minor}" != 1.32 ] || image=cluster-autoscaler
    line="$(grep -- "--tag registry.example/cozystack/${image}:test " "${BUILD_LOG}")"
    release="$(printf '%s\n' "${line}" | sed -n 's/.* --build-arg AUTOSCALER_VERSION=\([^ ]*\) .*/\1/p')"
    [ "${release%.*}" = "${minor}" ]
    printf '%s\n' "${line}" | grep --fixed-strings -- "--cache-from type=registry,ref=registry.example/cozystack/${image}:buildcache"
    printf '%s\n' "${line}" | grep --fixed-strings -- "--metadata-file images/${image}.json"
    [ "$(cat "${PKG}/images/${image}.tag")" = "registry.example/cozystack/${image}:test@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ]
  done
}

@test "a build that reports no digest fails and keeps the committed reference" {
  cp "${ROOT}/packages/apps/kubernetes/images/cluster-autoscaler-v1.33.tag" "${PKG}/images/"
  export METADATA='{}'
  run autoscaler_make PUSH=0 LOAD=0
  [ "${status}" -ne 0 ]
  [ "$(wc -l < "${BUILD_LOG}" | tr -d ' ')" -eq 1 ]
  cmp "${ROOT}/packages/apps/kubernetes/images/cluster-autoscaler-v1.33.tag" "${PKG}/images/cluster-autoscaler-v1.33.tag"
}

@test "autoscaler fork exports are separate archives with no push" {
  autoscaler_make OCI_EXPORT_DIR="${BATS_TEST_TMPDIR}" PUSH=1 LOAD=1
  catalog_minors
  [ "$(wc -l < "${BUILD_LOG}" | tr -d ' ')" -eq "$(printf '%s\n' ${MINORS} | wc -l | tr -d ' ')" ]
  for minor in ${MINORS}; do
    image="cluster-autoscaler-v${minor}"
    [ "${minor}" != 1.32 ] || image=cluster-autoscaler
    line="$(grep -- "--tag registry.example/cozystack/${image}:test " "${BUILD_LOG}")"
    printf '%s\n' "${line}" | grep --fixed-strings -- "--output type=oci,dest=${BATS_TEST_TMPDIR}/${image}.oci.tar"
    printf '%s\n' "${line}" | grep --fixed-strings -- '--push=0 --load=0'
  done
}

prepare_chart() {
  cp -R "${ROOT}/packages/apps/kubernetes/." "${PKG}/"
  mkdir -p "${FIXTURE}/packages/library"
  cp -R "${ROOT}/packages/library/cozy-lib" "${FIXTURE}/packages/library/cozy-lib"
}

@test "every minor in the shipped catalog selects its own autoscaler" {
  prepare_chart
  versions="$(yq 'keys | .[]' "${PKG}/files/versions.yaml")"
  [ -n "${versions}" ]
  for version in ${versions}; do
    helm template test-k8s "${PKG}" --namespace tenant-test --values "${PKG}/tests/values/common.yaml" --set "version=${version}" --show-only templates/cluster-autoscaler/deployment.yaml > "${BATS_TEST_TMPDIR}/rendered.yaml"
    image="$(yq 'select(.kind == "Deployment") | .spec.template.spec.containers[0].image' "${BATS_TEST_TMPDIR}/rendered.yaml")"
    tag="${PKG}/images/cluster-autoscaler-${version}.tag"
    [ "${version}" != v1.32 ] || tag="${PKG}/images/cluster-autoscaler.tag"
    [ "${image}" = "$(cat "${tag}")" ]
  done
}

@test "a missing matching autoscaler reference fails rather than falling back" {
  prepare_chart
  printf '\n/images/cluster-autoscaler-v1.33.tag\n' >> "${PKG}/.helmignore"
  run helm template test-k8s "${PKG}" --namespace tenant-test --values "${PKG}/tests/values/common.yaml" --set version=v1.33 --show-only templates/cluster-autoscaler/deployment.yaml
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"cluster-autoscaler image for Kubernetes v1.33 is missing"* ]]
}

@test "an empty matching autoscaler reference fails rather than falling back" {
  prepare_chart
  printf '\n' > "${PKG}/images/cluster-autoscaler-v1.33.tag"
  run helm template test-k8s "${PKG}" --namespace tenant-test --values "${PKG}/tests/values/common.yaml" --set version=v1.33 --show-only templates/cluster-autoscaler/deployment.yaml
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"cluster-autoscaler image for Kubernetes v1.33 is missing"* ]]
}

# Management-cluster calls of the clusterapi provider at the release tags
# the chart builds, under cluster-autoscaler/cloudprovider/clusterapi in
# kubernetes/autoscaler:
# - informers (list, watch) on machinedeployments, machinesets,
#   machinepools, machines and the infrastructure template kind
#   (clusterapi_controller.go:448,459,480,497,881 at 1.32.7;
#   :486,497,518,535,1029 at 1.37.0)
# - the scale subresource: get and update up to 1.32
#   (clusterapi_unstructured.go:121,131 at 1.32.7), get and merge patch
#   from 1.33 on (:102,137 at 1.33.6; :106,141 at 1.37.0)
# - machines: get and update for the delete annotation
#   (clusterapi_unstructured.go:141,149,155,170 at 1.32.7;
#   :169,177,183,198 at 1.37.0)
@test "the autoscaler Role grants every management-cluster call the provider makes" {
  helm template test-k8s "${ROOT}/packages/apps/kubernetes" --namespace tenant-test --values "${ROOT}/packages/apps/kubernetes/tests/values/common.yaml" --show-only templates/cluster-autoscaler/deployment.yaml > "${BATS_TEST_TMPDIR}/rendered.yaml"
  yq 'select(.kind == "Role")' "${BATS_TEST_TMPDIR}/rendered.yaml" > "${BATS_TEST_TMPDIR}/role.yaml"
  [ -s "${BATS_TEST_TMPDIR}/role.yaml" ]
  missing=""
  while read -r group resource verbs; do
    for verb in ${verbs//,/ }; do
      covered="$(GROUP="${group}" RESOURCE="${resource}" VERB="${verb}" yq '[.rules[] | select((.apiGroups | any_c(. == strenv(GROUP))) and (.resources | any_c(. == strenv(RESOURCE))) and (.verbs | any_c(. == strenv(VERB))))] | length' "${BATS_TEST_TMPDIR}/role.yaml")"
      [ "${covered}" -gt 0 ] || missing="${missing} ${group}/${resource}:${verb}"
    done
  done <<'CALLS'
cluster.x-k8s.io machinedeployments list,watch
cluster.x-k8s.io machinesets list,watch
cluster.x-k8s.io machinepools list,watch
cluster.x-k8s.io machines get,list,update,watch
cluster.x-k8s.io machinedeployments/scale get,update,patch
infrastructure.cluster.x-k8s.io kubevirtmachinetemplates list,watch
CALLS
  if [ -n "${missing}" ]; then echo "FAIL: Role lacks${missing}"; false; fi
}

@test "no autoscaler is pinned for a minor the catalog does not offer" {
  catalog_minors
  for tag in "${ROOT}"/packages/apps/kubernetes/images/cluster-autoscaler*.tag; do
    case "${tag##*/}" in
      cluster-autoscaler.tag) minor=1.32 ;;
      *) minor="${tag##*/cluster-autoscaler-v}"; minor="${minor%.tag}" ;;
    esac
    printf '%s\n' ${MINORS} | grep -qxF "${minor}" || { echo "FAIL: ${tag##*/} pins an autoscaler for ${minor}, which the catalog does not offer"; false; }
  done
}
