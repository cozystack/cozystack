#!/usr/bin/env bats
# `make image-packages` in packages/core/installer publishes the packages
# artifact with `flux push artifact` and then stamps the pushed digest into
# values.yaml as platformSourceRef. The operator hands that ref to Flux, which
# pulls the artifact by digest from the registry, so a build that pushes nothing
# must leave the committed ref alone rather than stamp one that resolves nowhere.
#
# Run with: bats hack/installer-image-packages-push_test.bats. The bodies avoid
# run/$status/$output so the legacy hack/cozytest.sh translator can still run
# them, and a `!`-negated pipeline is suppressed under set -e, so negative checks
# use the `if grep -q ...; then ...; false; fi` idiom.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"

@test "image-packages pushes nothing and stamps nothing with PUSH=0" {
  out=$(env -u PUSH -u LOAD make --dry-run -C "$REPO_ROOT/packages/core/installer" image-packages PUSH=0)
  if echo "$out" | grep -q 'flux push artifact'; then echo "FAIL: PUSH=0 still pushes the packages artifact"; false; fi
  if echo "$out" | grep -q 'platformSourceRef = '; then echo "FAIL: PUSH=0 still stamps platformSourceRef"; false; fi
}

@test "image-packages pushes and stamps the digest when PUSH is left at its default" {
  out=$(env -u PUSH -u LOAD make --dry-run -C "$REPO_ROOT/packages/core/installer" image-packages)
  echo "$out" | grep -q 'flux push artifact'
  # A push the registry throttles is retried rather than failing the build.
  echo "$out" | grep -q 'hack/retry-throttled.sh flux push artifact'
  # The push archives packages/, so its own log, which a retry fills with the
  # earlier attempts' errors, is written outside it.
  # The digest is read back from the same log the push wrote, and the log is
  # removed from there: tee, awk and rm all name the one path.
  echo "$out" | grep -q 'tee \.\./\.\./\.\./_out/cozystack-packages\.log'
  echo "$out" | grep -q "awk .*'/artifact successfully pushed/.*' \.\./\.\./\.\./_out/cozystack-packages\.log"
  echo "$out" | grep -q 'rm -f \.\./\.\./\.\./_out/cozystack-packages\.log'
  if echo "$out" | grep -q 'images/cozystack-packages\.log'; then echo "FAIL: the push log is still named inside the archived packages tree"; false; fi
  echo "$out" | grep -q "platformSourceUrl = strenv(REPO)"
  echo "$out" | grep -q 'platformSourceRef = "digest=" + strenv(DIGEST)'
}

@test "the operator image and the chart are pushed again when the registry throttles" {
  out=$(env -u PUSH -u LOAD make --dry-run -C "$REPO_ROOT/packages/core/installer" image-operator chart)
  echo "$out" | grep -q 'hack/retry-throttled.sh docker buildx build -f images/cozystack-operator/Dockerfile'
  echo "$out" | grep -q 'hack/retry-throttled.sh helm push'
}
