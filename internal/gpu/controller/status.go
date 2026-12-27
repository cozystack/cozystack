/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
)

const (
	reasonNotInPermittedDevice = "NotInPermittedHostDevices"
	reasonPermitted            = "Permitted"

	// permittedRecheck bounds how long a change to the KubeVirt
	// permittedHostDevices table takes to reach ResourceNameNotPermitted:
	// the table is read on every pass and not watched.
	permittedRecheck = time.Minute
)

var kubeVirtGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirt"}

// StatusReconciler publishes free units without exposing node inventory.
type StatusReconciler struct {
	Client client.Client
	// Reader is uncached: the KubeVirt CR is read on each pass because the
	// controller holds no watch on it, and the classes so that a pass compares
	// with the stored status and updates with its resourceVersion.
	Reader client.Reader
}

func (r *StatusReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	permitted, err := r.permittedResourceNames(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	var classList cozyv1alpha1.GPUClassList
	if err := r.Reader.List(ctx, &classList); err != nil {
		return ctrl.Result{}, err
	}
	var nodeList corev1.NodeList
	if err := r.Client.List(ctx, &nodeList); err != nil {
		return ctrl.Result{}, err
	}
	var podList corev1.PodList
	if err := r.Client.List(ctx, &podList); err != nil {
		return ctrl.Result{}, err
	}

	classes := make([]model.Class, len(classList.Items))
	names := sets.New[corev1.ResourceName]()
	for i := range classList.Items {
		classes[i] = model.ClassFrom(&classList.Items[i])
		names.Insert(classes[i].ResourceName)
	}
	nodes := make([]model.Node, len(nodeList.Items))
	for i := range nodeList.Items {
		nodes[i] = model.NodeFrom(&nodeList.Items[i])
	}
	var pods []model.Pod
	for i := range podList.Items {
		if p, ok := model.PodFrom(&podList.Items[i], names); ok {
			pods = append(pods, p)
		}
	}
	classCapacity.Reset()
	classUsed.Reset()
	var errs []error
	for i := range classList.Items {
		obj, c := &classList.Items[i], classes[i]
		var free, maxFree, capacity int64
		for _, n := range nodes {
			f := model.FreeOnNode(c, n, pods)
			free += f
			maxFree = max(maxFree, f)
			capacity += n.Allocatable[c.ResourceName]
		}
		var used int64
		for _, p := range pods {
			if p.NodeName != "" {
				used += p.Units[c.ResourceName]
			}
		}
		classCapacity.WithLabelValues(c.Name).Set(float64(capacity))
		classUsed.WithLabelValues(c.Name).Set(float64(used))

		before := obj.Status.DeepCopy()
		obj.Status.Free = ptr.To(int32(free))
		obj.Status.MaxFreePerNode = ptr.To(int32(maxFree))
		notPermitted := metav1.Condition{Type: cozyv1alpha1.GPUClassResourceNameNotPermitted, Status: metav1.ConditionFalse,
			Reason: reasonPermitted, ObservedGeneration: obj.Generation}
		if permitted != nil && !permitted.Has(string(c.ResourceName)) {
			notPermitted.Status, notPermitted.Reason = metav1.ConditionTrue, reasonNotInPermittedDevice
			notPermitted.Message = fmt.Sprintf("resource name %s is not in the KubeVirt permittedHostDevices table, so no VM of this class can start", c.ResourceName)
		}
		meta.SetStatusCondition(&obj.Status.Conditions, notPermitted)
		if equality.Semantic.DeepEqual(before, &obj.Status) {
			continue
		}
		errs = append(errs, client.IgnoreNotFound(r.Client.Status().Update(ctx, obj)))
	}
	if err := errors.Join(errs...); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: permittedRecheck}, nil
}

// permittedResourceNames returns nil, which KubeVirt reads as no table,
// where KubeVirt or its CR is absent, and an error where the CR holds a
// table that cannot be read.
func (r *StatusReconciler) permittedResourceNames(ctx context.Context) (sets.Set[string], error) {
	kv := &unstructured.Unstructured{}
	kv.SetGroupVersionKind(kubeVirtGVK)
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: gpu.KubeVirtNamespace, Name: gpu.KubeVirtName}, kv)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the KubeVirt CR: %w", err)
	}
	return gpu.PermittedResourceNames(kv)
}

// nodeCapacityChanged drops node updates that cannot change free units,
// such as the kubelet's heartbeats.
var nodeCapacityChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	o, ok1 := e.ObjectOld.(*corev1.Node)
	n, ok2 := e.ObjectNew.(*corev1.Node)
	if !ok1 || !ok2 {
		return true
	}
	return o.Spec.Unschedulable != n.Spec.Unschedulable ||
		!equality.Semantic.DeepEqual(o.Spec.Taints, n.Spec.Taints) ||
		!equality.Semantic.DeepEqual(o.Status.Allocatable, n.Status.Allocatable) ||
		model.Ready(o) != model.Ready(n)
}}

// podUsageChanged passes the events of pods that request an extended
// resource, and of their updates only the changes that move a pod into or
// out of a node's count: placement, phase and the requests. A deletion
// timestamp alone moves no pod out of the count: the pod leaves it with its
// terminal phase or with its Delete event, and both pass.
var podUsageChanged = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return requestsExtendedResource(e.Object) },
	DeleteFunc:  func(e event.DeleteEvent) bool { return requestsExtendedResource(e.Object) },
	GenericFunc: func(e event.GenericEvent) bool { return requestsExtendedResource(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*corev1.Pod)
		n, ok2 := e.ObjectNew.(*corev1.Pod)
		if !ok1 || !ok2 || !requestsExtendedResource(o) && !requestsExtendedResource(n) {
			return false
		}
		return o.Spec.NodeName != n.Spec.NodeName ||
			o.Status.Phase != n.Status.Phase ||
			!equality.Semantic.DeepEqual(o.Spec.Overhead, n.Spec.Overhead) ||
			!equality.Semantic.DeepEqual(containerResources(o), containerResources(n))
	},
}

func containerResources(p *corev1.Pod) []corev1.ResourceRequirements {
	var out []corev1.ResourceRequirements
	for _, cs := range [][]corev1.Container{p.Spec.Containers, p.Spec.InitContainers} {
		for i := range cs {
			out = append(out, cs[i].Resources)
		}
	}
	return out
}

// requestsExtendedResource keeps the events of pods that can change GPU
// usage without resolving the class resource names on every pod event. The
// pod overhead counts as PodFrom counts it.
func requestsExtendedResource(o client.Object) bool {
	p, ok := o.(*corev1.Pod)
	if !ok {
		return false
	}
	lists := []corev1.ResourceList{p.Spec.Overhead}
	for _, cs := range [][]corev1.Container{p.Spec.Containers, p.Spec.InitContainers} {
		for i := range cs {
			lists = append(lists, cs[i].Resources.Limits, cs[i].Resources.Requests)
		}
	}
	for _, rl := range lists {
		for name := range rl {
			if strings.Contains(string(name), "/") {
				return true
			}
		}
	}
	return false
}
