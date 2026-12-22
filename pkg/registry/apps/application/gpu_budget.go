// SPDX-License-Identifier: Apache-2.0

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"

	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	vmInstanceKind      = "VMInstance"
	kubernetesNodesKind = "KubernetesNodes"
	tenantReleasePrefix = "tenant-"
)

// tenantNamespace is the namespace a Tenant named name in namespace parent
// owns. Unlike REST.computeTenantNamespace it reads no release prefix, so
// the GPU checks of every application kind map a tenant release alike.
func tenantNamespace(parent, name string) string {
	if parent == rootTenantNamespace {
		return tenantReleasePrefix + name
	}
	return parent + "-" + name
}

// gpuFieldError names the spec field a refused value sits in, and why.
type gpuFieldError struct {
	path *field.Path
	msg  string
}

func (e *gpuFieldError) Error() string { return e.msg }

// gpuRefusal refuses values a GPU reader could not read, at the field and
// with the reason the reader gave.
func gpuRefusal(err error, path *field.Path) field.ErrorList {
	var fieldErr *gpuFieldError
	if errors.As(err, &fieldErr) {
		path = fieldErr.path
	}
	return field.ErrorList{field.Invalid(path, field.OmitValueType{}, err.Error())}
}

// maxGPUCounted is where what a release counts under a key stops growing:
// it is far above any budget, so a larger figure refuses the same writes.
const maxGPUCounted int64 = 1 << 40

// maxGPUSum bounds a sum of counted figures, which no number of releases
// takes past an int64.
const maxGPUSum int64 = 1 << 60

func addGPU(a, b int64) int64 { return min(a+b, maxGPUSum) }

// gpuInteger reads a count or replica number as the chart reads it from the
// values, see model.WholeNumber.
func gpuInteger(raw json.RawMessage) (*big.Int, error) { return model.WholeNumber(raw) }

// gpuNumberRefusal is why a number cannot be read: what lies outside what is
// read at all is named, anything else is not a whole number.
func gpuNumberRefusal(err error, whole string) string {
	var literal *model.LiteralError
	if errors.As(err, &literal) {
		return literal.Error()
	}
	return whole
}

func gpuCountRefusal(err error) string {
	var literal *model.LiteralError
	if errors.As(err, &literal) {
		return "count: " + literal.Error()
	}
	return "count must be a whole number"
}

// capGPU is a whole number as a figure of at most maxGPUCounted.
func capGPU(n *big.Int) int64 {
	if !n.IsInt64() || n.Int64() > maxGPUCounted {
		return maxGPUCounted
	}
	return n.Int64()
}

// sameGPUEntries reports whether both values carry the same gpus list, as
// JSON values rather than bytes.
func sameGPUEntries(oldRaw, newRaw []byte) bool {
	if len(oldRaw) == 0 {
		return false
	}
	entries := func(raw []byte) (any, bool) {
		var values map[string]any
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, false
		}
		return values["gpus"], true
	}
	before, okBefore := entries(oldRaw)
	after, okAfter := entries(newRaw)
	return okBefore && okAfter && reflect.DeepEqual(before, after)
}

// rawGPUEntriesOnly reports whether no gpus entry names a class, so the list
// counts nothing against a GPU budget. An entry with a name is a raw-name
// entry, whatever else it carries: the charts read the name only.
func rawGPUEntriesOnly(raw []byte) bool {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return false
	}
	var entries []map[string]json.RawMessage
	if data, ok := values["gpus"]; ok && json.Unmarshal(data, &entries) != nil {
		return false
	}
	for _, entry := range entries {
		var name, class string
		if data, ok := entry["name"]; ok && json.Unmarshal(data, &name) == nil && name != "" {
			continue
		}
		if data, named := entry["className"]; named && (json.Unmarshal(data, &class) != nil || class != "") {
			return false
		}
	}
	return true
}

// gpuReadMode says whose values gpuUnits reads.
type gpuReadMode int

const (
	// gpuReadWrite reads the values a write submits: an entry that cannot
	// be read is an error, and the write is refused for it.
	gpuReadWrite gpuReadMode = iota
	// gpuReadStored reads a stored release as the GPU budgets count it: a
	// list of raw names counts nothing, however it would be read today.
	gpuReadStored
)

// gpuUnits is what values count against the GPU budgets, by key. The budget
// check reads every release through it, the stored values of the release
// being written included, so no part of the check counts a release
// differently.
func gpuUnits(kind string, raw []byte, mode gpuReadMode) (map[string]int64, error) {
	demand, err := gpuDemand(kind, raw)
	if err != nil && mode == gpuReadStored && rawGPUEntriesOnly(raw) {
		return map[string]int64{}, nil
	}
	return demand, err
}

// poolMaxReplicas is the worker count a pool is charged for.
func poolMaxReplicas(values map[string]json.RawMessage) (int64, error) {
	data, present := values["maxReplicas"]
	if !present {
		// The kubernetes-nodes chart's default maxReplicas.
		return 10, nil
	}
	value, err := gpuInteger(data)
	if err != nil || value.Sign() < 0 {
		msg := "invalid worker maxReplicas"
		if err != nil && gpuNumberRefusal(err, "") != "" {
			msg += ": " + gpuNumberRefusal(err, "")
		}
		return 0, &gpuFieldError{path: field.NewPath("spec", "maxReplicas"), msg: msg}
	}
	return capGPU(value), nil
}

func gpuDemand(kind string, raw []byte) (map[string]int64, error) {
	out := map[string]int64{}
	if kind != vmInstanceKind && kind != kubernetesNodesKind {
		return out, nil
	}
	values := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, &gpuFieldError{path: field.NewPath("spec"), msg: "must be an object"}
		}
	}
	gpusPath := field.NewPath("spec", "gpus")
	var entries []json.RawMessage
	if data := values["gpus"]; len(data) > 0 {
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, &gpuFieldError{path: gpusPath, msg: "must be a list"}
		}
	}
	type classCount struct {
		class string
		count int64
	}
	var classes []classCount
	var total int64
	hasNames := false
	for i, rawEntry := range entries {
		invalid := func(msg string) error {
			return &gpuFieldError{path: gpusPath.Index(i), msg: msg}
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &fields); err != nil || fields == nil {
			return nil, invalid("must be an object")
		}
		var name, class string
		if data, ok := fields["name"]; ok {
			if err := json.Unmarshal(data, &name); err != nil {
				return nil, invalid("name must be a string")
			}
		}
		if data, ok := fields["className"]; ok {
			if err := json.Unmarshal(data, &class); err != nil {
				return nil, invalid("className must be a string")
			}
		}
		if (name == "") == (class == "") {
			return nil, invalid("set exactly one of name and className")
		}
		countRaw, present := fields["count"]
		if name != "" {
			if present {
				return nil, invalid("count applies to className entries only; drop count, or repeat the entry once per GPU")
			}
			hasNames = true
			continue
		}
		if errs := validation.IsDNS1123Label(class); len(errs) > 0 {
			return nil, invalid("className: " + strings.Join(errs, "; "))
		}
		count := big.NewInt(1)
		if present {
			var err error
			count, err = gpuInteger(countRaw)
			if err != nil {
				return nil, invalid(gpuCountRefusal(err))
			}
		}
		if count.Sign() < 1 || !count.IsInt64() || count.Int64() > int64(gpu.MaxVMIUnits)-total {
			return nil, invalid(fmt.Sprintf("count must be at least 1, and the className entries hold at most %d GPUs together", gpu.MaxVMIUnits))
		}
		total += count.Int64()
		classes = append(classes, classCount{class, count.Int64()})
	}
	if hasNames && len(classes) > 0 {
		return nil, &gpuFieldError{path: gpusPath, msg: "name entries and className entries cannot be mixed"}
	}
	if len(classes) == 0 {
		return out, nil
	}
	replicas := int64(1)
	if kind == kubernetesNodesKind {
		var err error
		if replicas, err = poolMaxReplicas(values); err != nil {
			return nil, err
		}
	}
	for _, entry := range classes {
		units := min(entry.count*replicas, maxGPUCounted)
		for _, key := range []string{string(model.ClassQuotaKey(entry.class)), gpu.QuotaKeyTotal} {
			out[key] = addGPU(out[key], units)
		}
	}
	return out, nil
}

func (r *REST) validateGPUBudget(ctx context.Context, app *appsv1alpha1.Application, oldValues []byte) (field.ErrorList, error) {
	if r.kindName == "Tenant" {
		return r.validateTenantGPUBudget(ctx, app, oldValues)
	}
	if r.kindName != vmInstanceKind && r.kindName != kubernetesNodesKind {
		return nil, nil
	}
	demand, err := gpuUnits(r.kindName, specRaw(app), gpuReadWrite)
	if err != nil && sameGPUEntries(oldValues, specRaw(app)) && rawGPUEntriesOnly(oldValues) {
		// Raw names stored before these rules stay as they are until edited;
		// no GPU budget counts them, whatever else the write changes.
		return nil, nil
	}
	if err != nil {
		return gpuRefusal(err, field.NewPath("spec", "gpus")), nil
	}
	if r.kindName == kubernetesNodesKind && len(demand) > 0 {
		if errs := workerReplicaBounds(specRaw(app)); len(errs) > 0 {
			return errs, nil
		}
	}
	// Stored values that cannot be read hold nothing.
	previous, _ := gpuUnits(r.kindName, oldValues, gpuReadStored)
	classes := poolClasses{next: workerClassName(specRaw(app)), previous: workerClassName(oldValues)}
	classes.perWorker, classes.replicas = poolSize(r.kindName, specRaw(app), gpuReadWrite)
	classes.previousPerWorker, classes.previousReplicas = poolSize(r.kindName, oldValues, gpuReadStored)
	if errs, err := r.validateGPUClasses(ctx, demand, previous, classes); len(errs) > 0 || err != nil {
		return errs, err
	}
	written := client.ObjectKey{Namespace: app.Namespace, Name: r.releaseConfig.Prefix + app.Name}
	return r.checkGPUPools(ctx, written, app.Namespace, demand, previous, field.NewPath("spec", "gpus"))
}

// workerReplicaBounds refuses minReplicas above maxReplicas on a pool with
// class entries: CAPI starts a new pool at its min-size annotation without
// comparing it with the max, so the pool would run more class GPUs than its
// budget is charged for. A minReplicas that is not a whole number is refused
// as well, since the chart cannot render the pool.
func workerReplicaBounds(raw []byte) field.ErrorList {
	values := map[string]json.RawMessage{}
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	path := field.NewPath("spec", "minReplicas")
	// The kubernetes-nodes chart defaults minReplicas to 0 and maxReplicas to 10.
	lowest := big.NewInt(0)
	if data, present := values["minReplicas"]; present && string(data) != "null" {
		value, err := gpuInteger(data)
		if err != nil {
			return field.ErrorList{field.Invalid(path, field.OmitValueType{}, gpuNumberRefusal(err, "must be a whole number"))}
		}
		lowest = value
	}
	highest := big.NewInt(10)
	if data, present := values["maxReplicas"]; present {
		value, err := gpuInteger(data)
		if err != nil {
			return nil
		}
		highest = value
	}
	if lowest.Cmp(highest) <= 0 {
		return nil
	}
	return field.ErrorList{field.Invalid(path, field.OmitValueType{}, fmt.Sprintf("must not exceed maxReplicas (%s) on a pool with GPU class entries", highest.String()))}
}
