#!/usr/bin/env bats
# The hoster's recipe for a Kairos GPU worker disk,
# packages/apps/kubernetes-nodes/images/kairos-worker-nvidia. CI has no NVIDIA
# driver, so the image's own test stage runs only where a hoster builds it.
# These tests run the recipe's Makefile against a stub docker and a copy of the
# image directory whose platform refs are replaced with probes: the disk has to
# be the platform's own worker OS, under the tag the pool chart asks for.
#
# Requires: make.

load test_helper

ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
BASE=registry.example.org/platform/kairos-worker-base:v1.99.7-0123456789ab@sha256:aaaa
TOOLCHAIN=registry.example.org/platform/hadron-toolchain:v9.9.9@sha256:bbbb
AURORABOOT=registry.example.org/platform/auroraboot:v9.9.9@sha256:cccc

# make_fixture <dir>: the chart's image directory with probe refs, a driver
# next to a file that must stay behind, and a docker that logs its arguments
# and writes the raw disk AuroraBoot would.
make_fixture() {
  chart="$1/packages/apps/kubernetes-nodes"
  mkdir -p "$chart" "$1/bin" "$1/downloads"
  cp -R "$ROOT/packages/apps/kubernetes-nodes/images" "$chart/images"
  sed "s|^AURORABOOT_IMAGE := .*|AURORABOOT_IMAGE := $AURORABOOT|" \
    "$ROOT/packages/apps/kubernetes-nodes/Makefile" > "$chart/Makefile"
  sed "s|^ARG HADRON_TOOLCHAIN_IMAGE=.*|ARG HADRON_TOOLCHAIN_IMAGE=$TOOLCHAIN|" \
    "$ROOT/packages/apps/kubernetes-nodes/images/kairos-worker/Dockerfile" > "$chart/images/kairos-worker/Dockerfile"
  printf '%s\n' "$BASE" > "$chart/images/kairos-worker-base-v1.99.tag"
  printf '%s\n' "registry.example.org/platform/kairos-worker:v1.99.7-0123456789ab@sha256:dddd" \
    > "$chart/images/kairos-worker-v1.99.tag"
  printf 'driver\n' > "$1/downloads/NVIDIA-Linux-x86_64-1.2.3.run"
  printf 'private\n' > "$1/downloads/token.tok"
  cat > "$1/bin/docker" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_LOG"
previous=
# docker buildx build <context>: without --file it reads the context's Dockerfile.
file="$3/Dockerfile"
for arg in "$@"; do
  case "$arg" in
    nvidia=*) ls "${arg#nvidia=}" >> "$DRIVER_LOG" ;;
    *:/aurora) printf 'raw\n' > "${arg%:/aurora}/disk.raw" ;;
    */context) ls "$arg/amd64" >> "$DISK_LOG" ;;
  esac
  if [ "$previous" = --file ]; then
    file="$arg"
  fi
  previous="$arg"
done
if [ "$1 $2" = "buildx build" ] && [ ! -f "$file" ]; then
  echo "docker: no file $file" >&2
  exit 1
fi
STUB
  chmod +x "$1/bin/docker"
}

# recipe <dir> <make arguments...>
recipe() {
  dir="$1"
  shift
  DOCKER_LOG="$dir/docker.log" DRIVER_LOG="$dir/driver.log" DISK_LOG="$dir/disk.log" PATH="$dir/bin:$PATH" \
    make --no-print-directory --directory "$dir/packages/apps/kubernetes-nodes/images/kairos-worker-nvidia" "$@"
}

@test "the GPU disk is built from the platform's pinned refs under the tag the pool chart asks for" {
  dir="$(mktemp -d)"
  make_fixture "$dir"
  mkdir "$dir/my files"
  cp "$dir/downloads/NVIDIA-Linux-x86_64-1.2.3.run" "$dir/my files/driver 1.run"

  # Docker setups often export BASE_IMAGE for an image of their own.
  BASE_IMAGE=registry.example.org/other/base:1 recipe "$dir" image MINOR=v1.99 \
    DISK_REPO=registry.example.org:5000/hoster/gpu NVIDIA_RUN="$dir/my files/driver 1.run"

  cat "$dir/docker.log"
  # The layer is built twice, the test stage first, on the same inputs.
  [ "$(grep -c -F -e "BASE_IMAGE=$BASE" "$dir/docker.log")" -eq 2 ]
  [ "$(grep -c -F -e "HADRON_TOOLCHAIN_IMAGE=$TOOLCHAIN" "$dir/docker.log")" -eq 2 ]
  sed -n 1p "$dir/docker.log" | grep -q -F -e '--target test'
  # The disk is made from the second build, with the platform's own first boot.
  os="$(sed -n '2s/.* --tag \([^ ]*\) .*/\1/p' "$dir/docker.log")"
  [ -n "$os" ]
  sed -n 2p "$dir/docker.log" | grep -q -F -e '--provenance=false'
  sed -n 3p "$dir/docker.log" > "$dir/run.log"
  grep '^run ' "$dir/run.log" | grep -q -F -e "$AURORABOOT"
  grep -q -F -e "container_image=docker://$os " "$dir/run.log"
  grep -q -F -e "/images/kairos-worker/disk.yaml:/config.yaml:ro" "$dir/run.log"
  grep -q -F -e '--cloud-config /config.yaml' "$dir/run.log"
  grep -q -x -F -e "image rm $os" "$dir/docker.log"
  tail -n 1 "$dir/docker.log" | grep -q -F -e '--tag registry.example.org:5000/hoster/gpu:v1.99.7-0123456789ab'
  [ "$(cat "$dir/disk.log")" = disk.raw ]
  rm -rf "$dir"
}

@test "the GPU disk recipe hands the build only the driver and pushes nothing" {
  dir="$(mktemp -d)"
  make_fixture "$dir"

  recipe "$dir" image MINOR=v1.99 DISK_REPO=registry.example.org/hoster/gpu \
    NVIDIA_RUN="$dir/downloads/NVIDIA-Linux-x86_64-1.2.3.run"

  cat "$dir/driver.log"
  [ "$(sort -u "$dir/driver.log")" = driver.run ]
  if grep -E '(^| )(--)?push( |=|$)|push=true|type=registry' "$dir/docker.log"; then
    echo "FAIL: the recipe pushes an image that carries the driver" >&2
    false
  fi
  [ -z "$(find "$dir" -name driver.run)" ]
  rm -rf "$dir"
}

@test "the GPU disk recipe stops before any build when an input is missing" {
  dir="$(mktemp -d)"
  make_fixture "$dir"
  run_file="$dir/downloads/NVIDIA-Linux-x86_64-1.2.3.run"
  repo=registry.example.org/hoster/gpu

  for args in "DISK_REPO=$repo NVIDIA_RUN=$run_file" \
              "MINOR=v1.99 NVIDIA_RUN=$run_file" \
              "MINOR=v1.99 DISK_REPO=$repo" \
              "MINOR=v1.99 DISK_REPO=$repo:v1 NVIDIA_RUN=$run_file" \
              "MINOR=v1.98 DISK_REPO=$repo NVIDIA_RUN=$run_file" \
              "MINOR=v1.99 DISK_REPO=$repo NVIDIA_RUN=$dir/downloads/absent.run"; do
    # shellcheck disable=SC2086 # each word is one make argument
    if recipe "$dir" image $args > "$dir/out" 2>&1; then
      echo "FAIL: built with: $args" >&2
      false
    fi
    grep -q -E 'MINOR|NVIDIA_RUN|DISK_REPO' "$dir/out"
    [ ! -e "$dir/docker.log" ]
  done
  rm -rf "$dir"
}

# The guest side of the GPULICENSE CD-ROM is one published script, the same for
# VMs and workers (cozystack/website static/examples/vgpu-guest/v1), so a fix
# there has to arrive here as a new copy and not as an edit of this one.
@test "the vGPU license script of the GPU disk is the published one, at the path its unit runs" {
  image="$ROOT/packages/apps/kubernetes-nodes/images/kairos-worker-nvidia"
  unit="$image/rootfs-vgpu/usr/lib/systemd/system/cozystack-vgpu-license.service"

  path="$(sed -n 's/^ExecStart=//p' "$unit")"
  [ "$path" = /usr/libexec/cozystack-vgpu-license ]
  sum="$(cksum -a sha256 "$image/rootfs-vgpu$path" 2>/dev/null | sed 's/.*= //' || true)"
  [ -n "$sum" ] || sum="$(sha256sum "$image/rootfs-vgpu$path" | awk '{print $1}')"
  [ "$sum" = fe03717fd25ef4692b286296ba19ec79bb52cc99ce41ae16412a0602d869c3d0 ]
}

@test "a worker without a license disk says so in the journal and still starts" {
  dir="$(mktemp -d)"
  unit="$ROOT/packages/apps/kubernetes-nodes/images/kairos-worker-nvidia/rootfs-vgpu/usr/lib/systemd/system/cozystack-vgpu-license.service"

  # systemd hands the text between the quotes to the shell.
  check="$(sed -n "s|^ExecStartPost=/bin/sh -c '\(.*\)'\$|\1|p" "$unit" | sed "s|/run/|$dir/run/|g")"
  [ -n "$check" ]
  mkdir -p "$dir/run/cozystack-vgpu-license/token"
  out="$(sh -c "$check")"
  printf '%s\n' "$out" | grep -q 'GPULICENSE'
  printf '%s\n' "$out" | grep -q 'unlicensed'

  touch "$dir/run/cozystack-vgpu-license/token/client_configuration_token.tok"
  [ -z "$(sh -c "$check")" ]
  rm -rf "$dir"
}
