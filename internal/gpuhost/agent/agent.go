// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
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

	// PodName is the agent's own pod, which carries LayoutAppliedCondition.
	// Empty reports only failures, as events on the node.
	PodName string

	started        bool
	pluginCurrent  bool
	condReported   *layoutStatus
	eventReported  *layoutStatus
	podObserved    bool
	observed       corev1.ConditionStatus
	transitionTime metav1.Time
}

const pendingRestartFile = "plugin-restart-pending"

// LayoutAppliedCondition on the agent's pod says whether the node's GPUs carry
// the profiles its model labels ask for. The labels are only the request: a
// profile the card does not offer leaves the GPUs as they are and turns this
// condition False.
const LayoutAppliedCondition corev1.PodConditionType = "cozystack.io/GPULayoutApplied"

type layoutStatus struct {
	status  corev1.ConditionStatus
	reason  string
	message string
}

// Sync applies the node's profiles once and reports the outcome.
func (a *Agent) Sync(ctx context.Context) error {
	node, err := a.Client.CoreV1().Nodes().Get(ctx, a.NodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	err = a.syncProfiles(ctx, node)
	a.report(ctx, node, dropLeaves(err, isRestartRecordError))
	// VFs appear a moment after a boot, and the condition reports them.
	return dropLeaves(err, isMissingVFs)
}

func (a *Agent) syncProfiles(ctx context.Context, node *corev1.Node) error {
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

// maxMessage keeps the condition and the event readable in kubectl output.
const maxMessage = 1024

func statusOf(err error) layoutStatus {
	if err == nil {
		return layoutStatus{corev1.ConditionTrue, "Applied", "Every GPU with VFs on the NVIDIA vGPU framework, of a model the node's labels give a profile, carries at least one instance of that profile."}
	}
	var other, unsupported, missing []error
	forEachLeaf(err, func(e error) {
		var u *UnsupportedProfileError
		var n *NoVirtualFunctionsError
		switch {
		case errors.As(e, &u):
			unsupported = append(unsupported, e)
		case errors.As(e, &n):
			missing = append(missing, e)
		default:
			other = append(other, e)
		}
	})
	// Every failure comes first, in the order the reason is picked, and what
	// the cards offer instead follows, so the lists cannot push a failure out
	// of the cut below.
	var lines []string
	for _, e := range other {
		lines = append(lines, e.Error())
	}
	refusals, offers := describeRefusals(unsupported)
	lines = append(lines, refusals...)
	for _, e := range missing {
		lines = append(lines, e.Error())
	}
	lines = append(lines, offers...)
	msg := strings.Join(lines, "\n")
	if len(msg) > maxMessage {
		msg = msg[:maxMessage-len("...")] + "..."
	}
	switch {
	case len(other) > 0:
		return layoutStatus{corev1.ConditionFalse, "ApplyFailed", msg}
	case len(unsupported) > 0:
		return layoutStatus{corev1.ConditionFalse, "ProfileNotSupported", msg}
	default:
		return layoutStatus{corev1.ConditionUnknown, "NoVirtualFunctions", msg}
	}
}

// describeRefusals gives one line per refused profile, naming every card that
// refused it, and one per profile and list of what the cards offer instead.
// A host with many cards of one model then costs a line, not a line per card.
// A list names its cards only when its profile meets more than one list.
func describeRefusals(refusals []error) (heads, offers []string) {
	type offer struct{ profile, offered string }
	var profiles []string
	var lists []offer
	first := map[string]*UnsupportedProfileError{}
	cards := map[string][]string{}
	offeredBy := map[offer][]string{}
	listsOf := map[string]int{}
	for _, e := range refusals {
		var u *UnsupportedProfileError
		errors.As(e, &u)
		if _, seen := first[u.Profile]; !seen {
			profiles = append(profiles, u.Profile)
			first[u.Profile] = u
		}
		cards[u.Profile] = append(cards[u.Profile], u.PF)
		o := offer{u.Profile, u.offered()}
		if _, seen := offeredBy[o]; !seen {
			lists = append(lists, o)
			listsOf[u.Profile]++
		}
		offeredBy[o] = append(offeredBy[o], u.PF)
	}
	for _, p := range profiles {
		if len(cards[p]) == 1 {
			heads = append(heads, cards[p][0]+": "+first[p].Error())
			continue
		}
		heads = append(heads, fmt.Sprintf("%s: the cards do not support %s and keep their current profiles", strings.Join(cards[p], ", "), p))
	}
	for _, o := range lists {
		by, verb := "the card", "offers"
		if len(offeredBy[o]) > 1 {
			by, verb = "the cards", "offer"
		}
		if listsOf[o.profile] > 1 {
			offers = append(offers, fmt.Sprintf("instead of %s: %s %s %s", o.profile, strings.Join(offeredBy[o], ", "), verb, o.offered))
			continue
		}
		offers = append(offers, fmt.Sprintf("instead of %s %s %s %s", o.profile, by, verb, o.offered))
	}
	return heads, offers
}

func forEachLeaf(err error, visit func(error)) {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			forEachLeaf(e, visit)
		}
		return
	}
	visit(err)
}

func dropLeaves(err error, drop func(error) bool) error {
	if err == nil {
		return nil
	}
	var kept []error
	forEachLeaf(err, func(e error) {
		if !drop(e) {
			kept = append(kept, e)
		}
	})
	return errors.Join(kept...)
}

func isMissingVFs(err error) bool {
	var n *NoVirtualFunctionsError
	return errors.As(err, &n)
}

// restartRecordError is a pending-restart record that could not be cleared.
// By then Apply has run and the plugin is current, so the record costs a
// plugin restart on each agent start until it can be removed, and stays out
// of the layout condition.
type restartRecordError struct{ err error }

func (e *restartRecordError) Error() string { return e.err.Error() }
func (e *restartRecordError) Unwrap() error { return e.err }

func isRestartRecordError(err error) bool {
	var r *restartRecordError
	return errors.As(err, &r)
}

// report writes a changed outcome to the agent's pod condition and a failure
// to an event on the node, each retried on the next sync until it lands.
func (a *Agent) report(ctx context.Context, node *corev1.Node, syncErr error) {
	st := statusOf(syncErr)
	if a.PodName != "" && !a.podObserved {
		if err := a.observeCondition(ctx); err != nil {
			a.Log.Error(err, "reading the layout condition of the agent's pod")
		}
	}
	if a.podObserved {
		if a.observed != st.status {
			a.transitionTime = metav1.Now()
			a.observed = st.status
		}
		if a.condReported == nil || *a.condReported != st {
			if err := a.patchCondition(ctx, st); err != nil {
				a.Log.Error(err, "reporting the layout condition")
			} else {
				a.condReported = &st
			}
		}
	}
	if st.status != corev1.ConditionFalse {
		a.eventReported = nil
		return
	}
	if a.eventReported == nil || *a.eventReported != st {
		if err := a.warn(ctx, node, st); err != nil {
			a.Log.Error(err, "recording the event on the node")
		} else {
			a.eventReported = &st
		}
	}
}

// observeCondition picks up the condition an earlier agent on this pod left,
// so a restart keeps its transition time. The agent may list pods but not get
// one, hence the field selector.
func (a *Agent) observeCondition(ctx context.Context) error {
	pods, err := a.Client.CoreV1().Pods(a.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", a.PodName).String(),
	})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.Name != a.PodName {
			continue
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == LayoutAppliedCondition {
				a.observed = c.Status
				a.transitionTime = c.LastTransitionTime
			}
		}
	}
	a.podObserved = true
	return nil
}

func (a *Agent) patchCondition(ctx context.Context, st layoutStatus) error {
	data, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []any{map[string]any{
		"type":               string(LayoutAppliedCondition),
		"status":             string(st.status),
		"reason":             st.reason,
		"message":            st.message,
		"lastTransitionTime": a.transitionTime,
	}}}})
	if err != nil {
		return err
	}
	_, err = a.Client.CoreV1().Pods(a.Namespace).Patch(ctx, a.PodName, types.StrategicMergePatchType, data, metav1.PatchOptions{}, "status")
	return err
}

// warn records the failure on the node, so `kubectl describe node` shows it
// next to the labels that asked for the profile. A cluster-scoped object's
// events live in the default namespace.
func (a *Agent) warn(ctx context.Context, node *corev1.Node, st layoutStatus) error {
	now := metav1.Now()
	_, err := a.Client.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{GenerateName: node.Name + ".", Namespace: metav1.NamespaceDefault},
		InvolvedObject:      corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID},
		Reason:              st.reason,
		Message:             st.message,
		Type:                corev1.EventTypeWarning,
		Source:              corev1.EventSource{Component: "gpu-host-agent", Host: node.Name},
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
		ReportingController: "cozystack.io/gpu-host-agent",
		ReportingInstance:   node.Name,
	}, metav1.CreateOptions{})
	return err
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
		return &restartRecordError{fmt.Errorf("clearing the pending plugin restart: %w", err)}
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
	failures := syncLog{log: a.Log}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-trigger:
		case <-ticker.C:
		}
		failures.record(a.Sync(ctx))
	}
}

// syncLog logs a sync failure only when it differs from the last one, so a
// failure that persists, such as a profile the card does not offer, is not
// logged again on every resync. Most failures also reach the condition and
// the node event; a node the agent cannot read and a restart record it
// cannot clear show only in this log.
type syncLog struct {
	log  logr.Logger
	last string
}

func (s *syncLog) record(err error) {
	if err == nil {
		if s.last != "" {
			s.log.Info("sync failure cleared")
		}
		s.last = ""
		return
	}
	if msg := err.Error(); msg != s.last {
		s.log.Error(err, "sync failed")
		s.last = msg
	}
}
