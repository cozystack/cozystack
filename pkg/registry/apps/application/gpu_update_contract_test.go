package application

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func gpuUpdateValues(kind string, count int) string {
	if kind == "Tenant" {
		return fmt.Sprintf(`{"resourceQuotas":{"gpuclass.cozystack.io/devices":"%d"}}`, count)
	}
	if count == 0 {
		return `{}`
	}
	if kind == kubernetesNodesKind {
		return fmt.Sprintf(`{"maxReplicas":1,"gpus":[{"className":"a","count":%d}]}`, count)
	}
	return fmt.Sprintf(`{"gpus":[{"className":"a","count":%d}]}`, count)
}

func TestGPUOwnSourceChangeRechecksTheWholeAttempt(t *testing.T) {
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind, "Tenant"} {
		for _, change := range []string{"resource version", "UID at the same version"} {
			for _, limit := range []string{"0", "1"} {
				t.Run(kind+"/"+change+"/limit="+limit, func(t *testing.T) {
					root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": limit})
					prefix := map[string]string{vmInstanceKind: "vm-instance-", kubernetesNodesKind: "kubernetes-nodes-", "Tenant": "tenant-"}[kind]
					own := gpuRelease(rootTenantNamespace, prefix+"example", kind, gpuUpdateValues(kind, 2))
					own.UID, own.ResourceVersion = "original", "7"
					creates := 0
					r := gpuProducerREST(t, kind, &creates, root, own)
					if kind == kubernetesNodesKind {
						class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
						if err := r.w.Create(context.Background(), class); err != nil {
							t.Fatal(err)
						}
					}
					fresh := false
					writes, callbacks, admissions := 0, 0, 0
					freshUID := change == "UID at the same version"
					projectFresh := func(hr *helmv2.HelmRelease) {
						if fresh && freshUID && client.ObjectKeyFromObject(hr) == client.ObjectKeyFromObject(own) {
							hr.UID = "replacement"
							hr.Spec.Values = &apiextv1.JSON{Raw: []byte(gpuUpdateValues(kind, 0))}
						}
					}
					// The release changes once the first attempt has read it, at
					// whichever read comes next: the GPU check's List for a write
					// that raises a key, the pre-write Get otherwise.
					stir := func(ctx context.Context, c client.WithWatch) error {
						if fresh || callbacks == 0 {
							return nil
						}
						if !freshUID {
							live := &helmv2.HelmRelease{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(own), live); err != nil {
								return err
							}
							live.Spec.Values = &apiextv1.JSON{Raw: []byte(gpuUpdateValues(kind, 0))}
							if err := c.Update(ctx, live); err != nil {
								return err
							}
						}
						fresh = true
						return nil
					}
					wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if _, ok := obj.(*helmv2.HelmRelease); ok && key == client.ObjectKeyFromObject(own) {
								if err := stir(ctx, c); err != nil {
									return err
								}
							}
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							if hr, ok := obj.(*helmv2.HelmRelease); ok {
								projectFresh(hr)
							}
							return nil
						},
						List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
							list, ok := obj.(*helmv2.HelmReleaseList)
							if !ok {
								return c.List(ctx, obj, opts...)
							}
							if err := stir(ctx, c); err != nil {
								return err
							}
							if err := c.List(ctx, obj, opts...); err != nil {
								return err
							}
							for i := range list.Items {
								projectFresh(&list.Items[i])
							}
							return nil
						},
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							writes++
							return c.Update(ctx, obj, opts...)
						},
					})
					r.c, r.w = wrapped, wrapped
					expectOld := func(old runtime.Object) {
						t.Helper()
						want := "2"
						if callbacks > 1 {
							want = "0"
						}
						raw := specRaw(old.(*appsv1alpha1.Application))
						demand, err := gpuDemand(kind, raw)
						if kind == "Tenant" {
							demand, _, err = gpuDeclarations(raw)
						}
						q := demand["gpuclass.cozystack.io/devices"]
						if err != nil || fmt.Sprint(q) != want {
							t.Fatalf("callback%d old=%d want=%s err=%v", callbacks, q, want, err)
						}
					}
					app := gpuApplication(rootTenantNamespace, "example", gpuUpdateValues(kind, 1))
					info := concurrencyObjectInfo{transform: func(_ context.Context, old runtime.Object) (runtime.Object, error) {
						callbacks++
						expectOld(old)
						old.(*appsv1alpha1.Application).Spec.Raw = []byte(`{}`)
						return app.DeepCopy(), nil
					}}
					_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, func(_ context.Context, _, old runtime.Object) error {
						admissions++
						expectOld(old)
						return nil
					}, false, &metav1.UpdateOptions{})
					if kind == "Tenant" && limit == "0" {
						// A Tenant budget is held to its owner, not to its own stored
						// values, so the first attempt is refused before the write.
						if callbacks != 1 || !apierrors.IsInvalid(err) || writes != 0 {
							t.Fatalf("callbacks=%d err=%v writes=%d, want the first attempt refused", callbacks, err, writes)
						}
						return
					}
					if callbacks != 2 || admissions != 2 || !fresh {
						t.Fatalf("callbacks=%d admissions=%d fresh=%v err=%v", callbacks, admissions, fresh, err)
					}
					if limit == "0" {
						if !apierrors.IsInvalid(err) || writes != 0 {
							t.Fatalf("fresh zero budget err=%v writes=%d", err, writes)
						}
					} else if err != nil || writes != 1 {
						t.Fatalf("fresh fitting budget err=%v writes=%d", err, writes)
					}
				})
			}
		}
	}
}

// A source that fails is a 500 for a write that raises a key, with no second
// attempt; a write that lowers it reads no source and is admitted.
func TestGPUUpdateDoesNotRetryASourceFailure(t *testing.T) {
	for _, failSource := range []bool{false, true} {
		t.Run(fmt.Sprint(failSource), func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "0"})
			own := gpuRelease(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`)
			own.UID, own.ResourceVersion = "original", "7"
			creates := 0
			r := gpuProducerREST(t, vmInstanceKind, &creates, root, own)
			writes, callbacks := 0, 0
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
					if _, ok := obj.(*helmv2.HelmReleaseList); ok && failSource {
						return errors.New("private backing source identifier")
					}
					return c.List(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					return c.Update(ctx, obj, opts...)
				},
			})
			r.c, r.w = wrapped, wrapped
			// A write that raises no key never reads the source, so the failing
			// source is met by one that does.
			raw := `{"gpus":[{"className":"a"}]}`
			if failSource {
				raw = `{"gpus":[{"className":"a","count":3}]}`
			}
			app := gpuApplication(rootTenantNamespace, "example", raw)
			info := concurrencyObjectInfo{transform: func(_ context.Context, old runtime.Object) (runtime.Object, error) {
				callbacks++
				old.(*appsv1alpha1.Application).Spec.Raw = []byte(`{}`)
				return app.DeepCopy(), nil
			}}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
			if callbacks != 1 {
				t.Fatalf("callbacks=%d, want one whole attempt", callbacks)
			}
			if failSource {
				if !apierrors.IsInternalError(err) || writes != 0 {
					t.Fatalf("source failure err=%v writes=%d", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("lowering write err=%v writes=%d", err, writes)
			}
		})
	}
}

// A release whose stored GPU entries predate the selector rules keeps taking
// writes that leave those entries alone; editing them applies the rules.
func TestGPUUpdateKeepsUnchangedLegacyEntries(t *testing.T) {
	legacy := `{"gpus":[{"name":"nvidia.com/X","count":2}],"running":true}`
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}))
	for _, tc := range legacyEntryCases {
		t.Run(tc.name, func(t *testing.T) {
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(legacy))
			if refused := err != nil || len(errs) > 0; refused != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
}

// A stored entry with a name and a class was rendered by name only, and stays
// as it is until its gpus list is edited.
func TestGPUUpdateKeepsStoredNameWithClassName(t *testing.T) {
	stored := `{"gpus":[{"name":"nvidia.com/X","className":"foo"}],"running":true}`
	for _, tc := range []struct {
		name, next string
		refused    bool
	}{
		{name: "another field changes", next: `{"gpus":[{"name":"nvidia.com/X","className":"foo"}],"running":false}`},
		{name: "the list is edited", next: `{"gpus":[{"name":"nvidia.com/X","className":"bar"}],"running":true}`, refused: true},
		{name: "the list is replaced by a class entry that fits", next: `{"gpus":[{"className":"foo"}],"maxReplicas":1,"running":true}`},
		{name: "the list is replaced by a class entry that does not fit", next: `{"gpus":[{"className":"foo","count":2}],"running":true}`, refused: true},
	} {
		for _, kind := range []string{vmInstanceKind, kubernetesNodesKind} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := gpuProducerREST(t, kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"}))
				errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(stored))
				if refused := err != nil || len(errs) > 0; refused != tc.refused {
					t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
				}
			})
		}
	}
}

var legacyEntryCases = []struct {
	name, next string
	refused    bool
}{
	{name: "another field changes", next: `{"gpus":[{"name":"nvidia.com/X","count":2}],"running":false}`},
	{name: "the same entries in another key order", next: `{"running":false,"gpus":[{"count":2,"name":"nvidia.com/X"}]}`},
	{name: "the legacy entry is edited", next: `{"gpus":[{"name":"nvidia.com/Y","count":2}],"running":false}`, refused: true},
}

// Only a list of raw names, which no GPU budget counts, is kept unchecked
// while it stays unchanged. Stored class entries that cannot be read are
// refused on any write, since their demand could have grown with it.
func TestGPUUpdateChecksUnreadableClassEntries(t *testing.T) {
	for _, tc := range unreadableClassEntryCases {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(tc.old))
			if refused := err != nil || len(errs) > 0; refused != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
}

var unreadableClassEntryCases = []struct {
	name, kind, old, next string
	refused               bool
}{
	{name: "worker pool with an unreadable class entry", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"className":"a","count":0}]}`, next: `{"maxReplicas":10,"gpus":[{"className":"a","count":0}]}`, refused: true},
	{name: "VM with an unreadable class entry", kind: vmInstanceKind, old: `{"running":true,"gpus":[{"className":"a","count":0}]}`, next: `{"running":false,"gpus":[{"className":"a","count":0}]}`, refused: true},
	{name: "worker pool with legacy raw entries", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: `{"maxReplicas":10,"gpus":[{"name":"nvidia.com/X","count":2}]}`},
}

// A neighbour whose stored gpus list holds raw names only counts nothing
// against a GPU budget, so it does not stop other writes from being decided;
// an unreadable neighbour with a class entry still does.
func TestGPUCheckSkipsLegacyRawNeighbours(t *testing.T) {
	for _, tc := range []struct {
		name, neighbour string
		refused         bool
	}{
		{name: "legacy raw neighbour", neighbour: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`},
		{name: "neighbour with a name and a class", neighbour: `{"gpus":[{"name":"nvidia.com/X","className":"foo"}]}`},
		{name: "unreadable class neighbour", neighbour: `{"gpus":[{"className":"a","count":0}]}`, refused: true},
	} {
		for _, kind := range []string{vmInstanceKind, "Tenant"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				objects := []client.Object{
					tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "4"}),
					tenantHelmRelease(t, "a", rootTenantNamespace, nil),
					tenantHelmRelease(t, "b", rootTenantNamespace, nil),
					gpuRelease("tenant-a", "vm-instance-legacy", vmInstanceKind, tc.neighbour),
				}
				creates := 0
				r := gpuProducerREST(t, kind, &creates, objects...)
				app := gpuApplication("tenant-b", "example", `{"gpus":[{"className":"a","count":1}]}`)
				namespace := "tenant-b"
				if kind == "Tenant" {
					app = gpuApplication(rootTenantNamespace, "c", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"}}`)
					namespace = rootTenantNamespace
				}
				_, err := r.Create(request.WithNamespace(context.Background(), namespace), app, nil, &metav1.CreateOptions{})
				if refused := err != nil; refused != tc.refused {
					t.Fatalf("err=%v creates=%d, want refused=%v", err, creates, tc.refused)
				}
			})
		}
	}
}

// A write that raises no key is not decided by an unreadable release in its
// pool; one that raises a key next to the same release is refused.
func TestGPUWriteThatRaisesNoKeyIgnoresAnUnreadableRelease(t *testing.T) {
	for _, tc := range gpuShortcutCases {
		t.Run(tc.name, func(t *testing.T) {
			old := tc.old
			switch {
			case old != "" || tc.create:
			case tc.kind == "Tenant":
				old = shortcutTenant
			default:
				old = shortcutVM
			}
			r := gpuProducerREST(t, tc.kind, new(int),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "10", classBKey: "10"}),
				tenantHelmRelease(t, "a", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2"}),
				tenantHelmRelease(t, "b", rootTenantNamespace, nil),
				gpuRelease("tenant-a", "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`),
				gpuRelease("tenant-b", "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
			var oldValues []byte
			if !tc.create {
				oldValues = []byte(old)
			}
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(tc.namespace, tc.app, tc.next), oldValues)
			if len(errs) > 0 {
				t.Fatalf("errs = %v, want none", errs)
			}
			if tc.refused != apierrors.IsInternalError(err) || !tc.refused && err != nil {
				t.Fatalf("err = %v, want refused=%v as unavailable", err, tc.refused)
			}
		})
	}
}

// The stored values a row of gpuShortcutCases leaves out of old.
const shortcutVM, shortcutTenant = `{"gpus":[{"className":"a","count":1}],"memory":"1Gi"}`, `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"},"monitoring":false}`

var gpuShortcutCases = []struct {
	name, kind, namespace, app, old, next string
	create, refused                       bool
}{
	{name: "VM changes its memory only", kind: vmInstanceKind, namespace: "tenant-a", app: "example", next: `{"gpus":[{"className":"a","count":1}],"memory":"2Gi"}`},
	{name: "VM raises its GPU count", kind: vmInstanceKind, namespace: "tenant-a", app: "example", next: `{"gpus":[{"className":"a","count":2}],"memory":"1Gi"}`, refused: true},
	{name: "VM moves to another class", kind: vmInstanceKind, namespace: "tenant-a", app: "example", next: `{"gpus":[{"className":"b","count":1}],"memory":"1Gi"}`, refused: true},
	{name: "VM lowers its GPU count", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"className":"a","count":2}],"memory":"1Gi"}`, next: shortcutVM},
	{name: "VM drops its GPUs", kind: vmInstanceKind, namespace: "tenant-a", app: "example", next: `{"memory":"1Gi"}`},
	{name: "pool lowers maxReplicas", kind: kubernetesNodesKind, namespace: "tenant-a", app: "pool", old: `{"gpus":[{"className":"a"}],"maxReplicas":3}`, next: `{"gpus":[{"className":"a"}],"maxReplicas":1}`},
	{name: "VM moves a GPU from one class to another", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"className":"a","count":2},{"className":"b","count":1}]}`, next: `{"gpus":[{"className":"a","count":1},{"className":"b","count":2}]}`, refused: true},
	{name: "VM trades two GPUs of a class for one of another", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"className":"a","count":2}]}`, next: `{"gpus":[{"className":"b","count":1}]}`, refused: true},
	{name: "pool raises count while it lowers maxReplicas", kind: kubernetesNodesKind, namespace: "tenant-a", app: "pool", old: `{"gpus":[{"className":"a"}],"maxReplicas":3}`, next: `{"gpus":[{"className":"a","count":4}],"maxReplicas":1}`, refused: true},
	{name: "VM drops the count of a stored raw name", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: `{"gpus":[{"name":"nvidia.com/X"}]}`},
	{name: "VM repeats a stored raw name once per GPU", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: `{"gpus":[{"name":"nvidia.com/X"},{"name":"nvidia.com/X"}]}`},
	{name: "VM drops a stored raw name with a count", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: `{"memory":"1Gi"}`},
	{name: "VM replaces a stored raw name with a class entry", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: shortcutVM, refused: true},
	{name: "pool is created paused", kind: kubernetesNodesKind, namespace: "tenant-a", app: "pool", create: true, next: `{"gpus":[{"className":"a"}],"maxReplicas":0}`},
	{name: "pool is created with a GPU", kind: kubernetesNodesKind, namespace: "tenant-a", app: "pool", create: true, next: `{"gpus":[{"className":"a"}],"maxReplicas":1}`, refused: true},
	{name: "VM drops its GPUs over unreadable stored class entries", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"className":"a","count":"x"}]}`, next: `{"memory":"1Gi"}`},
	{name: "VM keeps a GPU over unreadable stored class entries", kind: vmInstanceKind, namespace: "tenant-a", app: "example", old: `{"gpus":[{"className":"a","count":"x"}]}`, next: shortcutVM, refused: true},
	{name: "Tenant changes monitoring only", kind: "Tenant", namespace: rootTenantNamespace, app: "a", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"},"monitoring":true}`},
	{name: "Tenant changes its GPU budget", kind: "Tenant", namespace: rootTenantNamespace, app: "a", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"3"},"monitoring":false}`, refused: true},
}

// The refusal of an unreadable tree names no cause, so the log names the
// release that could not be read.
func TestGPUBudgetUnavailableNamesTheUnreadableRelease(t *testing.T) {
	var buf bytes.Buffer
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	klog.SetOutput(&buf)
	defer func() {
		klog.SetOutput(io.Discard)
		_ = fs.Set("logtostderr", "true")
	}()
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "a", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2"}),
		gpuRelease("tenant-a", "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
	_, err := r.Create(request.WithNamespace(context.Background(), "tenant-a"), gpuApplication("tenant-a", "example", `{"gpus":[{"className":"a"}]}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "vm-instance-broken") {
		t.Fatalf("err = %v, want a 500 that names no other release", err)
	}
	klog.Flush()
	if got := buf.String(); !strings.Contains(got, "tenant-a/vm-instance-broken") {
		t.Fatalf("log = %q, want the unreadable release", got)
	}
}

// A refusal for an unreadable tree logs the error that made it unreadable.
func TestGPUBudgetUnavailableLogsTheListError(t *testing.T) {
	var buf bytes.Buffer
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	klog.SetOutput(&buf)
	defer func() {
		klog.SetOutput(io.Discard)
		_ = fs.Set("logtostderr", "true")
	}()
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "a", rootTenantNamespace, nil))
	r.w = interceptor.NewClient(r.w, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*helmv2.HelmReleaseList); ok {
			return errors.New("etcdserver: request timed out")
		}
		return c.List(ctx, list, opts...)
	}})
	_, err := r.validateGPUBudget(context.Background(), gpuApplication("tenant-a", "example", `{"gpus":[{"className":"a"}]}`), nil)
	if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "etcdserver") {
		t.Fatalf("err = %v, want a 500 without the cause", err)
	}
	klog.Flush()
	if got := buf.String(); !strings.Contains(got, "etcdserver: request timed out") {
		t.Fatalf("log = %q, want the List error", got)
	}
}
