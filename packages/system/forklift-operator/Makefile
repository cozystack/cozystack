export NAME=forklift-operator
export NAMESPACE=cozy-forklift

# Upstream publishes the Forklift images for linux/amd64 only, and the images
# built here are re-hosts of them, so an arm64 build has nothing to start from.
# `override` beats any PLATFORM given on the command line, and
# hack/build-matrix.sh drops a unit that pins linux/amd64 this way from the
# arm64 leg. It must precede the include: common-envs.mk expands BUILDX_ARGS
# immediately.
override PLATFORM := linux/amd64

include ../../../hack/common-envs.mk
include ../../../hack/package.mk

# The Forklift images the operator runs on every cluster with VM import
# enabled, re-hosted in the Cozystack registry (see images/forklift/Dockerfile).
# Each name is a stage of that Dockerfile and an images/<name>.tag file, which
# templates/forklift-operator.yaml reads.
FORKLIFT_IMAGES = forklift-operator forklift-controller forklift-api forklift-validation forklift-populator-controller forklift-ova-proxy

.PHONY: test update image $(addprefix image-,$(FORKLIFT_IMAGES))

test:
	helm unittest .

image: $(addprefix image-,$(FORKLIFT_IMAGES))

$(addprefix image-,$(FORKLIFT_IMAGES)): image-%:
	docker buildx build images/forklift \
		--target $* \
		--build-arg FORKLIFT_CHANNEL=$(FORKLIFT_CHANNEL) \
		$(call image-tags,$*,v$(COZYSTACK_VERSION)) \
		$(call cache-args,$*) \
		--metadata-file images/$*.json \
		$(BUILDX_ARGS)
	echo "$(REGISTRY)/$*:$(IMAGE_TAG)@$$(yq e '."containerimage.digest"' images/$*.json -o json -r)" \
		> images/$*.tag
	rm -f images/$*.json

# Forklift release. Upstream tags container images as `release-2.11`,
# not `v2.11.x`, so we use that channel here. Bump VERSION to ride
# patch releases; bumping FORKLIFT_CHANNEL (e.g. release-2.12) is a
# breaking change that requires re-checking CRDs against vm-import.
#
# The channel tag is rebuilt daily and quay.io garbage-collects every digest
# it moves off, so a quay.io digest pinned here stops resolving within weeks
# and the operator then sits in ImagePullBackOff. The six images a cluster
# with VM import runs are therefore built by `make image` as re-hosts in the
# Cozystack registry and read from images/<name>.tag. The rest are started
# only for source types or conversion modes the migration controller never
# requests (oVirt, OpenStack, OVA, Hyper-V, guest conversion, copy offload,
# the OpenShift console and CLI download), so they keep their quay.io pins and
# age with them. must-gather and console-plugin are versioned independently
# of the operator channel upstream (no release-2.11 tag exists for them), so
# they carry their own tags (v2.7.1 / release-v2.6.7).
FORKLIFT_VERSION=v2.11.5
FORKLIFT_CHANNEL=release-2.11

update:
	rm -rf templates
	mkdir templates
	git clone --depth 1 --branch $(FORKLIFT_VERSION) https://github.com/kubev2v/forklift.git /tmp/forklift-$(FORKLIFT_VERSION)
	kubectl kustomize /tmp/forklift-$(FORKLIFT_VERSION)/operator/config/default/ > templates/forklift-operator.yaml
	rm -rf /tmp/forklift-$(FORKLIFT_VERSION)
	# Forklift kustomize emits ${VAR} placeholders for images and tunables;
	# the upstream OLM bundle substitutes them at install time. We don't use
	# OLM, so we substitute them statically against the kubev2v registry.
	sed -i 's|namespace: forklift-operator-system|namespace: $(NAMESPACE)|g' templates/forklift-operator.yaml
	sed -i 's|namespace: konveyor-forklift|namespace: $(NAMESPACE)|g' templates/forklift-operator.yaml
	# Cozystack doesn't use OLM, so WATCH_NAMESPACE (sourced from the
	# olm.targetNamespaces annotation) resolves empty and the Ansible role
	# defaults app_namespace to `konveyor-forklift`, deploying the controller
	# outside our RBAC scope. Pin it to our namespace.
	python3 -c "import re; p='templates/forklift-operator.yaml'; c=open(p).read(); c=re.sub(r'- name: WATCH_NAMESPACE\n\s*valueFrom:\n\s*fieldRef:\n\s*fieldPath: metadata.annotations\[.olm.targetNamespaces.\]', '- name: WATCH_NAMESPACE\n          value: $(NAMESPACE)', c); open(p,'w').write(c)"
	sed -i 's|$${MUST_GATHER_IMAGE}|quay.io/kubev2v/forklift-must-gather:v2.7.1@sha256:62eecec1408be00e907fbde6b13be9223fdbca116933ecba85cd87d68d6acfbb|g' templates/forklift-operator.yaml
	sed -i 's|$${UI_PLUGIN_IMAGE}|quay.io/kubev2v/forklift-console-plugin:release-v2.6.7@sha256:99c34ac714604853f4abf589e1ccddb13cd9eaf1bd1eae2c928c622deb22304d|g' templates/forklift-operator.yaml
	sed -i 's|$${CLI_DOWNLOAD_IMAGE}|quay.io/kubev2v/forklift-cli-download:release-2.11@sha256:96a2e96f0b4fde84eff6457350ed456f4b45732eaa8a61093be327e9e42a2155|g' templates/forklift-operator.yaml
	sed -i 's|$${VIRT_V2V_IMAGE}|quay.io/kubev2v/forklift-virt-v2v:release-2.11@sha256:ef42cdfb2c51097be64dd9aff8411a169e2987642a4a8b6e182a71b2ed1a2a33|g' templates/forklift-operator.yaml
	sed -i 's|$${VIRT_V2V_IMAGE_RHEL9}|quay.io/kubev2v/forklift-virt-v2v-xfs:release-2.11@sha256:6c4cd88ae302bdc427939a8192d8e064bcd29cce38460d1cafef9c0df8012cca|g' templates/forklift-operator.yaml
	sed -i 's|$${OVIRT_POPULATOR_IMAGE}|quay.io/kubev2v/ovirt-populator:release-2.11@sha256:79ca55180adbb5a26f0cac8e7dcc9f79b70e158e7a722fbbb3e64d17ed44591a|g' templates/forklift-operator.yaml
	sed -i 's|$${OPENSTACK_POPULATOR_IMAGE}|quay.io/kubev2v/openstack-populator:release-2.11@sha256:f22aff55a325ad9abf3c1f3e4be0ffb9edc6a87603b3c586322657be9bc13b78|g' templates/forklift-operator.yaml
	sed -i 's|$${OVA_PROVIDER_SERVER_IMAGE}|quay.io/kubev2v/forklift-ova-provider-server:release-2.11@sha256:9dd17f4a57fc59a35f30fd341999144f9370a220f2556b2c28167ceeecb89c29|g' templates/forklift-operator.yaml
	sed -i 's|$${VSPHERE_XCOPY_VOLUME_POPULATOR_IMAGE}|quay.io/kubev2v/vsphere-xcopy-volume-populator:release-2.11@sha256:6f56192c1e5fbd0bb3a6abd4dc815bcdb5d49dc6df2ee2bee77f7b80a3ced341|g' templates/forklift-operator.yaml
	sed -i 's|$${HYPERV_PROVIDER_SERVER_IMAGE}|quay.io/kubev2v/forklift-hyperv-provider-server:release-2.11@sha256:b343083995761a69d2984565c1c9f74d4687a09bed03b2e3599cb9fa6a0b206c|g' templates/forklift-operator.yaml
	# Tunable env vars (defaults from upstream Ansible role).
	sed -i 's|$${VIRT_V2V_DONT_REQUEST_KVM}|"false"|g' templates/forklift-operator.yaml
	sed -i 's|$${SNAPSHOT_REMOVAL_TIMEOUT}|"120"|g' templates/forklift-operator.yaml
	sed -i 's|$${SNAPSHOT_STATUS_CHECK_RATE}|"10"|g' templates/forklift-operator.yaml
	sed -i 's|$${CLEANUP_RETRIES}|"10"|g' templates/forklift-operator.yaml
	sed -i 's|$${CDI_EXPORT_TOKEN_TTL}|""|g' templates/forklift-operator.yaml
	sed -i 's|$${FILESYSTEM_OVERHEAD}|"0.055"|g' templates/forklift-operator.yaml
	sed -i 's|$${BLOCK_OVERHEAD}|"0"|g' templates/forklift-operator.yaml
	sed -i 's|$${OVIRT_OS_MAP}|""|g' templates/forklift-operator.yaml
	sed -i 's|$${VSPHERE_OS_MAP}|""|g' templates/forklift-operator.yaml
	sed -i 's|$${VIRT_CUSTOMIZE_MAP}|""|g' templates/forklift-operator.yaml
	# Drop residual Namespace resources — those are provisioned by Cozystack.
	python3 -c "content=open('templates/forklift-operator.yaml').read(); docs=content.split('---'); result=[d for d in docs if d.strip() and not any(l.strip()=='kind: Namespace' for l in d.strip().split(chr(10)))]; open('templates/forklift-operator.yaml','w').write('---'.join(result))"
	# Forklift CRDs ship Go-template literals (e.g. `{{.PlanName}}`) in
	# field descriptions/examples; Helm would try to evaluate them. Escape
	# every `{{`/`}}` as `{{\`{{\`}}`/`{{\`}}\`}}` so they survive rendering.
	python3 -c "import sys; p='templates/forklift-operator.yaml'; c=open(p).read(); c=c.replace('{{','XXLEFTXX').replace('}}','{{\`}}\`}}').replace('XXLEFTXX','{{\`{{\`}}'); open(p,'w').write(c)"
	# Point the six re-hosted images at their .tag files. This runs after the
	# escape above, which would otherwise quote the Helm expressions it writes.
	sed -i 's|$${OPERATOR_IMAGE}|{{ .Files.Get "images/forklift-operator.tag" \| trim }}|g' templates/forklift-operator.yaml
	sed -i 's|$${CONTROLLER_IMAGE}|{{ .Files.Get "images/forklift-controller.tag" \| trim }}|g' templates/forklift-operator.yaml
	sed -i 's|$${API_IMAGE}|{{ .Files.Get "images/forklift-api.tag" \| trim }}|g' templates/forklift-operator.yaml
	sed -i 's|$${VALIDATION_IMAGE}|{{ .Files.Get "images/forklift-validation.tag" \| trim }}|g' templates/forklift-operator.yaml
	sed -i 's|$${POPULATOR_CONTROLLER_IMAGE}|{{ .Files.Get "images/forklift-populator-controller.tag" \| trim }}|g' templates/forklift-operator.yaml
	sed -i 's|$${OVA_PROXY_IMAGE}|{{ .Files.Get "images/forklift-ova-proxy.tag" \| trim }}|g' templates/forklift-operator.yaml
