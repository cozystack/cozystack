package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

const (
	// kindWatchPollInterval is how often the controller looks for a watched
	// kind until its CRD is installed.
	kindWatchPollInterval = 30 * time.Second
	// kindWatchSyncTimeout bounds the wait for a kind's informer to sync. A
	// reconcile context has no deadline, so a reader installed on an informer
	// that never syncs would park every WorkloadMonitor reconcile for good.
	kindWatchSyncTimeout = time.Minute
	kindWatchSyncRequeue = 5 * time.Second
)

var errKindWatchSyncing = errors.New("the watch has not synced yet")

// kindWatch is the watch and reader of a kind whose CRD can be installed
// while the controller runs. A watch on a kind that is not served never
// syncs, and controller-runtime does not start a controller with unsynced
// caches, so the watch is added once the kind appears rather than at setup.
type kindWatch struct {
	mu sync.RWMutex
	// reader is nil until the kind's informer has synced; until then a
	// monitor keeps its stored verdict for the kind.
	reader client.Reader
	// syncing is set while the watch is started and its reader is not
	// installed yet. The source replays every object of the kind to the
	// handler in that window, and a reconcile it queues must be requeued:
	// nothing queues it again once the reader is in place.
	syncing bool
	// started is set once Watch has started the source. A started Kind source
	// adds an event handler to the informer and never removes it, so a retry
	// waits for the sync instead of watching again.
	started bool
	// absent is set while the API server does not serve the kind, so it has no
	// objects. It stays false until the first lookup: a restarted controller
	// does not know yet, and must keep a stored verdict.
	absent bool
}

func (w *kindWatch) getReader() (client.Reader, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.reader == nil && w.syncing {
		return nil, errKindWatchSyncing
	}
	return w.reader, nil
}

func (w *kindWatch) isAbsent() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.absent
}

func (w *kindWatch) setAbsent(absent bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.absent = absent
}

func (w *kindWatch) setSyncing(syncing bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.syncing = syncing
}

// kindServed treats a NoMatch as not served and returns any other discovery
// error, so the caller retries instead of concluding the CRD is absent.
func kindServed(mapper meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error) {
	_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}

type sourceWatcher interface {
	Watch(src source.Source) error
}

// tryStartKindWatch registers the watch and reader of gvk once the kind is
// served, and reports whether it did. The reader is set only after the
// informer has synced: the cache blocks a List on an unsynced informer until
// the caller's context ends. The source is started once, on the manager's
// context, and a call that times out leaves it running for the next call to
// wait on.
func (r *WorkloadMonitorReconciler) tryStartKindWatch(ctx context.Context, w *kindWatch, gvk schema.GroupVersionKind, mapper meta.RESTMapper, c sourceWatcher, informers cache.Cache, syncTimeout time.Duration) (bool, error) {
	served, err := kindServed(mapper, gvk)
	if err != nil {
		return false, err
	}
	if !served {
		if w.isAbsent() {
			return false, nil
		}
		w.setAbsent(true)
		// A reconcile that ran before this lookup kept its stored verdict,
		// and a kind that is gone sends no event to reconsider it.
		if err := c.Watch(source.Func(r.enqueueMonitorsWithVerdict)); err != nil {
			w.setAbsent(false)
			return false, fmt.Errorf("queueing monitors with a verdict: %w", err)
		}
		return false, nil
	}
	w.setAbsent(false)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if !w.started {
		src := source.Kind[client.Object](informers, obj,
			handler.EnqueueRequestsFromMapFunc(mapObjectToMonitor(client.Object(obj), r.Client)))
		w.setSyncing(true)
		if err := c.Watch(src); err != nil {
			w.setSyncing(false)
			return false, fmt.Errorf("watching %s: %w", gvk.Kind, err)
		}
		w.started = true
	}
	syncCtx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	informer, err := informers.GetInformer(syncCtx, obj)
	if err == nil && !toolscache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		err = syncCtx.Err()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if err != nil {
		return false, fmt.Errorf("waiting for the %s informer to sync: %w", gvk.Kind, err)
	}
	w.mu.Lock()
	// The manager's client reads unstructured objects straight from the API
	// server; the cache shares the informer the watch above starts.
	w.reader = informers
	w.syncing = false
	w.mu.Unlock()
	// A reconcile that ran before the watch started kept its stored verdict and
	// was not requeued, and the source's replay cannot deliver an object
	// deleted while the controller was down.
	if err := c.Watch(source.Func(r.enqueueMonitorsWithVerdict)); err != nil {
		return false, fmt.Errorf("queueing monitors with a verdict: %w", err)
	}
	return true, nil
}

func (r *WorkloadMonitorReconciler) enqueueMonitorsWithVerdict(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	var monitors cozyv1alpha1.WorkloadMonitorList
	if err := r.List(ctx, &monitors); err != nil {
		return err
	}
	for i := range monitors.Items {
		if monitors.Items[i].Status.Message != "" {
			queue.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&monitors.Items[i])})
		}
	}
	return nil
}

// watchKind adds the watch of gvk once the first reconcile has run and the
// kind is served, checking discovery again every interval until it is.
// Starting on the first reconcile rather than on the next tick keeps an object
// created right after a controller restart from being read as settled until
// then.
func (r *WorkloadMonitorReconciler) watchKind(ctx context.Context, w *kindWatch, gvk schema.GroupVersionKind, mapper meta.RESTMapper, c sourceWatcher, informers cache.Cache, interval time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-r.reconciledCh():
	}
	logger := log.FromContext(ctx).WithValues("kind", gvk.Kind)
	// The condition never returns an error, so the poll ends only when the
	// watch is added or the manager stops.
	_ = wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		done, err := r.tryStartKindWatch(ctx, w, gvk, mapper, c, informers, kindWatchSyncTimeout)
		if err != nil {
			logger.Error(err, "Unable to start the watch, retrying")
		}
		return done, nil
	})
}

// watchOptionalKinds runs watchKind for DataVolumes and for every kind in
// operatorKinds until each watch is added or the manager stops.
func (r *WorkloadMonitorReconciler) watchOptionalKinds(ctx context.Context, mapper meta.RESTMapper, c sourceWatcher, informers cache.Cache, interval time.Duration) {
	var wg sync.WaitGroup
	watch := func(w *kindWatch, gvk schema.GroupVersionKind) {
		wg.Go(func() {
			r.watchKind(ctx, w, gvk, mapper, c, informers, interval)
		})
	}
	watch(&r.dataVolumes, dataVolumeGVK)
	for i := range operatorKinds {
		watch(&r.operatorResources[i], operatorKinds[i].gvk)
	}
	wg.Wait()
}
