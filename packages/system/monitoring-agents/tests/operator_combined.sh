#!/usr/bin/env bash
set -euo pipefail

chart=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
default=$(helm template monitoring "$chart" --namespace cozy-monitoring --include-crds)
if grep --quiet --extended-regexp 'kind: ValidatingWebhookConfiguration|charts/victoria-metrics-operator/|kind: CustomResourceDefinition' <<< "$default"; then
  echo 'FAIL: management agents must not install an operator, webhook or CRDs' >&2
  exit 1
fi

plain=$(helm template monitoring "$chart" --namespace cozy-monitoring --set victoria-metrics-operator.enabled=true --include-crds)
grep --quiet '^kind: CustomResourceDefinition$' <<< "$plain"
grep --quiet '^  name: vmagents.operator.victoriametrics.com$' <<< "$plain"
grep --quiet '^# Source: cozy-monitoring-agents/charts/victoria-metrics-operator/charts/crds/crds/crd.yaml$' <<< "$plain"
templated=$(helm template monitoring "$chart" --namespace cozy-monitoring --set victoria-metrics-operator.enabled=true)
if grep --quiet '^kind: CustomResourceDefinition$' <<< "$templated"; then
  echo 'FAIL: operator CRDs must be native Helm CRDs, not release templates' >&2
  exit 1
fi
if grep --quiet --extended-regexp 'charts/victoria-metrics-operator/templates/cleanup.yaml|charts/victoria-metrics-operator/charts/crds/templates/job.yaml' <<< "$plain"; then
  echo 'FAIL: combined agents must not install broad cleanup or a CRD upgrader' >&2
  exit 1
fi
