// SPDX-License-Identifier: Apache-2.0

// Package keycontroller is the key controller of the cozystack-encryption
// package. For every namespace that holds the volume-encryption ConfigMap the
// tenant chart renders, it carries out what the ConfigMap asks of the
// namespace's volume encryption key and reports the result in the
// VolumeEncryptionKey named default.
//
// In the platform mode it
//
//   - creates the key Secret, a random KEK and an ID that carries the key
//     generation, when the first claim in a tenant-key class appears and the
//     namespace has no key, with a create, so two claims at once write it
//     once; never while a volume or snapshot records a key of the requested
//     generation or a later one, or one it did not mint;
//   - locks the key by moving its Secret to the name no StorageClass names:
//     it creates the target first and then deletes the source, so a crash
//     leaves both and the next pass finishes the move in the direction the
//     ConfigMap asks for; Active moves it back;
//   - destroys the key by moving it aside at once and deleting it a grace
//     period later, but never while a volume under it is open, since an
//     open volume still reads its data; Active before that cancels it.
//
// It refuses a mode change while a key exists, and in the external mode it
// never creates, moves, deletes or reads the key Secret. Without the
// ConfigMap it does nothing in a namespace.
//
// It does not know the storage backend: the drivers of
// pkg/encryptionkey/driver say which classes are tenant-key and count what
// is recorded under the keys. The key Secret's data is in the one form
// pkg/encryptionkey defines.
package keycontroller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	encryptionv1alpha1 "github.com/cozystack/cozystack/api/encryption/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const (
	// resync is how often a namespace is looked at again without an event.
	// Neither the key Secrets nor the backend's records are watched: the
	// controller may not list Secrets, and the records are the driver's.
	resync = 10 * time.Minute
	// openPoll is how often a due destroy looks for its volumes to close,
	// and how often the external mode looks for KMS failures.
	openPoll = time.Minute
)

// Reconciler looks after the key of one namespace per request.
type Reconciler struct {
	// Client reads, from the cache, the ConfigMap, claims, volumes, classes,
	// attachments and VolumeEncryptionKey, and writes the key Secrets and
	// VolumeEncryptionKey.
	Client client.Client
	// APIReader reads the two key Secrets by name, which the controller
	// may get but not list or watch, and Events, which are not cached.
	APIReader client.Reader
	Drivers   []driver.Driver
	// Grace is the time between a destroy and the deletion of the key.
	Grace time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// keys is what the namespace holds under the two key Secret names.
type keys struct {
	active, disabled *metav1.PartialObjectMetadata
}

func ours(m *metav1.PartialObjectMetadata) bool {
	return m != nil && encryptionkey.Ours(m.Labels)
}

// mode is the mode the existing key was created under, or "" without a key.
// A key Secret the controller did not write is someone else's.
func (k keys) mode() encryptionkey.Mode {
	switch {
	case ours(k.active) || ours(k.disabled):
		return encryptionkey.ModePlatform
	case k.active != nil || k.disabled != nil:
		return encryptionkey.ModeExternal
	}
	return ""
}

// outcome is what a pass found and did.
type outcome struct {
	reason  encryptionkey.Reason
	message string
	// kekID is the platform key's ID, while it exists.
	kekID string
	// deletionAt is the time a destroyed key is due.
	deletionAt *metav1.Time
	requeue    time.Duration
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ns := req.Namespace
	logger := log.FromContext(ctx).WithValues("namespace", ns)

	cm := &corev1.ConfigMap{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: encryptionkey.ConfigMapName}, cm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	settings, err := encryptionkey.SettingsFromConfigMap(cm.Data)
	if err != nil {
		// The tenant chart's schema keeps such a value out; doing nothing
		// on one is safer than guessing what was meant.
		logger.Error(err, "the volume-encryption ConfigMap holds a value the key controller does not know; nothing done")
		return ctrl.Result{}, nil
	}

	vk := &encryptionv1alpha1.VolumeEncryptionKey{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: encryptionkey.Name}, vk); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		vk = nil
	}
	var deletionAt *metav1.Time
	if vk != nil {
		deletionAt = vk.Status.DeletionAt
	}

	k, err := r.readKeys(ctx, ns)
	if err != nil {
		return ctrl.Result{}, err
	}
	usage, err := r.usage(ctx, ns)
	if err != nil {
		return ctrl.Result{}, err
	}
	classes, err := r.tenantKeyClasses(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	open, err := r.openVolumes(ctx, ns, classes)
	if err != nil {
		return ctrl.Result{}, err
	}

	var out outcome
	if settings.Mode == encryptionkey.ModeExternal {
		out, err = r.external(ctx, ns, settings, k)
	} else {
		out, err = r.platform(ctx, ns, settings, k, usage, classes, open, deletionAt)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	status := encryptionv1alpha1.VolumeEncryptionKeyStatus{
		Mode:        string(settings.Mode),
		KEKID:       out.kekID,
		Volumes:     usage.Volumes,
		Snapshots:   usage.Snapshots,
		OpenVolumes: open,
		DeletionAt:  out.deletionAt,
	}
	if g, ok := encryptionkey.GenerationOf(out.kekID); ok {
		status.KeyGeneration = g
	}
	if err := r.writeStatus(ctx, ns, vk, status, out); err != nil {
		return ctrl.Result{}, err
	}
	requeue := resync
	if out.requeue > 0 && out.requeue < requeue {
		requeue = out.requeue
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// platform carries out the state in the platform mode.
func (r *Reconciler) platform(ctx context.Context, ns string, s encryptionkey.Settings, k keys,
	u driver.Usage, classes map[string]bool, open []string, deletionAt *metav1.Time) (outcome, error) {
	switch k.mode() {
	case encryptionkey.ModeExternal:
		return outcome{reason: encryptionkey.ReasonModeChangeBlocked,
			message: "the namespace holds a key Secret the key controller did not write; set mode external, or remove that Secret while no volume records its key"}, nil
	case "":
		if n := foreign(u); n > 0 {
			return outcome{reason: encryptionkey.ReasonModeChangeBlocked, message: fmt.Sprintf(
				"%d volumes and snapshots record a kek-id the key controller did not mint, from an external key; set mode external, or delete them", n)}, nil
		}
	}

	switch s.State {
	case encryptionkey.Active:
		return r.activate(ctx, ns, s, k, u, classes)
	case encryptionkey.Locked:
		if ours(k.active) {
			if err := r.move(ctx, ns, encryptionkey.SecretName, encryptionkey.DisabledSecretName); err != nil {
				return outcome{}, err
			}
		}
		out := outcome{reason: encryptionkey.ReasonKeyLocked, message: "the key Secret is moved aside; no volume opens until state is Active"}
		if k.mode() == "" {
			out.message = "no key exists, and none is created while the state is Locked"
		}
		out.kekID, _ = r.kekID(ctx, ns, encryptionkey.DisabledSecretName)
		return out, nil
	default:
		return r.destroy(ctx, ns, k, open, deletionAt)
	}
}

func (r *Reconciler) activate(ctx context.Context, ns string, s encryptionkey.Settings, k keys,
	u driver.Usage, classes map[string]bool) (outcome, error) {
	active := outcome{reason: encryptionkey.ReasonKeyActive, message: "the platform key is in place"}
	switch {
	case ours(k.disabled):
		// Also after a crash in the middle of a move, which leaves both
		// names: the move is finished towards the one asked for.
		if err := r.move(ctx, ns, encryptionkey.DisabledSecretName, encryptionkey.SecretName); err != nil {
			return outcome{}, err
		}
	case ours(k.active):
	default:
		// No key: the generation table of the proposal.
		if n, newest := recorded(u); n > 0 && s.KeyGeneration <= newest {
			return outcome{reason: encryptionkey.ReasonNewKeyBlocked, message: fmt.Sprintf(
				"no key, and %d volumes and snapshots record a key of generation %d; a new key needs keyGeneration above %d",
				n, newest, newest)}, nil
		}
		if u.Unrecorded > 0 {
			return outcome{reason: encryptionkey.ReasonNewKeyBlocked, message: fmt.Sprintf(
				"no key, and %d volumes and snapshots may hold data under a key they record no ID of, such as restored ciphertext; no key is created while they exist",
				u.Unrecorded)}, nil
		}
		claimed, err := r.hasTenantKeyClaim(ctx, ns, classes)
		if err != nil {
			return outcome{}, err
		}
		if !claimed {
			return outcome{reason: encryptionkey.ReasonKeyMissing, message: "no claim in a tenant-key class yet; the key is created with the first one"}, nil
		}
		secret, err := encryptionkey.NewSecret(ns, s.KeyGeneration)
		if err != nil {
			return outcome{}, err
		}
		if err := r.Client.Create(ctx, secret); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Written since this pass read it; the next pass reads it.
				return outcome{}, fmt.Errorf("the key Secret appeared while it was created: %w", err)
			}
			return outcome{}, err
		}
		log.FromContext(ctx).Info("created the volume encryption key", "namespace", ns, "kekID", string(secret.Data[encryptionkey.KEKIDKey]))
		active.kekID = string(secret.Data[encryptionkey.KEKIDKey])
		return active, nil
	}
	id, err := r.kekID(ctx, ns, encryptionkey.SecretName)
	if err != nil {
		return outcome{}, err
	}
	active.kekID = id
	return active, nil
}

func (r *Reconciler) destroy(ctx context.Context, ns string, k keys, open []string, deletionAt *metav1.Time) (outcome, error) {
	if !ours(k.active) && !ours(k.disabled) {
		return outcome{reason: encryptionkey.ReasonKeyDestroyed, message: "the key Secret is deleted; nothing under the key opens again"}, nil
	}
	if ours(k.active) {
		if err := r.move(ctx, ns, encryptionkey.SecretName, encryptionkey.DisabledSecretName); err != nil {
			return outcome{}, err
		}
	}
	id, err := r.kekID(ctx, ns, encryptionkey.DisabledSecretName)
	if err != nil {
		return outcome{}, err
	}
	now := r.now()
	if deletionAt == nil {
		// Also when VolumeEncryptionKey was lost: the grace starts again rather
		// than a key going early.
		deletionAt = &metav1.Time{Time: now.Add(r.Grace).Truncate(time.Second)}
	}
	if now.Before(deletionAt.Time) {
		return outcome{reason: encryptionkey.ReasonDestroyPending, kekID: id, deletionAt: deletionAt, requeue: deletionAt.Sub(now) + time.Second,
			message: fmt.Sprintf("the key Secret is moved aside and is deleted at %s; state Active before then cancels it", deletionAt.UTC().Format(time.RFC3339))}, nil
	}
	if len(open) > 0 {
		return outcome{reason: encryptionkey.ReasonVolumesOpen, kekID: id, deletionAt: deletionAt, requeue: openPoll,
			message: fmt.Sprintf("the key is due, and is deleted once these claims are no longer attached: %s", strings.Join(open, ", "))}, nil
	}
	if err := r.deleteKey(ctx, ns, encryptionkey.DisabledSecretName); err != nil {
		return outcome{}, err
	}
	log.FromContext(ctx).Info("destroyed the volume encryption key", "namespace", ns, "kekID", id)
	return outcome{reason: encryptionkey.ReasonKeyDestroyed, message: "the key Secret is deleted; nothing under the key opens again"}, nil
}

// external reports the external mode, where the controller touches no
// Secret.
func (r *Reconciler) external(ctx context.Context, ns string, s encryptionkey.Settings, k keys) (outcome, error) {
	if k.mode() == encryptionkey.ModePlatform {
		return outcome{reason: encryptionkey.ReasonModeChangeBlocked, message: "a platform key exists; set mode platform, or destroy the key first"}, nil
	}
	if s.State != encryptionkey.Active {
		return outcome{reason: encryptionkey.ReasonStateNotSupported, message: fmt.Sprintf(
			"state %s is not supported in the external mode; revoke the key in its store or KMS", s.State)}, nil
	}
	if k.active == nil {
		return outcome{reason: encryptionkey.ReasonKeyMissing, requeue: openPoll,
			message: fmt.Sprintf("the external mode, and nobody has written %s yet; pods wait for it", encryptionkey.SecretName)}, nil
	}
	denied, err := r.kmsDenied(ctx, ns)
	if err != nil {
		return outcome{}, err
	}
	if denied != nil {
		return outcome{reason: encryptionkey.ReasonKmsAccessDenied, requeue: openPoll, message: fmt.Sprintf(
			"the node plugin reports the KMS refused the key for %s %s: %s", strings.ToLower(denied.InvolvedObject.Kind), denied.InvolvedObject.Name, denied.Message)}, nil
	}
	return outcome{reason: encryptionkey.ReasonExternal, requeue: openPoll, message: "the external mode; the key controller does not touch the key Secret"}, nil
}

// readKeys reads the metadata of both key Secrets, never their data.
func (r *Reconciler) readKeys(ctx context.Context, ns string) (keys, error) {
	var k keys
	for name, into := range map[string]**metav1.PartialObjectMetadata{
		encryptionkey.SecretName:         &k.active,
		encryptionkey.DisabledSecretName: &k.disabled,
	} {
		m := &metav1.PartialObjectMetadata{}
		m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, m); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return keys{}, err
		}
		*into = m
	}
	return k, nil
}

// kekID reads the KEK ID of a key Secret the controller wrote.
func (r *Reconciler) kekID(ctx context.Context, ns, name string) (string, error) {
	s := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if !encryptionkey.Ours(s.Labels) {
		return "", nil
	}
	return string(s.Data[encryptionkey.KEKIDKey]), nil
}

// move moves a key Secret the controller wrote from one name to the other:
// the target first, then the source, so the key exists under one name or
// both at every moment, never under none.
func (r *Reconciler) move(ctx context.Context, ns, from, to string) error {
	src := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: from}, src); err != nil {
		return err
	}
	if !encryptionkey.Ours(src.Labels) {
		return fmt.Errorf("%s/%s is not a key Secret the key controller wrote", ns, from)
	}
	dst := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: to, Namespace: ns, Labels: encryptionkey.Labels()},
		Type:       src.Type,
		Data:       src.Data,
	}
	if err := r.Client.Create(ctx, dst); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return r.dropCopy(ctx, ns, from, to)
}

// dropCopy deletes from once to holds the same key, which is how a move
// ends and how one cut short by a crash is finished.
func (r *Reconciler) dropCopy(ctx context.Context, ns, from, to string) error {
	src := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: from}, src); err != nil {
		return client.IgnoreNotFound(err)
	}
	dst := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: to}, dst); err != nil {
		return err
	}
	if !encryptionkey.Ours(src.Labels) || !encryptionkey.Ours(dst.Labels) ||
		string(src.Data[encryptionkey.KEKIDKey]) != string(dst.Data[encryptionkey.KEKIDKey]) ||
		string(src.Data[encryptionkey.KEKKey]) != string(dst.Data[encryptionkey.KEKKey]) {
		return fmt.Errorf("%s/%s and %s hold different keys; neither is deleted", ns, from, to)
	}
	uid, rv := src.UID, src.ResourceVersion
	if err := r.Client.Delete(ctx, src, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

func (r *Reconciler) deleteKey(ctx context.Context, ns, name string) error {
	s := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !encryptionkey.Ours(s.Labels) {
		return fmt.Errorf("%s/%s is not a key Secret the key controller wrote", ns, name)
	}
	uid, rv := s.UID, s.ResourceVersion
	return client.IgnoreNotFound(r.Client.Delete(ctx, s, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
}

// usage sums what every driver records under the namespace's keys.
func (r *Reconciler) usage(ctx context.Context, ns string) (driver.Usage, error) {
	total := driver.Usage{KEKIDs: map[string]int{}}
	var errs []error
	for _, d := range r.Drivers {
		u, err := d.Usage(ctx, ns)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name(), err))
			continue
		}
		total.Volumes += u.Volumes
		total.Snapshots += u.Snapshots
		total.Unrecorded += u.Unrecorded
		for id, n := range u.KEKIDs {
			total.KEKIDs[id] += n
		}
	}
	// Without every driver's records the generation guard cannot hold, so
	// nothing is decided on part of them.
	return total, errors.Join(errs...)
}

// recorded is how many volumes and snapshots record a key the controller
// minted, and the newest generation among them.
func recorded(u driver.Usage) (n, newest int) {
	for id, c := range u.KEKIDs {
		if g, ok := encryptionkey.GenerationOf(id); ok {
			n += c
			newest = max(newest, g)
		}
	}
	return n, newest
}

// foreign is how many volumes and snapshots record a key the controller did
// not mint.
func foreign(u driver.Usage) int {
	n := 0
	for id, c := range u.KEKIDs {
		if _, ok := encryptionkey.GenerationOf(id); !ok {
			n += c
		}
	}
	return n
}

// tenantKeyClasses names the StorageClasses labelled tenant-key that a
// driver claims. A labelled class no driver claims is not one: no driver
// would open its volumes under the key.
func (r *Reconciler) tenantKeyClasses(ctx context.Context) (map[string]bool, error) {
	list := &storagev1.StorageClassList{}
	if err := r.Client.List(ctx, list, client.MatchingLabels{encryptionkey.ModeLabel: encryptionkey.ModeTenantKey}); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for i := range list.Items {
		if driver.Claiming(r.Drivers, &list.Items[i]) != nil {
			out[list.Items[i].Name] = true
		}
	}
	return out, nil
}

func (r *Reconciler) hasTenantKeyClaim(ctx context.Context, ns string, classes map[string]bool) (bool, error) {
	if len(classes) == 0 {
		return false, nil
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := r.Client.List(ctx, pvcs, client.InNamespace(ns)); err != nil {
		return false, err
	}
	for i := range pvcs.Items {
		if c := pvcs.Items[i].Spec.StorageClassName; c != nil && classes[*c] && pvcs.Items[i].DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}

// openVolumes names the claims of namespace whose tenant-key volume is
// attached to a node, where it is open and stays open after a lock until its
// pod goes away.
func (r *Reconciler) openVolumes(ctx context.Context, ns string, classes map[string]bool) ([]string, error) {
	if len(classes) == 0 {
		return nil, nil
	}
	pvs := &corev1.PersistentVolumeList{}
	if err := r.Client.List(ctx, pvs); err != nil {
		return nil, err
	}
	claim := map[string]string{}
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace == ns && classes[pv.Spec.StorageClassName] {
			claim[pv.Name] = ref.Name
		}
	}
	if len(claim) == 0 {
		return nil, nil
	}
	vas := &storagev1.VolumeAttachmentList{}
	if err := r.Client.List(ctx, vas); err != nil {
		return nil, err
	}
	var open []string
	for i := range vas.Items {
		va := &vas.Items[i]
		if pv := va.Spec.Source.PersistentVolumeName; pv != nil && va.Status.Attached && claim[*pv] != "" {
			open = append(open, claim[*pv])
		}
	}
	slices.Sort(open)
	return slices.Compact(open), nil
}

// kmsDenied is the newest Event in namespace with which the node plugin
// reports the KMS refusing a key, or nil. Events expire after the API
// server's event TTL, so the condition clears once the plugin stops
// reporting it.
func (r *Reconciler) kmsDenied(ctx context.Context, ns string) (*corev1.Event, error) {
	events := &corev1.EventList{}
	if err := r.APIReader.List(ctx, events, client.InNamespace(ns),
		client.MatchingFields{"reason": string(encryptionkey.ReasonKmsAccessDenied)}); err != nil {
		return nil, err
	}
	var newest *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if newest == nil || eventTime(e).After(eventTime(newest)) {
			newest = e
		}
	}
	return newest, nil
}

func eventTime(e *corev1.Event) time.Time {
	for _, t := range []time.Time{e.EventTime.Time, e.LastTimestamp.Time, e.FirstTimestamp.Time, e.CreationTimestamp.Time} {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}
