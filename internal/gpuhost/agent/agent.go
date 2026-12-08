// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Agent keeps the VF profiles of one node in line with its labels and restarts
// the node's vGPU device plugin after a change, because the plugin discovers
// VFs only when it starts.
type Agent struct {
	Client         kubernetes.Interface
	NodeName       string
	Namespace      string
	PluginSelector string
	SysfsRoot      string
	Namer          TypeNamer
	Log            logr.Logger

	// pluginCurrent is false until the plugin has been restarted once by this
	// process: a write whose restart failed before the agent itself restarted
	// leaves no trace in sysfs, so every start restarts the plugin once.
	pluginCurrent bool
}

// Sync applies the node's profiles once.
func (a *Agent) Sync(ctx context.Context) error {
	node, err := a.Client.CoreV1().Nodes().Get(ctx, a.NodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	changed, applyErr := Apply(a.SysfsRoot, DesiredProfiles(node.Labels), a.Namer, a.Log)
	if changed {
		a.pluginCurrent = false
	}
	if !a.pluginCurrent {
		if err := a.restartPlugin(ctx); err != nil {
			return errors.Join(applyErr, fmt.Errorf("restarting the device plugin: %w", err))
		}
		a.pluginCurrent = true
	}
	return applyErr
}

func (a *Agent) restartPlugin(ctx context.Context) error {
	pods, err := a.Client.CoreV1().Pods(a.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: a.PluginSelector,
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", a.NodeName).String(),
	})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName != a.NodeName {
			continue
		}
		err := a.Client.CoreV1().Pods(a.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		a.Log.Info("restarted the device plugin", "pod", pod.Name)
	}
	return nil
}

// Run syncs whenever the node changes and every resync interval, which also
// picks up VFs the host creates after the agent started.
func (a *Agent) Run(ctx context.Context, resync time.Duration) error {
	factory := informers.NewSharedInformerFactoryWithOptions(a.Client, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", a.NodeName).String()
		}))
	trigger := make(chan struct{}, 1)
	notify := func(any) {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	if _, err := factory.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(old, cur any) { notify(cur) },
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())

	ticker := time.NewTicker(resync)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-trigger:
		case <-ticker.C:
		}
		if err := a.Sync(ctx); err != nil {
			a.Log.Error(err, "sync failed")
		}
	}
}
