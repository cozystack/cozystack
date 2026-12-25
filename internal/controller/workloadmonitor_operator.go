package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

var perconaServerMongoDBGVK = schema.GroupVersionKind{Group: "psmdb.percona.com", Version: "v1", Kind: "PerconaServerMongoDB"}

// psmdbConfigReplsetName is the name the PSMDB operator gives the config server
// replica set, whose entry in the spec carries none.
const psmdbConfigReplsetName = "cfg"

// operatorKind is a resource an operator reconciles for a workload. Its pods
// can all be ready while the operator still rolls out a change, or after the
// operator has failed on it, so the workload is operational only once the
// operator reports the current spec applied.
type operatorKind struct {
	gvk schema.GroupVersionKind
	// notReady returns why obj is not what was asked for: the operator has not
	// settled it, or settled on something else. It is "" when neither holds.
	notReady func(obj *unstructured.Unstructured) string
}

var operatorKinds = [...]operatorKind{
	{gvk: perconaServerMongoDBGVK, notReady: perconaServerMongoDBNotReady},
}

// perconaServerMongoDBNotReady reports the operator's state and a refused
// resize together, as either can be there without the other.
func perconaServerMongoDBNotReady(obj *unstructured.Unstructured) string {
	var causes []string
	for _, cause := range []string{stateNotReady(obj), storageNotReady(obj)} {
		if cause != "" {
			causes = append(causes, cause)
		}
	}
	return strings.Join(causes, "; ")
}

// stateNotReady reads the status that updateStatus of the PSMDB
// operator writes (pkg/controller/perconaservermongodb/status.go, v1.22.0).
// A failed reconcile sets state to error and message to the error and leaves
// observedGeneration where it was, so an error counts whatever generation it
// comes with. Any other pass sets observedGeneration to the generation it
// reconciled, so a state describes the current spec only when the two match.
func stateNotReady(obj *unstructured.Unstructured) string {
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

func storageNotReady(obj *unstructured.Unstructured) string {
	refused, err := refusedStorage(obj)
	if err != nil {
		return fmt.Sprintf("PerconaServerMongoDB %s: %v", obj.GetName(), err)
	}
	if len(refused) == 0 {
		return ""
	}
	// Applying the same values again may not reach the operator: a client-side
	// apply compares the old and the new render and finds no difference.
	return fmt.Sprintf("PerconaServerMongoDB %s kept the old storage size: %s; the operator could not expand the volumes: "+
		"check the storage quota and that the StorageClass allows expansion, then set the old size back and raise it again, or request a different size",
		obj.GetName(), strings.Join(refused, "; "))
}

// refusedStorage names every replica set whose size in the spec is below the
// one the chart recorded in WorkloadMonitorRequestedStorageAnnotation. When the
// PSMDB operator cannot expand a PVC it writes the old size back into the spec
// (handlePVCResizeFailure in pkg/controller/perconaservermongodb/volumes.go,
// v1.22.0), logs the cause and settles on the reverted spec, so nothing in the
// status tells. A chart that predates the annotation leaves nothing to compare.
func refusedStorage(obj *unstructured.Unstructured) ([]string, error) {
	record := obj.GetAnnotations()[cozyv1alpha1.WorkloadMonitorRequestedStorageAnnotation]
	if record == "" {
		return nil, nil
	}
	requested := map[string]string{}
	if err := json.Unmarshal([]byte(record), &requested); err != nil {
		return nil, fmt.Errorf("reading annotation %s: %w", cozyv1alpha1.WorkloadMonitorRequestedStorageAnnotation, err)
	}
	var refused []string
	compare := func(name string, replset map[string]any) error {
		want, recorded := requested[name]
		value, found, _ := unstructured.NestedFieldNoCopy(replset, "volumeSpec", "persistentVolumeClaim", "resources", "requests", "storage")
		if !recorded || !found {
			return nil
		}
		wantSize, err := resource.ParseQuantity(want)
		if err != nil {
			return fmt.Errorf("reading the requested storage %q of replset %s: %w", want, name, err)
		}
		have := fmt.Sprint(value)
		haveSize, err := resource.ParseQuantity(have)
		if err != nil {
			return fmt.Errorf("reading the storage %q of replset %s: %w", have, name, err)
		}
		if haveSize.Cmp(wantSize) < 0 {
			refused = append(refused, fmt.Sprintf("replset %s has %s, requested %s", name, have, want))
		}
		return nil
	}
	if configServers, found, _ := unstructured.NestedMap(obj.Object, "spec", "sharding", "configsvrReplSet"); found {
		if err := compare(psmdbConfigReplsetName, configServers); err != nil {
			return nil, err
		}
	}
	replsets, _, _ := unstructured.NestedSlice(obj.Object, "spec", "replsets")
	for _, item := range replsets {
		replset, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(replset, "name")
		if err := compare(name, replset); err != nil {
			return nil, err
		}
	}
	return refused, nil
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
