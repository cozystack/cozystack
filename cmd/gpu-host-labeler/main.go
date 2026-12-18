// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Cozystack Authors.

package main

import (
	"flag"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/cozystack/cozystack/internal/gpuhost"
	"github.com/cozystack/cozystack/internal/gpuhost/labeler"
)

func main() {
	var layoutFile, probeAddr string
	var leaderElect bool
	flag.StringVar(&layoutFile, "layout-file", "/etc/gpu-host-layer/layout.yaml", "Path of the node layout.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Run only while holding the leader lease.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("gpu-host-labeler")

	data, err := os.ReadFile(layoutFile)
	if err != nil {
		log.Error(err, "reading the layout")
		os.Exit(1)
	}
	layout, err := gpuhost.ParseLayout(data)
	if err != nil {
		log.Error(err, "parsing the layout")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "gpu-host-labeler.cozystack.io",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: labels.SelectorFromSet(labeler.LauncherLabels)},
		}},
	})
	if err != nil {
		log.Error(err, "creating the manager")
		os.Exit(1)
	}
	if err := (&labeler.Reconciler{
		Client:   mgr.GetClient(),
		Layout:   layout,
		Recorder: mgr.GetEventRecorder("gpu-host-labeler"),
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "setting up the labeler")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "adding the health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "adding the ready check")
		os.Exit(1)
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager stopped")
		os.Exit(1)
	}
}
