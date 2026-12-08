export NAME=gpu-host-layer
export NAMESPACE=cozy-$(NAME)

include ../../../hack/common-envs.mk
include ../../../hack/package.mk

test:
	helm unittest .

image:
	docker buildx build images/kubevirt-gpu-device-plugin \
		$(call image-tags,kubevirt-gpu-device-plugin,v$(COZYSTACK_VERSION)) \
		$(call cache-args,kubevirt-gpu-device-plugin) \
		--metadata-file images/kubevirt-gpu-device-plugin.json \
		$(BUILDX_ARGS)
	REPOSITORY="$(REGISTRY)/kubevirt-gpu-device-plugin" \
		yq -i '.devicePlugin.image.repository = strenv(REPOSITORY)' values.yaml
	TAG=$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/kubevirt-gpu-device-plugin.json -o json -r) \
		yq -i '.devicePlugin.image.tag = strenv(TAG)' values.yaml
	rm -f images/kubevirt-gpu-device-plugin.json
