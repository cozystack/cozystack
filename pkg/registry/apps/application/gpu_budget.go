package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"

	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	inf "gopkg.in/inf.v0"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	vmInstanceKind      = "VMInstance"
	kubernetesNodesKind = "KubernetesNodes"
	tenantReleasePrefix = "tenant-"
)

// gpuFieldError names the spec field a refused value sits in.
type gpuFieldError struct {
	field string
	msg   string
}

func (e *gpuFieldError) Error() string { return e.msg }

func gpuInteger(raw json.RawMessage) (*big.Int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	text, ok := value.(json.Number)
	if !ok {
		return nil, fmt.Errorf("GPU coordinate is not numeric")
	}
	r, ok := new(big.Rat).SetString(string(text))
	if !ok || !r.IsInt() {
		return nil, fmt.Errorf("GPU coordinate is not a whole number")
	}
	return new(big.Int).Set(r.Num()), nil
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
// reserves nothing under a GPU budget.
func rawGPUEntriesOnly(raw []byte) bool {
	var values struct {
		GPUs []map[string]json.RawMessage `json:"gpus"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return false
	}
	for _, entry := range values.GPUs {
		if _, named := entry["className"]; named {
			return false
		}
	}
	return true
}

func gpuDemand(kind string, raw []byte) (map[string]resource.Quantity, error) {
	out := map[string]resource.Quantity{}
	if kind != vmInstanceKind && kind != kubernetesNodesKind {
		return out, nil
	}
	values := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
	}
	var entries []json.RawMessage
	if data := values["gpus"]; len(data) > 0 {
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, err
		}
	}
	var classes []model.ClassEntry
	var total int64
	hasNames := false
	for _, rawEntry := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("invalid GPU entry")
		}
		count := big.NewInt(1)
		countRaw, present := fields["count"]
		if present {
			var err error
			count, err = gpuInteger(countRaw)
			if err != nil {
				return nil, err
			}
		}
		var name, class string
		if data, ok := fields["name"]; ok {
			if err := json.Unmarshal(data, &name); err != nil {
				return nil, err
			}
		}
		if data, ok := fields["className"]; ok {
			if err := json.Unmarshal(data, &class); err != nil {
				return nil, err
			}
		}
		if (name == "") == (class == "") {
			return nil, fmt.Errorf("set exactly one GPU selector")
		}
		if name != "" {
			if present {
				return nil, fmt.Errorf("count applies to class entries only")
			}
			hasNames = true
			continue
		}
		if count.Sign() < 1 || !count.IsInt64() || count.Int64() > int64(gpu.MaxVMIUnits)-total {
			return nil, fmt.Errorf("GPU class entries exceed VMI unit domain")
		}
		total += count.Int64()
		classes = append(classes, model.ClassEntry{ClassName: class, Count: int32(count.Int64())})
	}
	if hasNames && len(classes) > 0 {
		return nil, fmt.Errorf("mixed GPU selector kinds")
	}
	if len(classes) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(classes)
	if err != nil {
		return nil, err
	}
	if _, err := model.ParseClassEntries(string(encoded)); err != nil {
		return nil, err
	}
	replicas := big.NewInt(1)
	if kind == kubernetesNodesKind {
		// The kubernetes-nodes chart's default maxReplicas.
		replicas.SetInt64(10)
		if data, present := values["maxReplicas"]; present {
			value, err := gpuInteger(data)
			if err != nil || value.Sign() < 0 {
				return nil, &gpuFieldError{field: "maxReplicas", msg: "invalid worker maxReplicas"}
			}
			replicas = value
		}
	}
	for _, entry := range classes {
		units := new(inf.Dec).Mul(inf.NewDec(int64(entry.Count), 0), inf.NewDecBig(replicas, 0))
		q := *resource.NewDecimalQuantity(*units, resource.DecimalSI)
		for _, key := range []string{string(model.ClassQuotaKey(entry.ClassName)), gpu.QuotaKeyTotal} {
			current := out[key]
			current.Add(q)
			out[key] = current
		}
	}
	return out, nil
}

func (r *REST) validateGPUBudget(ctx context.Context, app *appsv1alpha1.Application, oldValues []byte, saved ...*helmv2.HelmRelease) (field.ErrorList, map[string]storedGPUClass, error) {
	var snapshot *helmv2.HelmRelease
	if len(saved) > 0 {
		snapshot = saved[0]
	}
	if r.kindName == "Tenant" {
		errs, err := r.validateTenantGPUBudget(ctx, app, oldValues, snapshot)
		return errs, nil, err
	}
	if r.kindName != vmInstanceKind && r.kindName != kubernetesNodesKind {
		return nil, nil, nil
	}
	demand, err := gpuDemand(r.kindName, specRaw(app))
	if err != nil && sameGPUEntries(oldValues, specRaw(app)) && rawGPUEntriesOnly(oldValues) {
		// Raw names stored before these rules stay as they are until edited;
		// no GPU budget counts them, whatever else the write changes.
		return nil, nil, nil
	}
	if err != nil {
		path := field.NewPath("spec", "gpus")
		var fieldErr *gpuFieldError
		if errors.As(err, &fieldErr) {
			path = field.NewPath("spec", fieldErr.field)
		}
		return field.ErrorList{field.Invalid(path, "", "invalid GPU reservation")}, nil, nil
	}
	if r.kindName == kubernetesNodesKind && len(demand) > 0 {
		if errs := workerReplicaBounds(specRaw(app)); len(errs) > 0 {
			return errs, nil, nil
		}
	}
	previous, oldErr := gpuDemand(r.kindName, oldValues)
	errs, vendors, err := r.validateGPUClasses(ctx, demand, previous, oldValues)
	if len(errs) > 0 || err != nil {
		return errs, nil, err
	}
	if len(demand) == 0 && len(previous) == 0 && oldErr == nil {
		return nil, nil, nil
	}
	write := gpuQuotaWrite{kind: r.kindName, key: client.ObjectKey{Namespace: app.Namespace, Name: r.releaseConfig.Prefix + app.Name}, namespace: app.Namespace, raw: specRaw(app), oldRaw: oldValues}
	write.saved = snapshot
	errs, err = r.checkGPUWrite(ctx, write, field.NewPath("spec", "gpus"))
	return errs, vendors, err
}

// workerReplicaBounds refuses minReplicas above maxReplicas on a pool with
// class entries: CAPI starts a new pool at its min-size annotation without
// comparing it with the max, so the pool would run more class GPUs than its
// budget is charged for.
func workerReplicaBounds(raw []byte) field.ErrorList {
	values := map[string]json.RawMessage{}
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	bound := func(key string, fallback int64) *big.Int {
		data, present := values[key]
		if !present {
			return big.NewInt(fallback)
		}
		value, err := gpuInteger(data)
		if err != nil {
			return nil
		}
		return value
	}
	// The kubernetes-nodes chart defaults minReplicas to 0 and maxReplicas to 10.
	lowest, highest := bound("minReplicas", 0), bound("maxReplicas", 10)
	if lowest == nil || highest == nil || lowest.Cmp(highest) <= 0 {
		return nil
	}
	return field.ErrorList{field.Invalid(field.NewPath("spec", "minReplicas"), lowest.String(), fmt.Sprintf("must not exceed maxReplicas (%s) on a pool with GPU class entries", highest.String()))}
}
