// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

	// StateDir holds a marker for a profile write whose plugin restart has
	// not happened yet. It has to outlive the agent's container and must not
	// outlive the node's boot, as a directory under the host's /run does.
	// Empty means no marker, and then every start restarts the plugin once,
	// since a write whose restart was lost leaves no trace in sysfs.
	StateDir string

	started       bool
	pluginCurrent bool
}

const pendingRestartFile = "plugin-restart-pending"

// Sync applies the node's profiles once.
func (a *Agent) Sync(ctx context.Context) error {
	node, err := a.Client.CoreV1().Nodes().Get(ctx, a.NodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !a.started {
		pending, err := a.restartPending()
		if err != nil {
			return err
		}
		a.pluginCurrent = a.StateDir != "" && !pending
		a.started = true
	}
	// Recorded before any write, so an agent that dies between a write and
	// the restart leaves the marker for the next one.
	if err := a.recordPendingRestart(); err != nil {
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
	return errors.Join(applyErr, a.clearPendingRestart())
}

func (a *Agent) restartPending() (bool, error) {
	if a.StateDir == "" {
		return false, nil
	}
	_, err := os.Stat(filepath.Join(a.StateDir, pendingRestartFile))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking for a pending plugin restart: %w", err)
	}
	return true, nil
}

func (a *Agent) recordPendingRestart() error {
	if a.StateDir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(a.StateDir, pendingRestartFile), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("recording a pending plugin restart: %w", err)
	}
	return f.Close()
}

func (a *Agent) clearPendingRestart() error {
	if a.StateDir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(a.StateDir, pendingRestartFile))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clearing the pending plugin restart: %w", err)
	}
	return nil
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
