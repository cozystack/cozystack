package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/classname"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	av1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ca "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Mutator assigns a class on CREATE and replaces a family alias with the
// class the platform currently publishes for that family, so a pool always
// stores a class whose spec is its whole, fixed OS profile.
type Mutator struct {
	// Defaults maps a pool's substrate to the class a pool created without
	// one receives, or to an alias of it.
	Defaults map[string]string
	// Aliases maps a family name a pool may request to the platform's class.
	Aliases map[string]string
}
type Validator struct {
	Reader client.Reader
	// Generated holds the classes this controller creates, by name, with the
	// spec each must have: the mutator hands the names out from start, before
	// a class may exist, and a class found under one with another spec is not
	// the class the name was generated for.
	Generated map[string]*workers.WorkerClassSpec
}

func matches(req ca.Request) bool {
	resource := config.PoolResource()
	return req.Resource.Group == resource.Group && req.Resource.Version == resource.Version && req.Resource.Resource == resource.Resource && (req.Operation == av1.Create || req.Operation == av1.Update)
}

func decode(raw []byte) (map[string]any, map[string]any, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, nil, err
	}
	if obj == nil {
		return nil, nil, fmt.Errorf("application object is missing")
	}
	spec := map[string]any{}
	if v, ok := obj["spec"]; ok && v != nil {
		var valid bool
		spec, valid = v.(map[string]any)
		if !valid {
			return nil, nil, fmt.Errorf("spec must be an object")
		}
	}
	obj["spec"] = spec
	return obj, spec, nil
}

func oldSpec(req ca.Request) (map[string]any, error) {
	if req.Operation != av1.Update {
		return nil, nil
	}
	_, old, err := decode(req.OldObject.Raw)
	return old, err
}

func (m *Mutator) Handle(_ context.Context, req ca.Request) ca.Response {
	if !matches(req) {
		return ca.Allowed("")
	}
	obj, pool, err := decode(req.Object.Raw)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	old, err := oldSpec(req)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	name, err := config.ClassName(pool)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	requested := name
	if name == "" && req.Operation == av1.Update {
		if name, err = config.ClassName(old); err != nil {
			return ca.Errored(http.StatusBadRequest, fmt.Errorf("stored pool: %w", err))
		}
	} else if name == "" {
		substrate := config.Substrate(pool)
		var set bool
		if name, set = m.Defaults[substrate]; !set {
			return ca.Denied(fmt.Sprintf("no default WorkerClass for substrate %q: name a WorkerClass in workerClassName, or publish a WorkerClass with substrates.%s and set defaultWorkerClass.%s in the cozystack.kubernetes-worker-classes Package to it", substrate, substrate, substrate))
		}
	}
	// An alias names the platform's current class of the family, on UPDATE
	// as on CREATE: it is how a pool asks to move to that class.
	if class, alias := m.Aliases[name]; alias {
		name = class
	}
	kept := false
	if name == "" {
		kept = keepStoredOSSettings(pool, old)
	}
	if name == requested && !kept {
		return ca.Allowed("")
	}
	if name != requested {
		pool[config.ClassField] = name
	}
	patched, err := json.Marshal(obj)
	if err != nil {
		return ca.Errored(http.StatusInternalServerError, err)
	}
	return ca.PatchResponseFromRaw(req.Object.Raw, patched)
}

// keepStoredOSSettings copies the OS settings a pool without a class stores
// into an update that leaves them out, so a client built for the schema
// without them can still update the pool, which renders them until the
// platform migration moves them into a class.
func keepStoredOSSettings(pool, old map[string]any) bool {
	kept := false
	for _, field := range config.OSFields {
		object, key, nested := strings.Cut(field, ".")
		if !nested {
			stored, present := old[object]
			if _, sent := pool[object]; present && !sent {
				pool[object], kept = stored, true
			}
			continue
		}
		stored, present := asObject(old[object])[key]
		if !present {
			continue
		}
		member := asObject(pool[object])
		if _, sent := member[key]; sent {
			continue
		}
		if member == nil {
			if pool[object] != nil {
				continue
			}
			member = map[string]any{}
			pool[object] = member
		}
		member[key], kept = stored, true
	}
	return kept
}

func asObject(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func (v *Validator) class(ctx context.Context, name string) (*workers.WorkerClass, error) {
	if name == "" {
		return nil, nil
	}
	wc := &workers.WorkerClass{}
	if err := v.Reader.Get(ctx, types.NamespacedName{Name: name}, wc); err != nil {
		return nil, err
	}
	return wc, nil
}

func (v *Validator) Handle(ctx context.Context, req ca.Request) ca.Response {
	if !matches(req) {
		return ca.Allowed("")
	}
	_, pool, err := decode(req.Object.Raw)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	old, err := oldSpec(req)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	name, err := config.ClassName(pool)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, err)
	}
	oldName, err := config.ClassName(old)
	if err != nil {
		return ca.Errored(http.StatusBadRequest, fmt.Errorf("stored pool: %w", err))
	}
	if name == "" && (req.Operation == av1.Create || oldName != "") {
		return ca.Denied("workerClassName must be assigned on CREATE and preserved on classified UPDATE")
	}
	if name == "" {
		// A pool without a class predates WorkerClass and renders the OS
		// settings it stores, or the chart defaults, until the migration moves
		// it onto a class. It may carry them, never change them: a new OS
		// choice is made by choosing a class once the pool has one.
		for _, field := range config.OSFields {
			if !reflect.DeepEqual(lookup(old, field), lookup(pool, field)) {
				return ca.Denied(fmt.Sprintf("%s cannot change on a pool without a WorkerClass; the platform migration moves the pool onto a class unless it refuses, and its HelmRelease migration annotation then says why; a pool rendered by a parent HelmRelease gets no class", field))
			}
		}
		// Only a changed field the resolver reads can change its verdict, so
		// a pool whose stored values it refuses can still change the others.
		for _, field := range config.ResolvedFields {
			if !reflect.DeepEqual(lookup(old, field), lookup(pool, field)) {
				if _, err := config.Resolve(nil, pool); err != nil {
					return ca.Denied(fmt.Sprintf("%s: %v", subject(name), err))
				}
				break
			}
		}
		return ca.Allowed("")
	}
	if oldName == "" && req.Operation == av1.Update {
		return ca.Denied("a pool without a WorkerClass is moved onto one by the platform migration, which keeps its workers; it cannot choose a class itself")
	}
	if strings.HasPrefix(name, config.LegacyClassPrefix) && (req.Operation == av1.Create || name != oldName) {
		return ca.Denied(fmt.Sprintf("WorkerClass %q holds the settings of pools moved by the platform migration; choose another class", name))
	}
	if name == string(workers.BootstrapKairos) {
		return ca.Denied(`the platform publishes no class for the "kairos" alias; name a WorkerClass with bootstrap kairos`)
	}
	if config.Alias(name) {
		return ca.Denied(fmt.Sprintf("%q is a family alias that admission replaces with a class; no platform class is published for it", name))
	}
	if _, _, err := classname.GeneratedHash(name); err != nil {
		return ca.Denied(err.Error())
	}
	class, err := v.class(ctx, name)
	expected, generated := v.Generated[name]
	if apierrors.IsNotFound(err) && generated {
		return ca.Denied(fmt.Sprintf("WorkerClass %q is not yet protected against deletion; retry in a few seconds", name))
	}
	if apierrors.IsNotFound(err) {
		return ca.Denied(fmt.Sprintf("WorkerClass %q does not exist", name))
	}
	if err != nil {
		return ca.Errored(http.StatusInternalServerError, fmt.Errorf("reading WorkerClass %q: %w", name, err))
	}
	// A class is immutable and held by its finalizer while a pool uses it, so
	// a pool staying on its class is not checked again: a class generated by
	// a newer controller, whose fields this version drops, would otherwise
	// freeze every pool on it during a rollback.
	if req.Operation == av1.Create || name != oldName {
		if generated && !equality.Semantic.DeepEqual(class.Spec, *expected) {
			return ca.Denied(fmt.Sprintf("WorkerClass %q is not the class the platform generated under that name; delete or rename it", name))
		}
		if err := classname.Verify(name, class.Spec); err != nil {
			return ca.Denied(err.Error())
		}
	}

	if generated && !class.DeletionTimestamp.IsZero() && (req.Operation == av1.Create || name != oldName) {
		return ca.Denied(fmt.Sprintf("WorkerClass %q, the platform class, is deleting and retained for operator cleanup; change platform.talos or defaultWorkerClass in the cozystack.kubernetes-worker-classes Package to get a new class for new pools", name))
	}
	if !class.DeletionTimestamp.IsZero() && (req.Operation == av1.Create || name != oldName) {
		return ca.Denied(fmt.Sprintf("WorkerClass %q is deleting; choose another class", name))
	}
	// The controller adds the finalizer to a class only after the class
	// exists; a pool admitted before that could outlive a class deleted in
	// between.
	if !controllerutil.ContainsFinalizer(class, controller.Finalizer) && (req.Operation == av1.Create || name != oldName) {
		return ca.Denied(fmt.Sprintf("WorkerClass %q is not yet protected against deletion; retry in a few seconds", name))
	}
	if req.Operation == av1.Update && name != oldName {
		denied, err := v.familySwitch(ctx, oldName, class)
		if err != nil {
			return ca.Errored(http.StatusInternalServerError, fmt.Errorf("reading the stored WorkerClass %q: %w", oldName, err))
		}
		if denied != "" {
			return ca.Denied(denied)
		}
	}
	if _, err := config.Resolve(&class.Spec, pool); err != nil {
		var own config.PoolError
		if errors.As(err, &own) {
			return ca.Denied(err.Error())
		}
		remedy := "choose a class that fits the pool, or send workerClassName: talos with the update to move it onto the current platform class"
		if class.Spec.Bootstrap == workers.BootstrapKairos {
			remedy = "choose a Kairos WorkerClass whose image matches the requested Kubernetes minor"
			if config.Substrate(pool) == "proxmox" && (class.Spec.Substrates == nil || class.Spec.Substrates.Proxmox == nil) {
				remedy = "choose a Kairos WorkerClass that selects a Proxmox template"
			}
		}
		return ca.Denied(fmt.Sprintf("%s: %v; %s", subject(name), err, remedy))
	}
	return ca.Allowed("")
}

// familySwitch refuses moving a pool between bootstrap families, which would
// replace every worker with one running the other OS. A stored class that is
// gone leaves the decision to the chart, which compares the live workers.
func (v *Validator) familySwitch(ctx context.Context, oldName string, class *workers.WorkerClass) (string, error) {
	old, err := v.class(ctx, oldName)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil || old.Spec.Bootstrap == class.Spec.Bootstrap {
		return "", err
	}
	return fmt.Sprintf("WorkerClass %q is %s and the pool runs %s workers of WorkerClass %q; a pool cannot change its bootstrap family, create a new pool instead", class.Name, class.Spec.Bootstrap, old.Spec.Bootstrap, oldName), nil
}

// lookup returns a top-level field, or a member for "object.member", and
// whether it is present; presence matters as much as the value.
func lookup(pool map[string]any, field string) any {
	object, key, nested := strings.Cut(field, ".")
	if !nested {
		value, present := pool[object]
		return [2]any{value, present}
	}
	member, _ := pool[object].(map[string]any)
	value, present := member[key]
	return [2]any{value, present}
}

func subject(class string) string {
	if class == "" {
		return "legacy pool"
	}
	return fmt.Sprintf("WorkerClass %q", class)
}
