package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	packages "github.com/cozystack/cozystack/api/v1alpha1"
	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	workeradmission "github.com/cozystack/cozystack/internal/kubernetesworker/admission"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	"github.com/cozystack/cozystack/internal/kubernetesworker/lifecycle"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	watcherv1 "github.com/fluxcd/source-watcher/api/v2/v1beta1"
	ar "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	ca "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

type options struct {
	kubeconfig       string
	defaultClasses   defaultClasses
	certDir          string
	bind             string
	port             int
	probes           string
	leader           bool
	namespace        string
	removeMutating   string
	removeValidating string
	platformTalos    string
}

func defaultOptions() options {
	return options{certDir: "/etc/worker-webhook/certs", bind: "0.0.0.0", port: 9443, probes: ":8081", namespace: "cozy-system"}
}
func (o options) validate() error {
	if (o.removeMutating == "") != (o.removeValidating == "") {
		return fmt.Errorf("both admission configuration names are required for cleanup")
	}
	for substrate, class := range o.defaultClasses {
		if len(validation.IsDNS1123Label(substrate)) > 0 {
			return fmt.Errorf("default-worker-classes: %q is not a substrate name", substrate)
		}
		if len(validation.IsDNS1123Subdomain(class)) > 0 {
			return fmt.Errorf("default-worker-classes: the default for substrate %q must name a WorkerClass", substrate)
		}
	}
	if o.certDir == "" {
		return fmt.Errorf("cert-dir must not be empty")
	}
	if o.port < 1 || o.port > 65535 {
		return fmt.Errorf("webhook-port must be between 1 and 65535")
	}
	return nil
}

// defaultClasses is the flag value of the default class per substrate.
type defaultClasses map[string]string

func (d *defaultClasses) String() string {
	data, _ := json.Marshal(*d)
	return string(data)
}

// Set replaces the defaults: a substrate the flag leaves out has none.
func (d *defaultClasses) Set(value string) error {
	parsed := defaultClasses{}
	if err := json.Unmarshal([]byte(value), &parsed); err != nil {
		return fmt.Errorf("expected a JSON object of substrate to WorkerClass: %w", err)
	}
	*d = parsed
	return nil
}

func workerScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{workers.AddToScheme, helmv2.AddToScheme, ar.AddToScheme, corev1.AddToScheme, packages.AddToScheme, sourcev1.AddToScheme, watcherv1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}

func main() {
	if err := run(ctrl.SetupSignalHandler(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	o := defaultOptions()
	flags := flag.NewFlagSet("kubernetes-worker-controller", flag.ContinueOnError)
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "Kubeconfig; empty uses the standard in-cluster client configuration.")
	flags.Var(&o.defaultClasses, "default-worker-classes", "JSON object mapping a pool substrate to the WorkerClass a new pool on it without a class receives; the chart passes its defaultWorkerClass, and without the flag no substrate has a default.")
	flags.StringVar(&o.platformTalos, "platform-talos-file", "", "File holding a JSON object of Talos settings for the platform class, over the shipped defaults; none means the defaults alone.")
	flags.StringVar(&o.certDir, "cert-dir", o.certDir, "Directory containing tls.crt and tls.key.")
	flags.StringVar(&o.bind, "webhook-bind-address", o.bind, "Webhook listener address.")
	flags.IntVar(&o.port, "webhook-port", o.port, "Webhook HTTPS port.")
	flags.StringVar(&o.probes, "health-probe-bind-address", o.probes, "Health and readiness listener address.")
	flags.BoolVar(&o.leader, "leader-elect", false, "Enable controller leader election.")
	flags.StringVar(&o.namespace, "leader-election-namespace", o.namespace, "Namespace for the leader election lease.")
	flags.StringVar(&o.removeMutating, "unregister-mutating-webhook", "", "Remove this registration and exit before backend teardown.")
	flags.StringVar(&o.removeValidating, "unregister-validating-webhook", "", "Remove this registration and exit before backend teardown.")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := o.validate(); err != nil {
		return err
	}
	platform, err := readPlatformTalos(o.platformTalos)
	if err != nil {
		return err
	}
	platformClass, platformSpec, err := config.PlatformClass(platform)
	if err != nil {
		return err
	}
	ctrl.SetLogger(zap.New())
	var cfg *rest.Config
	if o.kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", o.kubeconfig)
	} else {
		cfg, err = ctrl.GetConfig()
	}
	if err != nil {
		return err
	}
	scheme, err := workerScheme()
	if err != nil {
		return err
	}
	if o.removeMutating != "" {
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return lifecycle.Unregister(cleanupCtx, c, o.removeMutating, o.removeValidating)
	}
	// Every replica serves the mutator, which hands out the platform class
	// name, so none may serve before that class exists with this spec.
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	if err = controller.EnsureClass(ctx, direct, platformClass, platformSpec); err != nil {
		return err
	}
	shutdown := 10 * time.Second
	server := webhook.NewServer(webhook.Options{Host: o.bind, Port: o.port, CertDir: o.certDir, TLSOpts: []func(*tls.Config){func(c *tls.Config) { c.MinVersion = tls.VersionTLS12; c.NextProtos = []string{"http/1.1"} }}})
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, WebhookServer: server, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: o.probes, LeaderElection: o.leader, LeaderElectionNamespace: o.namespace, LeaderElectionID: "kubernetes-worker-classes.cozystack.io", GracefulShutdownTimeout: &shutdown})
	if err != nil {
		return err
	}
	// Only the leader reconciles classes, so the leader holds the platform
	// class while running; every replica checked it before serving.
	fatal := func(err error) {
		ctrl.Log.Error(err, "the platform WorkerClass was replaced")
		os.Exit(1)
	}
	if err = (&controller.Reconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Platform: platformClass, PlatformSpec: platformSpec, Fatal: fatal}).SetupWithManager(mgr); err != nil {
		return err
	}
	aliases := map[string]string{string(workers.BootstrapTalos): platformClass}
	if err = (&controller.Migrator{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder("cozystack.io/kubernetes-worker-controller"), Platform: platformClass, PlatformSpec: platformSpec}).SetupWithManager(mgr); err != nil {
		return err
	}
	mgr.GetWebhookServer().Register("/mutate-worker-pool", &ca.Webhook{Handler: &workeradmission.Mutator{Defaults: o.defaultClasses, Aliases: aliases}})
	mgr.GetWebhookServer().Register("/validate-worker-pool", &ca.Webhook{Handler: &workeradmission.Validator{Reader: mgr.GetAPIReader(), Generated: map[string]*workers.WorkerClassSpec{platformClass: platformSpec}}})
	if err = mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// readPlatformTalos reads the platform Talos settings from a file: the chart
// mounts them, because a command-line argument is capped at 128 KiB and a CA
// bundle can exceed that.
func readPlatformTalos(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("platform-talos-file: %w", err)
	}
	var platform map[string]any
	if err = json.Unmarshal(raw, &platform); err != nil {
		return nil, fmt.Errorf("platform-talos-file %s: %w", path, err)
	}
	return platform, nil
}
