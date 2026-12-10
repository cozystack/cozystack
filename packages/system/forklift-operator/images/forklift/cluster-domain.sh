#!/bin/sh
# Make the Forklift operator's Ansible role honour the cluster domain.
#
# Usage: cluster-domain.sh <role-dir>   e.g. /app/roles/forkliftcontroller
#
# Upstream writes `svc.cluster.local` literally into the controller's API_HOST,
# the policy agent URL, the inventory and API hosts of forklift-api, and the
# DNS names of every serving certificate it issues. On a cluster whose domain
# is anything else those names do not resolve, the controller cannot reach its
# own inventory, and every Plan stalls on StorageMapNotReady with
# `no such host`. Cozystack's domain is configurable and defaults to cozy.local.
#
# This replaces the literal with a role variable, `cluster_domain`, defaulting
# to cluster.local so the role behaves as upstream does when nothing sets it;
# the ForkliftController in packages/system/forklift passes the platform's
# domain. It is the change proposed to kubev2v/forklift, and the checks below
# fail the image build when upstream either moves the literal or adopts a
# variable of the same name, so the patch cannot go stale unnoticed.
set -eu

role="${1:?usage: cluster-domain.sh <role-dir>}"
defaults="$role/defaults/main.yml"

if [ ! -f "$defaults" ] || [ ! -d "$role/templates" ]; then
  echo "cluster-domain: $role is not the forkliftcontroller role" >&2
  exit 1
fi
if grep -q '^cluster_domain:' "$defaults"; then
  echo "cluster-domain: the role already defines cluster_domain; drop this patch" >&2
  exit 1
fi

files="$(grep -rl 'svc\.cluster\.local' "$role/templates" || true)"
if [ -z "$files" ]; then
  echo "cluster-domain: no svc.cluster.local under $role/templates; the role changed, re-check this patch" >&2
  exit 1
fi

# Rewritten through a temporary file and copied back, so the file keeps its
# owner and mode, and the script does not depend on GNU or BSD `sed -i`.
for f in $files; do
  sed 's/svc\.cluster\.local/svc.{{ cluster_domain }}/g' "$f" > "$f.cluster-domain"
  cat "$f.cluster-domain" > "$f"
  rm -f "$f.cluster-domain"
done

printf '\n# Cluster DNS domain of the Services the role addresses and certifies.\ncluster_domain: "cluster.local"\n' >> "$defaults"

if grep -rn 'svc\.cluster\.local' "$role"; then
  echo "cluster-domain: svc.cluster.local is still present after the rewrite" >&2
  exit 1
fi
