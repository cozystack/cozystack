// SPDX-License-Identifier: Apache-2.0

package labeler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"unicode/utf8"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

const leaderElectionID = "gpu-host-labeler.cozystack.io"

// Options configure Run.
type Options struct {
	LayoutFile  string
	ProbeAddr   string
	LeaderElect bool
	// PodName, PodNamespace and PodUID name the labeler's own pod, which
	// carries the event about a layout it cannot use. PodNamespace is also
	// where the leader lease lives.
	PodName, PodNamespace, PodUID string
}

// Run labels the GPU nodes from the layout until ctx ends.
//
// A layout it cannot read or parse does not end it. The pod stays alive and
// unready, records why on itself and stays out of leader election, so a
// rollout of that layout stalls and the pods of the previous rollout keep
// labelling with the layout they loaded at start, until they restart. A pod
// of that previous rollout that restarts meanwhile reads the bad layout too.
// Once the file parses again, liveness fails and the kubelet restarts the
// container to load it: reverting the layout reuses the previous ReplicaSet,
// which creates no new pod that would.
func Run(ctx context.Context, cfg *rest.Config, o Options, log logr.Logger) error {
	layout, layoutErr := loadLayout(o.LayoutFile)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  o.ProbeAddr,
		LeaderElection:          o.LeaderElect && layoutErr == nil,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: o.PodNamespace,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Label: labels.SelectorFromSet(LauncherLabels)},
		}},
	})
	if err != nil {
		return fmt.Errorf("creating the manager: %w", err)
	}
	alive, ready := healthz.Ping, healthz.Ping
	if layoutErr != nil {
		ready = func(*http.Request) error { return layoutErr }
		alive = func(*http.Request) error {
			if _, err := loadLayout(o.LayoutFile); err == nil {
				return errors.New("the layout parses now; restart to load it")
			}
			return nil
		}
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			reportInvalidLayout(mgr, o, layoutErr, log)
			<-ctx.Done()
			return nil
		})); err != nil {
			return err
		}
	} else if err := (&Reconciler{
		Client:   mgr.GetClient(),
		Layout:   layout,
		Recorder: mgr.GetEventRecorder("gpu-host-labeler"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up the labeler: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", alive); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", ready); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func loadLayout(path string) (*gpuhost.Layout, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the layout: %w", err)
	}
	layout, err := gpuhost.ParseLayout(data)
	if err != nil {
		return nil, fmt.Errorf("parsing the layout: %w", err)
	}
	return layout, nil
}

const invalidLayoutConsequence = "This pod labels nothing until the layout parses, then restarts to load it. " +
	"Labeler pods still running keep the layout they loaded at start until they restart."

// eventNoteLimit is the longest note the API server accepts on an
// events.k8s.io event; a longer one is refused and the event is lost.
const eventNoteLimit = 1024

func reportInvalidLayout(mgr manager.Manager, o Options, layoutErr error, log logr.Logger) {
	log.Error(layoutErr, "the layout is not usable", "consequence", invalidLayoutConsequence)
	if o.PodName == "" {
		return
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: o.PodName, Namespace: o.PodNamespace, UID: types.UID(o.PodUID)}}
	mgr.GetEventRecorder("gpu-host-labeler").Eventf(pod, nil, corev1.EventTypeWarning, "LayoutInvalid", "LoadLayout",
		"%s", invalidLayoutNote(layoutErr))
}

// invalidLayoutNote cuts the error, which can list many problems, so the
// note fits and keeps the consequence. The cut lands on a character
// boundary so the note stays valid UTF-8.
func invalidLayoutNote(layoutErr error) string {
	suffix := ". " + invalidLayoutConsequence
	text := layoutErr.Error()
	if budget := eventNoteLimit - len(suffix); len(text) > budget {
		cut := budget - len("...")
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "..."
	}
	return text + suffix
}
