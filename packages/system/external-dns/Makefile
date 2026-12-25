export NAME=external-dns
export NAMESPACE=cozy-$(NAME)

# Pinned below 1.24.0: from external-dns 0.24.0 on, --server also applies inside
# the cluster and is sent the ServiceAccount token
# (kubernetes-sigs/external-dns#6736), and tenants set extraArgs themselves.
CHART_VERSION=1.23.0

include ../../../hack/package.mk

test:
	helm unittest .

update:
	rm -rf charts
	helm repo add external-dns https://kubernetes-sigs.github.io/external-dns/
	helm repo update external-dns
	helm pull external-dns/external-dns --version $(CHART_VERSION) --untar --untardir charts
