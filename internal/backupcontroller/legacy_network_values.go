// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// A backup keeps the release values of its time. One taken before the platform's
// migration 73 names VPCs and additional networks under keys the charts refuse
// now, and that migration does not run again for a release a restore brings
// back. The restore therefore moves the values itself, by the migration's
// rules: TestMoveLegacyNetworkValues_MatchesMigration73 runs both on the same
// values.

const (
	kubernetesNodesAppKind = "KubernetesNodes"
	// What the vm-instance chart puts on the template of a VM it runs on the
	// cozyplane variant: the VM's own PortClaim, and the VPC of its pod
	// interface when that is not the default network.
	podVPCAnnotation    = "sdn.cozystack.io/vpc"
	portClaimAnnotation = "sdn.cozystack.io/port-claim"
)

var vpcGroupKind = schema.GroupKind{Group: "sdn.cozystack.io", Kind: "VPC"}

var (
	legacyNetworkKeys = map[string][]string{
		vmInstanceKind:         {"primaryNetwork", "networks", "subnets", "routeTable"},
		kubernetesAppKind:      {"network"},
		kubernetesNodesAppKind: {"network", "routeTable"},
	}
	networkKeys = map[string][]string{
		vmInstanceKind:         {"primaryInterface", "additionalInterfaces"},
		kubernetesAppKind:      {"vpc"},
		kubernetesNodesAppKind: {"vpc"},
	}
)

// podNetwork is what is known of the network a VM's pod interface was on when
// the backup was taken.
type podNetwork struct {
	Known bool
	// VPC is the name of the VPC object, empty for the default network.
	VPC string
}

// moveLegacyNetworkValues returns values with the keys the charts read now, or
// nil when they set none of the old ones. A non-empty refusal says why the
// values cannot be moved without guessing.
func moveLegacyNetworkValues(kind string, values map[string]any, cozyplane bool, pod podNetwork) (moved map[string]any, refusal string) {
	old := keysSet(values, legacyNetworkKeys[kind])
	if len(old) == 0 {
		return nil, ""
	}
	if current := keysSet(values, networkKeys[kind]); len(current) > 0 {
		return nil, fmt.Sprintf("the backed-up values set %s together, so which of them is meant is not known", strings.Join(append(old, current...), ", "))
	}
	values = runtime.DeepCopyJSON(values)
	if kind == vmInstanceKind {
		return moveVMValues(values, cozyplane, pod)
	}
	return moveClusterValues(values), ""
}

func moveVMValues(values map[string]any, cozyplane bool, pod podNetwork) (map[string]any, string) {
	primary, _ := values["primaryNetwork"].(map[string]any)
	further := legacyNetworkList(values)
	if name, _ := primary["name"].(string); name == "" && cozyplane && len(further) > 0 {
		// Up to v1.8 the first network was the pod interface's VPC. Builds
		// after it read the same entry as an additional interface.
		first, _ := further[0]["name"].(string)
		if !pod.Known {
			return nil, fmt.Sprintf("the backup does not tell whether network %q is that of the VM's pod interface or of an additional one", first)
		}
		if pod.VPC == vpcNamePrefix+first {
			primary = compactValues(primary)
			maps.Copy(primary, further[0])
			further = further[1:]
		}
	}

	primaryInterface := vpcInterface(primary)
	if table := values["routeTable"]; !blankValue(table) {
		vpc, _ := primaryInterface["vpc"].(map[string]any)
		if vpc == nil {
			vpc = map[string]any{}
		}
		vpc["routeTable"] = table
		primaryInterface["vpc"] = vpc
	}
	additional := make([]any, 0, len(further))
	for _, network := range further {
		if cozyplane {
			additional = append(additional, vpcInterface(network))
			continue
		}
		network["networkAttachment"] = network["name"]
		delete(network, "name")
		additional = append(additional, compactValues(network))
	}

	for _, key := range legacyNetworkKeys[vmInstanceKind] {
		delete(values, key)
	}
	if len(primaryInterface) > 0 {
		values["primaryInterface"] = primaryInterface
	}
	if len(additional) > 0 {
		values["additionalInterfaces"] = additional
	}
	return values, ""
}

// moveClusterValues keeps an empty securityGroups: the KubernetesNodes input
// digest hashes it, and a pool whose digest changes rolls its workers.
func moveClusterValues(values map[string]any) map[string]any {
	network, _ := values["network"].(map[string]any)
	vpc := map[string]any{}
	for key, value := range network {
		if value != nil && value != "" {
			vpc[key] = value
		}
	}
	if table := values["routeTable"]; !blankValue(table) {
		vpc["routeTable"] = table
	}
	delete(values, "network")
	delete(values, "routeTable")
	if len(vpc) > 0 {
		values["vpc"] = vpc
	}
	return values
}

// legacyNetworkList returns the entries of networks, or of the older subnets
// when networks is empty.
func legacyNetworkList(values map[string]any) []map[string]any {
	list, _ := values["networks"].([]any)
	if len(list) == 0 {
		list, _ = values["subnets"].([]any)
	}
	var out []map[string]any
	for _, item := range list {
		if entry, ok := item.(map[string]any); ok {
			out = append(out, entry)
		}
	}
	return out
}

// vpcInterface returns an old network entry as an interface in a VPC.
func vpcInterface(network map[string]any) map[string]any {
	out := compactValues(network)
	vpc := map[string]any{}
	for _, key := range []string{"name", "securityGroups"} {
		if value, ok := out[key]; ok {
			vpc[key] = value
			delete(out, key)
		}
	}
	if len(vpc) > 0 {
		out["vpc"] = vpc
	}
	return out
}

func compactValues(in map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range in {
		if !blankValue(value) {
			out[key] = value
		}
	}
	return out
}

func blankValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

func keysSet(values map[string]any, keys []string) []string {
	var set []string
	for _, key := range keys {
		if !blankValue(values[key]) {
			set = append(set, key)
		}
	}
	return set
}

// moveRestoredVMValues moves the values of the VMInstance release Velero has
// restored. It runs before the release is renamed or resumed: until its values
// are moved the chart refuses to render it, so the restored VM and its
// PortClaims stay as Velero left them. refusal is set when the values had to
// be left alone; the chart goes on refusing the release then, rather than
// putting the VM on a network nobody chose.
func (r *RestoreJobReconciler) moveRestoredVMValues(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, ur *runtime.RawExtension, target restoreTarget) (refusal string, err error) {
	if backup.Spec.ApplicationRef.Kind != vmInstanceKind {
		return "", nil
	}
	source := vmNamePrefix + backup.Spec.ApplicationRef.Name
	names := []string{source}
	if renamed := vmNamePrefix + target.AppName; renamed != source {
		// A pass after the rename finds the release under its new name.
		names = append(names, renamed)
	}
	hrClient := r.Resource(helmReleaseGVR).Namespace(target.Namespace)
	for _, name := range names {
		// helm-controller writes to the restored release too.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			refusal = ""
			hr, err := hrClient.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			values, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")
			if len(keysSet(values, legacyNetworkKeys[vmInstanceKind])) == 0 {
				return nil
			}
			cozyplane, err := r.servesVPCs()
			if err != nil {
				return err
			}
			var pod podNetwork
			if cozyplane {
				if pod, err = r.backedUpPodNetwork(ctx, ur, target.Namespace, source); err != nil {
					return err
				}
			}
			moved, why := moveLegacyNetworkValues(vmInstanceKind, values, cozyplane, pod)
			if why != "" {
				refusal = fmt.Sprintf("HelmRelease %s keeps values from before the VPC keys were renamed: %s. Move them by hand as the release's message says", name, why)
				return nil
			}
			if err := unstructured.SetNestedMap(hr.Object, moved, "spec", "values"); err != nil {
				return err
			}
			if _, err := hrClient.Update(ctx, hr, metav1.UpdateOptions{}); err != nil {
				return err
			}
			r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "MoveValues",
				fmt.Sprintf("Moved the network values of HelmRelease %s to the keys its chart reads now", name))
			return nil
		})
		switch {
		case errors.IsNotFound(err):
			continue
		case err != nil:
			return "", fmt.Errorf("move the network values of HelmRelease %s: %w", name, err)
		}
		return refusal, nil
	}
	return "", nil
}

// servesVPCs reports whether the cluster runs the cozyplane networking variant,
// by the test the charts use. A discovery error is returned, so that an API
// server that is down does not pass for another variant.
func (r *RestoreJobReconciler) servesVPCs() (bool, error) {
	_, err := r.RESTMapping(vpcGroupKind, "v1alpha1")
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the %s API: %w", vpcGroupKind.Group, err)
	}
	return true, nil
}

// backedUpPodNetwork returns the network of the VM's pod interface at backup
// time: the one its own PortClaim, named after the release, was recorded with,
// else the one the restored VirtualMachine was rendered with. Backups taken by
// v1.8 record no claims.
func (r *RestoreJobReconciler) backedUpPodNetwork(ctx context.Context, ur *runtime.RawExtension, ns, release string) (podNetwork, error) {
	if res := getVMInstanceResources(ur); res != nil {
		for _, claim := range res.PortClaims {
			if claim.Name == release {
				return podNetwork{Known: true, VPC: vpcNamePrefix + claim.Network}, nil
			}
		}
	}
	vm, err := r.Resource(virtualMachineGVR).Namespace(ns).Get(ctx, release, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return podNetwork{}, nil
	}
	if err != nil {
		return podNetwork{}, fmt.Errorf("read VirtualMachine %s: %w", release, err)
	}
	annotations, _, _ := unstructured.NestedStringMap(vm.Object, "spec", "template", "metadata", "annotations")
	_, claimed := annotations[portClaimAnnotation]
	vpc := annotations[podVPCAnnotation]
	return podNetwork{Known: claimed || vpc != "", VPC: vpc}, nil
}

// moveKubernetesReleaseValues moves the values of a HelmRelease recorded with a
// Kubernetes backup, the cluster's own or a worker pool's.
func moveKubernetesReleaseValues(release map[string]any) error {
	hr := &unstructured.Unstructured{Object: release}
	kind := hr.GetLabels()[appKindLabel]
	if kind == "" {
		// The label postdates some releases.
		switch chart, _, _ := unstructured.NestedString(release, "spec", "chartRef", "name"); chart {
		case "cozystack-kubernetes-application-kubevirt-kubernetes":
			kind = kubernetesAppKind
		case "cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes":
			kind = kubernetesNodesAppKind
		}
	}
	if kind != kubernetesAppKind && kind != kubernetesNodesAppKind {
		return nil
	}
	values, _, _ := unstructured.NestedMap(release, "spec", "values")
	moved, refusal := moveLegacyNetworkValues(kind, values, false, podNetwork{})
	if refusal != "" {
		return fmt.Errorf("HelmRelease %s: %s", hr.GetName(), refusal)
	}
	if moved == nil {
		return nil
	}
	return unstructured.SetNestedMap(release, moved, "spec", "values")
}
