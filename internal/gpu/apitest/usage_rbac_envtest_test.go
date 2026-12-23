//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package apitest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func renderedRBACObjects(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	type renderCase struct {
		path, release, namespace, origin string
		values                           []string
	}
	providers := map[string]bool{}
	charts, err := os.ReadDir(filepath.Join(root, "packages/system"))
	if err != nil {
		t.Fatal(err)
	}
	for _, chart := range charts {
		chartPath := filepath.Join(root, "packages/system", chart.Name())
		if !chart.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(chartPath, "Chart.yaml")); os.IsNotExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		selected := false
		if err := filepath.WalkDir(chartPath, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "tests" || entry.Name() == "images" {
					return filepath.SkipDir
				}
				return nil
			}
			if extension := filepath.Ext(path); extension != ".yaml" && extension != ".yml" && extension != ".tpl" {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			selected = selected || bytes.Contains(data, []byte("ClusterRole")) || bytes.Contains(data, []byte("clusterRoleSelectors"))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if selected {
			providers["system/"+chart.Name()] = false
		}
	}
	var cases []renderCase
	sources, err := filepath.Glob(filepath.Join(root, "packages/core/platform/sources/*.yaml"))
	if err != nil || len(sources) == 0 {
		t.Fatalf("PackageSource discovery: %v", err)
	}
	for _, filename := range sources {
		data, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		var source cozyv1alpha1.PackageSource
		if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(&source); err != nil {
			t.Fatal(err)
		}
		for _, variant := range source.Spec.Variants {
			for _, component := range variant.Components {
				if _, selected := providers[component.Path]; !selected || component.Install == nil {
					continue
				}
				if component.Install.Namespace == "" {
					t.Fatalf("installed RBAC component %s/%s/%s has no namespace", source.Name, variant.Name, component.Name)
				}
				release := component.Install.ReleaseName
				if release == "" {
					release = component.Name
				}
				cases = append(cases, renderCase{component.Path, release, component.Install.Namespace, source.Name + "/" + variant.Name + "/" + component.Name, component.ValuesFiles})
				providers[component.Path] = true
			}
		}
	}
	for path, installed := range providers {
		if !installed {
			cases = append(cases, renderCase{path, filepath.Base(path), "tenant-gpu", "chart-default fixture; no direct management Install", nil})
		}
	}
	cases = append(cases, renderCase{"apps/tenant", "tenant-gpu", "tenant-root", "tenant role binding fixture", nil})
	sort.Slice(cases, func(i, j int) bool { return cases[i].path+cases[i].origin < cases[j].path+cases[j].origin })
	var objects []*unstructured.Unstructured
	rendered := map[string]bool{}
	for _, c := range cases {
		chart := filepath.Join(root, "packages", c.path)
		args := []string{"template", c.release, chart, "--namespace", c.namespace}
		for _, values := range c.values {
			args = append(args, "--values", filepath.Join(chart, values))
		}
		if c.path == "apps/tenant" {
			args = append(args, "--show-only", "templates/tenant.yaml",
				"--set-string", "_tenantNamespace=tenant-gpu")
		}
		if c.path == "system/kuberture" {
			args = append(args, "--set-json", `kuberture.config.outputs=[{"name":"rbac-fixture","hostname":["api.example.test"],"serviceName":"kubernetes"}]`)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		command := exec.CommandContext(ctx, "helm", args...)
		output, err := command.Output()
		cancel()
		if err != nil {
			t.Fatalf("RBAC provider %s (%s) did not render: %v", c.path, c.origin, err)
		}
		rendered[c.path] = true
		t.Logf("RBAC render %s: release=%s namespace=%s values=%v source=%s", c.path, c.release, c.namespace, c.values, c.origin)
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
		for {
			var object unstructured.Unstructured
			if err := decoder.Decode(&object); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if object.GetNamespace() == "" && (object.GetKind() == "Role" || object.GetKind() == "RoleBinding" || object.GetKind() == "ServiceAccount") {
				object.SetNamespace(c.namespace)
			}
			switch object.GetKind() {
			case "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "ServiceAccount":
				t.Logf("RBAC object %s %s/%s from %s", object.GetKind(), object.GetNamespace(), object.GetName(), c.origin)
				objects = append(objects, &object)
			}
		}
	}
	for provider := range providers {
		if !rendered[provider] {
			t.Fatalf("RBAC provider %s was discovered but not rendered", provider)
		}
	}
	if len(providers) == 0 || len(objects) == 0 {
		t.Fatal("RBAC discovery produced no providers or objects")
	}
	return objects
}

func effectiveRoleRules(t *testing.T, roles map[string]*rbacv1.ClusterRole) map[string][]rbacv1.PolicyRule {
	t.Helper()
	effective := map[string][]rbacv1.PolicyRule{}
	selectors := map[string][]labels.Selector{}
	for name, role := range roles {
		if role.AggregationRule == nil {
			effective[name] = role.Rules
			continue
		}
		for _, expression := range role.AggregationRule.ClusterRoleSelectors {
			selector, err := metav1.LabelSelectorAsSelector(&expression)
			if err != nil {
				t.Fatal(err)
			}
			selectors[name] = append(selectors[name], selector)
		}
	}
	for pass := 0; pass <= len(roles); pass++ {
		changed := false
		for name, role := range roles {
			if role.AggregationRule == nil {
				continue
			}
			union := map[string]rbacv1.PolicyRule{}
			for _, selector := range selectors[name] {
				for candidate, rules := range effective {
					if candidate == name || !selector.Matches(labels.Set(roles[candidate].Labels)) {
						continue
					}
					for _, rule := range rules {
						key, err := json.Marshal(rule)
						if err != nil {
							t.Fatal(err)
						}
						union[string(key)] = rule
					}
				}
			}
			keys := make([]string, 0, len(union))
			for key := range union {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			next := make([]rbacv1.PolicyRule, 0, len(keys))
			for _, key := range keys {
				next = append(next, union[key])
			}
			if !reflect.DeepEqual(effective[name], next) {
				effective[name] = next
				changed = true
			}
		}
		if !changed {
			return effective
		}
	}
	t.Fatal("RBAC aggregation did not reach a fixed point")
	return nil
}

func TestEnvtestWorkloadUsageAuthorityFromAggregatedTenantRoles(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API server authorization")
	}
	crd := readWorkloadCRD(t)
	if version := crd.Spec.Versions[0]; version.Subresources != nil && version.Subresources.Status != nil {
		t.Fatal("Workload writer contract requires the primary resource endpoint")
	}
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}, ControlPlaneStartTimeout: time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	objects := renderedRBACObjects(t)
	selectorKeys := map[string]bool{}
	for _, object := range objects {
		if object.GetKind() != "ClusterRole" {
			continue
		}
		var role rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &role); err != nil {
			t.Fatal(err)
		}
		if role.AggregationRule == nil {
			continue
		}
		for _, selector := range role.AggregationRule.ClusterRoleSelectors {
			for key := range selector.MatchLabels {
				selectorKeys[key] = true
			}
			for _, expression := range selector.MatchExpressions {
				selectorKeys[expression.Key] = true
			}
		}
	}
	roles := map[string]*rbacv1.ClusterRole{}
	namespacedRoles := map[string]*unstructured.Unstructured{}
	for _, object := range objects {
		if object.GetKind() == "ClusterRole" {
			var role rbacv1.ClusterRole
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &role); err != nil {
				t.Fatal(err)
			}
			if previous := roles[role.Name]; previous != nil {
				for key := range selectorKeys {
					if previous.Labels[key] != role.Labels[key] {
						t.Fatalf("role %s has conflicting selector label %s across render cases", role.Name, key)
					}
				}
				if !reflect.DeepEqual(previous.AggregationRule, role.AggregationRule) {
					t.Fatalf("role %s has conflicting aggregation selectors across render cases", role.Name)
				}
				previous.Rules = append(previous.Rules, role.Rules...)
			} else {
				roles[role.Name] = &role
			}
		}
		if object.GetKind() == "Role" {
			key := object.GetNamespace() + "/" + object.GetName()
			if previous := namespacedRoles[key]; previous != nil {
				oldRules, _, err := unstructured.NestedSlice(previous.Object, "rules")
				if err != nil {
					t.Fatal(err)
				}
				newRules, _, err := unstructured.NestedSlice(object.Object, "rules")
				if err != nil {
					t.Fatal(err)
				}
				if err := unstructured.SetNestedSlice(previous.Object, append(oldRules, newRules...), "rules"); err != nil {
					t.Fatal(err)
				}
			} else {
				namespacedRoles[key] = object.DeepCopy()
			}
		}
		if namespace := object.GetNamespace(); namespace != "" {
			_, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
			if err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatal(err)
			}
		}
	}
	effective := effectiveRoleRules(t, roles)
	for name, original := range roles {
		role := original.DeepCopy()
		role.Rules = effective[name]
		role.AggregationRule = nil
		if _, err := admin.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	installedRoles := map[string]bool{}
	bindingIndex := 0
	for _, object := range objects {
		var gvr schema.GroupVersionResource
		switch object.GetKind() {
		case "ClusterRoleBinding":
			object = object.DeepCopy()
			bindingIndex++
			object.SetName(fmt.Sprintf("usage-binding-%d", bindingIndex))
			gvr = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}
		case "RoleBinding":
			object = object.DeepCopy()
			bindingIndex++
			object.SetName(fmt.Sprintf("usage-binding-%d", bindingIndex))
			gvr = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
		case "Role":
			key := object.GetNamespace() + "/" + object.GetName()
			if installedRoles[key] {
				continue
			}
			installedRoles[key] = true
			object = namespacedRoles[key]
			gvr = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
		case "ServiceAccount":
			gvr = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
		default:
			continue
		}
		var resource dynamic.ResourceInterface = dyn.Resource(gvr)
		if object.GetNamespace() != "" {
			resource = dyn.Resource(gvr).Namespace(object.GetNamespace())
		}
		if _, err := resource.Create(ctx, object, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install %s %s/%s: %v", object.GetKind(), object.GetNamespace(), object.GetName(), err)
		}
	}
	gvr := schema.GroupVersionResource{Group: "cozystack.io", Version: "v1alpha1", Resource: "workloads"}
	workload := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cozystack.io/v1alpha1", "kind": "Workload",
		"metadata": map[string]any{"name": "authority", "namespace": "tenant-gpu"},
		"status": map[string]any{"kind": "virtual-machine", "resources": map[string]any{"cpu": "1"}, "gpuUsage": []any{
			map[string]any{"className": "h100", "classUID": "admitted-uid", "count": int64(1), "resourceName": "nvidia.com/gpu"},
		}},
	}}
	stored, err := dyn.Resource(gvr).Namespace("tenant-gpu").Create(ctx, workload, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	actors := map[string]rest.ImpersonationConfig{}
	for _, level := range []string{"view", "use", "admin", "super-admin"} {
		actors[level] = rest.ImpersonationConfig{UserName: "tenant-user", Groups: []string{"system:authenticated", "tenant-gpu-" + level}}
	}
	for _, name := range []string{"tenant-gpu:tenant-gpu", "cozy-system:cozystack-controller"} {
		namespace, account, _ := strings.Cut(name, ":")
		sa, err := admin.CoreV1().ServiceAccounts(namespace).Get(ctx, account, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		actors[name] = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + name, UID: string(sa.UID), Groups: []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + namespace}}
	}
	for name, identity := range actors {
		t.Run(name, func(t *testing.T) {
			actorConfig := rest.CopyConfig(cfg)
			actorConfig.Impersonate = identity
			actor, err := dynamic.NewForConfig(actorConfig)
			if err != nil {
				t.Fatal(err)
			}
			clientset, err := kubernetes.NewForConfig(actorConfig)
			if err != nil {
				t.Fatal(err)
			}
			access, err := clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: "tenant-gpu", Verb: "get", Group: gvr.Group, Resource: gvr.Resource}}}, metav1.CreateOptions{})
			if err != nil || !access.Status.Allowed {
				t.Fatalf("positive workload read control: allowed=%v error=%v", access, err)
			}
			for _, verb := range []string{"create", "update", "patch"} {
				forged := stored.DeepCopy()
				_ = unstructured.SetNestedSlice(forged.Object, []any{map[string]any{"className": "h100", "classUID": "forged-uid", "count": int64(1), "resourceName": "nvidia.com/gpu"}}, "status", "gpuUsage")
				resource := actor.Resource(gvr).Namespace("tenant-gpu")
				switch verb {
				case "create":
					forged.SetResourceVersion("")
					forged.SetUID("")
					forged.SetName("")
					forged.SetGenerateName("forged-")
					_, err = resource.Create(ctx, forged, metav1.CreateOptions{})
				case "update":
					_, err = resource.Update(ctx, forged, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
				case "patch":
					_, err = resource.Patch(ctx, stored.GetName(), types.MergePatchType, []byte(`{"status":{"gpuUsage":[{"className":"h100","classUID":"forged-uid","count":1,"resourceName":"nvidia.com/gpu"}]}}`), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
				}
				if name == "cozy-system:cozystack-controller" {
					if err != nil {
						t.Errorf("controller %s path refused: %v", verb, err)
					}
				} else if !apierrors.IsForbidden(err) {
					t.Errorf("tenant %s %s workloads primary endpoint = %v, want RBAC Forbidden", name, verb, err)
				}
			}
		})
	}
}

func TestEnvtestRBACRoleAggregationTransitiveCycles(t *testing.T) {
	roles := map[string]*rbacv1.ClusterRole{
		"a":    {ObjectMeta: metav1.ObjectMeta{Name: "a", Labels: map[string]string{"bridge": "a"}}, AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"bridge": "b"}}}}},
		"b":    {ObjectMeta: metav1.ObjectMeta{Name: "b", Labels: map[string]string{"bridge": "b"}}, AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "bridge", Operator: metav1.LabelSelectorOpIn, Values: []string{"a"}}}}}}},
		"seed": {ObjectMeta: metav1.ObjectMeta{Name: "seed", Labels: map[string]string{"bridge": "a"}}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"cozystack.io"}, Resources: []string{"workloads"}, Verbs: []string{"create", "update", "patch"}}}},
	}
	effective := effectiveRoleRules(t, roles)
	for _, name := range []string{"a", "b"} {
		rules := effective[name]
		if len(rules) != 1 || len(rules[0].Resources) != 1 || rules[0].Resources[0] != "workloads" {
			t.Fatalf("%s transitive cyclic aggregation = %v, want the seed workload grant", name, rules)
		}
	}
}
