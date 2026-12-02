// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/dryrun"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

var (
	_ rest.NamedCreater             = &SetREST{}
	_ rest.Scoper                   = &SetREST{}
	_ rest.GroupVersionKindProvider = &SetREST{}
)

// SetREST is the set subresource of an EncryptionKey. It takes an
// EncryptionKeyRequest and makes its passphrase the tenant's current key.
//
// The first set creates the key's Secret with a fresh random salt. A later
// one writes the new passphrase in place and moves the one it replaces under
// passphrase.<its key ID>, in one JSON patch conditional on the version of
// the Secret it read, so a volume whose header still holds only the earlier
// version keeps opening until the node plugin has replaced its keyslot. The
// salt never changes while the key exists. The Secret's data is never read:
// the patch moves the old value without the API seeing it.
type SetREST struct {
	parent *REST
}

// NewSetREST returns the set subresource storage of an encryption keys
// registry.
func NewSetREST(parent *REST) *SetREST { return &SetREST{parent: parent} }

func (*SetREST) New() runtime.Object   { return &corev1alpha1.EncryptionKeyRequest{} }
func (*SetREST) Destroy()              {}
func (*SetREST) NamespaceScoped() bool { return true }
func (s *SetREST) GroupVersionKind(schema.GroupVersion) schema.GroupVersionKind {
	return s.parent.gvr.GroupVersion().WithKind("EncryptionKeyRequest")
}

// Create sets the passphrase of the named key.
func (s *SetREST) Create(ctx context.Context, name string, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	r := s.parent
	req, ok := obj.(*corev1alpha1.EncryptionKeyRequest)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected EncryptionKeyRequest, got %T", obj))
	}
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}
	user, ok := request.UserFrom(ctx)
	if !ok {
		return nil, apierrors.NewUnauthorized("user missing in context")
	}
	if len(r.drivers) == 0 {
		return nil, &apierrors.StatusError{ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    http.StatusMethodNotAllowed,
			Reason:  metav1.StatusReasonMethodNotAllowed,
			Message: unavailableMessage,
		}}
	}
	if name != encryptionkey.Name {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("a tenant has one encryption key, named %q", encryptionkey.Name))
	}
	if createValidation != nil {
		if err := createValidation(ctx, req); err != nil {
			return nil, err
		}
	}
	passphrase := []byte(req.Spec.Passphrase)
	if err := encryptionkey.ValidatePassphrase(passphrase); err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	l, err := r.settled(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	if l.foreign {
		return nil, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
			"Secret %s exists and was not written by this API; a platform administrator has to remove it first", encryptionkey.SecretName))
	}
	var precondition, current string
	if req.Spec.Preconditions != nil {
		precondition = req.Spec.Preconditions.ResourceVersion
	}
	if l.record != nil {
		current = l.record.ResourceVersion
	}
	if precondition != "" && precondition != current {
		return nil, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf("encryption key %s changed since resourceVersion %s", name, precondition))
	}
	now := r.now().UTC().Truncate(time.Second)
	dryRun := options != nil && dryrun.IsDryRun(options.DryRun)

	if l.record == nil {
		return r.create(ctx, ns, passphrase, now, user.GetName(), dryRun)
	}
	m := l.record
	if state := encryptionkey.StateOf(m.Name, m.Annotations); state != encryptionkey.Enabled {
		return nil, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
			"encryption key %s is %s; unlock it before setting a new passphrase", name, state))
	}
	currentID := m.Annotations[encryptionkey.KeyIDAnnotation]
	if currentID == "" {
		return nil, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
			"Secret %s carries no %s annotation, so the passphrase it holds cannot be kept under its key ID; a platform administrator has to repair it", encryptionkey.SecretName, encryptionkey.KeyIDAnnotation))
	}
	verifiers := encryptionkey.ParseVerifiers(m.Annotations[encryptionkey.VerifiersAnnotation])
	verifierSalt := m.Annotations[encryptionkey.VerifierSaltAnnotation]
	var verifier, match string
	if verifierSalt != "" {
		if verifier, err = r.verifier(verifierSalt, passphrase); err != nil {
			return nil, apierrors.NewInternalError(err)
		}
		match = encryptionkey.MatchVerifier(verifiers, verifier)
	}
	answer := answerFor(currentID, now)
	if match == currentID {
		key := toKey(m)
		answer.Status.SetAt = key.Status.SetAt
		return answer, nil
	}

	retiredBefore := encryptionkey.ParseKeyIDs(m.Annotations[encryptionkey.RetiredKeyIDsAnnotation])
	reinstated := match != "" && slices.Contains(retiredBefore, match)
	newID := match
	if !reinstated {
		if newID, err = r.newKeyID(); err != nil {
			return nil, apierrors.NewInternalError(err)
		}
	}
	retired := append(slices.DeleteFunc(slices.Clone(retiredBefore), func(id string) bool { return id == newID }), currentID)
	if err := r.checkRotation(name, m, len(retired)); err != nil {
		return nil, err
	}
	answer.Status.KeyID = newID
	if dryRun {
		return answer, nil
	}
	if verifier != "" {
		verifiers[newID] = verifier
	}
	patch, err := rotation(rotationPatch{
		resourceVersion: m.ResourceVersion,
		currentID:       currentID,
		newID:           newID,
		reinstated:      reinstated,
		retired:         retired,
		verifiers:       encryptionkey.FormatVerifiers(verifiers, append([]string{newID}, retired...)),
		passphrase:      passphrase,
		at:              now,
		by:              user.GetName(),
	})
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	target := secretMeta()
	target.Namespace, target.Name = ns, encryptionkey.SecretName
	if err := r.c.Patch(ctx, target, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) || apierrors.IsInvalid(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	return answer, nil
}

func answerFor(keyID string, at time.Time) *corev1alpha1.EncryptionKeyRequest {
	return &corev1alpha1.EncryptionKeyRequest{
		TypeMeta: metav1.TypeMeta{APIVersion: corev1alpha1.SchemeGroupVersion.String(), Kind: "EncryptionKeyRequest"},
		Status:   corev1alpha1.EncryptionKeyRequestStatus{KeyID: keyID, SetAt: metav1.NewTime(at)},
	}
}

// create writes the key's Secret on the first set, with a fresh salt.
func (r *REST) create(ctx context.Context, namespace string, passphrase []byte, at time.Time, by string, dryRun bool) (runtime.Object, error) {
	keyID, err := r.newKeyID()
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	answer := answerFor(keyID, at)
	if dryRun {
		return answer, nil
	}
	salt, err := r.newSalt()
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	verifierSalt, err := encryptionkey.NewVerifierSalt()
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	verifier, err := r.verifier(verifierSalt, passphrase)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      encryptionkey.SecretName,
			Namespace: namespace,
			Labels:    map[string]string{encryptionkey.KeyLabel: "true"},
			Annotations: map[string]string{
				encryptionkey.KeyIDAnnotation:        keyID,
				encryptionkey.SetAtAnnotation:        at.Format(time.RFC3339),
				encryptionkey.SetByAnnotation:        by,
				encryptionkey.VerifierSaltAnnotation: verifierSalt,
				encryptionkey.VerifiersAnnotation:    encryptionkey.FormatVerifiers(map[string]string{keyID: verifier}, []string{keyID}),
			},
		},
		Type: encryptionkey.SecretType,
		Data: map[string][]byte{
			encryptionkey.PassphraseKey: passphrase,
			encryptionkey.SaltKey:       salt,
			encryptionkey.KeyIDKey:      []byte(keyID),
		},
	}
	if err := r.c.Create(ctx, sec); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, apierrors.NewConflict(r.gvr.GroupResource(), encryptionkey.Name, fmt.Errorf("encryption key %s is being set by another request; retry", encryptionkey.Name))
		}
		return nil, err
	}
	return answer, nil
}

// checkRotation refuses a new passphrase that a backend holding volumes
// under the key cannot take, or one that would keep more earlier versions
// than the most restrictive such backend holds. Until the controller has
// counted, every enabled driver is taken to hold volumes.
func (r *REST) checkRotation(name string, m *metav1.PartialObjectMetadata, retired int) error {
	counts, known := volumesByDriver(m)
	var holders []string
	if known {
		for d, n := range counts {
			if n > 0 {
				holders = append(holders, d)
			}
		}
	} else {
		for _, d := range r.drivers {
			holders = append(holders, d.Name())
		}
	}
	slices.Sort(holders)
	limit := encryptionkey.MaxRetiredKeys
	for _, h := range holders {
		d := driver.Lookup(r.drivers, h)
		if d == nil {
			if ds, err := driver.New([]string{h}, nil); err == nil && len(ds) == 1 {
				d = ds[0]
			}
		}
		if d == nil || !d.Capabilities().Rotation {
			volumes := "some"
			if known {
				volumes = fmt.Sprint(counts[h])
			}
			return apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
				"the key encrypts %s volumes on %s, which cannot change a passphrase; copy them to volumes under a new key or delete them first", volumes, h))
		}
		limit = min(limit, d.Capabilities().MaxRetired)
	}
	if retired > limit {
		return apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
			"encryption key %s still keeps %d earlier passphrases for volumes not yet re-keyed; set a new one once status.retiredKeyIDs has shrunk", name, retired-1))
	}
	return nil
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	From  string `json:"from,omitempty"`
	Value any    `json:"value,omitempty"`
}

func pointer(parts ...string) string {
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	var b strings.Builder
	for _, p := range parts {
		b.WriteString("/")
		b.WriteString(escape.Replace(p))
	}
	return b.String()
}

type rotationPatch struct {
	resourceVersion  string
	currentID, newID string
	reinstated       bool
	retired          []string
	verifiers        string
	passphrase       []byte
	at               time.Time
	by               string
}

// rotation is the JSON patch that makes the passphrase current and keeps the
// one it replaces under its key ID. Its first operation sets the
// resourceVersion the Secret was read at, which makes the whole patch
// conditional on it. A reinstated passphrase is an earlier one the Secret
// still keeps, whose entry the current one takes over.
func rotation(p rotationPatch) ([]byte, error) {
	ops := []jsonPatchOp{{Op: "replace", Path: pointer("metadata", "resourceVersion"), Value: p.resourceVersion}}
	if p.reinstated {
		ops = append(ops, jsonPatchOp{Op: "remove", Path: pointer("data", encryptionkey.RetiredKeyPrefix+p.newID)})
	}
	ann := func(k, v string) jsonPatchOp {
		return jsonPatchOp{Op: "add", Path: pointer("metadata", "annotations", k), Value: v}
	}
	ops = append(ops,
		jsonPatchOp{Op: "move", From: pointer("data", encryptionkey.PassphraseKey), Path: pointer("data", encryptionkey.RetiredKeyPrefix+p.currentID)},
		jsonPatchOp{Op: "add", Path: pointer("data", encryptionkey.PassphraseKey), Value: base64.StdEncoding.EncodeToString(p.passphrase)},
		jsonPatchOp{Op: "add", Path: pointer("data", encryptionkey.KeyIDKey), Value: base64.StdEncoding.EncodeToString([]byte(p.newID))},
		ann(encryptionkey.KeyIDAnnotation, p.newID),
		ann(encryptionkey.RetiredKeyIDsAnnotation, encryptionkey.FormatKeyIDs(p.retired)),
		ann(encryptionkey.SetAtAnnotation, p.at.Format(time.RFC3339)),
		ann(encryptionkey.SetByAnnotation, p.by),
	)
	if p.verifiers != "" {
		ops = append(ops, ann(encryptionkey.VerifiersAnnotation, p.verifiers))
	}
	return json.Marshal(ops)
}
