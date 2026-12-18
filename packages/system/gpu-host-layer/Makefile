export NAME=gpu-host-layer
export NAMESPACE=cozy-$(NAME)

include ../../../hack/common-envs.mk
include ../../../hack/package.mk

test:
	helm unittest .

.PHONY: image-kubevirt-gpu-device-plugin image-gpu-host-agent image-gpu-host-labeler

# Each target rewrites values.yaml with yq -i, so they must not run at once
# under make -j.
image: image-kubevirt-gpu-device-plugin image-gpu-host-agent image-gpu-host-labeler

image-kubevirt-gpu-device-plugin:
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

image-gpu-host-agent: image-kubevirt-gpu-device-plugin
	docker buildx build -f images/gpu-host-agent/Dockerfile ../../.. \
		$(call image-tags,gpu-host-agent,v$(COZYSTACK_VERSION)) \
		$(call cache-args,gpu-host-agent) \
		--metadata-file images/gpu-host-agent.json \
		$(BUILDX_ARGS)
	IMAGE="$(REGISTRY)/gpu-host-agent:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/gpu-host-agent.json -o json -r)" \
		yq -i '.agent.image = strenv(IMAGE)' values.yaml
	rm -f images/gpu-host-agent.json

image-gpu-host-labeler: image-gpu-host-agent
	docker buildx build -f images/gpu-host-labeler/Dockerfile ../../.. \
		$(call image-tags,gpu-host-labeler,v$(COZYSTACK_VERSION)) \
		$(call cache-args,gpu-host-labeler) \
		--metadata-file images/gpu-host-labeler.json \
		$(BUILDX_ARGS)
	IMAGE="$(REGISTRY)/gpu-host-labeler:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/gpu-host-labeler.json -o json -r)" \
		yq -i '.labeler.image = strenv(IMAGE)' values.yaml
	rm -f images/gpu-host-labeler.json
