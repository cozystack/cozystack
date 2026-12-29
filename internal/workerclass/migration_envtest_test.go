//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package workerclass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const (
	hookNamespace = "tenant-test"
	hookRelease   = "kubernetes-nodes-myk8s-md0"
	hookPool      = "kubernetes-myk8s-md0"
)

var (
	helmReleases       = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	machineDeployments = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "machinedeployments"}
)

// machineDeploymentCRD stands in for the Cluster API CRD: the hook reads only
// the template references and the chart's annotations.
func machineDeploymentCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "machinedeployments.cluster.x-k8s.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "cluster.x-k8s.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "machinedeployments", Singular: "machinedeployment", Kind: "MachineDeployment", ListKind: "MachineDeploymentList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1beta1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type:       "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", XPreserveUnknownFields: ptr.To(true)}},
				}},
			}},
		},
	}
}

// renderDocuments renders one template of a chart with helm where the
// WorkerClass API is not served, as for a pool that upgrades before the worker
// classes package.
func renderDocuments(t *testing.T, chart, template string, args ...string) []*unstructured.Unstructured {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatalf("helm is required: %v", err)
		}
		t.Skip("helm is not installed")
	}
	cmd := exec.Command("helm", append([]string{"template", hookRelease, chart, "--namespace", hookNamespace,
		"--show-only", template}, args...)...)
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		t.Fatalf("helm template %s: %v\n%s", chart, err, exit.Stderr)
	}
	if err != nil {
		t.Fatal(err)
	}
	var docs []*unstructured.Unstructured
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatal(err)
		}
		if len(obj.Object) > 0 {
			docs = append(docs, obj)
		}
	}
}

type hook struct {
	t           *testing.T
	admin       kubernetes.Interface
	dyn         dynamic.Interface
	cfg         *rest.Config
	clusterRole []*unstructured.Unstructured
	talos       *unstructured.Unstructured
	account     string
	osSettings  string
	extraEnv    []string
	kubeconfig  string
	path        string
	env         []string
	script      string
}

// poolArgs render the pool of the fixtures below; legacyArgs add the OS keys of
// legacyValues.
var (
	poolArgs   = []string{"--set", "cluster=myk8s", "--set", "_cluster.cluster-domain=cozy.local", "--set", "instanceType=", "--set", "resources.cpu=2", "--set", "resources.memory=4Gi"}
	legacyArgs = []string{"--set-json", `talos={"version":"v1.13.6"}`, "--set-json", "kernelModules=[]", "--set-json", "osImage={}", "--set-json", `proxmox.templateTags=["a"]`}
)

func jobContainer(job *unstructured.Unstructured) map[string]any {
	return job.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
}

// osSettings is the file of OS keys the hook's Job gets for the pool rendered
// with args.
func osSettings(t *testing.T, args ...string) string {
	t.Helper()
	for _, doc := range renderDocuments(t, "../../packages/apps/kubernetes-nodes", "templates/workerclass-migration.yaml", append(append([]string{}, poolArgs...), args...)...) {
		if doc.GetKind() != "ConfigMap" {
			continue
		}
		if settings, ok := doc.Object["data"].(map[string]any)["os-settings.json"].(string); ok {
			return settings
		}
	}
	t.Fatal("the hook's ConfigMap carries no OS keys")
	return ""
}

// startHook runs an API server without the WorkerClass API, creates the
// hook's ServiceAccount, Role and bindings as the chart renders them, from an
// identity bound to cluster-admin as helm-controller is, and returns a runner
// that executes the Job's own script as that ServiceAccount.
func startHook(t *testing.T) *hook {
	t.Helper()
	log.SetLogger(zap.New(zap.UseDevMode(true)))
	env, cfg := startEnvironment(t, []string{"../fluxinstall/manifests"}, machineDeploymentCRD())
	admin := kubernetes.NewForConfigOrDie(cfg)
	ctx := context.Background()
	if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hookNamespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller, err := env.AddUser(envtest.User{Name: "helm-controller", Groups: []string{"system:authenticated"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "helm-controller"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "helm-controller"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	release := dynamic.NewForConfigOrDie(controller.Config())
	h := &hook{t: t, admin: admin, dyn: dynamic.NewForConfigOrDie(cfg), cfg: cfg,
		clusterRole: renderDocuments(t, "../../packages/system/kubernetes-worker-classes-crds", "templates/migration-clusterrole.yaml"),
		talos:       object(t, `{apiVersion: cozystack.io/v1alpha1, kind: WorkerClass, metadata: {name: talos}, spec: `+talosSpec+`}`)}
	wait, deadline, run := "", "", ""
	h.osSettings = osSettings(t, legacyArgs...)
	for _, doc := range renderDocuments(t, "../../packages/apps/kubernetes-nodes", "templates/workerclass-migration.yaml", append(append([]string{}, poolArgs...), legacyArgs...)...) {
		if doc.GetKind() == "Job" {
			container := jobContainer(doc)
			for _, e := range container["env"].([]any) {
				e := e.(map[string]any)
				switch e["name"] {
				case "WAIT_SECONDS":
					wait = e["value"].(string)
				case "DEADLINE_SECONDS":
					run = e["value"].(string)
					h.env = append(h.env, "DEADLINE_SECONDS="+run)
				case "HOME", "OS_SETTINGS_FILE":
				default:
					h.env = append(h.env, e["name"].(string)+"="+e["value"].(string))
				}
			}
			h.script = container["command"].([]any)[2].(string)
			h.account = doc.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["serviceAccountName"].(string)
			deadline = fmt.Sprint(doc.Object["spec"].(map[string]any)["activeDeadlineSeconds"])
			continue
		}
		gvk := doc.GroupVersionKind()
		client := release.Resource(gvk.GroupVersion().WithResource(strings.ToLower(gvk.Kind) + "s"))
		var err error
		if gvk.Kind == "ClusterRoleBinding" {
			_, err = client.Create(ctx, doc, metav1.CreateOptions{})
		} else {
			_, err = client.Namespace(hookNamespace).Create(ctx, doc, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatalf("create %s %s: %v", gvk.Kind, doc.GetName(), err)
		}
	}
	if h.script == "" || h.account == "" {
		t.Fatal("the hook renders no Job")
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(h.osSettings), &settings); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(settings, map[string]any{"talos": map[string]any{"version": "v1.13.6"}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox.templateTags": []any{"a"}}) {
		t.Fatalf("the hook's Job gets the OS keys %s, not as the pool stores them", h.osSettings)
	}
	definition, err := os.ReadFile("../../packages/system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	annotations := object(t, string(definition)).GetAnnotations()
	upgrade := annotations["release.cozystack.io/helm-upgrade-timeout"]
	if upgrade == "" {
		upgrade = annotations["release.cozystack.io/helm-install-timeout"]
	}
	timeout, err := time.ParseDuration(upgrade)
	if err != nil {
		t.Fatal(err)
	}
	w, err := strconv.Atoi(wait)
	if err != nil {
		t.Fatalf("WAIT_SECONDS %q: %v", wait, err)
	}
	d, err := strconv.Atoi(deadline)
	if err != nil || d-w < 120 || time.Duration(d)*time.Second >= timeout {
		t.Fatalf("the Job's activeDeadlineSeconds %s has to leave two minutes after its wait of %ds for its start, its reads and the retries of its write, and end before the pool's Helm upgrade timeout of %s", deadline, w, timeout)
	}
	if r, err := strconv.Atoi(run); err != nil || r >= d {
		t.Fatalf("the script's DEADLINE_SECONDS %q has to end before the Job's activeDeadlineSeconds %s", run, deadline)
	}
	user, err := env.AddUser(envtest.User{
		Name:   "system:serviceaccount:" + hookNamespace + ":" + h.account,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + hookNamespace, "system:authenticated"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, err := user.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	h.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(h.kubeconfig, kubeconfig, 0o600); err != nil {
		t.Fatal(err)
	}
	h.path = os.Getenv("KUBEBUILDER_ASSETS") + string(os.PathListSeparator) + os.Getenv("PATH")
	return h
}

// serveClasses installs what the worker classes package brings: the
// WorkerClass CRD, the ClusterRole the hook binds and the class talos.
func (h *hook) serveClasses() error {
	if _, err := envtest.InstallCRDs(h.cfg, envtest.CRDInstallOptions{Paths: []string{crdDir}, ErrorIfPathMissing: true}); err != nil {
		return err
	}
	ctx := context.Background()
	for _, doc := range h.clusterRole {
		if _, err := h.dyn.Resource(rbacv1.SchemeGroupVersion.WithResource("clusterroles")).Create(ctx, doc, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	_, err := h.dyn.Resource(workerClasses).Create(ctx, h.talos, metav1.CreateOptions{})
	return err
}

// afterFailedRead returns a kubectl wrapper that records each failed read of
// the WorkerClass talos, and a channel with the result of serve, which runs
// once the hook has failed such a read.
func (h *hook) afterFailedRead(serve func() error) (string, <-chan error) {
	tried := filepath.Join(h.t.TempDir(), "tried")
	wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\nkubectl \"$@\" && exit 0\nstatus=$?\ncase \"$*\" in *' workerclasses.cozystack.io talos '*) : >'" + tried + "' ;; esac\nexit $status\n"
	served := make(chan error, 1)
	go func() {
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if _, err := os.Stat(tried); err == nil {
				served <- serve()
				return
			}
		}
		served <- errors.New("the hook never failed to read the WorkerClass talos")
	}()
	return wrapper, served
}

// otherWriter returns a kubectl wrapper under which another writer runs
// command just before the hook writes the HelmRelease: before its first write
// only, or before every one.
func otherWriter(command string, every bool) string {
	write := command + " >/dev/null"
	if !every {
		write = "[ -e wrote ] || { " + write + "; : >wrote; }"
	}
	return "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) " + write + " ;; esac\nexec kubectl \"$@\"\n"
}

// onHelmRelease is a kubectl command of verb on the pool's HelmRelease.
func onHelmRelease(verb, args string) string {
	return "kubectl -n " + hookNamespace + " " + verb + " helmreleases.helm.toolkit.fluxcd.io " + hookRelease + " " + args
}

// run executes the Job's script in a scratch directory with kubectl wrapped by
// wrapper, if set, and returns its output; the script exits 0 or fails the
// test.
func (h *hook) run(wait string, wrapper string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	path := h.path
	if wrapper != "" {
		bin := filepath.Join(dir, "bin")
		if err := os.Mkdir(bin, 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(wrapper), 0o755); err != nil {
			h.t.Fatal(err)
		}
		path = bin + string(os.PathListSeparator) + path
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", h.script)
	// The kill reaches sh alone, and a kubectl it started holds the output
	// open, so a script that overruns fails its case instead of hanging the
	// binary.
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	settings := filepath.Join(dir, "os-settings.json")
	if err := os.WriteFile(settings, []byte(h.osSettings), 0o600); err != nil {
		h.t.Fatal(err)
	}
	cmd.Env = append([]string{"PATH=" + path, "KUBECONFIG=" + h.kubeconfig, "HOME=" + dir, "WAIT_SECONDS=" + wait, "REAL_PATH=" + h.path, "OS_SETTINGS_FILE=" + settings}, append(h.env, h.extraEnv...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("the hook script failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "BOOM")); err == nil {
		h.t.Fatal("the recorded class spec ran through the shell")
	}
	return string(out)
}

func (h *hook) put(gvr schema.GroupVersionResource, namespace, doc string) {
	h.t.Helper()
	obj := object(h.t, doc)
	client := h.dyn.Resource(gvr)
	ctx := context.Background()
	var err error
	if namespace == "" {
		if err := client.Delete(ctx, obj.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			h.t.Fatal(err)
		}
		_, err = client.Create(ctx, obj, metav1.CreateOptions{})
	} else {
		if err := client.Namespace(namespace).Delete(ctx, obj.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			h.t.Fatal(err)
		}
		_, err = client.Namespace(namespace).Create(ctx, obj, metav1.CreateOptions{})
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *hook) values() map[string]any {
	h.t.Helper()
	hr, err := h.dyn.Resource(helmReleases).Namespace(hookNamespace).Get(context.Background(), hookRelease, metav1.GetOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	return hr.Object["spec"].(map[string]any)["values"].(map[string]any)
}

const talosSpec = `{"bootstrapProvider":"talos","bootstrapConfig":{"version":"v1.13.12","schematicID":"abc","imageFactoryURL":"https://factory.example.org","installerRepository":"registry.example.org/installer"},"infrastructureProvider":"kubevirt"}`

func helmRelease(labels, annotations, values, valuesFrom string) string {
	return `
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: ` + hookRelease + `
  labels: ` + labels + `
  annotations: ` + annotations + `
spec:
  interval: 5m
  chartRef: {kind: ExternalArtifact, name: kubernetes-nodes, namespace: cozy-system}
  values: ` + values + `
  valuesFrom: ` + valuesFrom
}

func machineDeployment(spec string, references string) string {
	annotations := `{workerclasses.cozystack.io/bootstrap-template: kubernetes-myk8s-md0-aaaaaa, workerclasses.cozystack.io/infrastructure-template: kubernetes-myk8s-md0-bbbbbb`
	if spec != "" {
		quoted, _ := json.Marshal(spec)
		annotations += `, workerclasses.cozystack.io/class-spec: ` + string(quoted)
	}
	return `
apiVersion: cluster.x-k8s.io/v1beta1
kind: MachineDeployment
metadata:
  name: ` + hookPool + `
  annotations: ` + annotations + `}
spec:
  template:
    spec: ` + references
}

const (
	application  = `{apps.cozystack.io/application.kind: KubernetesNodes}`
	references   = `{bootstrap: {configRef: {name: kubernetes-myk8s-md0-aaaaaa}}, infrastructureRef: {name: kubernetes-myk8s-md0-bbbbbb}}`
	legacyValues = `{cluster: myk8s, maxReplicas: 3, talos: {version: v1.13.6}, kernelModules: [], osImage: {}, proxmox: {templateTags: [a], network: {bridge: vmbr0}}}`
	cozyValues   = `[{kind: Secret, name: cozystack-values}]`
)

func TestEnvtestMigrationHook(t *testing.T) {
	h := startHook(t)
	h.put(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, hookNamespace, `{apiVersion: v1, kind: Secret, metadata: {name: cozystack-values}, stringData: {values.yaml: "_cluster: {cluster-domain: cozy.local}\n"}}`)

	t.Run("no-worker-classes", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		before := h.values()
		start := time.Now()
		out := h.run("10", "")
		if !strings.Contains(out, "stays without a WorkerClass: the WorkerClass talos cannot be read") {
			t.Fatal(out)
		}
		if waited := time.Since(start); waited < 10*time.Second {
			t.Fatalf("the hook gave up after %s, within its wait of 10s:\n%s", waited, out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a pool the hook leaves was written")
		}
	})

	for _, tc := range []struct{ name, labels, annotations, reason string }{
		{"parent-does-not-wait", `{apps.cozystack.io/application.kind: KubernetesNodes, helm.toolkit.fluxcd.io/name: computeplane-cluster}`, `{}`, "another HelmRelease renders it"},
		{"held-does-not-wait", application, `{workerclasses.cozystack.io/migration-hold: restored-for-rollback}`, "it carries the migration hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			h.put(helmReleases, hookNamespace, helmRelease(tc.labels, tc.annotations, legacyValues, cozyValues))
			h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
			start := time.Now()
			out := h.run("10", "")
			if !strings.Contains(out, tc.reason) {
				t.Fatalf("want the reason %q, got:\n%s", tc.reason, out)
			}
			if waited := time.Since(start); waited >= 10*time.Second {
				t.Fatalf("a pool skipped before the wait took %s", waited)
			}
		})
	}

	// The worker classes package arrives once the Job has failed to read
	// talos; every case below that reaches the wait needs what it installs.
	if !t.Run("worker-classes-after-the-job-starts", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper, served := h.afterFailedRead(h.serveClasses)
		out := h.run("60", wrapper)
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "moved onto the WorkerClass talos") || h.values()["workerClassName"] != "talos" {
			t.Fatal(out)
		}
	}) {
		t.FailNow()
	}

	t.Run("refused-read-counts-as-not-there", func(t *testing.T) {
		h.t = t
		ctx := context.Background()
		roles := h.dyn.Resource(rbacv1.SchemeGroupVersion.WithResource("clusterroles"))
		if err := roles.Delete(ctx, "cozystack-workerclass-migration", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               "system:serviceaccount:" + hookNamespace + ":" + h.account,
			Groups:             []string{"system:serviceaccounts", "system:serviceaccounts:" + hookNamespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "get", Group: "cozystack.io", Resource: "workerclasses", Name: "talos"},
		}}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			got, err := h.admin.AuthorizationV1().SubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !got.Status.Allowed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the hook may still read classes without the ClusterRole")
			}
		}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper, served := h.afterFailedRead(func() error {
			for _, doc := range h.clusterRole {
				if _, err := roles.Create(ctx, doc, metav1.CreateOptions{}); err != nil {
					return err
				}
			}
			return nil
		})
		out := h.run("60", wrapper)
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "(Forbidden)") || !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
	})

	t.Run("api-server-that-stops-answering", func(t *testing.T) {
		h.t = t
		hole, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var held []net.Conn
		go func() {
			for {
				conn, err := hole.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				held = append(held, conn)
				mu.Unlock()
			}
		}()
		defer func() {
			_ = hole.Close()
			mu.Lock()
			defer mu.Unlock()
			for _, conn := range held {
				_ = conn.Close()
			}
		}()
		defer func() { h.extraEnv = nil }()
		// The bound covers kubectl's start and discovery too, so it leaves room
		// for a loaded machine.
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		// The class is read from a server that accepts the connection and
		// never answers. Plain HTTP, since a TLS handshake that never ends
		// times out on its own.
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' workerclasses.cozystack.io talos '*) exec kubectl --server=http://" + hole.Addr().String() + " \"$@\" ;; esac\nexec kubectl \"$@\"\n"
		if out := h.run("10", wrapper); !strings.Contains(out, "stays without a WorkerClass: the WorkerClass talos cannot be read") {
			t.Fatal(out)
		}
	})

	t.Run("wait-counts-the-time-its-reads-take", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' workerclasses.cozystack.io talos '*) sleep 10; exit 1 ;; esac\nexec kubectl \"$@\"\n"
		start := time.Now()
		out := h.run("30", wrapper)
		if !strings.Contains(out, "stays without a WorkerClass: the WorkerClass talos cannot be read") {
			t.Fatal(out)
		}
		// Reads of 10 s and pauses of 5 s pass the 30 s bound after the third
		// read; counting only the pauses would make it seven reads.
		if took := time.Since(start); took < 30*time.Second || took > 50*time.Second {
			t.Fatalf("the wait of 30 s took %s", took)
		}
	})
	// onMachineDeployment returns a kubectl wrapper whose first n reads of the
	// MachineDeployment run fail instead of reaching the API server, and the
	// count of those reads so far.
	onMachineDeployment := func(t *testing.T, n int, fail string) (string, func() int) {
		count := filepath.Join(t.TempDir(), "reads")
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' get machinedeployments.'*) echo x >>'" + count + "'; [ \"$(grep -c . '" + count + "')\" -gt " + strconv.Itoa(n) + " ] || { " + fail + "; } ;; esac\nexec kubectl \"$@\"\n"
		return wrapper, func() int {
			raw, err := os.ReadFile(count)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			return strings.Count(string(raw), "x")
		}
	}
	// A read cut off by timeout, as while an etcd member stalls, an error of the
	// API server, one that quotes a refusal, and an error the hook does not know
	// are tried again.
	for _, tc := range []struct{ name, fail string }{
		{"stalled-read-is-tried-again", "exec sleep 30"},
		{"server-error-on-a-read-is-tried-again", `echo 'Error from server (InternalError): an error on the server ("etcdserver: request timed out") has prevented the request from succeeding' >&2; exit 1`},
		{"unknown-error-on-a-read-is-tried-again", "echo 'error: something no one has seen' >&2; exit 1"},
		{"server-error-quoting-a-refusal-is-tried-again", `echo 'Error from server (InternalError): Internal error occurred: failed calling webhook "example.org": Error from server (Forbidden): denied' >&2; exit 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			defer func() { h.extraEnv = nil }()
			h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
			h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
			h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
			wrapper, reads := onMachineDeployment(t, 2, tc.fail)
			if out := h.run("60", wrapper); !strings.Contains(out, "moved onto the WorkerClass talos") || reads() != 3 {
				t.Fatalf("%d reads:\n%s", reads(), out)
			}
		})
	}

	t.Run("read-that-keeps-stalling-ends-with-the-budget", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=2"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper, _ := onMachineDeployment(t, 1000, "exec sleep 30")
		start := time.Now()
		out := h.run("10", wrapper)
		if !strings.Contains(out, "stays without a WorkerClass: its MachineDeployment cannot be read: the call did not finish within 2s, and the wait of 10s ran out") {
			t.Fatal(out)
		}
		// The budget is counted in whole seconds, so it can end up to one early.
		if took := time.Since(start); took < 9*time.Second || took > 30*time.Second {
			t.Fatalf("a read stalling through a budget of 10 s took %s", took)
		}
	})

	// Every call answers just before its timeout and every write conflicts, so
	// only the bound of the whole run ends the script before its deadline.
	t.Run("slow-calls-and-conflicts-end-before-the-deadline", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=6", "DEADLINE_SECONDS=80"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\nsleep 3.5\ncase \"$*\" in *' patch '*' --type=json '*) " + onHelmRelease("label", "--overwrite touched=$$") + " >/dev/null ;; esac\nexec kubectl \"$@\"\n"
		start := time.Now()
		out := h.run("0", wrapper)
		if !strings.Contains(out, "stays without a WorkerClass: the Job's deadline is too near for a write") {
			t.Fatal(out)
		}
		if took := time.Since(start); took >= 80*time.Second {
			t.Fatalf("a run with a deadline of 80 s took %s", took)
		}
	})

	t.Run("read-that-keeps-failing-ends-before-the-deadline", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=2", "DEADLINE_SECONDS=40"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper, _ := onMachineDeployment(t, 1000, "echo 'error: something no one has seen' >&2; exit 1")
		start := time.Now()
		out := h.run("60", wrapper)
		if !strings.Contains(out, "its MachineDeployment cannot be read: error: something no one has seen, and the Job's deadline is near") {
			t.Fatal(out)
		}
		if took := time.Since(start); took >= 40*time.Second {
			t.Fatalf("a run with a deadline of 40 s took %s", took)
		}
	})

	t.Run("refused-read-is-not-tried-again", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper, reads := onMachineDeployment(t, 1000, `echo 'Error from server (Forbidden): machinedeployments.cluster.x-k8s.io "kubernetes-myk8s-md0" is forbidden' >&2; exit 1`)
		start := time.Now()
		out := h.run("60", wrapper)
		if !strings.Contains(out, "stays without a WorkerClass: its MachineDeployment cannot be read: Error from server (Forbidden)") || strings.Contains(out, "ran out") || reads() != 1 {
			t.Fatalf("%d reads:\n%s", reads(), out)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("a refused read took %s", took)
		}
	})

	legacySpec := `{"bootstrapProvider":"talos","bootstrapConfig":{"version":"v1.13.6","schematicID":"abc","imageFactoryURL":"https://factory.example.org","installerRepository":"registry.example.org/installer","sysctls":{"kernel.example":"$(touch BOOM)` + "`touch BOOM`" + `"}},"infrastructureProvider":"kubevirt"}`

	for _, tc := range []struct {
		name, labels, annotations, values, valuesFrom, spec, refs, reason string
	}{
		{"parent", `{apps.cozystack.io/application.kind: KubernetesNodes, helm.toolkit.fluxcd.io/name: computeplane-cluster}`, `{}`, legacyValues, cozyValues, talosSpec, references, "another HelmRelease renders it"},
		{"unlabelled", `{}`, `{}`, legacyValues, cozyValues, talosSpec, references, "the application API does not write it"},
		{"held", application, `{workerclasses.cozystack.io/migration-hold: restored-for-rollback}`, legacyValues, cozyValues, talosSpec, references, "it carries the migration hold"},
		{"classed", application, `{}`, `{cluster: myk8s, workerClassName: talos}`, cozyValues, talosSpec, references, "it has a class"},
		{"templates-differ", application, `{}`, legacyValues, cozyValues, talosSpec, `{bootstrap: {configRef: {name: kubernetes-myk8s-md0-cccccc}}, infrastructureRef: {name: kubernetes-myk8s-md0-bbbbbb}}`, "references other templates"},
		{"other-values", application, `{}`, legacyValues, `[{kind: Secret, name: cozystack-values}, {kind: ConfigMap, name: pool-settings}]`, talosSpec, references, "valuesFrom reference other than the cozystack-values Secret"},
		{"no-spec", application, `{}`, legacyValues, cozyValues, "", references, "records no class spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			h.put(helmReleases, hookNamespace, helmRelease(tc.labels, tc.annotations, tc.values, tc.valuesFrom))
			h.put(machineDeployments, hookNamespace, machineDeployment(tc.spec, tc.refs))
			before := h.values()
			out := h.run("0", "")
			if !strings.Contains(out, "stays without a WorkerClass: ") || !strings.Contains(out, tc.reason) {
				t.Fatalf("want the reason %q, got:\n%s", tc.reason, out)
			}
			if !equality.Semantic.DeepEqual(before, h.values()) {
				t.Fatalf("a pool the hook leaves was written: %v", h.values())
			}
		})
	}

	t.Run("os-setting-in-cozystack-values", func(t *testing.T) {
		h.t = t
		h.put(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, hookNamespace, `{apiVersion: v1, kind: Secret, metadata: {name: cozystack-values}, stringData: {values.yaml: "talos: {schematicID: abc}\n"}}`)
		defer h.put(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, hookNamespace, `{apiVersion: v1, kind: Secret, metadata: {name: cozystack-values}, stringData: {values.yaml: "_cluster: {cluster-domain: cozy.local}\n"}}`)
		// The render read the Secret's key merged into the pool's.
		defer func(saved string) { h.osSettings = saved }(h.osSettings)
		h.osSettings = osSettings(t, append(legacyArgs, "--set-json", `talos={"version":"v1.13.6","schematicID":"abc"}`)...)
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		if out := h.run("0", ""); !strings.Contains(out, "the cozystack-values Secret carries an OS setting") {
			t.Fatal(out)
		}
	})

	t.Run("cozystack-values-without-values", func(t *testing.T) {
		h.t = t
		h.put(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, hookNamespace, `{apiVersion: v1, kind: Secret, metadata: {name: cozystack-values}, stringData: {other.yaml: "x: 1\n"}}`)
		defer h.put(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, hookNamespace, `{apiVersion: v1, kind: Secret, metadata: {name: cozystack-values}, stringData: {values.yaml: "_cluster: {cluster-domain: cozy.local}\n"}}`)
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		if out := h.run("0", ""); !strings.Contains(out, "the cozystack-values Secret has no values.yaml") {
			t.Fatal(out)
		}
	})

	t.Run("no-machinedeployment", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		if err := h.dyn.Resource(machineDeployments).Namespace(hookNamespace).Delete(context.Background(), hookPool, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		start := time.Now()
		if out := h.run("60", ""); !strings.Contains(out, "its MachineDeployment cannot be read: Error from server (NotFound)") || strings.Contains(out, "ran out") {
			t.Fatal(out)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("a read of a missing MachineDeployment took %s", took)
		}
	})

	t.Run("onto-talos", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		before := h.values()
		if out := h.run("0", ""); !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
		want := before
		for _, key := range []string{"talos", "kernelModules", "osImage"} {
			delete(want, key)
		}
		delete(want["proxmox"].(map[string]any), "templateTags")
		want["workerClassName"] = "talos"
		if got := h.values(); !equality.Semantic.DeepEqual(want, got) {
			t.Fatalf("the write changed more than the class and the OS keys:\n got %v\nwant %v", got, want)
		}
		hr, err := h.dyn.Resource(helmReleases).Namespace(hookNamespace).Get(context.Background(), hookRelease, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if out := h.run("0", ""); !strings.Contains(out, "it has a class") {
			t.Fatal(out)
		}
		again, err := h.dyn.Resource(helmReleases).Namespace(hookNamespace).Get(context.Background(), hookRelease, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if hr.GetResourceVersion() != again.GetResourceVersion() {
			t.Fatal("a second run wrote the HelmRelease again")
		}
	})

	var legacyName string
	t.Run("creates-a-legacy-class", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(legacySpec, references))
		out := h.run("0", "")
		legacyName = h.values()["workerClassName"].(string)
		if !strings.HasPrefix(legacyName, "legacy-") || len(legacyName) != len("legacy-")+40 || !strings.Contains(out, "moved onto the WorkerClass "+legacyName) {
			t.Fatalf("moved onto %q:\n%s", legacyName, out)
		}
		class, err := h.dyn.Resource(workerClasses).Get(context.Background(), legacyName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var want map[string]any
		if err := json.Unmarshal([]byte(legacySpec), &want); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(class.Object["spec"], want) {
			t.Fatalf("the class does not carry the recorded spec:\n got %v\nwant %v", class.Object["spec"], want)
		}
	})

	t.Run("reuses-a-legacy-class", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(legacySpec, references))
		if out := h.run("0", ""); !strings.Contains(out, "moved onto the WorkerClass "+legacyName) {
			t.Fatal(out)
		}
	})

	t.Run("legacy-name-taken", func(t *testing.T) {
		h.t = t
		h.put(workerClasses, "", `{apiVersion: cozystack.io/v1alpha1, kind: WorkerClass, metadata: {name: `+legacyName+`}, spec: `+talosSpec+`}`)
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(legacySpec, references))
		before := h.values()
		if out := h.run("0", ""); !strings.Contains(out, "has another spec than the one its MachineDeployment records") {
			t.Fatal(out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a pool the hook leaves was written")
		}
	})

	t.Run("metadata-written-between-read-and-write", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		out := h.run("0", otherWriter(onHelmRelease("label", "--overwrite touched=$$"), false))
		if !strings.Contains(out, "changed while it was read; reading it again") || !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
		hr, err := h.dyn.Resource(helmReleases).Namespace(hookNamespace).Get(context.Background(), hookRelease, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if hr.GetLabels()["touched"] == "" {
			t.Fatal("the other writer's label is gone")
		}
		// What the hook's failed write got: nothing in it names the test, so
		// only a moved resourceVersion tells a conflict from a refusal.
		_, err = h.dyn.Resource(helmReleases).Namespace(hookNamespace).Patch(context.Background(), hookRelease, types.JSONPatchType,
			[]byte(`[{"op":"test","path":"/metadata/resourceVersion","value":"1"}]`), metav1.PatchOptions{})
		var status apierrors.APIStatus
		if !errors.As(err, &status) {
			t.Fatalf("a failed test operation gives %v", err)
		}
		got := status.Status()
		if got.Code != http.StatusUnprocessableEntity || got.Reason != metav1.StatusReasonInvalid || got.Message != "the server rejected our request due to an error in our request" ||
			got.Details != nil && (got.Details.Name != "" || len(got.Details.Causes) != 0) {
			t.Fatalf("a failed test operation gives %+v", got)
		}
	})

	t.Run("values-written-between-read-and-write", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		want := h.values()
		out := h.run("0", otherWriter(onHelmRelease("patch", `--type=merge --patch '{"spec":{"values":{"maxReplicas":7}}}'`), false))
		if !strings.Contains(out, "reading it again") || !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
		for _, key := range []string{"talos", "kernelModules", "osImage"} {
			delete(want, key)
		}
		delete(want["proxmox"].(map[string]any), "templateTags")
		want["maxReplicas"] = int64(7)
		want["workerClassName"] = "talos"
		if got := h.values(); !equality.Semantic.DeepEqual(want, got) {
			t.Fatalf("the write lost the values written in between:\n got %v\nwant %v", got, want)
		}
	})

	for _, tc := range []struct{ name, command, reason string }{
		{"class-named-between-read-and-write", onHelmRelease("patch", `--type=merge --patch '{"spec":{"values":{"workerClassName":"talos"}}}'`), "it has a class"},
		{"hold-set-between-read-and-write", onHelmRelease("annotate", "workerclasses.cozystack.io/migration-hold=manual"), "it carries the migration hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
			h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
			out := h.run("0", otherWriter(tc.command, false))
			if !strings.Contains(out, "reading it again") || !strings.Contains(out, "stays without a WorkerClass: "+tc.reason) {
				t.Fatal(out)
			}
			for _, key := range []string{"talos", "kernelModules", "osImage"} {
				if _, ok := h.values()[key]; !ok {
					t.Fatalf("the hook wrote a pool it reads again as one to leave: %v", h.values())
				}
			}
		})
	}

	t.Run("os-settings-changed-after-the-render", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, `{cluster: myk8s, maxReplicas: 3, talos: {version: v1.13.20}, kernelModules: [], osImage: {}, proxmox: {templateTags: [a], network: {bridge: vmbr0}}}`, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		before := h.values()
		out := h.run("0", "")
		if !strings.Contains(out, "stays without a WorkerClass: its OS settings changed after the render") || strings.Contains(out, "reading it again") {
			t.Fatal(out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a pool the hook leaves was written")
		}
	})

	t.Run("os-settings-written-between-read-and-write", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		out := h.run("0", otherWriter(onHelmRelease("patch", `--type=merge --patch '{"spec":{"values":{"talos":{"version":"v1.13.20"}}}}'`), false))
		if !strings.Contains(out, "reading it again") || !strings.Contains(out, "stays without a WorkerClass: its OS settings changed after the render") {
			t.Fatal(out)
		}
		values := h.values()
		if version, _ := values["talos"].(map[string]any)["version"].(string); version != "v1.13.20" || values["workerClassName"] != nil {
			t.Fatalf("the hook wrote over the OS settings written in between: %v", values)
		}
	})

	// osImage.builtin: null selects an image where {} selects the factory one.
	t.Run("os-settings-differ-in-a-nested-null", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, `{cluster: myk8s, maxReplicas: 3, talos: {version: v1.13.6}, kernelModules: [], osImage: {builtin: null}, proxmox: {templateTags: [a], network: {bridge: vmbr0}}}`, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		before := h.values()
		if out := h.run("0", ""); !strings.Contains(out, "stays without a WorkerClass: its OS settings changed after the render") {
			t.Fatal(out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a pool the hook leaves was written")
		}
	})

	// A key the pool does not store is null on the stored side and absent from
	// the chart's toJson, and jq keeps number literals as written.
	t.Run("os-settings-equal-up-to-nulls-and-number-forms", func(t *testing.T) {
		h.t = t
		defer func(saved string) { h.osSettings = saved }(h.osSettings)
		h.osSettings = `{"kernelModules":[],"proxmox.templateTags":["a"],"talos":{"version":"v1.13.6","weight":1.0,"limit":1E+2}}`
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, `{cluster: myk8s, maxReplicas: 3, talos: {version: v1.13.6, weight: 1, limit: 100}, kernelModules: [], proxmox: {templateTags: [a], network: {bridge: vmbr0}}}`, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		if out := h.run("0", ""); !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
	})

	t.Run("os-settings-file-missing-or-malformed", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		malformed := filepath.Join(t.TempDir(), "os-settings.json")
		if err := os.WriteFile(malformed, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{filepath.Join(t.TempDir(), "missing.json"), malformed} {
			h.extraEnv = []string{"OS_SETTINGS_FILE=" + file}
			if out := h.run("0", ""); !strings.Contains(out, "stays without a WorkerClass: the OS settings the chart passed cannot be read") {
				t.Fatalf("%s: %s", file, out)
			}
		}
	})

	t.Run("write-keeps-conflicting", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		out := h.run("0", otherWriter(onHelmRelease("label", "--overwrite touched=$$"), true))
		if !strings.Contains(out, "stays without a WorkerClass: its HelmRelease kept changing while it was read") || strings.Count(out, "reading it again") != 4 {
			t.Fatal(out)
		}
		if _, ok := h.values()["workerClassName"]; ok {
			t.Fatal("the hook wrote a HelmRelease that changed after it was read")
		}
	})

	// The write lands and its call hangs until timeout ends it. The timeout on
	// PATH here, GNU's or BSD's, exits 124 where the Job's BusyBox one exits
	// 143; the script tells only 1 from any other status, so both take one path.
	t.Run("write-lands-but-runs-out-of-time", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) kubectl \"$@\"; exec sleep 30 ;; esac\nexec kubectl \"$@\"\n"
		if out := h.run("0", wrapper); !strings.Contains(out, "moved onto the WorkerClass talos, though its write did not finish") {
			t.Fatal(out)
		}
		if name, _ := h.values()["workerClassName"].(string); name != "talos" {
			t.Fatalf("the pool has the class %q", name)
		}
	})

	t.Run("write-runs-out-of-time", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		before := h.values()
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) exec sleep 30 ;; esac\nexec kubectl \"$@\"\n"
		out := h.run("0", wrapper)
		if !strings.Contains(out, "whether pool tenant-test/kubernetes-nodes-myk8s-md0 moves onto the WorkerClass talos is unknown: its write did not finish") || strings.Contains(out, "stays without a WorkerClass") {
			t.Fatal(out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a write that never reached the API server changed the pool")
		}
	})

	t.Run("write-runs-out-of-time-and-the-pool-cannot-be-read", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) : >patched; exec sleep 30 ;; *' get helmreleases.'*) [ ! -e patched ] || exit 1 ;; esac\nexec kubectl \"$@\"\n"
		out := h.run("0", wrapper)
		if !strings.Contains(out, "whether pool tenant-test/kubernetes-nodes-myk8s-md0 moves onto the WorkerClass talos is unknown: its write did not finish") || strings.Contains(out, "stays without a WorkerClass") {
			t.Fatal(out)
		}
	})

	// Another writer moves the resourceVersion before the first write, whose
	// call then hangs, so its test can no longer pass and it is a conflict.
	t.Run("write-runs-out-of-time-after-a-conflict", func(t *testing.T) {
		h.t = t
		defer func() { h.extraEnv = nil }()
		h.extraEnv = []string{"REQUEST_TIMEOUT_SECONDS=5"}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) [ -e wrote ] || { " + onHelmRelease("label", "--overwrite touched=yes") + " >/dev/null; : >wrote; exec sleep 30; } ;; esac\nexec kubectl \"$@\"\n"
		out := h.run("0", wrapper)
		if !strings.Contains(out, "reading it again") || !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
	})

	t.Run("refused-write-and-the-pool-cannot-be-read", func(t *testing.T) {
		h.t = t
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		wrapper := "#!/bin/sh\nPATH=\"$REAL_PATH\"\ncase \"$*\" in *' patch '*' --type=json '*) : >patched; echo refused >&2; exit 1 ;; *' get helmreleases.'*) [ ! -e patched ] || exit 1 ;; esac\nexec kubectl \"$@\"\n"
		if out := h.run("0", wrapper); !strings.Contains(out, "stays without a WorkerClass: its HelmRelease cannot be read") || strings.Contains(out, "reading it again") {
			t.Fatal(out)
		}
	})

	t.Run("refused-write", func(t *testing.T) {
		h.t = t
		ctx := context.Background()
		policies := h.admin.AdmissionregistrationV1()
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "refuse-a-class"},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{"helm.toolkit.fluxcd.io"}, APIVersions: []string{"*"}, Resources: []string{"helmreleases"}},
					},
				}}},
				Validations: []admissionregistrationv1.Validation{{Expression: "!has(object.spec.values.workerClassName)", Message: "no class here"}},
			},
		}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "refuse-a-class"},
			Spec:       admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "refuse-a-class", ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}},
		}
		if _, err := policies.ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := policies.ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		refused := func() bool {
			_, err := h.dyn.Resource(helmReleases).Namespace(hookNamespace).Patch(ctx, hookRelease, types.MergePatchType,
				[]byte(`{"spec":{"values":{"workerClassName":"talos"}}}`), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
			return apierrors.IsInvalid(err)
		}
		until := func(want bool) {
			for deadline := time.Now().Add(time.Minute); refused() != want; time.Sleep(100 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the policy does not reach refused=%v", want)
				}
			}
		}
		until(true)
		defer func() {
			if err := policies.ValidatingAdmissionPolicyBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{}); err != nil {
				t.Error(err)
			}
			if err := policies.ValidatingAdmissionPolicies().Delete(ctx, policy.Name, metav1.DeleteOptions{}); err != nil {
				t.Error(err)
			}
			until(false)
		}()
		before := h.values()
		out := h.run("0", "")
		if !strings.Contains(out, "stays without a WorkerClass: the write was refused: ") || !strings.Contains(out, "no class here") || strings.Contains(out, "reading it again") {
			t.Fatal(out)
		}
		if !equality.Semantic.DeepEqual(before, h.values()) {
			t.Fatal("a refused write changed the pool")
		}
	})

	t.Run("talos-arrives-later", func(t *testing.T) {
		h.t = t
		ctx := context.Background()
		if err := h.dyn.Resource(workerClasses).Delete(ctx, "talos", metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, legacyValues, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(talosSpec, references))
		if out := h.run("0", ""); !strings.Contains(out, "the WorkerClass talos cannot be read") {
			t.Fatal(out)
		}
		talos := object(t, `{apiVersion: cozystack.io/v1alpha1, kind: WorkerClass, metadata: {name: talos}, spec: `+talosSpec+`}`)
		created := make(chan error, 1)
		go func() {
			time.Sleep(3 * time.Second)
			_, err := h.dyn.Resource(workerClasses).Create(ctx, talos, metav1.CreateOptions{})
			created <- err
		}()
		if out := h.run("60", ""); !strings.Contains(out, "moved onto the WorkerClass talos") {
			t.Fatal(out)
		}
		if err := <-created; err != nil {
			t.Fatal(err)
		}
	})

	// Last, since the policies it installs stay: a typed client stores an unset
	// module parameter list as null, and the recorded spec of such a pool has to
	// be one the Talos policy admits, or the hook can never move the pool.
	t.Run("module-without-parameters-under-the-policies", func(t *testing.T) {
		h.t = t
		installProviderPolicies(t, h.admin, h.dyn.Resource(workerClasses), "talos-policy.yaml", "kubevirt-policy.yaml")
		var spec string
		for _, doc := range renderDocuments(t, "../../packages/apps/kubernetes-nodes", "templates/nodegroup.yaml", "--set", "cluster=myk8s",
			"--set", "_cluster.cluster-domain=cozy.local", "--set", "instanceType=", "--set", "resources.cpu=2", "--set", "resources.memory=4Gi",
			"--set-json", `kernelModules=[{"name":"nbd","parameters":null}]`) {
			if doc.GetKind() == "MachineDeployment" {
				spec = doc.GetAnnotations()["workerclasses.cozystack.io/class-spec"]
			}
		}
		if spec == "" {
			t.Fatal("the pool records no class spec")
		}
		h.osSettings = osSettings(t, "--set-json", `kernelModules=[{"name":"nbd","parameters":null}]`)
		h.put(helmReleases, hookNamespace, helmRelease(application, `{}`, `{cluster: myk8s, kernelModules: [{name: nbd, parameters: null}]}`, cozyValues))
		h.put(machineDeployments, hookNamespace, machineDeployment(spec, references))
		out := h.run("0", "")
		name, _ := h.values()["workerClassName"].(string)
		if !strings.HasPrefix(name, "legacy-") || !strings.Contains(out, "moved onto the WorkerClass "+name) {
			t.Fatalf("recorded %s, moved onto %q:\n%s", spec, name, out)
		}
	})
}
