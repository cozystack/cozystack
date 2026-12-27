# The worker disk of a Kairos GPU pool: the platform's Kairos worker OS with an
# NVIDIA driver, the data-center driver for GPUs attached whole (passthrough)
# or the vGPU guest driver of the host manager's branch for vGPU. The hoster
# builds it on an amd64 machine with Docker, from the checkout of the
# platform release it is about to install:
#
#   make image MINOR=v1.35 \
#     NVIDIA_RUN=/path/to/NVIDIA-Linux-x86_64-595.91.07.run \
#     DISK_REPO=registry.example.org/kairos-worker-nvidia
#
# The disk stays in the local Docker. Push it with `docker push` to a private
# registry, since it carries NVIDIA's binaries, and do so before installing the
# release. DISK_REPO is the imageRepository of a WorkerClass that lists the
# driver's mode, passthrough or vgpu, in gpu.modes; each driver needs a
# repository and a class of its own. On the new release a pool that is created,
# or that renders new machine templates, asks it for the tag of that release's
# platform disk; every other pool goes on booting the disk it has. So build one
# disk per Kubernetes minor the pools use, never push a tag twice, and keep the
# disks of earlier releases while a pool still boots them. To change the driver
# without changing the release, build into a new repository and give it a
# WorkerClass of its own.
#
# Run one build at a time on a Docker host: the image between the two steps has
# the same name in every build of a minor.
#
# The driver has to support the kernel of the worker OS: 595.91.07 builds on
# Linux 7.3. The disk gets NVIDIA's open kernel modules, which need a GPU of the
# Turing generation or later. For vGPU, NVIDIA supports them from Ada Lovelace
# on, so vGPU workers on older cards are not supported with this disk.
#
# This is not a target of the chart's Makefile because the Kairos part of that
# file, where it would belong, is an input of the platform disk's tag.
BASE_IMAGE = $(shell cat ../kairos-worker-base-$(MINOR).tag)
DISK_TAG = $(shell sed -E 's/@.*//; s/.*://' ../kairos-worker-$(MINOR).tag)
HADRON_TOOLCHAIN_IMAGE := $(shell sed -n 's/^ARG HADRON_TOOLCHAIN_IMAGE=//p' ../kairos-worker/Dockerfile)
AURORABOOT_IMAGE := $(shell sed -n 's/^AURORABOOT_IMAGE := //p' ../../Makefile)

OS_IMAGE = cozystack.local/kairos-worker-nvidia:$(MINOR)
OUT = $(abspath ../../../../../_out/kairos-worker-nvidia)/$(MINOR)
# An attestation would turn the image AuroraBoot reads into an index.
BUILD_ARGS = --provenance=false --build-context nvidia="$(OUT)/driver" \
	--build-arg BASE_IMAGE="$(BASE_IMAGE)" \
	--build-arg HADRON_TOOLCHAIN_IMAGE="$(HADRON_TOOLCHAIN_IMAGE)"

.PHONY: image check

check:
	$(if $(wildcard ../kairos-worker-base-$(MINOR).tag),,$(error MINOR has to name a Kubernetes minor the platform builds a Kairos disk for: $(patsubst ../kairos-worker-base-%.tag,%,$(wildcard ../kairos-worker-base-*.tag))))
	$(if $(DISK_REPO),,$(error DISK_REPO has to name the repository of the disk, without a tag))
	$(if $(findstring :,$(notdir $(DISK_REPO))),$(error DISK_REPO has to be the repository alone, without a tag: $(DISK_REPO)))
	$(if $(NVIDIA_RUN),,$(error NVIDIA_RUN has to name an NVIDIA driver installer, a .run file))
	@test -f "$(NVIDIA_RUN)" || { echo "NVIDIA_RUN: no file $(NVIDIA_RUN)" >&2; exit 1; }

# The driver goes into a directory of its own because a build context is sent
# whole, and a download directory holds more than the driver.
image: check
	rm -rf "$(OUT)"
	mkdir -p "$(OUT)/driver" "$(OUT)/aurora" "$(OUT)/context/amd64"
	cp "$(NVIDIA_RUN)" "$(OUT)/driver/driver.run"
	docker buildx build . --file Containerfile --target test $(BUILD_ARGS)
	docker buildx build . --file Containerfile --tag "$(OS_IMAGE)" --load $(BUILD_ARGS)
	docker run --rm --privileged \
		--volume /var/run/docker.sock:/var/run/docker.sock \
		--volume "$(OUT)/aurora:/aurora" \
		--volume "$(abspath ../kairos-worker/disk.yaml):/config.yaml:ro" \
		$(AURORABOOT_IMAGE) --set arch=amd64 --set disable_http_server=true --set disable_netboot=true \
		--set disk.efi=true --set container_image="docker://$(OS_IMAGE)" --set state_dir=/aurora \
		--cloud-config /config.yaml
	docker image rm "$(OS_IMAGE)" >/dev/null
	mv "$(OUT)"/aurora/*.raw "$(OUT)/context/amd64/"
	docker buildx build "$(OUT)/context" --file ../kairos-worker-disk/Dockerfile \
		--platform linux/amd64 --load --tag "$(DISK_REPO):$(DISK_TAG)"
	rm -rf "$(OUT)"
