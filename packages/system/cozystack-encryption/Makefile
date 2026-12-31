NAME=cozystack-encryption
NAMESPACE=cozy-system

include ../../../hack/common-envs.mk
include ../../../hack/package.mk

test:
	helm unittest .

image: image-cozystack-key-controller

# The key controller is built from this repository's Go code, so the build
# context is the repository root and it carries the cozystack version.
image-cozystack-key-controller:
	docker buildx build --file images/cozystack-key-controller/Containerfile ../../.. \
		$(call image-tags,cozystack-key-controller,v$(COZYSTACK_VERSION)) \
		$(call cache-args,cozystack-key-controller) \
		--metadata-file images/cozystack-key-controller.json \
		$(BUILDX_ARGS)
	IMAGE="$(REGISTRY)/cozystack-key-controller:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/cozystack-key-controller.json -o json -r)" \
		yq -i '.keyController.image = strenv(IMAGE)' values.yaml
	rm -f images/cozystack-key-controller.json
