package application

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"

	"github.com/cozystack/cozystack/internal/gpu/model"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// longLiteral is a number of value 1 written with millions of characters.
func longLiteral() string { return "1." + strings.Repeat("0", 3_000_000) }

const literalBudget = 2 * time.Second

func expectQuick(t *testing.T, name string, run func()) {
	t.Helper()
	start := time.Now()
	run()
	if elapsed := time.Since(start); elapsed > literalBudget {
		t.Fatalf("%s took %s, want it bounded", name, elapsed)
	}
}

// A count or replica literal of any length is refused before it is parsed.
func TestGPUCoordinateLiteralOfAnyLengthIsRefusedBeforeParsing(t *testing.T) {
	for _, tc := range []struct {
		name, kind, values, field string
	}{
		{"count", vmInstanceKind, `{"gpus":[{"className":"a","count":` + longLiteral() + `}]}`, "spec.gpus[0]"},
		{"maxReplicas", kubernetesNodesKind, `{"maxReplicas":` + longLiteral() + `,"gpus":[{"className":"a"}]}`, "spec.maxReplicas"},
		{"minReplicas", kubernetesNodesKind, `{"minReplicas":` + longLiteral() + `,"maxReplicas":2,"gpus":[{"className":"a"}]}`, "spec.minReplicas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), gpuClass("a"), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
			expectQuick(t, tc.name, func() {
				list, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.values), nil)
				if err != nil || len(list) == 0 || !strings.HasPrefix(list[0].Field, tc.field) {
					t.Fatalf("errs=%v err=%v, want a refusal at %s", list, err, tc.field)
				}
			})
		})
	}
}

// A write is not slowed or failed by what is stored in a pool it is not held
// to, a release with a huge count in another pool, or by a tenant of its own
// pool whose huge budget is under a key the write does not raise, which
// declares nothing.
func TestGPUOversizedStoredValueOfAnotherPoolDoesNotAffectAWrite(t *testing.T) {
	huge := gpuRelease("tenant-other", "vm-instance-huge", vmInstanceKind, `{"gpus":[{"className":"a","count":`+longLiteral()+`}]}`)
	hugeBudget := tenantHelmRelease(t, "hugebudget", rootTenantNamespace, map[string]string{classBKey: longLiteral()})
	r := gpuProducerREST(t, vmInstanceKind, new(int), gpuClass("a"),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}),
		// other is a pool root of its own for the total.
		tenantHelmRelease(t, "other", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		tenantHelmRelease(t, "mine", rootTenantNamespace, nil),
		huge, hugeBudget)
	expectQuick(t, "write", func() {
		_, err := r.Create(request.WithNamespace(context.Background(), "tenant-mine"), gpuApplication("tenant-mine", "example", `{"gpus":[{"className":"a"}]}`), nil, &metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("err=%v, want the write admitted", err)
		}
	})
}

// A stored count too long to read makes its release unreadable, so the write
// that raises its key gets a 500; a stored budget that long declares nothing,
// so its tenant's VMs count in the pool above. Both are decided quickly.
func TestGPUOversizedStoredValueInThePoolIsUnreadable(t *testing.T) {
	for name, hr := range map[string]*helmv2.HelmRelease{
		"count":  gpuRelease(rootTenantNamespace, "vm-instance-huge", vmInstanceKind, `{"gpus":[{"className":"a","count":`+longLiteral()+`}]}`),
		"budget": tenantHelmRelease(t, "huge", rootTenantNamespace, map[string]string{totalGPU: longLiteral()}),
	} {
		t.Run(name, func(t *testing.T) {
			objects := []client.Object{tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}), hr}
			if name == "budget" {
				objects = append(objects, gpuRelease("tenant-huge", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":7}]}`))
			}
			r := gpuProducerREST(t, vmInstanceKind, new(int), append(objects, gpuClass("a"))...)
			expectQuick(t, "write", func() {
				count := "1"
				if name == "budget" {
					count = "2"
				}
				_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":`+count+`}]}`), nil, &metav1.CreateOptions{})
				if name == "count" && !apierrors.IsInternalError(err) {
					t.Fatalf("err=%v, want a 500 for the unreadable release in the pool", err)
				}
				// A budget too long to read declares nothing, so its tenant's VM,
				// which holds 7 of the root's 8, counts in the root's pool.
				if name == "budget" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "7 in use by its VMs and worker pools")) {
					t.Fatalf("err=%v, want a refusal against the root with 7 in use", err)
				}
			})
		})
	}
}

// A write that no budget bounds reads at most the tenants on its chain: a
// release list that fails does not fail it.
func TestGPUWriteNoBudgetBoundsDoesNotListReleases(t *testing.T) {
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind, "Tenant"} {
		t.Run(kind, func(t *testing.T) {
			r := gpuProducerREST(t, kind, new(int), gpuClass("a"),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classBKey: "1"}),
				tenantHelmRelease(t, "mine", rootTenantNamespace, nil))
			lists := 0
			r.w = interceptor.NewClient(r.w, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*helmv2.HelmReleaseList); ok {
					lists++
					return errors.New("etcdserver: request timed out")
				}
				return c.List(ctx, list, opts...)
			}})
			namespace, app := "tenant-mine", gpuApplication("tenant-mine", "example", `{"maxReplicas":1,"gpus":[{"className":"a"}]}`)
			if kind == "Tenant" {
				namespace, app = rootTenantNamespace, gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"`+classAKey+`":"2"}}`)
			}
			errs, err := r.validateGPUBudget(request.WithNamespace(context.Background(), namespace), app, nil)
			if len(errs) > 0 || err != nil || lists != 0 {
				t.Fatalf("errs=%v err=%v lists=%d, want the write decided without listing", errs, err, lists)
			}
		})
	}
}

// A tenant of the chain that cannot be read is an unavailable source.
func TestGPUChainReadFailureIsSanitized(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), gpuClass("a"), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
	r.w = interceptor.NewClient(r.w, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*helmv2.HelmRelease); ok {
			return errors.New("private backing source identifier")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	_, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a"}]}`), nil)
	if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "private backing") {
		t.Fatalf("err=%v, want a sanitized 500", err)
	}
}

// The bounds are inclusive: the longest literal is read, one character more
// is not.
func TestGPUCoordinateLiteralBoundary(t *testing.T) {
	digits := func(n int) string { return "1" + strings.Repeat("0", n-1) }
	r := gpuProducerREST(t, kubernetesNodesKind, new(int), gpuClass("a"), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
	for _, tc := range []struct {
		length  int
		wantMsg string
	}{
		{model.MaxNumberLen, "requested"},
		{model.MaxNumberLen + 1, "invalid worker maxReplicas"},
	} {
		errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "pool", `{"maxReplicas":`+digits(tc.length)+`,"gpus":[{"className":"a"}]}`), nil)
		if err != nil || len(errs) == 0 || !strings.Contains(errs[0].Detail, tc.wantMsg) {
			t.Errorf("length %d: errs=%v err=%v, want a refusal saying %q", tc.length, errs, err, tc.wantMsg)
		}
	}
}

func TestTenantReleaseKey(t *testing.T) {
	for namespace, want := range map[string]client.ObjectKey{
		"tenant-root":        {Namespace: "tenant-root", Name: "tenant-root"},
		"tenant-foo":         {Namespace: "tenant-root", Name: "tenant-foo"},
		"tenant-foo-bar":     {Namespace: "tenant-foo", Name: "tenant-bar"},
		"tenant-foo-bar-baz": {Namespace: "tenant-foo-bar", Name: "tenant-baz"},
	} {
		if got := tenantReleaseKey(namespace); got != want {
			t.Errorf("tenantReleaseKey(%q) = %v, want %v", namespace, got, want)
		}
	}
}

// A HelmRelease that sits where a tenant's would but is no Tenant of this API
// group declares nothing.
func TestGPUChainIgnoresAReleaseThatIsNoTenant(t *testing.T) {
	foreign := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "0"})
	foreign.Labels = nil
	r := gpuProducerREST(t, vmInstanceKind, new(int), gpuClass("a"), foreign)
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a"}]}`), nil)
	if err != nil || len(errs) > 0 {
		t.Fatalf("errs=%v err=%v, want the budget of a foreign release not to apply", errs, err)
	}
}

// The release list is narrowed to the kinds the check reads, and the tenants
// and releases outside the pools of the keys it decides are not parsed.
func TestGPUPoolListReadsOnlyWhatTheCheckNeeds(t *testing.T) {
	var buf bytes.Buffer
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	klog.SetOutput(&buf)
	defer func() {
		klog.SetOutput(io.Discard)
		_ = fs.Set("logtostderr", "true")
	}()
	broken := tenantHelmRelease(t, "broken", rootTenantNamespace, map[string]string{totalGPU: "x"})
	r := gpuProducerREST(t, vmInstanceKind, new(int), gpuClass("a"),
		tenantHelmRelease(t, "root", rootTenantNamespace, nil),
		tenantHelmRelease(t, "mine", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		broken)
	var selector labels.Selector
	r.w = interceptor.NewClient(r.w, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*helmv2.HelmReleaseList); ok {
			o := &client.ListOptions{}
			o.ApplyOptions(opts)
			selector = o.LabelSelector
		}
		return c.List(ctx, list, opts...)
	}})
	if _, err := r.Create(request.WithNamespace(context.Background(), "tenant-mine"), gpuApplication("tenant-mine", "example", `{"gpus":[{"className":"a"}]}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	klog.Flush()
	if selector == nil || selector.Matches(labels.Set{ApplicationGroupLabel: "apps.cozystack.io", ApplicationKindLabel: "Postgres"}) || !selector.Matches(labels.Set{ApplicationGroupLabel: "apps.cozystack.io", ApplicationKindLabel: "Tenant"}) {
		t.Errorf("selector = %v, want the tenants, VMs and worker pools of the API group only", selector)
	}
	if strings.Contains(buf.String(), "tenant-root/tenant-broken") {
		t.Errorf("log = %q, want a tenant outside the pool left unparsed", buf.String())
	}
}

// The exponent of a count or replica number is bounded, whatever its
// mantissa, so reading it is quick and is refused saying why.
func TestGPUNumberExponentIsRefusedBeforeItIsRead(t *testing.T) {
	for _, tc := range []struct {
		name, kind, values string
	}{
		{"count small", vmInstanceKind, `{"gpus":[{"className":"a","count":1e-1000000}]}`},
		{"count zero", vmInstanceKind, `{"gpus":[{"className":"a","count":0e-1000000}]}`},
		{"count large", vmInstanceKind, `{"gpus":[{"className":"a","count":1e1000000}]}`},
		{"maxReplicas small", kubernetesNodesKind, `{"maxReplicas":1e-1000000,"gpus":[{"className":"a"}]}`},
		{"maxReplicas zero", kubernetesNodesKind, `{"maxReplicas":0e1000000,"gpus":[{"className":"a"}]}`},
		{"minReplicas small", kubernetesNodesKind, `{"minReplicas":1e-1000000,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
		{"minReplicas large", kubernetesNodesKind, `{"minReplicas":1e999999,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
			expectQuick(t, tc.name, func() {
				list, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.values), nil)
				if err != nil || len(list) == 0 || !strings.Contains(list[0].Detail, "exponent of at most 400") {
					t.Fatalf("errs=%v err=%v, want a refusal naming the exponent limit", list, err)
				}
			})
		})
	}
}

// A literal longer than the limit is refused saying so, even when its value
// is whole, and without echoing it back.
func TestGPUNumberLongerThanTheLimitIsRefusedSayingSo(t *testing.T) {
	long := "1." + strings.Repeat("0", 400)
	for _, tc := range []struct {
		kind, values, field string
	}{
		{vmInstanceKind, `{"gpus":[{"className":"a","count":` + long + `}]}`, "spec.gpus[0]"},
		{kubernetesNodesKind, `{"minReplicas":` + long + `,"maxReplicas":2,"gpus":[{"className":"a"}]}`, "spec.minReplicas"},
		{kubernetesNodesKind, `{"maxReplicas":` + long + `,"gpus":[{"className":"a"}]}`, "spec.maxReplicas"},
	} {
		r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
		list, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.values), nil)
		if err != nil || len(list) == 0 || !strings.HasPrefix(list[0].Field, tc.field) || !strings.Contains(list[0].Detail, "at most 320 characters") || strings.Contains(list[0].ErrorBody(), "0000000000") {
			t.Fatalf("%s: errs=%v err=%v, want a refusal naming the length limit and not the literal", tc.field, list, err)
		}
	}
}
