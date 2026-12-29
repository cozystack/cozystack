// SPDX-License-Identifier: Apache-2.0

// Command workerclass-restore prepares pools on a WorkerClass for a rollback
// to the chart before WorkerClass: it writes the settings each pool runs back
// into the fields that chart reads, after proving that chart renders the same
// templates, and holds the pool so its migration hook does not move it back.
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
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/internal/workerclass/restore"
)

const poolTimeout = 2 * time.Minute

// rollbackStep is the step that follows the rollback itself, printed after an
// apply for the cluster the tool wrote: the worker classes package outlives
// the rollback, and its admission policies would go on refusing the pools the
// previous version writes.
func rollbackStep(apply bool, kubeconfig, kubecontext string) string {
	if !apply {
		return ""
	}
	return fmt.Sprintf(`After rolling back to the previous version, delete the HelmReleases of the worker classes package:

  kubectl delete helmrelease kubernetes-worker-classes kubernetes-worker-classes-crds --namespace cozy-system --kubeconfig %s --context %s

Keep the Package cozystack.kubernetes-worker-classes: its values hold the operator's configuration, and the next upgrade recreates both HelmReleases from it.
`, shellQuote(kubeconfig), shellQuote(kubecontext))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("workerclass-restore", flag.ContinueOnError)
	var kubeconfig, kubecontext, namespace, release, oldChart string
	var apply, all bool
	flags.StringVar(&kubeconfig, "kubeconfig", "", "Kubeconfig of the management cluster.")
	flags.StringVar(&kubecontext, "context", "", "Context in that kubeconfig.")
	flags.StringVar(&namespace, "namespace", "", "Namespace of the pool HelmRelease.")
	flags.StringVar(&release, "release", "", "Name of the pool HelmRelease.")
	flags.StringVar(&oldChart, "old-chart", "", "Extracted kubernetes-nodes chart of the release the rollback goes to.")
	flags.BoolVar(&apply, "apply", false, "Write the restored values and the migration hold; without it the values are only proven and printed.")
	flags.BoolVar(&all, "all", false, "Every KubernetesNodes pool HelmRelease instead of the one --namespace and --release name.")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if all && (namespace != "" || release != "") {
		return fmt.Errorf("--all takes no --namespace or --release")
	}
	if kubeconfig == "" || kubecontext == "" || oldChart == "" || !all && (namespace == "" || release == "") {
		return fmt.Errorf("--kubeconfig, --context, --old-chart and --namespace with --release, or --all, are required")
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: kubecontext}).ClientConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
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
	restorer := &restore.Restorer{Client: c, OldChart: oldChart, Render: helmTemplate(kubeconfig, kubecontext)}
	pool := func(ctx context.Context, hr *helmv2.HelmRelease) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, poolTimeout)
		defer cancel()
		values, err := restorer.Restore(ctx, hr)
		if err != nil {
			return "", err
		}
		raw, err := json.MarshalIndent(values, "", "  ")
		if err != nil {
			return "", err
		}
		if !apply {
			return "proven, not written\n" + string(raw), nil
		}
		if err = restore.Write(ctx, c, hr, values); err != nil {
			return "", fmt.Errorf("writing the restored values failed; run the tool again rather than retrying the write: %w", err)
		}
		return "restored\n" + string(raw), nil
	}
	var target *types.NamespacedName
	if !all {
		target = &types.NamespacedName{Namespace: namespace, Name: release}
	}
	return execute(context.Background(), c, pool, target, rollbackStep(apply, kubeconfig, kubecontext), os.Stdout)
}

// execute runs pool on the HelmRelease target names, or on every pool when
// target is nil, and prints step, if any, once it has finished without an
// error.
func execute(ctx context.Context, c client.Reader, pool func(context.Context, *helmv2.HelmRelease) (string, error), target *types.NamespacedName, step string, w io.Writer) error {
	if target == nil {
		if err := restore.All(ctx, c, pool, w); err != nil {
			return err
		}
	} else {
		hr := &helmv2.HelmRelease{}
		if err := c.Get(ctx, *target, hr); err != nil {
			return err
		}
		out, err := pool(ctx, hr)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintln(w, out); err != nil {
			return err
		}
	}
	if step != "" {
		_, err := fmt.Fprint(w, "\n"+step)
		return err
	}
	return nil
}

// helmTemplate renders against the cluster, so the chart's lookups see what
// they see when helm-controller renders the pool.
func helmTemplate(kubeconfig, kubecontext string) restore.Renderer {
	return func(ctx context.Context, hr *helmv2.HelmRelease, chart string, values map[string]any) ([]byte, error) {
		file, err := os.CreateTemp("", "workerclass-restore-*.json")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.Remove(file.Name()) }()
		if err = json.NewEncoder(file).Encode(values); err != nil {
			_ = file.Close()
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
		out, err := exec.CommandContext(ctx, "helm", "template", hr.GetReleaseName(), chart,
			"--namespace", hr.GetReleaseNamespace(), "--kubeconfig", kubeconfig, "--kube-context", kubecontext,
			"--dry-run=server", "--values", file.Name()).Output()
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			return nil, fmt.Errorf("rendering %s: %w: %s", chart, err, exit.Stderr)
		}
		return out, err
	}
}
