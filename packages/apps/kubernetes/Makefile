KUBERNETES_VERSIONS = $(shell awk -F'"' '{print $$2}' files/versions.yaml)
KUBERNETES_PKG_TAG = $(shell awk '$$1 == "version:" {print $$2}' Chart.yaml)

include ../../../hack/common-envs.mk
include ../../../hack/package.mk

.PHONY: test generate update

test:
	helm unittest .
	# Schema validation rejects 2 before the template guard can run.
	helm unittest --skip-schema-validation --file tests/etcd_render_guards.yaml .

generate:
	cozyvalues-gen -m 'kubernetes' -v values.yaml -s values.schema.json -r README.md -g ../../../api/apps/v1alpha1/kubernetes/types.go
	../../../hack/update-crd.sh

update:
	hack/update-versions.sh
	make generate

image: image-kubevirt-cloud-provider image-kubevirt-csi-driver image-cluster-autoscaler image-talos-csr-signer

image-talos-csr-signer:
	docker buildx build images/talos-csr-signer \
		$(call image-tags,talos-csr-signer,$(KUBERNETES_PKG_TAG)) \
		$(call cache-args,talos-csr-signer) \
		--metadata-file images/talos-csr-signer.json \
		$(BUILDX_ARGS)
	echo "$(REGISTRY)/talos-csr-signer:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/talos-csr-signer.json -o json -r)" \
		> images/talos-csr-signer.tag
	rm -f images/talos-csr-signer.json

image-kubevirt-cloud-provider:
	docker buildx build images/kubevirt-cloud-provider \
		$(call image-tags,kubevirt-cloud-provider,$(KUBERNETES_PKG_TAG)) \
		$(call cache-args,kubevirt-cloud-provider) \
		--metadata-file images/kubevirt-cloud-provider.json \
		$(BUILDX_ARGS)
	echo "$(REGISTRY)/kubevirt-cloud-provider:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/kubevirt-cloud-provider.json -o json -r)" \
		> images/kubevirt-cloud-provider.tag
	rm -f images/kubevirt-cloud-provider.json

image-kubevirt-csi-driver:
	docker buildx build images/kubevirt-csi-driver \
		$(call image-tags,kubevirt-csi-driver,$(KUBERNETES_PKG_TAG)) \
		$(call cache-args,kubevirt-csi-driver) \
		--metadata-file images/kubevirt-csi-driver.json \
		$(BUILDX_ARGS)
	echo "$(REGISTRY)/kubevirt-csi-driver:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/kubevirt-csi-driver.json -o json -r)" \
		> images/kubevirt-csi-driver.tag
	IMAGE=$$(cat images/kubevirt-csi-driver.tag) \
		yq -i '.csiDriver.image = strenv(IMAGE)' ../../system/kubevirt-csi-node/values.yaml
	rm -f images/kubevirt-csi-driver.json


CLUSTER_AUTOSCALER_VERSIONS := 1.31.5 1.32.7 1.33.6 1.34.6 1.35.3 1.36.2 1.37.0
CLUSTER_AUTOSCALER_MINORS := $(sort $(basename $(CLUSTER_AUTOSCALER_VERSIONS)))
AUTOSCALER_IMAGE = $(if $(filter 1.32,$*),cluster-autoscaler,cluster-autoscaler-v$*)

.PHONY: image-cluster-autoscaler
image-cluster-autoscaler: $(addprefix image-cluster-autoscaler-,$(CLUSTER_AUTOSCALER_MINORS))

image-cluster-autoscaler-%:
	docker buildx build images/cluster-autoscaler \
		--build-arg AUTOSCALER_VERSION=$(filter $*.%,$(CLUSTER_AUTOSCALER_VERSIONS)) \
		$(call image-tags,$(AUTOSCALER_IMAGE),$(KUBERNETES_PKG_TAG)) \
		$(call cache-args,$(AUTOSCALER_IMAGE)) \
		--metadata-file images/$(AUTOSCALER_IMAGE).json \
		$(BUILDX_ARGS)
	digest=$$(yq --exit-status --unwrapScalar '."containerimage.digest"' images/$(AUTOSCALER_IMAGE).json) && \
		printf '%s\n' "$(REGISTRY)/$(AUTOSCALER_IMAGE):$(IMAGE_TAG)@$${digest}" > images/$(AUTOSCALER_IMAGE).tag
	rm -f images/$(AUTOSCALER_IMAGE).json

