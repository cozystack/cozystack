// SPDX-License-Identifier: Apache-2.0

package labeler

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

const nodeNameField = "spec.nodeName"

// LauncherLabels select the virt-launcher pods whose GPU requests hold back a
// profile change.
var LauncherLabels = map[string]string{"kubevirt.io": "virt-launcher"}

type Reconciler struct {
	client.Client
	Layout *gpuhost.Layout
	// Recorder records a waiting layout change on the node. Nil records
	// nothing.
	Recorder events.EventRecorder
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	node := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if node.Labels[gpuhost.GPUNodeLabel] != "true" {
		return reconcile.Result{}, nil
	}
	desired, err := r.Layout.DesiredLabels(selectable(node.Labels))
	if err != nil {
		return reconcile.Result{}, err
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingFields{nodeNameField: node.Name}, client.MatchingLabels(LauncherLabels)); err != nil {
		return reconcile.Result{}, err
	}
	changes := plan(node, desired, runsGPUVM(pods.Items))
	if len(changes) == 0 {
		return reconcile.Result{}, nil
	}
	// The cache can still miss this labeler's own last patch, and the plan is
	// only right for the labels it read; the resourceVersion makes a patch
	// planned on an older node fail with a conflict and retry.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"labels":          changes,
		"resourceVersion": node.ResourceVersion,
	}})
	if err != nil {
		return reconcile.Result{}, err
	}
	err = r.Patch(ctx, node, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		return reconcile.Result{}, nil
	}
	if err == nil {
		r.recordWait(node, changes[gpuhost.LayoutPendingLabel])
	}
	return reconcile.Result{}, err
}

// recordWait tells the hoster, next to the pending label, what a waiting
// layout change needs from them.
func (r *Reconciler) recordWait(node *corev1.Node, pending *string) {
	if r.Recorder == nil || pending == nil {
		return
	}
	if *pending == "true" {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "LayoutChangeWaitsForGPUVMs", "DeferLayoutChange",
			"A layout change to the vGPU profiles of this node waits until no GPU VM runs here. Stop the GPU VMs to let it apply, "+
				"and switch a VM on a vGPU profile that no layout entry names to one the new layout offers.")
		return
	}
	r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "LayoutChangeWaitsForReboot", "DeferLayoutChange",
		"The node layout removed a vGPU profile from this node. The profile stays on its VFs until the node boots again. Reboot the node to finish the change.")
}

// selectable drops the labels this controller writes, so a selector can never
// match on its own output and flip a node back and forth.
func selectable(nodeLabels map[string]string) map[string]string {
	out := make(map[string]string, len(nodeLabels))
	for k, v := range nodeLabels {
		if gpuhost.IsLabelerOwned(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, nodeNameField, podNodeName); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gpu-host-labeler").
		For(&corev1.Node{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podToNode)).
		Complete(r)
}

func podNodeName(obj client.Object) []string {
	if name := obj.(*corev1.Pod).Spec.NodeName; name != "" {
		return []string{name}
	}
	return nil
}

func podToNode(_ context.Context, obj client.Object) []reconcile.Request {
	names := podNodeName(obj)
	if len(names) == 0 {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: names[0]}}}
}
