#!/usr/bin/env bash
set -euo pipefail
# Usage: worker-upgrade-needed.sh <changed-path file>
# Prints "required" when the upgrade scenario must run, "off" otherwise.
[ "$#" -eq 1 ] && [ -f "$1" ] || { echo "worker upgrade selection requires a changed-path file" >&2; exit 1; }
pattern='^(pkg/apis/apps/v1alpha1/|pkg/registry/apps/application/|cmd/workerclass-restore/|internal/workerclass/restore/|packages/library/cozy-lib/|packages/apps/kubernetes/|packages/apps/kubernetes-nodes/|packages/system/kubernetes(-nodes)?-rd/|packages/system/kubernetes-worker-classes|packages/system/capi-providers-(bootstrap|core|infraprovider)/|packages/system/kubevirt(-operator)?/|packages/core/platform/sources/(kubernetes-(application|nodes-application|worker-classes)|capi-provider-(bootstrap-|core\.yaml|infra-kubevirt\.yaml)|kubevirt\.yaml)|packages/core/testing/Makefile|hack/(worker-upgrade|testdata/worker-upgrade|e2e-chainsaw-run\.sh|e2e-talos-image-cache\.yaml|e2e-chainsaw/(kubernetes-latest/|\.chainsaw\.yaml)|e2e-chainsaw/_lib/(run-kubernetes(-upgrade)?|talos-image-cache)\.sh)|\.github/workflows/pull-requests\.yaml)'
while IFS= read -r path || [ -n "$path" ]; do
  case "$path" in *.md|*.MD|packages/apps/kubernetes-nodes/images/kairos-worker*) continue ;; esac
  if [[ "$path" =~ $pattern ]]; then
    echo required
    exit 0
  fi
done < "$1"
echo off
