// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Cozystack Authors.

package main

import (
	"flag"
	"os"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/cozystack/cozystack/internal/gpuhost/agent"
	"github.com/cozystack/cozystack/internal/gpuhost/nvmlnamer"
)

func main() {
	a := &agent.Agent{}
	var resync time.Duration
	flag.StringVar(&a.NodeName, "node-name", os.Getenv("NODE_NAME"), "Name of the node the agent runs on.")
	flag.StringVar(&a.Namespace, "namespace", os.Getenv("POD_NAMESPACE"), "Namespace of the agent's own pod and of the device plugin pods.")
	flag.StringVar(&a.PodName, "pod-name", os.Getenv("POD_NAME"), "Name of the agent's own pod, which carries the layout condition.")
	flag.StringVar(&a.PluginSelector, "plugin-selector",
		"app.kubernetes.io/name=kubevirt-gpu-device-plugin,app.kubernetes.io/component=vgpu",
		"Label selector of the vGPU device plugin pods to restart after a profile change.")
	flag.StringVar(&a.SysfsRoot, "sysfs-root", "/sys/bus/pci/devices", "Directory of PCI devices in sysfs.")
	flag.DurationVar(&resync, "resync", 30*time.Second, "How often to reapply profiles without a node change.")
	flag.StringVar(&a.StateDir, "state-dir", "",
		"Directory that keeps a pending plugin restart across agent restarts but not across a reboot. Empty restarts the plugin on every start.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("gpu-host-agent")
	if a.NodeName == "" || a.Namespace == "" {
		log.Error(nil, "--node-name and --namespace are required")
		os.Exit(1)
	}
	if resync <= 0 {
		log.Error(nil, "--resync must be positive")
		os.Exit(1)
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Error(err, "loading the kubeconfig")
		os.Exit(1)
	}
	a.Client, err = kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Error(err, "creating the client")
		os.Exit(1)
	}
	a.Namer = nvmlnamer.Namer{Lib: nvml.New()}
	a.Log = log

	if err := a.Run(ctrl.SetupSignalHandler(), resync); err != nil {
		log.Error(err, "agent stopped")
		os.Exit(1)
	}
}
