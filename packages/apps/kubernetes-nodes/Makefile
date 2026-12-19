include ../../../hack/common-envs.mk
include ../../../hack/package.mk

.PHONY: test generate update image kairos-worker-os-test kairos-worker-base kairos-worker-raw

test:
	helm unittest .

generate:
	cozyvalues-gen -m 'kubernetesnodes' -v values.yaml -s values.schema.json -r README.md -g ../../../api/apps/v1alpha1/kubernetesnodes/types.go
	../../../hack/update-crd.sh
	go run ../../../internal/kubernetesworker/schema/updateresource --input ../../system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml --go-output ../../../internal/kubernetesworker/config/resource.json --chart-output ../../system/kubernetes-worker-classes/files/pool-resource.json

# Copy the Kubernetes version map (files/versions.yaml, minor -> patch release)
# and the kubectl.tag the reconcile Jobs use from the kubernetes chart, which
# owns both. They are copied, not symlinked, so `helm package` bundles them;
# run this after either changes there.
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
# kubelet and kubeadm of that minor's patch.
# images/kairos-worker builds the OS, AuroraBoot turns it into a raw EFI disk
# per architecture, and images/kairos-worker-disk wraps the disks into the
# container disk CDI imports. The ref of each lands in
# images/kairos-worker-<minor>.tag, for a Kairos WorkerClass to name in its
# image; the chart itself reads only the class.
#
# The OS image itself is published as kairos-worker-base-<minor>, pinned in
# images/kairos-worker-base-<minor>.tag, so an operator can build a worker
# image FROM it by digest. When the build pushes, each disk is made from that
# published image pulled back by digest, so the disk and the image an operator
# builds on are the same bytes. A build that neither pushes nor exports makes
# the disk from a local build of the OS and publishes no OS image. A build that
# exports OCI archives (OCI_EXPORT_DIR, as fork pull requests do) exports the
# OS image and stamps its tag too, but makes the disk from a separate local
# build of the OS, so there the two are not proven to be the same bytes.
NODES_PKG_TAG = $(shell awk '$$1 == "version:" {print $$2}' Chart.yaml)
KAIROS_MINIMUM_MINOR := $(shell yq -r '.kairosMinimumKubernetesMinor | sub("^v1\\.";"")' files/kairos-defaults.json)
KAIROS_WORKER_MINORS := $(if $(KAIROS_MINIMUM_MINOR),$(shell yq -r 'keys | .[] | select((sub("^v1\\.";"") | tonumber) >= $(KAIROS_MINIMUM_MINOR))' files/versions.yaml))
# PLATFORM is empty under LOAD=1, which means the host architecture only.
KAIROS_WORKER_ARCHES := $(patsubst linux/%,%,$(subst $(comma), ,$(or $(PLATFORM),linux/$(patsubst x86_64,amd64,$(patsubst aarch64,arm64,$(shell uname -m))))))
KAIROS_WORKER_OUT := $(abspath ../../../_out/kairos-worker)
AURORABOOT_IMAGE := quay.io/kairos/auroraboot:v4.8.0@sha256:b3f593b36d5dee9b4492a6c7c2535045b818b49ded500eb439c01a1b2c63a686

image: $(addprefix image-kairos-worker-,$(KAIROS_WORKER_MINORS))
	$(if $(KAIROS_WORKER_MINORS),,$(error no Kairos Kubernetes minors read from files/versions.yaml and files/kairos-defaults.json))

image-kairos-worker-%:
	rm -rf "$(KAIROS_WORKER_OUT)/$*"
	set -e; for a in $(KAIROS_WORKER_ARCHES); do \
		$(MAKE) kairos-worker-os-test KAIROS_WORKER_MINOR=$* PLATFORM=linux/$$a PUSH=0 LOAD=0 SBOM=0; \
	done
	$(if $(or $(filter 1,$(PUSH)),$(strip $(OCI_EXPORT_DIR))),$(MAKE) kairos-worker-base KAIROS_WORKER_MINOR=$*)
	set -e; for a in $(KAIROS_WORKER_ARCHES); do \
		$(MAKE) kairos-worker-raw KAIROS_WORKER_MINOR=$* PLATFORM=linux/$$a PUSH=0 LOAD=1 SBOM=0 OCI_EXPORT_DIR= \
			KAIROS_WORKER_BASE_PULL=$(filter 1,$(PUSH)); \
	done
	docker buildx build "$(KAIROS_WORKER_OUT)/$*" --file images/kairos-worker-disk/Dockerfile \
		$(call image-tags,kairos-worker-$*,$(NODES_PKG_TAG)) \
		--metadata-file "$(KAIROS_WORKER_OUT)/$*/metadata.json" \
		$(BUILDX_ARGS)
	digest=$$(../../../hack/build-digest.sh "$(KAIROS_WORKER_OUT)/$*/metadata.json") && \
	echo "$(REGISTRY)/kairos-worker-$*:$(IMAGE_TAG)@$$digest" > images/kairos-worker-$*.tag
	rm -rf "$(KAIROS_WORKER_OUT)/$*"

# The OS test image and the raw disk run in a sub-make per architecture: the
# raw disk loads the OS image into the docker store for AuroraBoot, and the
# store cannot hold a multi-platform index. SBOM=0 on both: the test stage
# loads nothing and is never published, so it needs no attestation, and on the
# raw disk an attestation would turn the loaded image into an index. The raw
# disk's sub-make clears OCI_EXPORT_DIR, under which common-envs.mk forces LOAD
# off.
KAIROS_WORKER_K8S = $(shell yq -r '."$(KAIROS_WORKER_MINOR)"' files/versions.yaml)
KAIROS_WORKER_ARCH = $(patsubst linux/%,%,$(PLATFORM))
KAIROS_WORKER_OS = cozystack.local/kairos-worker-os:$(KAIROS_WORKER_MINOR)-$(KAIROS_WORKER_ARCH)
KAIROS_WORKER_RAW = $(KAIROS_WORKER_OUT)/$(KAIROS_WORKER_MINOR)/$(KAIROS_WORKER_ARCH)

kairos-worker-os-test:
	docker buildx build images/kairos-worker --target test \
		--build-arg KUBERNETES_VERSION="$(KAIROS_WORKER_K8S)" \
		--cache-from type=registry,ref=$(CACHE_REGISTRY)/kairos-worker-os-$(KAIROS_WORKER_MINOR):$(CACHE_TAG) \
		$(BUILDX_ARGS)

kairos-worker-base:
	mkdir -p "$(KAIROS_WORKER_OUT)"
	docker buildx build images/kairos-worker \
		--build-arg KUBERNETES_VERSION="$(KAIROS_WORKER_K8S)" \
		$(call image-tags,kairos-worker-base-$(KAIROS_WORKER_MINOR),$(NODES_PKG_TAG)) \
		$(call cache-args,kairos-worker-os-$(KAIROS_WORKER_MINOR)) \
		--metadata-file "$(KAIROS_WORKER_OUT)/base-$(KAIROS_WORKER_MINOR).json" \
		$(BUILDX_ARGS)
	digest=$$(../../../hack/build-digest.sh "$(KAIROS_WORKER_OUT)/base-$(KAIROS_WORKER_MINOR).json") && \
	echo "$(REGISTRY)/kairos-worker-base-$(KAIROS_WORKER_MINOR):$(IMAGE_TAG)@$$digest" > images/kairos-worker-base-$(KAIROS_WORKER_MINOR).tag
	rm -f "$(KAIROS_WORKER_OUT)/base-$(KAIROS_WORKER_MINOR).json"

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
