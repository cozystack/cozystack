export NAME=hetzner-robotlb
export NAMESPACE=cozy-$(NAME)

include ../../../hack/package.mk

# The digest pins the chart artifact; the signature ties that digest to
# the upstream release workflow run for v$(ROBOTLB_CHART_VERSION). Bump
# both together with robotlb.image.tag in values.yaml.
ROBOTLB_CHART_VERSION ?= 0.2.0
ROBOTLB_CHART_DIGEST ?= sha256:13ad563f328f87ac356d41e1edea735de34f133909abcb771c8005faacb3c347

update:
	cosign verify \
	  --certificate-identity https://github.com/aenix-io/go-robotlb/.github/workflows/release.yaml@refs/tags/v$(ROBOTLB_CHART_VERSION) \
	  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
	  ghcr.io/aenix-io/charts/robotlb@$(ROBOTLB_CHART_DIGEST) > /dev/null
	rm -rf charts
	mkdir -p charts
	helm pull oci://ghcr.io/aenix-io/charts/robotlb@$(ROBOTLB_CHART_DIGEST) --untar --untardir charts
	rm -rf "charts/robotlb@$(ROBOTLB_CHART_DIGEST)"

test:
	helm unittest .
