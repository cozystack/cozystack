package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

var perconaServerMongoDBGVK = schema.GroupVersionKind{Group: "psmdb.percona.com", Version: "v1", Kind: "PerconaServerMongoDB"}

// operatorKind is a resource an operator reconciles for a workload. Its pods
// can all be ready while the operator still rolls out a change, or after the
// operator has failed on it, so the workload is operational only once the
// operator reports the current spec applied.
type operatorKind struct {
	gvk schema.GroupVersionKind
	// notReady returns why the operator has not settled obj, or "" once it has.
	notReady func(obj *unstructured.Unstructured) string
}

var operatorKinds = [...]operatorKind{
	{gvk: perconaServerMongoDBGVK, notReady: perconaServerMongoDBNotReady},
}

// perconaServerMongoDBNotReady reads the status that updateStatus of the PSMDB
// operator writes (pkg/controller/perconaservermongodb/status.go, v1.22.0).
// A failed reconcile sets state to error and message to the error and leaves
// observedGeneration where it was, so an error counts whatever generation it
// comes with. Any other pass sets observedGeneration to the generation it
// reconciled, so a state describes the current spec only when the two match.
func perconaServerMongoDBNotReady(obj *unstructured.Unstructured) string {
	name := obj.GetName()
	state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
	switch state {
	case "":
		return fmt.Sprintf("PerconaServerMongoDB %s has not reported a state yet", name)
	case "error":
		if message, _, _ := unstructured.NestedString(obj.Object, "status", "message"); message != "" {
			return fmt.Sprintf("PerconaServerMongoDB %s: %s", name, message)
		}
		return withComponentCauses(obj, fmt.Sprintf("PerconaServerMongoDB %s is error", name))
	}
	// An absent observedGeneration reads as 0, below any generation.
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if observed < obj.GetGeneration() {
		return withComponentCauses(obj, fmt.Sprintf("PerconaServerMongoDB %s has not applied its current spec yet", name))
	}
	if state != "ready" {
		return withComponentCauses(obj, fmt.Sprintf("PerconaServerMongoDB %s is %s", name, state))
	}
	return ""
}

// withComponentCauses appends the message of every replica set, and of the
// mongos routers, that is not ready. The operator puts the scheduler's message
// for a pod unschedulable over a minute, and the message of a waiting
// container, there while the top-level state stays initializing with no
// message.
func withComponentCauses(obj *unstructured.Unstructured, verdict string) string {
	var causes []string
	add := func(component string, status map[string]any) {
		state, _, _ := unstructured.NestedString(status, "status")
		message, _, _ := unstructured.NestedString(status, "message")
		// The operator ends each container's waiting message with "; ".
		message = strings.TrimRight(message, "; ")
		if state != "ready" && message != "" {
			causes = append(causes, component+": "+message)
		}
	}
	replsets, _, _ := unstructured.NestedMap(obj.Object, "status", "replsets")
	for name, rs := range replsets {
		if rs, ok := rs.(map[string]any); ok {
			add("replset "+name, rs)
		}
	}
	if mongos, found, _ := unstructured.NestedMap(obj.Object, "status", "mongos"); found {
		add("mongos", mongos)
	}
	if len(causes) == 0 {
		return verdict
	}
	sort.Strings(causes)
	return verdict + ": " + strings.Join(causes, "; ")
}

// operatorVerdict is what the operators report about the resources a monitor
// selects.
type operatorVerdict struct {
	// message names every resource its operator has not settled, and is empty
	// when no kind that was read has one.
	message string
	// read is false when some kind could not be read, so an empty message
	// does not clear a stored verdict.
	read bool
	// syncing is set while the watch of some kind has not synced.
	syncing bool
	err     error
}

// readOperatorResources reads each kind through the watch at the same index.
// A kind that cannot be read leaves the others' verdicts in place, and a kind
// that is not installed has no resources: otherwise a cluster without one of
// the operators would keep the last verdict of the rest for good.
func readOperatorResources(ctx context.Context, monitor *cozyv1alpha1.WorkloadMonitor, kinds []operatorKind, watches []*kindWatch) operatorVerdict {
	verdict := operatorVerdict{read: true}
	var notReady []string
	for i := range kinds {
		kind := &kinds[i]
		if watches[i].isAbsent() {
			continue
		}
		reader, err := watches[i].getReader()
		if reader == nil {
			verdict.read = false
			verdict.syncing = verdict.syncing || errors.Is(err, errKindWatchSyncing)
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.gvk.GroupVersion().WithKind(kind.gvk.Kind + "List"))
		if err := reader.List(
			ctx,
			list,
			client.InNamespace(monitor.Namespace),
			client.MatchingLabels(monitor.Spec.Selector),
		); err != nil {
			if !meta.IsNoMatchError(err) {
				verdict.read = false
				verdict.err = errors.Join(verdict.err, fmt.Errorf("listing %s: %w", kind.gvk.Kind, err))
			}
			continue
		}
		for j := range list.Items {
			if entry := kind.notReady(&list.Items[j]); entry != "" {
				notReady = append(notReady, entry)
			}
		}
	}
	sort.Strings(notReady)
	verdict.message = strings.Join(notReady, "; ")
	return verdict
}
