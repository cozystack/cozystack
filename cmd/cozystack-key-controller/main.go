// SPDX-License-Identifier: Apache-2.0

// Command cozystack-key-controller is the key controller of the
// cozystack-encryption package: it creates, locks, unlocks and destroys
// tenants' volume encryption keys as their volume-encryption ConfigMaps ask,
// and reports each in its VolumeEncryptionKey.
package main

import (
	"flag"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	encryptionv1alpha1 "github.com/cozystack/cozystack/api/encryption/v1alpha1"
	"github.com/cozystack/cozystack/internal/keycontroller"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

func main() {
	var (
		probeAddr    string
		leaderElect  bool
		drivers      string
		destroyGrace time.Duration
	)
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election, so one replica acts at a time.")
	flag.StringVar(&drivers, "drivers", driver.BlockstorCSIName,
		"Comma-separated storage drivers whose records are read, of: "+strings.Join(driver.Known(), ", "))
	flag.DurationVar(&destroyGrace, "destroy-grace", encryptionkey.DefaultGrace,
		"Time between a destroy and the deletion of the key.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	if destroyGrace < 0 {
		setupLog.Error(nil, "--destroy-grace must not be negative")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(encryptionv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "cozystack-key-controller.encryption.cozystack.io",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			// RBAC lets the controller list and watch this one name only.
			&corev1.ConfigMap{}: {Field: fields.OneTermEqualSelector("metadata.name", encryptionkey.ConfigMapName)},
		}},
		Client: client.Options{Cache: &client.CacheOptions{
			// The controller may get the two key Secrets but not list or
			// watch Secrets, so they are never cached.
			DisableFor: []client.Object{&corev1.Secret{}, &corev1.Event{}},
			// The drivers read the backend's records as unstructured
			// objects; caching them keeps every pass off the API server.
			Unstructured: true,
		}},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	ds, err := driver.New(strings.Split(drivers, ","), mgr.GetClient())
	if err != nil || len(ds) == 0 {
		setupLog.Error(err, "no usable storage driver", "drivers", drivers)
		os.Exit(1)
	}
	if err := (&keycontroller.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Drivers:   ds,
		Grace:     destroyGrace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to set up the key controller")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	setupLog.Info("starting", "drivers", drivers, "destroyGrace", destroyGrace)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
