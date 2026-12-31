export NAME=nri-volume-qos
export NAMESPACE=cozy-linstor

include ../../../hack/package.mk

# Pin the upstream chart by version and OCI manifest digest. The digest is the
# chart artifact at ghcr.io/piraeusdatastore/nri-volume-qos, not the plugin
# image: that one is pinned in values.yaml under nri-volume-qos.image.tag.
# Bump both together:
#   crane digest ghcr.io/piraeusdatastore/nri-volume-qos:<version>
#   crane digest quay.io/piraeusdatastore/nri-volume-qos:v<version>
NRI_VOLUME_QOS_CHART_VERSION ?= 0.1.3
NRI_VOLUME_QOS_CHART_DIGEST ?= sha256:ad0446d8f665964394b30d7526510234aae2607d8dbbfacc443d073d3e241d97

test:
	helm unittest .

update:
	rm -rf charts
	mkdir -p charts
	helm pull oci://ghcr.io/piraeusdatastore/nri-volume-qos@$(NRI_VOLUME_QOS_CHART_DIGEST) --untar --untardir charts
	@actual_version=$$(awk '/^version:/ {print $$2}' charts/nri-volume-qos/Chart.yaml | tr -d '"'); \
	if [ "$$actual_version" != "$(NRI_VOLUME_QOS_CHART_VERSION)" ]; then \
	  echo "ERROR: pulled chart version=$$actual_version but NRI_VOLUME_QOS_CHART_VERSION=$(NRI_VOLUME_QOS_CHART_VERSION). Bump both in lockstep."; \
	  exit 1; \
	fi
