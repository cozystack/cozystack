# Cozystack installer

[Cozystack](https://cozystack.io) is an open-source platform for building clouds with managed Kubernetes clusters, virtual machines, databases, and object storage. This chart deploys the Cozystack operator, which bootstraps the platform's package management.

## Before installing

Follow the [installation documentation](https://cozystack.io/docs/) to prepare your Kubernetes cluster and nodes. Cozystack manages cluster networking and storage; this is not an application chart for an arbitrary existing cluster.

## Install the operator

Chart versions are listed on [Artifact Hub](https://artifacthub.io/packages/helm/cozystack/cozy-installer).

The example below is for a prepared Talos cluster. Set `KUBE_CONTEXT` to the target cluster's kubeconfig context and `COZYSTACK_VERSION` to the chart version you want to install.

```bash
KUBE_CONTEXT="<TARGET_CONTEXT>"
COZYSTACK_VERSION="<CHART_VERSION>"

helm upgrade --install cozystack \
  oci://ghcr.io/cozystack/cozystack/cozy-installer \
  --kube-context "$KUBE_CONTEXT" \
  --namespace cozy-system \
  --create-namespace \
  --version "$COZYSTACK_VERSION" \
  --set cozystackOperator.variant=talos
```

The operator variants are `talos` (default), `generic`, and `hosted`. For `generic`, also set `cozystack.apiServerHost` to the control-plane node's internal IP address and `cozystack.apiServerPort` to its API port (default `6443`). Follow the installation guide for your environment rather than using the Talos example unchanged.

## Configure the platform

Pass `--context "$KUBE_CONTEXT"` to every `kubectl` command in the linked guide, so configuration is applied to the same cluster as the Helm install.

Installing the operator does not configure the complete platform. Create the platform `Package` and configure networking, publishing, and storage as described in the [getting started guide](https://cozystack.io/docs/v1.6/getting-started/).

## Source and license

The source is available in [cozystack/cozystack](https://github.com/cozystack/cozystack). Cozystack is licensed under [Apache-2.0](https://github.com/cozystack/cozystack/blob/main/LICENSE).
