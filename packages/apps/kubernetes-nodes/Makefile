include ../../../hack/common-envs.mk
include ../../../hack/package.mk

.PHONY: test generate update image kairos-worker-disk kairos-worker-os-test kairos-worker-base kairos-worker-raw

test:
	helm unittest .

generate:
	cozyvalues-gen -m 'kubernetesnodes' -v values.yaml -s values.schema.json -r README.md -g ../../../api/apps/v1alpha1/kubernetesnodes/types.go
	../../../hack/update-crd.sh

# Copy the Kubernetes version map (files/versions.yaml, minor -> patch release)
# and the kubectl.tag used by the talos-reconcile Job from the kubernetes
# chart, which owns both. They are copied, not symlinked, so `helm package`
# bundles them; run this after either changes there.
#
# _talosconfigtemplate.tpl is not copied from anywhere: this chart owns the
# worker machine config. The TalosConfigTemplate it renders is content-hash
# named and both consumers in this chart - nodegroup.yaml, which writes
# bootstrap.configRef, and talos-reconcile-job.yaml, which creates the
# object - have to hash the same bytes.
update:
	cp ../kubernetes/files/versions.yaml files/versions.yaml
	cp ../kubernetes/images/kubectl.tag images/kubectl.tag
	$(MAKE) generate

# Kairos worker disks, one per Kubernetes minor in files/versions.yaml from
# kairosMinimumKubernetesMinor in files/kairos-defaults.json on, each with
# kubelet and kubeadm of that minor's patch. images/kairos-worker builds the
# OS, AuroraBoot turns it into a raw EFI disk per architecture, and
# images/kairos-worker-disk wraps the disks into the container disk CDI
# imports.
#
# Every minor's disk goes into one repository, kairos-worker, and the OS image
# it is made from into kairos-worker-base, both under the tag
# <Kubernetes release>-<digest of the disk inputs>, pinned in
# images/kairos-worker-<minor>.tag and images/kairos-worker-base-<minor>.tag.
# A worker pulls its disk by that tag (docs/agents/image-refs.md), so a tag is
# never pushed again, and deriving it from the inputs is what makes that hold:
# a pushing build looks the tag up first, and a minor whose disk the registry
# has is not built at all, its refs stamped from what the registry holds. A
# changed input gives a new tag, and so does any change to this Makefile from
# this comment on, which carries the recipe. The arm64 legs push
# <tag>-arm64, the twin hack/stitch-multiarch.sh joins to it.
#
# A pushing build makes each disk from the published OS image pulled back by
# digest, so the disk and the image an operator builds on are the same bytes.
# It attaches the SBOM and provenance attestations to both whatever SBOM says:
# the first push of a tag is what every later build stamps, a release
# candidate's included, and a release requires an SBOM of each image it pins.
# A build that does not push, a fork pull request's OCI export included,
# publishes neither, since only a push can publish the tag a worker pulls: it
# makes the disk from a local build of the OS and stamps nothing.
KAIROS_MINIMUM_MINOR := $(shell yq -r '.kairosMinimumKubernetesMinor | sub("^v1\\.";"")' files/kairos-defaults.json)
KAIROS_WORKER_MINORS := $(if $(KAIROS_MINIMUM_MINOR),$(shell yq -r 'keys | .[] | select((sub("^v1\\.";"") | tonumber) >= $(KAIROS_MINIMUM_MINOR))' files/versions.yaml))
# PLATFORM is empty under LOAD=1, which means the host architecture only.
KAIROS_WORKER_ARCHES := $(patsubst linux/%,%,$(subst $(comma), ,$(or $(PLATFORM),linux/$(patsubst x86_64,amd64,$(patsubst aarch64,arm64,$(shell uname -m))))))
KAIROS_WORKER_OUT := $(abspath ../../../_out/kairos-worker)
KAIROS_WORKER_REPO = $(REGISTRY)/kairos-worker
KAIROS_WORKER_BASE_REPO = $(REGISTRY)/kairos-worker-base
KAIROS_WORKER_INPUTS := $(shell { find images/kairos-worker images/kairos-worker-disk -type f | LC_ALL=C sort | xargs sha256sum; sed -n '/^\# Kairos worker disks/,$$p' Makefile; } | sha256sum | cut -c1-12)
# kairos-worker-tag <minor>
kairos-worker-tag = $(shell yq -r '."$(1)"' files/versions.yaml)-$(KAIROS_WORKER_INPUTS)$(if $(filter %-arm64,$(IMAGE_TAG)),-arm64)
AURORABOOT_IMAGE := quay.io/kairos/auroraboot:v4.8.0@sha256:b3f593b36d5dee9b4492a6c7c2535045b818b49ded500eb439c01a1b2c63a686

image: $(addprefix image-kairos-worker-,$(KAIROS_WORKER_MINORS))
	$(if $(KAIROS_WORKER_MINORS),,$(error no Kairos Kubernetes minors read from files/versions.yaml and files/kairos-defaults.json))

kairos-worker-tag-%:
	@echo "$(call kairos-worker-tag,$*)"

image-kairos-worker-%:
	rm -rf "$(KAIROS_WORKER_OUT)/$*"
	mkdir -p "$(KAIROS_WORKER_OUT)/$*"
ifeq ($(PUSH),1)
	../../../hack/registry-tag-digest.sh "$(KAIROS_WORKER_REPO):$(call kairos-worker-tag,$*)" > "$(KAIROS_WORKER_OUT)/$*/published-disk"
	../../../hack/registry-tag-digest.sh "$(KAIROS_WORKER_BASE_REPO):$(call kairos-worker-tag,$*)" > "$(KAIROS_WORKER_OUT)/$*/published-base"
	set -e; disk="$(KAIROS_WORKER_OUT)/$*/published-disk"; base="$(KAIROS_WORKER_OUT)/$*/published-base"; \
	if [ -s "$$disk" ]; then \
		[ -s "$$base" ] || { echo "$(KAIROS_WORKER_REPO):$(call kairos-worker-tag,$*) is published without its OS image" >&2; exit 1; }; \
		echo "$(KAIROS_WORKER_BASE_REPO):$(call kairos-worker-tag,$*)@$$(cat "$$base")" > images/kairos-worker-base-$*.tag; \
		echo "$(KAIROS_WORKER_REPO):$(call kairos-worker-tag,$*)@$$(cat "$$disk")" > images/kairos-worker-$*.tag; \
		echo "$(KAIROS_WORKER_REPO):$(call kairos-worker-tag,$*) is published; built nothing"; \
	else \
		$(MAKE) kairos-worker-disk KAIROS_WORKER_MINOR=$* SBOM=1; \
	fi
else
	$(MAKE) kairos-worker-disk KAIROS_WORKER_MINOR=$*
endif
	rm -rf "$(KAIROS_WORKER_OUT)/$*"

# The OS test image and the raw disk run in a sub-make per architecture: the
# raw disk loads the OS image into the docker store for AuroraBoot, and the
# store cannot hold a multi-platform index. SBOM=0 on both: the test stage
# loads nothing and is never published, so it needs no attestation, and on the
# raw disk an attestation would turn the loaded image into an index. Both
# clear OCI_EXPORT_DIR, under which common-envs.mk forces LOAD off and which
# would export a result that never leaves the runner.
KAIROS_WORKER_K8S = $(shell yq -r '."$(KAIROS_WORKER_MINOR)"' files/versions.yaml)
KAIROS_WORKER_TAG = $(call kairos-worker-tag,$(KAIROS_WORKER_MINOR))
KAIROS_WORKER_ARCH = $(patsubst linux/%,%,$(PLATFORM))
KAIROS_WORKER_OS = cozystack.local/kairos-worker-os:$(KAIROS_WORKER_MINOR)-$(KAIROS_WORKER_ARCH)
KAIROS_WORKER_RAW = $(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/$(KAIROS_WORKER_ARCH)
KAIROS_WORKER_PUBLISHED_BASE = $(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/published-base

kairos-worker-disk:
	set -e; for a in $(KAIROS_WORKER_ARCHES); do \
		$(MAKE) kairos-worker-os-test KAIROS_WORKER_MINOR=$(KAIROS_WORKER_MINOR) PLATFORM=linux/$$a PUSH=0 LOAD=0 SBOM=0 OCI_EXPORT_DIR=; \
	done
ifeq ($(PUSH),1)
	if [ -s "$(KAIROS_WORKER_PUBLISHED_BASE)" ]; then \
		echo "$(KAIROS_WORKER_BASE_REPO):$(KAIROS_WORKER_TAG)@$$(cat "$(KAIROS_WORKER_PUBLISHED_BASE)")" > images/kairos-worker-base-$(KAIROS_WORKER_MINOR).tag; \
	else \
		$(MAKE) kairos-worker-base KAIROS_WORKER_MINOR=$(KAIROS_WORKER_MINOR); \
	fi
endif
	set -e; for a in $(KAIROS_WORKER_ARCHES); do \
		$(MAKE) kairos-worker-raw KAIROS_WORKER_MINOR=$(KAIROS_WORKER_MINOR) PLATFORM=linux/$$a PUSH=0 LOAD=1 SBOM=0 OCI_EXPORT_DIR= \
			KAIROS_WORKER_BASE_PULL=$(filter 1,$(PUSH)); \
	done
	docker buildx build "$(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)" --file images/kairos-worker-disk/Dockerfile \
		--tag "$(KAIROS_WORKER_REPO):$(KAIROS_WORKER_TAG)" \
		--metadata-file "$(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/disk.json" \
		$(BUILDX_ARGS)
ifeq ($(PUSH),1)
	digest=$$(../../../hack/build-digest.sh "$(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/disk.json") && \
	echo "$(KAIROS_WORKER_REPO):$(KAIROS_WORKER_TAG)@$$digest" > images/kairos-worker-$(KAIROS_WORKER_MINOR).tag
endif

kairos-worker-os-test:
	docker buildx build images/kairos-worker --target test \
		--build-arg KUBERNETES_VERSION="$(KAIROS_WORKER_K8S)" \
		--cache-from type=registry,ref=$(CACHE_REGISTRY)/kairos-worker-os-$(KAIROS_WORKER_MINOR):$(CACHE_TAG) \
		$(BUILDX_ARGS)

kairos-worker-base:
	docker buildx build images/kairos-worker \
		--build-arg KUBERNETES_VERSION="$(KAIROS_WORKER_K8S)" \
		--tag "$(KAIROS_WORKER_BASE_REPO):$(KAIROS_WORKER_TAG)" \
		$(call cache-args,kairos-worker-os-$(KAIROS_WORKER_MINOR)) \
		--metadata-file "$(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/base.json" \
		$(BUILDX_ARGS)
	digest=$$(../../../hack/build-digest.sh "$(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/base.json") && \
	echo "$(KAIROS_WORKER_BASE_REPO):$(KAIROS_WORKER_TAG)@$$digest" > images/kairos-worker-base-$(KAIROS_WORKER_MINOR).tag

kairos-worker-raw:
ifeq ($(KAIROS_WORKER_BASE_PULL),1)
	ref="$$(sed -E 's/:[^/:@]+@/@/' images/kairos-worker-base-$(KAIROS_WORKER_MINOR).tag)"; \
	docker pull --platform "$(PLATFORM)" "$$ref" && \
	docker tag "$$ref" "$(KAIROS_WORKER_OS)" && \
	docker image rm "$$ref" >/dev/null
else
	docker buildx build images/kairos-worker --tag "$(KAIROS_WORKER_OS)" \
		--build-arg KUBERNETES_VERSION="$(KAIROS_WORKER_K8S)" \
		$(call cache-args,kairos-worker-os-$(KAIROS_WORKER_MINOR)) \
		$(BUILDX_ARGS)
endif
	mkdir -p "$(KAIROS_WORKER_RAW)"
	docker run --rm --privileged -v /var/run/docker.sock:/var/run/docker.sock \
		-v "$(KAIROS_WORKER_RAW):/aurora" -v "$(abspath images/kairos-worker/disk.yaml):/config.yaml:ro" \
		$(AURORABOOT_IMAGE) --set arch="$(KAIROS_WORKER_ARCH)" --set disable_http_server=true --set disable_netboot=true \
		--set disk.efi=true --set container_image="docker://$(KAIROS_WORKER_OS)" --set state_dir=/aurora \
		--cloud-config /config.yaml
	docker image rm "$(KAIROS_WORKER_OS)" >/dev/null
	find "$(KAIROS_WORKER_RAW)" -mindepth 1 -maxdepth 1 ! -name '*.raw' -exec rm -rf {} +
