package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cozystack/cozystack/pkg/lineage"
)

const (
	// PortClaimsByNetworkAnnotation, on an object that controls pods through
	// other controllers, maps each cozyplane VPC its pods may have a secondary
	// interface in, as "<namespace>/<name>", to the PortClaim that pins that
	// interface: a JSON object. A pod's own annotations are a copy made when
	// its direct controller was created, which for a KubeVirt launcher pod is
	// the start of the VirtualMachineInstance, not the last change to the
	// VirtualMachine.
	PortClaimsByNetworkAnnotation = "networking.cozystack.io/port-claims"

	// podNetworksAnnotation lists a pod's secondary interfaces in the Network
	// Plumbing Working Group's syntax; cozyplane reads each entry as a VPC.
	podNetworksAnnotation = "k8s.v1.cni.cncf.io/networks"

	// podPortClaimsAnnotation lists, comma-separated, the PortClaims cozyplane
	// binds the pod's secondary interfaces to.
	podPortClaimsAnnotation = "sdn.cozystack.io/port-claims"

	// portClaimOwnerDepth bounds the walk up a pod's controllers. A launcher
	// pod is two steps from its VirtualMachine.
	portClaimOwnerDepth = 4
)

// applyPortClaims names, on a pod with secondary interfaces, the PortClaims
// that the nearest controller carrying PortClaimsByNetworkAnnotation assigns
// to the pod's networks. It only adds: cozyplane refuses a pod that lists a
// claim for a network it does not have, so a claim is named for the networks
// this pod has and no other, and a claim the pod already names stays.
//
// The owners are read from the API server, not from the owner cache: a
// network added to a running VM is followed within seconds by the pod that
// needs its claim, and a cached VirtualMachine would not have it yet.
func (h *LineageControllerWebhook) applyPortClaims(ctx context.Context, pod *unstructured.Unstructured) error {
	if pod.GetKind() != "Pod" {
		return nil
	}
	networks, err := podNetworks(pod.GetAnnotations()[podNetworksAnnotation], pod.GetNamespace())
	if err != nil {
		// Not ours to refuse: the CNI reports a malformed networks annotation.
		return nil
	}
	if len(networks) == 0 {
		return nil
	}

	raw, err := h.portClaimsOfOwner(ctx, pod)
	if err != nil || raw == "" {
		return err
	}
	byNetwork := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &byNetwork); err != nil {
		return fmt.Errorf("annotation %s on an owner of pod %s/%s is not a JSON object of strings: %w",
			PortClaimsByNetworkAnnotation, pod.GetNamespace(), pod.GetName(), err)
	}

	annotations := pod.GetAnnotations()
	var claims []string
	for name := range strings.SplitSeq(annotations[podPortClaimsAnnotation], ",") {
		if name = strings.TrimSpace(name); name != "" {
			claims = append(claims, name)
		}
	}
	added := false
	for _, network := range networks {
		if claim := byNetwork[network]; claim != "" && !slices.Contains(claims, claim) {
			claims = append(claims, claim)
			added = true
		}
	}
	if !added {
		return nil
	}
	annotations[podPortClaimsAnnotation] = strings.Join(claims, ",")
	pod.SetAnnotations(annotations)
	return nil
}

// portClaimsOfOwner returns PortClaimsByNetworkAnnotation of the nearest
// controller of obj that carries it, or "" when none does.
func (h *LineageControllerWebhook) portClaimsOfOwner(ctx context.Context, obj *unstructured.Unstructured) (string, error) {
	for range portClaimOwnerDepth {
		ref := metav1.GetControllerOf(obj)
		if ref == nil {
			return "", nil
		}
		id := lineage.ObjectID{APIVersion: ref.APIVersion, Kind: ref.Kind, Namespace: obj.GetNamespace(), Name: ref.Name}
		owner, err := id.GetUnstructured(ctx, h.dynClient, h.mapper)
		switch {
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
			return "", nil
		case err != nil:
			return "", fmt.Errorf("reading %s %s/%s for its port claims: %w", ref.Kind, obj.GetNamespace(), ref.Name, err)
		}
		if v := owner.GetAnnotations()[PortClaimsByNetworkAnnotation]; v != "" {
			return v, nil
		}
		obj = owner
	}
	return "", nil
}

// podNetworks returns the networks of a pod's networks annotation as
// "<namespace>/<name>", in order. The annotation is a JSON list of objects, as
// KubeVirt writes it, or a comma-separated list of [<namespace>/]<name>[@<interface>].
func podNetworks(value, podNamespace string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	var out []string
	if strings.HasPrefix(value, "[") {
		var elements []struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		}
		if err := json.Unmarshal([]byte(value), &elements); err != nil {
			return nil, err
		}
		for _, e := range elements {
			if e.Namespace == "" {
				e.Namespace = podNamespace
			}
			out = append(out, e.Namespace+"/"+e.Name)
		}
		return out, nil
	}
	for element := range strings.SplitSeq(value, ",") {
		element, _, _ = strings.Cut(strings.TrimSpace(element), "@")
		if element == "" {
			continue
		}
		namespace, name, ok := strings.Cut(element, "/")
		if !ok {
			namespace, name = podNamespace, element
		}
		out = append(out, namespace+"/"+name)
	}
	return out, nil
}
