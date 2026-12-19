package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	av1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ca "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func req(op av1.Operation, pool, old map[string]any) ca.Request {
	raw, _ := json.Marshal(map[string]any{"apiVersion": "apps.cozystack.io/v1alpha1", "kind": "KubernetesNodes", "metadata": map[string]any{"name": "k-md0", "namespace": "tenant-test"}, "spec": pool})
	var oldRaw []byte
	if old != nil {
		oldRaw, _ = json.Marshal(map[string]any{"spec": old})
	}
	return ca.Request{AdmissionRequest: av1.AdmissionRequest{Operation: op, Resource: metav1.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: config.PoolResource().Resource}, Kind: metav1.GroupVersionKind{Group: "apps.cozystack.io", Version: "v1alpha1", Kind: "KubernetesNodes"}, Namespace: "tenant-test", Name: "k-md0", Object: runtime.RawExtension{Raw: raw}, OldObject: runtime.RawExtension{Raw: oldRaw}}}
}

func reader(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	s := runtime.NewScheme()
	if err := workers.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
}

func class(name string) *workers.WorkerClass {
	return &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{controller.Finalizer}}, Spec: workers.WorkerClassSpec{
		Bootstrap: workers.BootstrapTalos,
		Talos:     &workers.TalosSettings{Version: "v1.13.9", SchematicID: "class123", ImageFactoryURL: "https://factory.example.com", InstallerRepository: "registry.example.com/installer"},
	}}
}

func patched(t *testing.T, resp ca.Response) string {
	t.Helper()
	if !resp.Allowed {
		t.Fatalf("mutation denied: %v", resp.Result)
	}
	if len(resp.Patches) == 0 {
		return ""
	}
	if len(resp.Patches) != 1 || resp.Patches[0].Path != "/spec/workerClassName" {
		t.Fatalf("patches=%v", resp.Patches)
	}
	return fmt.Sprint(resp.Patches[0].Value)
}

func TestMutatorStoresAConcreteClass(t *testing.T) {
	m := &Mutator{Defaults: map[string]string{"kubevirt": "talos"}, Aliases: map[string]string{"talos": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}}
	for _, tc := range []struct {
		name      string
		op        av1.Operation
		pool, old map[string]any
		want      string
	}{
		{"create without a class takes the platform class", av1.Create, map[string]any{}, nil, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
		{"create with an empty class takes the platform class", av1.Create, map[string]any{"workerClassName": ""}, nil, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
		{"create naming the alias takes the platform class", av1.Create, map[string]any{"workerClassName": "talos"}, nil, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
		{"create naming a class keeps it", av1.Create, map[string]any{"workerClassName": "custom"}, nil, ""},
		{"update omitting the class keeps the stored one", av1.Update, map[string]any{}, map[string]any{"workerClassName": "custom"}, "custom"},
		{"update emptying the class keeps the stored one", av1.Update, map[string]any{"workerClassName": ""}, map[string]any{"workerClassName": "custom"}, "custom"},
		{"update naming the alias moves to the platform class", av1.Update, map[string]any{"workerClassName": "talos"}, map[string]any{"workerClassName": "custom"}, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
		{"update naming the alias leaves a migration class", av1.Update, map[string]any{"workerClassName": "talos"}, map[string]any{"workerClassName": "legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
		{"update naming another class is left to validation", av1.Update, map[string]any{"workerClassName": "other"}, map[string]any{"workerClassName": "custom"}, ""},
		{"a pool without a class stays without one", av1.Update, map[string]any{}, map[string]any{}, ""},
		{"an alias on a pool without a class is resolved and left to validation", av1.Update, map[string]any{"workerClassName": "talos"}, map[string]any{}, "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := patched(t, m.Handle(context.Background(), req(tc.op, tc.pool, tc.old))); got != tc.want {
				t.Fatalf("patched workerClassName=%q, want %q", got, tc.want)
			}
		})
	}
}

// A client built for the schema without OS fields omits them; the stored
// values of a pool without a class are kept rather than refused as a change.
func TestAPoolWithoutAClassKeepsItsStoredOSSettings(t *testing.T) {
	stored := map[string]any{"version": "v1.35", "talos": map[string]any{"version": "v1.13.6"}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox": map[string]any{"templateTags": []any{"t"}, "cores": 2}}
	for _, tc := range []struct {
		name string
		pool map[string]any
		want map[string]any
	}{
		{"all omitted", map[string]any{"version": "v1.35", "maxReplicas": 3}, map[string]any{"version": "v1.35", "maxReplicas": 3, "talos": map[string]any{"version": "v1.13.6"}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox": map[string]any{"templateTags": []any{"t"}}}},
		{"proxmox sent without its template", map[string]any{"version": "v1.35", "proxmox": map[string]any{"cores": 4}}, map[string]any{"version": "v1.35", "talos": map[string]any{"version": "v1.13.6"}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox": map[string]any{"cores": 4, "templateTags": []any{"t"}}}},
		{"sent values stay as sent", map[string]any{"talos": map[string]any{"version": "v1.13.9"}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox": map[string]any{"templateTags": []any{}}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Mutator{Defaults: map[string]string{"kubevirt": "talos"}, Aliases: map[string]string{"talos": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}}
			resp := m.Handle(context.Background(), req(av1.Update, tc.pool, stored))
			if !resp.Allowed {
				t.Fatalf("denied: %v", resp.Result)
			}
			if tc.want == nil {
				if len(resp.Patches) != 0 {
					t.Fatalf("patches = %v, want none", resp.Patches)
				}
				return
			}
			raw, _ := json.Marshal(map[string]any{"spec": tc.pool})
			patch, _ := json.Marshal(resp.Patches)
			got := applyPatch(t, raw, patch)
			want, _ := json.Marshal(tc.want)
			if string(got) != string(want) {
				t.Fatalf("spec = %s, want %s", got, want)
			}
		})
	}
}

// applyPatch applies the add and replace operations a mutation returns, which
// are the only ones keeping stored values produces.
func applyPatch(t *testing.T, doc, patch []byte) []byte {
	t.Helper()
	var obj map[string]any
	var ops []struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal(doc, &obj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Op != "add" && op.Op != "replace" {
			t.Fatalf("unexpected patch operation %+v", op)
		}
		parts := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
		node := obj
		for _, part := range parts[:len(parts)-1] {
			next, ok := node[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				node[part] = next
			}
			node = next
		}
		node[parts[len(parts)-1]] = op.Value
	}
	spec, _ := json.Marshal(obj["spec"])
	return spec
}

func TestADefaultThatIsAClassNeedsNoAlias(t *testing.T) {
	m := &Mutator{Defaults: map[string]string{"kubevirt": "hoster-default"}}
	if got := patched(t, m.Handle(context.Background(), req(av1.Create, map[string]any{}, nil))); got != "hoster-default" {
		t.Fatalf("patched workerClassName=%q", got)
	}
}

// A pool created without a class gets the default of its substrate; a
// substrate without one needs a class named.
func TestTheDefaultClassFollowsThePoolSubstrate(t *testing.T) {
	platform := "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"
	both := map[string]string{"kubevirt": "talos", "proxmox": "acme-proxmox"}
	kubevirtOnly := map[string]string{"kubevirt": "talos"}
	for _, tc := range []struct {
		name      string
		defaults  map[string]string
		op        av1.Operation
		pool, old map[string]any
		want      string
		refused   string
	}{
		{"a pool without a substrate takes the kubevirt default", both, av1.Create, map[string]any{}, nil, platform, ""},
		{"a kubevirt pool takes the kubevirt default", both, av1.Create, map[string]any{"substrate": "kubevirt"}, nil, platform, ""},
		{"an empty substrate is the default substrate", both, av1.Create, map[string]any{"substrate": ""}, nil, platform, ""},
		{"a proxmox pool takes the proxmox default", both, av1.Create, map[string]any{"substrate": "proxmox"}, nil, "acme-proxmox", ""},
		{"a proxmox pool without a proxmox default is refused", kubevirtOnly, av1.Create, map[string]any{"substrate": "proxmox"}, nil, "", `no default WorkerClass for substrate "proxmox": name a WorkerClass in workerClassName, or publish a WorkerClass with substrates.proxmox and set defaultWorkerClass.proxmox in the cozystack.kubernetes-worker-classes Package to it`},
		{"no defaults refuse a kubevirt pool", map[string]string{}, av1.Create, map[string]any{}, nil, "", `no default WorkerClass for substrate "kubevirt"`},
		{"a proxmox pool naming a class needs no default", kubevirtOnly, av1.Create, map[string]any{"substrate": "proxmox", "workerClassName": "acme-proxmox"}, nil, "", ""},
		{"an update keeps the stored class without a default", kubevirtOnly, av1.Update, map[string]any{"substrate": "proxmox"}, map[string]any{"substrate": "proxmox", "workerClassName": "acme-proxmox"}, "acme-proxmox", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Mutator{Defaults: tc.defaults, Aliases: map[string]string{"talos": platform}}
			resp := m.Handle(context.Background(), req(tc.op, tc.pool, tc.old))
			if tc.refused != "" {
				if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, tc.refused) {
					t.Fatalf("allowed=%v result=%v, want refused with %q", resp.Allowed, resp.Result, tc.refused)
				}
				return
			}
			if got := patched(t, resp); got != tc.want {
				t.Fatalf("patched workerClassName=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidation(t *testing.T) {
	deleting := class("deleting")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	unprotected := class("unprotected")
	unprotected.Finalizers = nil
	v := &Validator{Reader: reader(t, class("custom"), class("other"), class("legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d"), deleting, unprotected)}
	legacy := map[string]any{"version": "v1.35", "talos": map[string]any{"version": "v1.13.6"}, "kernelModules": []any{}}
	with := func(base map[string]any, k string, val any) map[string]any {
		out := map[string]any{}
		for key, value := range base {
			out[key] = value
		}
		out[k] = val
		return out
	}
	for _, tc := range []struct {
		name      string
		op        av1.Operation
		pool, old map[string]any
		message   string
	}{
		{"create on a class", av1.Create, map[string]any{"workerClassName": "custom"}, nil, ""},
		{"create without a class", av1.Create, map[string]any{}, nil, "workerClassName"},
		{"create naming an alias the mutator did not replace", av1.Create, map[string]any{"workerClassName": "talos"}, nil, "family alias"},
		{"create on a missing class", av1.Create, map[string]any{"workerClassName": "missing"}, nil, `"missing" does not exist`},
		{"create on a deleting class", av1.Create, map[string]any{"workerClassName": "deleting"}, nil, "is deleting"},
		{"create on a class not yet protected", av1.Create, map[string]any{"workerClassName": "unprotected"}, nil, "not yet protected"},
		{"stay on a deleting class", av1.Update, map[string]any{"workerClassName": "deleting"}, map[string]any{"workerClassName": "deleting"}, ""},
		{"stay on a class not yet protected", av1.Update, map[string]any{"workerClassName": "unprotected"}, map[string]any{"workerClassName": "unprotected"}, ""},
		{"move onto a deleting class", av1.Update, map[string]any{"workerClassName": "deleting"}, map[string]any{"workerClassName": "custom"}, "is deleting"},
		{"move between classes", av1.Update, map[string]any{"workerClassName": "other"}, map[string]any{"workerClassName": "custom"}, ""},
		{"remove the class", av1.Update, map[string]any{}, map[string]any{"workerClassName": "custom"}, "preserved"},
		{"create on a migration class", av1.Create, map[string]any{"workerClassName": "legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, nil, "platform migration"},
		{"move onto a migration class", av1.Update, map[string]any{"workerClassName": "legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, map[string]any{"workerClassName": "custom"}, "platform migration"},
		{"stay on a migration class", av1.Update, map[string]any{"workerClassName": "legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d", "maxReplicas": 3}, map[string]any{"workerClassName": "legacy-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, ""},
		{"a pool without a class keeps its OS settings", av1.Update, with(legacy, "maxReplicas", 3), legacy, ""},
		{"a pool without a class changes talos", av1.Update, with(legacy, "talos", map[string]any{"version": "v1.13.9"}), legacy, "talos cannot change on a pool without a WorkerClass"},
		{"a pool without a class drops kernelModules", av1.Update, map[string]any{"version": "v1.35", "talos": map[string]any{"version": "v1.13.6"}}, legacy, "kernelModules cannot change"},
		{"a pool without a class adds osImage", av1.Update, with(legacy, "osImage", map[string]any{}), legacy, "osImage cannot change"},
		{"a pool without a class adds templateTags", av1.Update, with(legacy, "proxmox", map[string]any{"templateTags": []any{"talos"}}), legacy, "proxmox.templateTags cannot change"},
		{"Talos refuses SSH keys", av1.Create, map[string]any{"workerClassName": "custom", "sshKeys": []any{"key"}}, nil, "Talos has no SSH server"},
		{"a pool without a class keeps other proxmox settings mutable", av1.Update, with(legacy, "proxmox", map[string]any{"cores": 4}), legacy, ""},
		{"a pool without a class chooses a class", av1.Update, map[string]any{"workerClassName": "custom", "version": "v1.35"}, legacy, "platform migration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := v.Handle(context.Background(), req(tc.op, tc.pool, tc.old))
			if resp.Allowed != (tc.message == "") {
				t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
			}
			if tc.message != "" && (resp.Result == nil || !strings.Contains(resp.Result.Message, tc.message)) {
				t.Fatalf("message=%v want %q", resp.Result, tc.message)
			}
		})
	}
}

// The key's presence is the choice, so an empty value is refused like any
// other, on both verbs.
func TestAPoolWithAClassCarriesNoOSKey(t *testing.T) {
	v := &Validator{Reader: reader(t, class("custom"))}
	for _, field := range []struct {
		key   string
		value any
	}{
		{"talos", map[string]any{"version": "v1.13.9"}},
		{"talos", map[string]any{}},
		{"kernelModules", []any{}},
		{"osImage", map[string]any{}},
		{"proxmox", map[string]any{"templateTags": []any{}}},
	} {
		pool := map[string]any{"workerClassName": "custom", field.key: field.value}
		for _, op := range []av1.Operation{av1.Create, av1.Update} {
			old := map[string]any(nil)
			if op == av1.Update {
				old = map[string]any{"workerClassName": "custom"}
			}
			t.Run(fmt.Sprintf("%s %v %s", field.key, field.value, op), func(t *testing.T) {
				resp := v.Handle(context.Background(), req(op, pool, old))
				if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "is set by the WorkerClass and cannot be set on a pool") {
					t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
				}
			})
		}
	}
}

// The mutator names the platform class from start, while the controller may
// still be creating it.
func TestAPlatformClassNotCreatedYetIsRetried(t *testing.T) {
	v := &Validator{Reader: reader(t), Generated: map[string]*workers.WorkerClassSpec{"talos-71937a93be3b81b60ff6658bbf1fe66af40c833d": &class("talos-71937a93be3b81b60ff6658bbf1fe66af40c833d").Spec}}
	resp := v.Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, nil))
	if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "not yet protected against deletion; retry") {
		t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
	}
}

// The controller notices a replaced platform class asynchronously; admission
// must not hand pools a foreign class under the generated name meanwhile.
func TestAForeignClassUnderAGeneratedNameIsRefused(t *testing.T) {
	foreign := class("talos-71937a93be3b81b60ff6658bbf1fe66af40c833d")
	foreign.Spec.Talos.Version = "v1.13.6"
	v := &Validator{Reader: reader(t, foreign), Generated: map[string]*workers.WorkerClassSpec{"talos-71937a93be3b81b60ff6658bbf1fe66af40c833d": &class("talos-71937a93be3b81b60ff6658bbf1fe66af40c833d").Spec}}
	resp := v.Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, nil))
	if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "is not the class the platform generated") {
		t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
	}
}

// A deleting platform class that pools still hold cannot take new pools, and
// the denial says how the operator gets a new one; the pools on it move off
// to the class that replaces it.
func TestADeletingPlatformClassNamesTheRemedy(t *testing.T) {
	deleting := class("talos-71937a93be3b81b60ff6658bbf1fe66af40c833d")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	v := &Validator{Reader: reader(t, deleting, class("hoster-new")), Generated: map[string]*workers.WorkerClassSpec{"talos-71937a93be3b81b60ff6658bbf1fe66af40c833d": &class("talos-71937a93be3b81b60ff6658bbf1fe66af40c833d").Spec}}
	resp := v.Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}, nil))
	if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "change platform.talos or defaultWorkerClass in the cozystack.kubernetes-worker-classes Package") {
		t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
	}
	resp = v.Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": "hoster-new"}, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}))
	if !resp.Allowed {
		t.Fatalf("moving off the deleting class: %v", resp.Result)
	}
	resp = v.Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d", "maxReplicas": 3}, map[string]any{"workerClassName": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}))
	if !resp.Allowed {
		t.Fatalf("a pool staying on the deleting class: %v", resp.Result)
	}
}

func TestAPoolWithoutAClassIsCheckedWithoutReadingClasses(t *testing.T) {
	r := interceptor.NewClient(reader(t), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return apierrors.NewForbidden(schema.GroupResource{Group: "cozystack.io", Resource: "workerclasses"}, "custom", fmt.Errorf("read denied"))
	}})
	v := &Validator{Reader: r}
	resp := v.Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "custom"}, nil))
	if resp.Allowed || resp.Result == nil || resp.Result.Code != http.StatusInternalServerError {
		t.Fatalf("a failed class read was admitted: %v", resp)
	}
	if resp = v.Handle(context.Background(), req(av1.Update, map[string]any{}, map[string]any{})); !resp.Allowed {
		t.Fatalf("a pool without a class read a class: %v", resp.Result)
	}
}

// A stored legacy null means "not set" and a pool keeping it must stay
// admissible.
func TestAPoolWithoutAClassKeepsAStoredNull(t *testing.T) {
	stored := map[string]any{"version": "v1.35", "talos": map[string]any{"imageFactoryCA": nil}}
	update := map[string]any{"version": "v1.34", "talos": map[string]any{"imageFactoryCA": nil}}
	if resp := (&Validator{Reader: reader(t)}).Handle(context.Background(), req(av1.Update, update, stored)); !resp.Allowed {
		t.Fatalf("denied: %v", resp.Result)
	}
}

// The stored pool is one the resolver refuses. An update that leaves every
// field the resolver reads as stored cannot change that and is admitted;
// one that changes such a field is resolved and refused.
func TestAPoolWithoutAClassIsResolvedOnlyWhenAResolvedFieldChanges(t *testing.T) {
	stored := map[string]any{"version": "v1.35", "maxReplicas": 1, "osImage": map[string]any{"factory": map[string]any{"version": "v1.13"}}}
	refused := `legacy pool: osImage.factory.version "v1.13" must be a full release`
	with := func(base map[string]any, k string, v any) map[string]any { m := maps.Clone(base); m[k] = v; return m }
	for _, tc := range []struct {
		name   string
		update map[string]any
		want   string
	}{
		{"maxReplicas", with(stored, "maxReplicas", 3), ""},
		{"version", with(stored, "version", "v1.34"), refused},
		{"gpus", with(stored, "gpus", []any{map[string]any{"name": "nvidia.com/AD102GL_L40S"}}), refused},
		{"sshKeys", with(stored, "sshKeys", []any{"ssh-ed25519 AAAA"}), "legacy pool: sshKeys: Talos has no SSH server"},
		{"osImage", with(stored, "osImage", map[string]any{"factory": map[string]any{"version": "v1.13.6"}}), "osImage cannot change on a pool without a WorkerClass"},
	} {
		resp := (&Validator{Reader: reader(t)}).Handle(context.Background(), req(av1.Update, tc.update, stored))
		switch {
		case tc.want == "" && !resp.Allowed:
			t.Errorf("%s: denied: %s", tc.name, resp.Result.Message)
		case tc.want != "" && (resp.Allowed || !strings.HasPrefix(resp.Result.Message, tc.want)):
			t.Errorf("%s: allowed=%v message=%q, want %q", tc.name, resp.Allowed, resp.Result.Message, tc.want)
		}
	}
}

func TestANullWorkerClassNameIsRefused(t *testing.T) {
	handlers := []ca.Handler{&Mutator{Defaults: map[string]string{"kubevirt": "custom"}}, &Validator{Reader: reader(t)}}
	null := map[string]any{"workerClassName": nil, "version": "v1.35"}
	for _, r := range []ca.Request{req(av1.Create, null, nil), req(av1.Update, null, map[string]any{"version": "v1.35"}), req(av1.Update, null, map[string]any{"workerClassName": "custom", "version": "v1.35"})} {
		for _, h := range handlers {
			resp := h.Handle(context.Background(), r)
			if resp.Allowed || !strings.Contains(resp.Result.Message, "workerClassName: got null, want string") {
				t.Errorf("%s by %T: allowed=%v %v", r.Operation, h, resp.Allowed, resp.Result)
			}
		}
	}
}

func TestANullClassStoredOnThePoolIsNamedAsStored(t *testing.T) {
	stored := map[string]any{"workerClassName": nil, "version": "v1.35"}
	for _, tc := range []struct {
		h   ca.Handler
		new map[string]any
	}{
		{&Mutator{Defaults: map[string]string{"kubevirt": "custom"}}, map[string]any{"version": "v1.35"}},
		{&Validator{Reader: reader(t)}, map[string]any{"workerClassName": "custom", "version": "v1.35"}},
	} {
		resp := tc.h.Handle(context.Background(), req(av1.Update, tc.new, stored))
		if resp.Allowed || !strings.Contains(resp.Result.Message, "stored pool: workerClassName: got null, want string") {
			t.Errorf("%T: allowed=%v %v", tc.h, resp.Allowed, resp.Result)
		}
	}
}

func TestMalformedRequestsFailClosed(t *testing.T) {
	handlers := []ca.Handler{&Mutator{Defaults: map[string]string{"kubevirt": "custom"}}, &Validator{Reader: reader(t)}}
	for _, h := range handlers {
		for _, r := range []ca.Request{req(av1.Update, map[string]any{}, nil), req(av1.Create, map[string]any{"workerClassName": 123}, nil)} {
			if resp := h.Handle(context.Background(), r); resp.Allowed {
				t.Errorf("malformed request allowed by %T", h)
			}
		}
	}
}

// Mutating and validating admission can land on different controller versions
// during rollout. The old validator knows only its old generated class, but
// verifies the identity of a new generated name from its live content too.
func TestANewMutatorAndAnOldValidatorAgreeOnGeneratedClassIdentity(t *testing.T) {
	oldName, oldSpec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	newName, newSpec, err := config.PlatformClass(map[string]any{"installerRepository": "registry.example.com/new-installer"})
	if err != nil {
		t.Fatal(err)
	}
	m := &Mutator{Defaults: map[string]string{"kubevirt": "talos"}, Aliases: map[string]string{"talos": newName}}
	name := patched(t, m.Handle(context.Background(), req(av1.Create, map[string]any{}, nil)))
	for _, foreign := range []bool{false, true} {
		live := &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: newName, Finalizers: []string{controller.Finalizer}}, Spec: *newSpec.DeepCopy()}
		if foreign {
			live.Spec.Talos.InstallerRepository = "registry.example.com/foreign"
		}
		v := &Validator{Reader: reader(t, live), Generated: map[string]*workers.WorkerClassSpec{oldName: oldSpec}}
		resp := v.Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": name}, nil))
		if resp.Allowed == foreign {
			t.Fatalf("foreign=%v: allowed=%v, result=%v", foreign, resp.Allowed, resp.Result)
		}
		if foreign && (resp.Result == nil || !strings.Contains(resp.Result.Message, "does not match the content hash")) {
			t.Fatalf("foreign identity not named: %v", resp.Result)
		}
	}
}

// Only a pool taking a class is checked against its content hash; one that
// stays on it keeps scaling during a rollback to a controller that decodes the
// class differently.
func TestAPoolStayingOnAGeneratedClassIsNotCheckedAgain(t *testing.T) {
	name, spec, err := config.PlatformClass(map[string]any{"installerRepository": "registry.example.com/new-installer"})
	if err != nil {
		t.Fatal(err)
	}
	drifted := &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{controller.Finalizer}}, Spec: *spec.DeepCopy()}
	drifted.Spec.Talos.InstallerRepository = "registry.example.com/as-decoded"
	v := &Validator{Reader: reader(t, drifted, class("hoster-other"))}
	staying := v.Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": name, "maxReplicas": 3}, map[string]any{"workerClassName": name}))
	if !staying.Allowed {
		t.Fatalf("a pool staying on its class was refused: %v", staying.Result)
	}
	for _, r := range []ca.Request{
		req(av1.Create, map[string]any{"workerClassName": name}, nil),
		req(av1.Update, map[string]any{"workerClassName": name}, map[string]any{"workerClassName": "hoster-other"}),
	} {
		if resp := v.Handle(context.Background(), r); resp.Allowed || !strings.Contains(resp.Result.Message, "does not match the content hash") {
			t.Fatalf("%s onto the class: allowed=%v %v", r.Operation, resp.Allowed, resp.Result)
		}
	}
}

func TestAPoolStayingOnItsPlatformClassIsNotComparedAgain(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	live := &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{controller.Finalizer}}, Spec: *spec.DeepCopy()}
	expected := spec.DeepCopy()
	expected.Talos.InstallerRepository = "registry.example.com/expected-by-this-version"
	v := &Validator{Reader: reader(t, live, class("hoster-other")), Generated: map[string]*workers.WorkerClassSpec{name: expected}}
	staying := v.Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": name, "maxReplicas": 3}, map[string]any{"workerClassName": name}))
	if !staying.Allowed {
		t.Fatalf("a pool staying on its class was refused: %v", staying.Result)
	}
	for _, r := range []ca.Request{
		req(av1.Create, map[string]any{"workerClassName": name}, nil),
		req(av1.Update, map[string]any{"workerClassName": name}, map[string]any{"workerClassName": "hoster-other"}),
	} {
		if resp := v.Handle(context.Background(), r); resp.Allowed || !strings.Contains(resp.Result.Message, "is not the class the platform generated") {
			t.Fatalf("%s onto the class: allowed=%v %v", r.Operation, resp.Allowed, resp.Result)
		}
	}
}

// A tenant whose class does not support a new Kubernetes minor raises the
// pool in one update: the new version with the alias, which admission turns
// into the current platform class.
func TestOneUpdateMovesAPoolToANewMinorAndThePlatformClass(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	platform := &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{controller.Finalizer}}, Spec: *spec}
	old := class("hoster-old")
	old.Spec.Talos.Version = "v1.13.6"
	stored := map[string]any{"workerClassName": "hoster-old", "version": "v1.30"}

	alone := (&Validator{Reader: reader(t, old, platform)}).Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": "hoster-old", "version": "v1.29"}, stored))
	if alone.Allowed || !strings.Contains(alone.Result.Message, "does not support Kubernetes v1.29") || !strings.Contains(alone.Result.Message, "send workerClassName: talos") {
		t.Fatalf("a minor the class does not support: allowed=%v %v", alone.Allowed, alone.Result)
	}

	update := map[string]any{"workerClassName": "talos", "version": "v1.36"}
	moved := patched(t, (&Mutator{Defaults: map[string]string{"kubevirt": "talos"}, Aliases: map[string]string{"talos": name}}).Handle(context.Background(), req(av1.Update, update, stored)))
	if moved != name {
		t.Fatalf("alias resolved to %q, want %q", moved, name)
	}
	update["workerClassName"] = moved
	if resp := (&Validator{Reader: reader(t, old, platform)}).Handle(context.Background(), req(av1.Update, update, stored)); !resp.Allowed {
		t.Fatalf("the moved pool was refused: %v", resp.Result)
	}
}

// A name under a generated prefix without a valid content hash is refused for
// its form, before any lookup; no class can carry it, since the CRD refuses it.
func TestAMalformedGeneratedNameIsRefusedForItsForm(t *testing.T) {
	resp := (&Validator{Reader: reader(t)}).Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "talos-notahash"}, nil))
	if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "reserved generated-name prefix but has no valid content hash") {
		t.Fatalf("malformed generated name: allowed=%v %v", resp.Allowed, resp.Result)
	}
}

// A refusal about the pool itself is returned as it is: the remedy for a class
// that does not fit would point the tenant at the wrong change.
func TestAPoolRefusalCarriesNoClassRemedy(t *testing.T) {
	resp := (&Validator{Reader: reader(t, class("custom"))}).Handle(context.Background(), req(av1.Create, map[string]any{"workerClassName": "custom", "kernelModules": []any{}}, nil))
	if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, "is set by the WorkerClass") || strings.Contains(resp.Result.Message, "choose a class that fits the pool") {
		t.Fatalf("pool refusal: allowed=%v %v", resp.Allowed, resp.Result)
	}
}

func kairosClass(name, release string) *workers.WorkerClass {
	return &workers.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{controller.Finalizer}}, Spec: workers.WorkerClassSpec{
		Bootstrap: workers.BootstrapKairos,
		Image:     &workers.WorkerImage{KubernetesVersion: release, Reference: "registry.example.com/kairos/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
	}}
}

func TestKairosValidation(t *testing.T) {
	v := &Validator{Reader: reader(t, kairosClass("acme-kairos", "v1.35.2"), kairosClass("acme-kairos-next", "v1.35.3"), kairosClass("acme-kairos-old", "v1.34.3"), class("custom"))}
	m := &Mutator{Defaults: map[string]string{"kubevirt": "talos"}, Aliases: map[string]string{"talos": "talos-71937a93be3b81b60ff6658bbf1fe66af40c833d"}}
	kairos := func(extra map[string]any) map[string]any {
		pool := map[string]any{"workerClassName": "acme-kairos", "version": "v1.35"}
		for k, val := range extra {
			pool[k] = val
		}
		return pool
	}
	for _, tc := range []struct {
		name      string
		op        av1.Operation
		pool, old map[string]any
		message   string
	}{
		{"create on a Kairos class", av1.Create, kairos(nil), nil, ""},
		{"create with one SSH key", av1.Create, kairos(map[string]any{"sshKeys": []any{"ssh-ed25519 AAAA one"}}), nil, ""},
		{"create with two SSH keys", av1.Create, kairos(map[string]any{"sshKeys": []any{"ssh-ed25519 AAAA one", "ssh-ed25519 AAAA two"}}), nil, "authorizes a single key"},
		{"create with a GPU", av1.Create, kairos(map[string]any{"gpus": []any{map[string]any{"name": "nvidia.com/GA102GL_A10"}}}), nil, "no NVIDIA driver path"},
		{"create on Proxmox", av1.Create, kairos(map[string]any{"substrate": "proxmox"}), nil, "substrates.proxmox.templateTags"},
		{"create with another minor", av1.Create, kairos(map[string]any{"workerClassName": "acme-kairos-old"}), nil, "is not a release of the pool's version v1.35"},
		{"create below the Kairos minimum on a class above it", av1.Create, kairos(map[string]any{"version": "v1.34"}), nil, "Kairos workers need Kubernetes v1.35 or later; raise the pool's version"},
		{"create below the Kairos minimum", av1.Create, map[string]any{"workerClassName": "acme-kairos-old", "version": "v1.34"}, nil, "Kairos workers need Kubernetes v1.35 or later; raise the pool's version"},
		{"create with Talos settings", av1.Create, kairos(map[string]any{"talos": map[string]any{}}), nil, "is set by the WorkerClass and cannot be set on a pool"},
		{"create naming the kairos alias", av1.Create, kairos(map[string]any{"workerClassName": "kairos"}), nil, "name a WorkerClass with bootstrap kairos"},
		{"move between Kairos classes", av1.Update, kairos(map[string]any{"workerClassName": "acme-kairos-next"}), kairos(nil), ""},
		{"move from Kairos to Talos", av1.Update, kairos(map[string]any{"workerClassName": "custom"}), kairos(nil), `WorkerClass "custom" is talos and the pool runs kairos workers of WorkerClass "acme-kairos"`},
		{"move from Talos to Kairos", av1.Update, kairos(nil), map[string]any{"workerClassName": "custom", "version": "v1.35"}, `WorkerClass "acme-kairos" is kairos and the pool runs talos workers of WorkerClass "custom"`},
		{"move off a gone class is left to the chart", av1.Update, kairos(nil), map[string]any{"workerClassName": "gone", "version": "v1.35"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req(tc.op, tc.pool, tc.old)
			if tc.op == av1.Create {
				if mutated := m.Handle(context.Background(), r); !mutated.Allowed || len(mutated.Patches) != 0 {
					t.Fatalf("the mutator changed a Kairos request: %v %v", mutated.Result, mutated.Patches)
				}
			}
			resp := v.Handle(context.Background(), r)
			if resp.Allowed != (tc.message == "") {
				t.Fatalf("allowed=%v result=%v", resp.Allowed, resp.Result)
			}
			if tc.message != "" && (resp.Result == nil || !strings.Contains(resp.Result.Message, tc.message)) {
				t.Fatalf("message=%v want %q", resp.Result, tc.message)
			}
			// Only a class whose image is of another minor is fixed by choosing
			// another Kairos class; no Kairos refusal suggests the Talos alias.
			if tc.message != "" {
				classRemedy := strings.Contains(resp.Result.Message, "choose a Kairos WorkerClass whose image matches")
				if classRemedy != (tc.name == "create with another minor") || strings.Contains(resp.Result.Message, "workerClassName: talos") {
					t.Fatalf("remedy in %q", resp.Result.Message)
				}
			}
		})
	}
}

func TestAFailedReadOfTheStoredClassFailsClosed(t *testing.T) {
	r := interceptor.NewClient(reader(t, kairosClass("acme-kairos", "v1.35.2")), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if key.Name == "stored" {
			return apierrors.NewForbidden(schema.GroupResource{Group: "cozystack.io", Resource: "workerclasses"}, key.Name, fmt.Errorf("read denied"))
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	resp := (&Validator{Reader: r}).Handle(context.Background(), req(av1.Update, map[string]any{"workerClassName": "acme-kairos", "version": "v1.35"}, map[string]any{"workerClassName": "stored", "version": "v1.35"}))
	if resp.Allowed || resp.Result == nil || resp.Result.Code != http.StatusInternalServerError {
		t.Fatalf("a failed read of the stored class was admitted: %v", resp)
	}
}

func TestKairosMinorUpgradeRefusalNamesAKairosClass(t *testing.T) {
	v := &Validator{Reader: reader(t, kairosClass("hoster-kairos", "v1.35.2"))}
	response := v.Handle(context.Background(), req(av1.Update,
		map[string]any{"workerClassName": "hoster-kairos", "version": "v1.36"},
		map[string]any{"workerClassName": "hoster-kairos", "version": "v1.35"}))
	if response.Allowed || response.Result == nil {
		t.Fatalf("incompatible minor was allowed: %v", response)
	}
	if !strings.Contains(response.Result.Message, "is not a release of the pool's version v1.36") || !strings.Contains(response.Result.Message, "choose a Kairos WorkerClass") || strings.Contains(response.Result.Message, "workerClassName: talos") {
		t.Fatalf("refusal suggests a forbidden family switch: %s", response.Result.Message)
	}
}
