package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"time"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	"github.com/cozystack/cozystack/internal/kubernetesworker/restore"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	flags := flag.NewFlagSet("workerclass-restore", flag.ContinueOnError)
	var kubeconfig, kubecontext, namespace, release, currentChart, oldChart string
	var apply, repair, all bool
	flags.StringVar(&kubeconfig, "kubeconfig", "", "Explicit hoster kubeconfig.")
	flags.StringVar(&kubecontext, "context", "", "Explicit context in that kubeconfig.")
	flags.StringVar(&namespace, "namespace", "", "Pool HelmRelease namespace.")
	flags.StringVar(&release, "release", "", "Pool HelmRelease name.")
	flags.StringVar(&currentChart, "current-chart", "", "Extracted chart currently rendering the classified pool; with --repair, the chart revision that rendered the live MachineDeployment.")
	flags.StringVar(&oldChart, "old-chart", "", "Extracted pre-class chart targeted by rollback.")
	flags.BoolVar(&apply, "apply", false, "Write restored values only after both server-backed renders agree.")
	flags.BoolVar(&repair, "repair", false, "Instead of preparing a rollback, write the class settings back to a pool whose first classed render failed at the template guard, proven against the live MachineDeployment with the current chart only.")
	flags.BoolVar(&all, "all", false, "Prove, and with --apply restore, every KubernetesNodes pool HelmRelease in every namespace instead of the one --namespace and --release name.")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if repair && oldChart != "" {
		return fmt.Errorf("--repair proves against the live MachineDeployment and takes no old-chart")
	}
	if all && (namespace != "" || release != "") {
		return fmt.Errorf("--all takes no --namespace or --release")
	}
	if all && repair {
		return fmt.Errorf("--repair proves one pool against the chart revision that rendered it; name the pool with --namespace and --release")
	}
	if kubeconfig == "" || kubecontext == "" || (namespace == "" || release == "") && !all || currentChart == "" || oldChart == "" && !repair {
		return fmt.Errorf("kubeconfig, context, namespace and release (or --all), current-chart and old-chart (or --repair) are required")
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}, &clientcmd.ConfigOverrides{CurrentContext: kubecontext})
	cfg, err := loader.ClientConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err = workers.AddToScheme(scheme); err != nil {
		return err
	}
	if err = corev1.AddToScheme(scheme); err != nil {
		return err
	}
	if err = helmv2.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	p := &restorer{c: c, kubeconfig: kubeconfig, kubecontext: kubecontext, currentChart: currentChart, oldChart: oldChart, apply: apply, repair: repair}
	if all {
		return restoreAll(context.Background(), c, p.restore, apply, os.Stdout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), poolTimeout)
	defer cancel()
	hr := &helmv2.HelmRelease{}
	if err = c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: release}, hr); err != nil {
		return err
	}
	raw, err := p.restore(ctx, hr)
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

const poolTimeout = 2 * time.Minute

var errLegacy = errors.New("pool is already legacy")

// restoreAll proves, and with apply restores, every KubernetesNodes pool
// HelmRelease. A pool that fails is reported and the rest still run, so one
// broken pool does not hide the state of the others.
func restoreAll(ctx context.Context, c client.Reader, restorePool func(context.Context, *helmv2.HelmRelease) ([]byte, error), apply bool, out io.Writer) error {
	list := &helmv2.HelmReleaseList{}
	listCtx, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	if err := c.List(listCtx, list, client.MatchingLabels{appsv1alpha1.ApplicationKindLabel: "KubernetesNodes"}); err != nil {
		return err
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		return a.Namespace < b.Namespace || a.Namespace == b.Namespace && a.Name < b.Name
	})
	failed := 0
	for i := range list.Items {
		hr := &list.Items[i]
		id := hr.Namespace + "/" + hr.Name
		// A parent chart would write its own values over the restored ones.
		if parent, rendered := hr.Labels[controller.RenderedByLabel]; rendered {
			_, _ = fmt.Fprintf(out, "%s: skipped: rendered by HelmRelease %s\n", id, parent)
			continue
		}
		if config.MigrationHeld(hr.Annotations) {
			_, _ = fmt.Fprintf(out, "%s: skipped: %s is %q\n", id, config.RollbackHoldAnnotation, hr.Annotations[config.RollbackHoldAnnotation])
			continue
		}
		poolCtx, cancel := context.WithTimeout(ctx, poolTimeout)
		raw, err := restorePool(poolCtx, hr)
		cancel()
		switch {
		case errors.Is(err, errLegacy):
			_, _ = fmt.Fprintf(out, "%s: skipped: %v\n", id, err)
		case err != nil:
			failed++
			_, _ = fmt.Fprintf(out, "%s: failed: %v\n", id, err)
		case apply:
			_, _ = fmt.Fprintf(out, "%s: restored\n%s\n", id, raw)
		default:
			_, _ = fmt.Fprintf(out, "%s: proven, not written\n%s\n", id, raw)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d pools failed", failed, len(list.Items))
	}
	return nil
}

type restorer struct {
	c                                               client.Client
	kubeconfig, kubecontext, currentChart, oldChart string
	apply, repair                                   bool
}

func (p *restorer) restore(ctx context.Context, hr *helmv2.HelmRelease) ([]byte, error) {
	c, kubeconfig, kubecontext, currentChart, oldChart, apply, repair := p.c, p.kubeconfig, p.kubecontext, p.currentChart, p.oldChart, p.apply, p.repair
	if hr.Spec.Values == nil {
		return nil, fmt.Errorf("pool has no inline values")
	}
	var values map[string]any
	if err := json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
		return nil, err
	}
	references, err := restore.ReferenceValues(ctx, c, hr)
	if err != nil {
		return nil, err
	}
	name, err := inlineClass(values, references)
	if err != nil {
		return nil, err
	}
	class, err := poolClass(ctx, c, name)
	if err != nil {
		return nil, err
	}
	effective := restore.MergeValues(references, values)
	prepared, err := restore.Prepare(&class.Spec, effective)
	if err != nil {
		return nil, err
	}
	legacy := restore.Legacy(values, prepared)
	render := func(chart string, pool map[string]any) ([]byte, error) {
		file, err := os.CreateTemp("", "workerclass-restore-*.json")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.Remove(file.Name()) }()
		data, err := json.Marshal(pool)
		if err != nil {
			_ = file.Close()
			return nil, err
		}
		if _, err = file.Write(data); err != nil {
			_ = file.Close()
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
		cmd := helmTemplateCommand(ctx, hr, chart, kubeconfig, kubecontext, file.Name())
		out, err := cmd.Output()
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				return nil, fmt.Errorf("rendering %s: %w: %s", chart, err, exit.Stderr)
			}
			return nil, fmt.Errorf("rendering %s: %w", chart, err)
		}
		return out, nil
	}
	if repair {
		// The classed render is the one the template guard refuses, so the
		// proof is the classless render against the live MachineDeployment.
		restored, err := render(currentChart, restore.MergeValues(references, legacy))
		if err != nil {
			return nil, err
		}
		if err = verifyRepair(ctx, c, restored); err != nil {
			return nil, err
		}
	} else {
		current, err := render(currentChart, restore.MergeValues(references, values))
		if err != nil {
			return nil, err
		}
		restored, err := render(oldChart, restore.MergeValues(references, legacy))
		if err != nil {
			return nil, err
		}
		if err = restore.VerifyRendered(current, restored); err != nil {
			return nil, err
		}
	}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		return nil, err
	}
	if apply {
		if err = writeRestored(ctx, c, hr, raw); err != nil {
			return nil, fmt.Errorf("restoration write failed; re-read and re-prove instead of refreshing resourceVersion: %w", err)
		}
	}
	return raw, nil
}

// The restored values drop only the inline workerClassName, so a class set
// through valuesFrom would still apply after the restoration. It is checked
// before the inline name, which is empty for such a pool and would otherwise
// report it as already legacy.
func inlineClass(inline, references map[string]any) (string, error) {
	name, err := config.ClassName(references)
	if err != nil {
		return "", fmt.Errorf("reading workerClassName from valuesFrom: %w", err)
	}
	if name != "" {
		return "", fmt.Errorf("workerClassName is set through valuesFrom; restoring removes only the inline value, so remove it from the referenced object first")
	}
	return config.ClassName(inline)
}

func helmTemplateCommand(ctx context.Context, hr *helmv2.HelmRelease, chart, kubeconfig, kubecontext, valuesFile string) *exec.Cmd {
	return exec.CommandContext(ctx, "helm", "template", hr.GetReleaseName(), chart, "--namespace", hr.GetReleaseNamespace(), "--kubeconfig", kubeconfig, "--kube-context", kubecontext, "--dry-run=server", "--values", valuesFile)
}

// poolClass refuses a classless pool before any lookup: an empty name would
// otherwise fail as a client error rather than as the legacy refusal.
func poolClass(ctx context.Context, c client.Reader, name string) (*workers.WorkerClass, error) {
	if name == "" {
		return nil, errLegacy
	}
	class := &workers.WorkerClass{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, class); err != nil {
		return nil, err
	}
	return class, nil
}

func verifyRepair(ctx context.Context, c client.Reader, rendered []byte) error {
	desired, err := restore.RenderedDeployment(rendered)
	if err != nil {
		return err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desired.GroupVersionKind())
	if err = c.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		return fmt.Errorf("reading the live MachineDeployment: %w", err)
	}
	return restore.VerifyRepair(desired, live)
}

func writeRestored(ctx context.Context, c client.Client, hr *helmv2.HelmRelease, raw []byte) error {
	patch := client.MergeFromWithOptions(hr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	hr.Spec.Values = &ext.JSON{Raw: raw}
	if hr.Annotations == nil {
		hr.Annotations = map[string]string{}
	}
	hr.Annotations[config.RollbackHoldAnnotation] = config.RestoredForRollback
	return c.Patch(ctx, hr, patch)
}
