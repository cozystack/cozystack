#!/usr/bin/env bash
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
export COZY_UPGRADE_CONTEXT=synthetic COZY_UPGRADE_TENANT_CONTEXT=synthetic COZY_UPGRADE_KC=synthetic
cozy_guard_helmrelease() { :; }
# CAPTURE is before or after. After the upgrade the migration has written a class
# into the pools, which their values and GET carry; that alone is no change.
kubectl() {
  local args=" $* " uid=stable version=v1.35.6 provider=kubevirt://stable phase=Running generation=1 bootstrap=bootstrap class='' template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN"' node_ready=True
  [ "$CAPTURE" = before ] || class=',"workerClassName":"talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"'
  [ "${BEFORE:-}" != classed ] || class=',"workerClassName":"talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"'
  case "${MUTATION:-}" in
    uid) uid=replaced ;;
    version) version=v1.35.7 ;;
    provider) provider=kubevirt://replacement ;;
    not-ready) phase=Pending ;;
    generation) generation=2 ;;
    template) bootstrap="bootstrap-renamed" ;;
    template-spec) template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN","replicas":2' ;;
    node-not-ready) node_ready=False ;;
    node-foreign-provider) provider=aws://stable ;;
  esac
  # A KubeVirt restart replaces the VMI alone, and a VM spec change need not
  # touch the Machine: each must show without a Machine replacement.
  case "${MUTATION:-}:$args" in
    vmi-uid:*' get virtualmachineinstances '*) uid=restarted ;;
    vm-spec:*' get virtualmachines '*) version=v1.35.6-changed ;;
  esac
  case "$args" in
    *' get virtualmachines --selector '*) echo "deployment labels belong to the VM template" >&2; return 1 ;;
    *' get machinedeployments.v1beta1.cluster.x-k8s.io --selector '*) echo "CAPI puts deployment-name on a MachineDeployment's selector and template, not on the object" >&2; return 1 ;;
    *' get machinedeployments.v1beta1.cluster.x-k8s.io --output json '*)
      jq --null-input --arg uid "$uid" --arg version "$version" --argjson generation "$generation" '["example-md0","example-custom","other-md0"] | {items:map({kind:"MachineDeployment",metadata:{name:("kubernetes-"+.),uid:($uid+.),generation:$generation,labels:{"cluster.x-k8s.io/cluster-name":"kubernetes-example"}},spec:{template:{metadata:{labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-"+.)}},spec:{version:$version}}},status:{v1beta2:{readyReplicas:1}}})}' ;;
    *' get machines.v1beta1.cluster.x-k8s.io --selector '*|*' get virtualmachines '*|*' get virtualmachineinstances '*)
      jq --null-input --arg phase "$phase" --arg uid "$uid" --arg version "$version" '["md0","custom"] | {items:map({metadata:{name:.,uid:($uid+.),labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-example-"+.)}},spec:{template:{metadata:{labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-example-"+.)}},spec:{version:$version,volumes:[{cloudInitNoCloud:{userData:"DO_NOT_EXPORT_BOOTSTRAP_TOKEN"}}]}}},status:{nodeRef:{name:.},phase:$phase,conditions:[{type:"Ready",status:"True"}],v1beta2:{readyReplicas:1}}})}' ;;
    *' get machinedeployments.v1beta1.cluster.x-k8s.io '*) printf '{"spec":{"template":{"spec":{"bootstrap":{"configRef":{"name":"%s"}},"infrastructureRef":{"name":"infrastructure"}}}}}\n' "$bootstrap" ;;
    *' get talosconfigtemplates.'*|*' get kubevirtmachinetemplates.'*) printf '{"metadata":{"uid":"%s"},"spec":{%s}}\n' "$uid" "$template_spec" ;;
    *' get kuberneteses.'*) printf '{"metadata":{"uid":"%s"},"spec":{"version":"v1.35","credential":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN"}}\n' "$uid" ;;
    *' get kubernetesnodeses.'*)
      if [ "${MUTATION:-}" = get-defaults ]; then
        printf '{"metadata":{"uid":"%s"},"spec":{"version":"v1.35","credential":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN"%s}}\n' "$uid" "$class"
      else
        printf '{"metadata":{"uid":"%s"},"spec":{"version":"v1.35","talos":{"version":"v1.13.6"},"credential":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN"%s}}\n' "$uid" "$class"
      fi ;;
    *' get helmrelease kubernetes-example '*)
      local parent_values='{"version":"v1.35"}'
      [ "${MUTATION:-}" != parent-values ] || parent_values='{"version":"v1.36"}'
      printf '{"metadata":{"uid":"%s"},"spec":{"values":%s},"status":{"conditions":[{"type":"Ready","status":"True"}]}}\n' "$uid" "$parent_values" ;;
    *' get helmrelease '*) printf '{"metadata":{"uid":"%s"},"spec":{"values":{"version":"v1.35"%s}},"status":{"conditions":[{"type":"Ready","status":"True"}]}}\n' "$uid" "$class" ;;
    *' get node '*) printf '{"metadata":{"uid":"%s","name":"node"},"spec":{"providerID":"%s"},"status":{"conditions":[{"type":"Ready","status":"%s"}]}}\n' "$uid" "$provider" "$node_ready" ;;
    *' get pod '*) printf '{"metadata":{"uid":"%s"},"spec":{"nodeName":"node"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}\n' "$uid" ;;
    *) echo "unexpected synthetic request: $args" >&2; return 1 ;;
  esac
}
work=$(mktemp -d)
rc=0
CAPTURE=before cozy_worker_upgrade_snapshot example "$work/before" before || rc=$?
export MUTATION=${1:-}
[ "$rc" -ne 0 ] || CAPTURE=after cozy_worker_upgrade_snapshot example "$work/after" || rc=$?
if [ "$rc" -eq 0 ]; then
  if grep --recursive --quiet DO_NOT_EXPORT_BOOTSTRAP_TOKEN "$work"; then
    echo "sensitive bootstrap content was exported" >&2
    rc=2
  else
    printf '%s\n' 'snapshots complete'
    diff --recursive "$work/before" "$work/after" || rc=$?
  fi
fi
rm -rf "$work"
exit "$rc"
