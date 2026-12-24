// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Cozystack Authors.

package main

import (
	"flag"
	"os"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/cozystack/cozystack/internal/gpuhost/labeler"
)

func main() {
	var o labeler.Options
	flag.StringVar(&o.LayoutFile, "layout-file", "/etc/gpu-host-layer/layout.yaml", "Path of the node layout.")
	flag.StringVar(&o.ProbeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&o.LeaderElect, "leader-elect", false, "Run only while holding the leader lease.")
	flag.StringVar(&o.PodName, "pod-name", os.Getenv("POD_NAME"), "Name of the labeler's own pod, which carries the event about a layout it cannot use.")
	flag.StringVar(&o.PodNamespace, "pod-namespace", os.Getenv("POD_NAMESPACE"), "Namespace of the labeler's own pod.")
	flag.StringVar(&o.PodUID, "pod-uid", os.Getenv("POD_UID"), "UID of the labeler's own pod.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("gpu-host-labeler")
	if err := labeler.Run(ctrl.SetupSignalHandler(), ctrl.GetConfigOrDie(), o, log); err != nil {
		log.Error(err, "labeler stopped")
		os.Exit(1)
	}
}
