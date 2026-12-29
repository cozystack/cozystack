#!/usr/bin/env bash
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
export COZY_UPGRADE_CONTEXT=synthetic COZY_UPGRADE_TENANT_CONTEXT=synthetic COZY_UPGRADE_KC=synthetic
cozy_guard_helmrelease() { :; }
# CAPTURE is before or after. After the upgrade the migration has written a class
# into the pools, which their values and GET carry; that alone is no change.
kubectl() {
  local args=" $* " uid=stable version=v1.35.6 provider=kubevirt://stable phase=Running generation=1 bootstrap=bootstrap class='' template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN","template":{"spec":{}}' node_ready=True md_change=. ms_change=.
  [ "$CAPTURE" = before ] || class=',"workerClassName":"talos"'
  [ "${BEFORE:-}" != classed ] || class=',"workerClassName":"talos"'
  case "${MUTATION:-}" in
    uid) uid=replaced ;;
    version) version=v1.35.7 ;;
    provider) provider=kubevirt://replacement ;;
    not-ready) phase=Pending ;;
    # Cluster API copies a template label or annotation from the
    # MachineDeployment into its MachineSet and bumps both generations.
    md-label)
      generation=2
      md_change='.spec.template.metadata.labels["node.cluster.x-k8s.io/node-group"] = "pool"'
      ms_change="$md_change | .metadata.labels[\"node.cluster.x-k8s.io/node-group\"] = \"pool\"" ;;
    md-annotation)
      generation=2
      md_change='.spec.template.metadata.annotations["example.com/note"] = "x"'
      ms_change=$md_change ;;
    # The API prunes such a key; it stands for whatever else template metadata
    # could carry, which the comparison does not leave out.
    md-template-metadata) md_change='.spec.template.metadata.other = "x"' ;;
    md-version) md_change='.spec.template.spec.version = "v1.35.7"' ;;
    md-bootstrap) md_change='.spec.template.spec.bootstrap.configRef.name = "bootstrap-renamed"' ;;
    md-infrastructure) md_change='.spec.template.spec.infrastructureRef.name = "infrastructure-renamed"' ;;
    md-replicas) md_change='.spec.replicas = 2' ;;
    md-strategy) md_change='.spec.strategy.rollingUpdate.maxSurge = 0' ;;
    ms-uid) ms_change='.metadata.uid = "replaced"' ;;
    ms-name) ms_change='.metadata.name += "-next"' ;;
    ms-revision) ms_change='.metadata.annotations["machinedeployment.clusters.x-k8s.io/revision"] = "2"' ;;
    ms-label) ms_change='.spec.template.metadata.labels["example.com/set-only"] = "x"' ;;
    ms-template-metadata) ms_change='.spec.template.metadata.other = "x"' ;;
    ms-version) ms_change='.spec.template.spec.version = "v1.35.7"' ;;
    ms-replicas) ms_change='.spec.replicas = 2' ;;
    md-not-ready) md_change='.status.v1beta2.readyReplicas = 0' ;;
    ms-not-ready) ms_change='.status.v1beta2.readyReplicas = 0' ;;
    template) bootstrap="bootstrap-renamed" ;;
    template-spec) template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN","template":{"spec":{}},"replicas":2' ;;
    template-hostname) template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN","template":{"spec":{"hostname":{"source":"MachineName"}}}' ;;
    template-empty-hostname) template_spec='"secret":"DO_NOT_EXPORT_BOOTSTRAP_TOKEN","template":{"spec":{"hostname":{}}}' ;;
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
      jq --null-input --arg uid "$uid" --arg version "$version" --argjson generation "$generation" '["example-md0","example-custom","other-md0"] | {items:map({kind:"MachineDeployment",metadata:{name:("kubernetes-"+.),uid:($uid+.),generation:$generation,labels:{"cluster.x-k8s.io/cluster-name":"kubernetes-example"},annotations:{"machinedeployment.clusters.x-k8s.io/revision":"1"}},spec:{replicas:1,strategy:{type:"RollingUpdate",rollingUpdate:{maxSurge:1,maxUnavailable:0}},template:{metadata:{labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-"+.)}},spec:{version:$version,bootstrap:{configRef:{name:"bootstrap"}},infrastructureRef:{name:"infrastructure"}}}},status:{v1beta2:{readyReplicas:1}}} | '"$md_change"')}' ;;
    *' get machinesets.v1beta1.cluster.x-k8s.io --selector '*)
      jq --null-input --arg uid "$uid" --arg version "$version" --argjson generation "$generation" '["md0","custom"] | {items:map({kind:"MachineSet",metadata:{name:("kubernetes-example-"+.+"-abcde"),uid:($uid+.),generation:$generation,labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-example-"+.)},annotations:{"machinedeployment.clusters.x-k8s.io/revision":"1"}},spec:{replicas:1,template:{metadata:{labels:{"cluster.x-k8s.io/deployment-name":("kubernetes-example-"+.)}},spec:{version:$version}}},status:{v1beta2:{readyReplicas:1}}} | '"$ms_change"')}' ;;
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
dir=$work/_out/cozyreport/snapshots/worker-upgrade
rc=0
CAPTURE=before cozy_worker_upgrade_snapshot example "$dir/before" before || rc=$?
export MUTATION=${1:-}
[ "$rc" -ne 0 ] || CAPTURE=after cozy_worker_upgrade_snapshot example "$dir/after" || rc=$?
if [ "$rc" -eq 0 ]; then
  if grep --recursive --quiet DO_NOT_EXPORT_BOOTSTRAP_TOKEN "$work"; then
    echo "sensitive bootstrap content was exported" >&2
    rc=2
  else
    printf '%s\n' 'snapshots complete'
    (cd "$work" && cozy_worker_upgrade_compare after) || rc=$?
  fi
fi
rm -rf "$work"
exit "$rc"
