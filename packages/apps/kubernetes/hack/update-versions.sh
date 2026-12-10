#!/usr/bin/env bash
# Refresh each Kubernetes minor listed in files/versions.yaml to its newest
# upstream patch release.
#
# The set of minors and the default are changed by hand: removing a minor
# needs a platform migration for the clusters still on it, and adding one
# needs kubectl and autoscaler images and a row in the Talos support matrix.
# So this never adds or drops a minor and never touches values.yaml.

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KUBERNETES_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
VERSIONS_FILE="${KUBERNETES_DIR}/files/versions.yaml"
KAMAJI_DOCKERFILE="${KUBERNETES_DIR}/../../system/kamaji/images/kamaji/Dockerfile"

for tool in curl jq skopeo; do
  if ! command -v "$tool" >/dev/null; then
    echo "Error: $tool is not installed" >&2
    exit 1
  fi
done

KAMAJI_VERSION=$(sed -n 's/^ARG VERSION=//p' "$KAMAJI_DOCKERFILE" | tr -d '"')
if [ -z "$KAMAJI_VERSION" ]; then
  echo "Error: no ARG VERSION in $KAMAJI_DOCKERFILE" >&2
  exit 1
fi

# Kamaji writes its KubeadmVersion with the patch set to zero, so only the
# minor is a ceiling: comparing whole versions would pin that minor to .0.
KAMAJI_MINOR=$(curl -fsSL "https://raw.githubusercontent.com/clastix/kamaji/${KAMAJI_VERSION}/internal/upgrade/kubeadm_version.go" \
  | sed -n 's/.*KubeadmVersion = "\(v[0-9]*\.[0-9]*\)\.[0-9]*".*/\1/p')
if [ -z "$KAMAJI_MINOR" ]; then
  echo "Error: no KubeadmVersion in Kamaji ${KAMAJI_VERSION}" >&2
  exit 1
fi
echo "Kamaji ${KAMAJI_VERSION} builds control planes up to ${KAMAJI_MINOR}"

TAGS=$(skopeo list-tags docker://registry.k8s.io/kube-apiserver \
  | jq -r '.Tags[] | select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))')

UPDATED=$(mktemp)
trap 'rm -f "$UPDATED"' EXIT

while IFS= read -r line || [ -n "$line" ]; do
  [ -n "$line" ] || continue
  minor=$(printf '%s\n' "$line" | sed -n 's/^"\(v[0-9]*\.[0-9]*\)": .*/\1/p')
  if [ -z "$minor" ]; then
    echo "Error: cannot read a minor from '$line' in $VERSIONS_FILE" >&2
    exit 1
  fi
  if [ "$(printf '%s\n' "$minor" "$KAMAJI_MINOR" | sort -V | tail -n1)" != "$KAMAJI_MINOR" ]; then
    echo "Error: $minor is above $KAMAJI_MINOR, the newest minor Kamaji ${KAMAJI_VERSION} builds" >&2
    exit 1
  fi
  latest=$(printf '%s\n' "$TAGS" | awk -v prefix="${minor}." 'index($0, prefix) == 1' | sort -V | tail -n1)
  if [ -z "$latest" ]; then
    echo "Error: registry.k8s.io lists no release of $minor" >&2
    exit 1
  fi
  echo "${minor}: ${latest}"
  printf '"%s": "%s"\n' "$minor" "$latest" >> "$UPDATED"
done < "$VERSIONS_FILE"

# Written in place rather than moved, so the file keeps its mode.
cat "$UPDATED" > "$VERSIONS_FILE"
