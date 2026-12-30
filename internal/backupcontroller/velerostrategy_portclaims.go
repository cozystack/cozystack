package backupcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// On the cozyplane networking variant a VM keeps its VPC address and MAC
// through PortClaims rather than through OVN pod annotations. The vm-instance
// chart renders one claim per network: the claim of the pod interface
// (spec.primaryInterface) is named after the VM, that of each entry in
// spec.additionalInterfaces gets a name of its own, and each points at the VPC
// of its interface. cozyplane pins the identity in status.ip/status.mac
// at first bind, and a claim created with spec.ip/spec.mac pins exactly those.
// The chart never sets spec.ip/spec.mac, so a claim Velero recreates would get
// a fresh identity; the restore writes the recorded one into its spec instead.

var portClaimGVR = schema.GroupVersionResource{Group: "sdn.cozystack.io", Version: "v1alpha1", Resource: "portclaims"}

const (
	// portClaimGroupResource is how Velero names PortClaims in includedResources
	// and in resource modifier conditions.
	portClaimGroupResource = "portclaims.sdn.cozystack.io"
	// The vm-instance chart names the VPC of network <n> virtualprivatecloud-<n>.
	vpcNamePrefix = "virtualprivatecloud-"
	// Release label the vm-instance chart puts on its PortClaims; the default
	// Velero strategy selects the VM's objects by the same label.
	appInstanceLabel = "app.kubernetes.io/instance"
	// addressOriginAnnotation marks a PortClaim the restore created with the
	// recorded identity in its spec. The vm-instance chart refuses a claim
	// whose spec.ip its values do not ask for, to keep an address the user
	// pinned from being dropped silently; on a claim marked restored it keeps
	// the spec instead, since the VM's values never named that address.
	addressOriginAnnotation = "sdn.cozystack.io/address-origin"
	addressOriginRestored   = "restored"
)

// portClaimResource is the identity a PortClaim pinned at backup time.
type portClaimResource struct {
	// Name of the PortClaim.
	Name string `json:"name"`
	// Network is the VirtualPrivateCloud (vpc.name of the interface) the claim
	// serves.
	Network string `json:"network"`
	IP      string `json:"ip,omitempty"`
	MAC     string `json:"mac,omitempty"`
	// Pinned records that the VMInstance values at backup time set
	// the interface's ip: the address is the user's, and the
	// restored values name it again. A Backup taken before this was recorded
	// reads as not pinned.
	Pinned bool `json:"pinned,omitempty"`
}

// vmNetwork is the VirtualPrivateCloud of one interface of a VMInstance.
type vmNetwork struct {
	Name string
	// IP is the address the values pin, empty to let the network assign one.
	IP string
}

// vmNetworks returns the VPCs a VMInstance's interfaces attach to, that of
// the pod interface (spec.primaryInterface) first, then those of
// spec.additionalInterfaces. An interface on the default network or on a
// NetworkAttachmentDefinition has no PortClaim and is left out.
//
// A VM whose values the platform's migration 73 has not moved yet, such as one
// with a suspended release, still names its VPCs in primaryNetwork, networks or
// subnets. They are read too: a claim is matched by its VPC, so which interface
// an entry stands for does not matter, and without them the backup would record
// no identity for the VM.
func vmNetworks(app *unstructured.Unstructured) []vmNetwork {
	var interfaces []any
	if primary, found, _ := unstructured.NestedMap(app.Object, "spec", "primaryInterface"); found {
		interfaces = append(interfaces, primary)
	}
	additional, _, _ := unstructured.NestedSlice(app.Object, "spec", "additionalInterfaces")
	interfaces = append(interfaces, additional...)
	if primary, found, _ := unstructured.NestedMap(app.Object, "spec", "primaryNetwork"); found {
		interfaces = append(interfaces, primary)
	}
	legacy, _, _ := unstructured.NestedSlice(app.Object, "spec", "networks")
	if len(legacy) == 0 {
		legacy, _, _ = unstructured.NestedSlice(app.Object, "spec", "subnets")
	}
	interfaces = append(interfaces, legacy...)
	var networks []vmNetwork
	for _, item := range interfaces {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(m, "vpc", "name")
		if name == "" {
			name, _ = m["name"].(string)
		}
		if name != "" {
			ip, _ := m["ip"].(string)
			networks = append(networks, vmNetwork{Name: name, IP: ip})
		}
	}
	return networks
}

// isAPIAbsent reports whether err means the PortClaim API is not served, as on
// a cluster without the cozyplane networking variant.
func isAPIAbsent(err error) bool {
	return errors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// collectPortClaims returns the identity pinned to each PortClaim of a
// VMInstance, primary network first. Claims are found by the chart's release
// label and matched to the networks by VPC, so a secondary claim whose name the
// chart shortened with a hash is still found. A claim that pins nothing yet
// (the VM never ran) is left out: there is nothing to keep.
func (r *BackupJobReconciler) collectPortClaims(ctx context.Context, app *unstructured.Unstructured, ns string) ([]portClaimResource, error) {
	networks := vmNetworks(app)
	if len(networks) == 0 {
		return nil, nil
	}
	list, err := r.Resource(portClaimGVR).Namespace(ns).List(ctx, metav1.ListOptions{
		LabelSelector: appInstanceLabel + "=" + vmNamePrefix + app.GetName(),
	})
	if err != nil {
		if isAPIAbsent(err) {
			return nil, nil
		}
		return nil, err
	}
	byVPC := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		// A further address on an interface (extraAddresses) is a child claim
		// in the same VPC. It needs no record: the values name its address,
		// and its claim requests that address in the backup too.
		if parent, _, _ := unstructured.NestedMap(list.Items[i].Object, "spec", "parentRef"); parent != nil {
			continue
		}
		vpc, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "vpcRef", "name")
		if vpc != "" {
			byVPC[vpc] = &list.Items[i]
		}
	}
	var claims []portClaimResource
	for _, network := range networks {
		pc, ok := byVPC[vpcNamePrefix+network.Name]
		if !ok {
			continue
		}
		ip, _, _ := unstructured.NestedString(pc.Object, "status", "ip")
		mac, _, _ := unstructured.NestedString(pc.Object, "status", "mac")
		if ip == "" && mac == "" {
			continue
		}
		claims = append(claims, portClaimResource{Name: pc.GetName(), Network: network.Name, IP: ip, MAC: mac, Pinned: network.IP != ""})
	}
	return claims, nil
}

// withPortClaims returns ur with the PortClaims added to the VMInstance data.
func withPortClaims(ur *runtime.RawExtension, claims []portClaimResource) (*runtime.RawExtension, error) {
	if len(claims) == 0 {
		return ur, nil
	}
	var res vmInstanceResources
	if ur != nil && len(ur.Raw) > 0 {
		if err := json.Unmarshal(ur.Raw, &res); err != nil {
			return nil, fmt.Errorf("failed to decode underlying resources: %w", err)
		}
	}
	res.PortClaims = claims
	return marshalUnderlyingResources(res)
}

// keepsPortClaims reports whether a restore pins the recorded PortClaim
// identities. A copy gets fresh ones so it never collides with the source VM,
// whatever keepOriginalIpAndMac says.
func keepsPortClaims(backup *backupsv1alpha1.Backup, target restoreTarget, opts RestoreOptions) bool {
	return opts.GetKeepOriginalIpAndMac() && !target.IsCopy && backup.Spec.ApplicationRef.Kind == vmInstanceKind
}

// withoutPortClaims leaves PortClaims out of a Velero Restore. Velero maps the
// namespace of a restored object but not the one its spec.vpcRef names, and a
// claim that an earlier in-place restore recreated, or whose values pin the
// address, holds the source VM's address in its spec. Restored into another
// namespace it would ask for that address in the source's VPC, and the chart
// could not correct it, since the spec is immutable. The chart creates the
// claims of the copy instead.
func withoutPortClaims(spec *velerov1.RestoreSpec) {
	spec.IncludedResources = slices.DeleteFunc(spec.IncludedResources, func(r string) bool { return r == portClaimGroupResource })
	if !slices.Contains(spec.ExcludedResources, portClaimGroupResource) {
		spec.ExcludedResources = append(spec.ExcludedResources, portClaimGroupResource)
	}
}

// portClaimIdentity returns the identity a live claim holds: the pinned status,
// or the requested spec of a claim that has not been bound yet.
func portClaimIdentity(pc *unstructured.Unstructured) (ip, mac string) {
	ip, _, _ = unstructured.NestedString(pc.Object, "status", "ip")
	mac, _, _ = unstructured.NestedString(pc.Object, "status", "mac")
	if ip == "" {
		ip, _, _ = unstructured.NestedString(pc.Object, "spec", "ip")
	}
	if mac == "" {
		mac, _, _ = unstructured.NestedString(pc.Object, "spec", "mac")
	}
	return ip, mac
}

// holdsIdentity reports whether a live claim already holds the recorded one.
func holdsIdentity(pc *unstructured.Unstructured, want portClaimResource) bool {
	ip, mac := portClaimIdentity(pc)
	return (want.IP == "" || ip == want.IP) && (want.MAC == "" || mac == want.MAC)
}

// releaseStalePortClaims deletes, for an in-place restore of a halted VM, each
// PortClaim that exists under a recorded name but holds another identity, and
// reports whether all of them are gone. A claim's spec is immutable, so Velero
// cannot move an existing claim back to the recorded address: it would fail to
// patch it and leave the VM on the new one. A claim that holds the recorded
// identity already is kept as it is.
func (r *RestoreJobReconciler) releaseStalePortClaims(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns string, claims []portClaimResource) (bool, error) {
	pcClient := r.Resource(portClaimGVR).Namespace(ns)
	ready := true
	for _, want := range claims {
		pc, err := pcClient.Get(ctx, want.Name, metav1.GetOptions{})
		if err != nil {
			if isAPIAbsent(err) {
				continue
			}
			return false, fmt.Errorf("failed to read PortClaim %s: %w", want.Name, err)
		}
		if pc.GetDeletionTimestamp() != nil {
			ready = false
			continue
		}
		if holdsIdentity(pc, want) {
			continue
		}
		if err := pcClient.Delete(ctx, want.Name, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete PortClaim %s: %w", want.Name, err)
		}
		ip, mac := portClaimIdentity(pc)
		r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "PrepareForRestore",
			fmt.Sprintf("Deleted PortClaim %s holding %s/%s so the restore can pin %s/%s", want.Name, ip, mac, want.IP, want.MAC))
		ready = false
	}
	return ready, nil
}

// portClaimModifierRules returns the resource modifier rules that write the
// recorded identity into the spec of each restored PortClaim. Velero creates a
// missing claim with that spec, so cozyplane pins the recorded address and MAC,
// and marks it with addressOriginAnnotation so the vm-instance chart adopts the
// pinned spec rather than refusing it. A claim that exists still is marked
// too, unless the backed-up values pinned its address (see below).
// A claim that exists still (it holds the recorded identity, see
// releaseStalePortClaims) is patched by Velero's existingResourcePolicy=update
// instead; its immutable spec is given back unchanged so the patch is accepted.
func (r *RestoreJobReconciler) portClaimModifierRules(ctx context.Context, ns string, claims []portClaimResource) ([]resourceModifierRule, error) {
	logger := getLogger(ctx)
	var rules []resourceModifierRule
	for _, want := range claims {
		ip, mac := want.IP, want.MAC
		live, err := r.Resource(portClaimGVR).Namespace(ns).Get(ctx, want.Name, metav1.GetOptions{})
		switch {
		case err == nil:
			ip, _, _ = unstructured.NestedString(live.Object, "spec", "ip")
			mac, _, _ = unstructured.NestedString(live.Object, "spec", "mac")
		case isAPIAbsent(err):
		default:
			// Pin the recorded identity anyway: at worst Velero warns that it
			// could not patch a claim that exists.
			logger.Error(err, "failed to read PortClaim, pinning the recorded identity", "portClaim", want.Name)
		}
		spec := map[string]any{}
		if ip != "" {
			spec["ip"] = ip
		}
		if mac != "" {
			spec["mac"] = mac
		}
		if len(spec) == 0 {
			continue
		}
		data := map[string]any{"spec": spec}
		// A claim whose address the backed-up values left to the network
		// carries the mark, whether Velero creates it or updates it: an
		// update applies the backed-up metadata, which predates any earlier
		// restore, so a claim marked by that restore would otherwise lose the
		// mark and keep its spec.ip, and the chart would refuse the VM from
		// then on. A claim the values pinned loses it: the restored values
		// name the address again, and the chart keeps guarding it. The
		// backed-up claim may still carry a mark from an earlier restore,
		// made before the user pinned the address.
		var origin any = addressOriginRestored
		if want.Pinned {
			origin = nil
		}
		data["metadata"] = map[string]any{
			"annotations": map[string]any{addressOriginAnnotation: origin},
		}
		patch, err := marshalPatchData(data)
		if err != nil {
			return nil, err
		}
		rules = append(rules, resourceModifierRule{
			Conditions: resourceModifierConditions{
				GroupResource:     portClaimGroupResource,
				ResourceNameRegex: "^" + regexp.QuoteMeta(want.Name) + "$",
				Namespaces:        []string{ns},
			},
			MergePatches: []mergePatch{{PatchData: patch}},
		})
	}
	return rules, nil
}
