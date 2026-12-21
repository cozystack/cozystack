#!/usr/bin/env bats
# The capi-providers-cpprovider `image` target stamps the kamaji reference into
# three places: images/<name>.tag, files/control-plane-components.yaml and the
# files/components.gz the chart ships. hack/retry-throttled.sh can run the
# target again in the same tree, so a second run has to restamp all three
# rather than leave the first run's digest in the manifests.
#
# Runs the real target in a copy of the package, against a fake `docker` that
# writes the buildx metadata file with the digest in FAKE_DIGEST.

load test_helper

setup() {
  strict_setup
  work="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$work/hack" "$work/packages/system" "$work/bin"
  cp hack/common-envs.mk hack/package.mk "$work/hack/"
  cp -R packages/system/capi-providers-cpprovider "$work/packages/system/"
  pkg="$work/packages/system/capi-providers-cpprovider"
  cat > "$work/bin/docker" <<'EOF'
#!/usr/bin/env bash
while [ "$#" -gt 0 ]; do
  if [ "$1" = --metadata-file ]; then
    printf '{"containerimage.digest":"sha256:%s"}\n' "$FAKE_DIGEST" > "$2"
  fi
  shift
done
EOF
  chmod +x "$work/bin/docker"
}

build_with() {
  FAKE_DIGEST="$1" PATH="$work/bin:$PATH" make -s -C "$pkg" image \
    REGISTRY=iad.ocir.io/ci/cozystack IMAGE_TAG=pr-1-abc COZYSTACK_VERSION=0 BUILDER=
}

@test "a second build restamps the kamaji digest in the tag, the manifest and the gzip" {
  first=$(printf 'a%.0s' $(seq 64))
  second=$(printf 'b%.0s' $(seq 64))
  build_with "$first"
  grep -qF "@sha256:$first" "$pkg/files/control-plane-components.yaml"
  build_with "$second"
  grep -qF "@sha256:$second" "$pkg/images/cluster-api-control-plane-provider-kamaji.tag"
  grep -qF "image: iad.ocir.io/ci/cozystack/cluster-api-control-plane-provider-kamaji:" "$pkg/files/control-plane-components.yaml"
  grep -qF "@sha256:$second" "$pkg/files/control-plane-components.yaml"
  gzip -dc "$pkg/files/components.gz" | grep -qF "@sha256:$second"
  for f in "$pkg/files/control-plane-components.yaml" "$pkg/images/cluster-api-control-plane-provider-kamaji.tag"; do
    if grep -qF "$first" "$f"; then echo "FAIL: $f keeps the first build's digest"; false; fi
  done
  if gzip -dc "$pkg/files/components.gz" | grep -qF "$first"; then echo "FAIL: components.gz keeps the first build's digest"; false; fi
}
