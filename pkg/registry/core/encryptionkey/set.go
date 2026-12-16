// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/dryrun"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

var (
	_ rest.NamedCreater             = &SetREST{}
	_ rest.Scoper                   = &SetREST{}
	_ rest.GroupVersionKindProvider = &SetREST{}
)

// SetREST is the set subresource of an EncryptionKey. It takes an
// EncryptionKeyRequest and makes its passphrase or raw key the one the
// tenant's KEK is wrapped with.
//
// Every set derives a wrap key from the passphrase or raw key, and only the
// wrap key is stored. The first set generates the KEK and creates the key's
// Secret. A later one reads the Secret and derives again with the salt and
// method stored there: the same wrap key means the same secret was set
// again, and nothing changes. Otherwise it unwraps the KEK with the stored
// wrap key and wraps it again under one derived from the new secret and a
// fresh salt, in one JSON patch conditional on the version read. The KEK
// never changes, so volumes, snapshots and ciphertext backups keep opening
// and no header is touched. Nothing secret is returned.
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

// wrappingSecret reads the one wrapping secret a request carries.
func (r *REST) wrappingSecret(spec corev1alpha1.EncryptionKeyRequestSpec) (encryptionkey.Secret, error) {
	given := 0
	for _, set := range []bool{spec.Passphrase != "", spec.RawKey != "", spec.KMSRef != nil} {
		if set {
			given++
		}
	}
	gk := schema.GroupKind{Group: r.gvr.Group, Kind: "EncryptionKeyRequest"}
	if spec.KMSRef != nil {
		err := apierrors.NewInvalid(gk, encryptionkey.Name, field.ErrorList{
			field.Invalid(field.NewPath("spec", "kmsRef"), spec.KMSRef.Name, "keys held in a key management service are not implemented yet; set passphrase or rawKey"),
		})
		err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{
			Type: metav1.CauseType(corev1alpha1.EncryptionKeyReasonKmsNotImplemented), Field: "spec.kmsRef",
			Message: "spec.kmsRef is reserved and not implemented",
		})
		return encryptionkey.Secret{}, err
	}
	if given != 1 {
		return encryptionkey.Secret{}, r.invalidKeyMaterial("spec", "set exactly one of spec.passphrase and spec.rawKey")
	}
	if spec.RawKey != "" {
		if _, err := encryptionkey.DecodeRawKey(spec.RawKey); err != nil {
			return encryptionkey.Secret{}, r.invalidKeyMaterial("spec.rawKey", "spec.rawKey: "+err.Error())
		}
		return encryptionkey.Secret{Wrap: encryptionkey.WrapRawKey, Value: []byte(spec.RawKey)}, nil
	}
	if err := encryptionkey.ValidatePassphrase([]byte(spec.Passphrase)); err != nil {
		return encryptionkey.Secret{}, r.invalidKeyMaterial("spec.passphrase", "spec.passphrase: "+err.Error())
	}
	return encryptionkey.Secret{Wrap: encryptionkey.WrapPassphrase, Value: []byte(spec.Passphrase)}, nil
}

// invalidKeyMaterial is a 400 for a passphrase or raw key the API does not
// take. It never echoes the value.
func (r *REST) invalidKeyMaterial(path, message string) error {
	err := r.refuse(http.StatusBadRequest, metav1.StatusReasonBadRequest, corev1alpha1.EncryptionKeyReasonKeyMaterialInvalid, message)
	var status *apierrors.StatusError
	if errors.As(err, &status) {
		status.ErrStatus.Details.Causes[0].Field = path
	}
	return err
}

// Create sets the passphrase or raw key of the named key.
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
		return nil, r.refuse(http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed,
			corev1alpha1.EncryptionKeyReasonNoTenantKeyDriver, unavailableMessage)
	}
	if name != encryptionkey.Name {
		return nil, r.refuse(http.StatusBadRequest, metav1.StatusReasonBadRequest, corev1alpha1.EncryptionKeyReasonNameNotDefault,
			fmt.Sprintf("a tenant has one encryption key, named %q", encryptionkey.Name))
	}
	if createValidation != nil {
		if err := createValidation(ctx, req); err != nil {
			return nil, err
		}
	}
	secret, err := r.wrappingSecret(req.Spec)
	if err != nil {
		return nil, err
	}

	l, err := r.settled(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	if l.foreign {
		return nil, r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonUnmanagedSecret, fmt.Sprintf(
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
		return nil, r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonPreconditionFailed,
			fmt.Sprintf("encryption key %s changed since resourceVersion %s", name, precondition))
	}
	now := r.now().UTC().Truncate(time.Second)
	dryRun := options != nil && dryrun.IsDryRun(options.DryRun)

	if l.record == nil {
		return r.create(ctx, ns, secret, now, user.GetName(), dryRun)
	}
	m := l.record
	switch encryptionkey.StateOf(m.Name, m.Annotations) {
	case encryptionkey.Disabled:
		return nil, r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonKeyLocked,
			fmt.Sprintf("encryption key %s is locked; unlock it before setting a new passphrase or raw key", name))
	case encryptionkey.PendingDeletion:
		return nil, r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonKeyPendingDeletion,
			fmt.Sprintf("encryption key %s is scheduled for deletion; unlock it to cancel the deletion before setting a new passphrase or raw key", name))
	}
	return r.rewrap(ctx, m, secret, now, user.GetName(), dryRun)
}

func answerFor(kekID string, at time.Time) *corev1alpha1.EncryptionKeyRequest {
	return &corev1alpha1.EncryptionKeyRequest{
		TypeMeta: metav1.TypeMeta{APIVersion: corev1alpha1.SchemeGroupVersion.String(), Kind: "EncryptionKeyRequest"},
		Status:   corev1alpha1.EncryptionKeyRequestStatus{KEKID: kekID, SetAt: metav1.NewTime(at)},
	}
}

// derive derives a wrap key, one Argon2id with 64 MiB for a passphrase,
// holding one of the registry's slots so concurrent sets cannot exhaust the
// API server's memory.
func (r *REST) derive(ctx context.Context, s encryptionkey.Secret, salt string) ([]byte, error) {
	if err := r.acquire(ctx); err != nil {
		return nil, err
	}
	defer r.release()
	return r.deriveFn(s, salt)
}

// seal wraps kek under a wrap key derived from s and a fresh salt.
func (r *REST) seal(ctx context.Context, kek []byte, kekID string, s encryptionkey.Secret) (encryptionkey.Wrapping, error) {
	salt, err := r.newSalt()
	if err != nil {
		return encryptionkey.Wrapping{}, apierrors.NewInternalError(err)
	}
	key, err := r.derive(ctx, s, salt)
	if err != nil {
		return encryptionkey.Wrapping{}, err
	}
	w, err := encryptionkey.Seal(kek, kekID, s.Wrap, salt, key)
	if err != nil {
		return encryptionkey.Wrapping{}, apierrors.NewInternalError(err)
	}
	return w, nil
}

func (r *REST) acquire(ctx context.Context) error {
	select {
	case r.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return apierrors.NewTimeoutError("too many encryption keys are being set at once; retry", 1)
	}
}

func (r *REST) release() { <-r.slots }

// create writes the key's Secret on the first set, with a fresh KEK.
func (r *REST) create(ctx context.Context, namespace string, secret encryptionkey.Secret, at time.Time, by string, dryRun bool) (runtime.Object, error) {
	kekID, err := r.newKEKID()
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	answer := answerFor(kekID, at)
	if dryRun {
		return answer, nil
	}
	kek, err := r.newKEK()
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	w, err := r.seal(ctx, kek, kekID, secret)
	clear(kek)
	if err != nil {
		return nil, err
	}
	ann := map[string]string{
		encryptionkey.KEKIDAnnotation: kekID,
		encryptionkey.WrapAnnotation:  secret.Wrap,
		encryptionkey.SetAtAnnotation: at.Format(time.RFC3339),
		encryptionkey.SetByAnnotation: by,
	}
	if secret.Wrap == encryptionkey.WrapPassphrase {
		ann[encryptionkey.WrapParamsAnnotation] = encryptionkey.WrapParams()
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        encryptionkey.SecretName,
			Namespace:   namespace,
			Labels:      encryptionkey.Labels(),
			Annotations: ann,
		},
		Type: encryptionkey.SecretType,
		Data: w.Data(),
	}
	if err := r.c.Create(ctx, sec); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, apierrors.NewConflict(r.gvr.GroupResource(), encryptionkey.Name, fmt.Errorf("encryption key %s is being set by another request; retry", encryptionkey.Name))
		}
		return nil, err
	}
	return answer, nil
}

// rewrap wraps the KEK of the enabled key with a new passphrase or raw key,
// or leaves it be when the one set is the one it is wrapped with.
func (r *REST) rewrap(ctx context.Context, m *metav1.PartialObjectMetadata, secret encryptionkey.Secret, at time.Time, by string, dryRun bool) (runtime.Object, error) {
	kekID := m.Annotations[encryptionkey.KEKIDAnnotation]
	answer := answerFor(kekID, at)
	if dryRun {
		return answer, nil
	}
	sec := &corev1.Secret{}
	if err := r.c.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: m.Name}, sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	if sec.UID != m.UID || sec.ResourceVersion != m.ResourceVersion {
		return nil, r.inFlight()
	}
	if kekID == "" || string(sec.Data[encryptionkey.KEKIDKey]) != kekID {
		return nil, apierrors.NewInternalError(fmt.Errorf(
			"Secret %s does not name its KEK consistently; a platform administrator has to repair it", encryptionkey.SecretName))
	}
	if string(sec.Data[encryptionkey.WrapMethodKey]) == secret.Wrap {
		again, err := r.derive(ctx, secret, string(sec.Data[encryptionkey.SaltKey]))
		if err != nil {
			if errors.Is(err, context.Canceled) || apierrors.IsTimeout(err) {
				return nil, err
			}
			return nil, apierrors.NewInternalError(fmt.Errorf(
				"Secret %s does not hold a usable salt (%v); a platform administrator has to repair it", encryptionkey.SecretName, err))
		}
		same := encryptionkey.Matches(sec.Data, secret.Wrap, again)
		clear(again)
		if same {
			if setAt, err := time.Parse(time.RFC3339, m.Annotations[encryptionkey.SetAtAnnotation]); err == nil {
				answer.Status.SetAt = metav1.NewTime(setAt)
			}
			return answer, nil
		}
	}
	kek, err := encryptionkey.Unwrap(sec.Data)
	if err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf(
			"the KEK in Secret %s does not unwrap (%v); a platform administrator has to repair it", encryptionkey.SecretName, err))
	}
	w, err := r.seal(ctx, kek, kekID, secret)
	clear(kek)
	if err != nil {
		return nil, err
	}
	patch, err := rewrapPatch(sec, w, at, by)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	target := secretMeta()
	target.Namespace, target.Name = m.Namespace, m.Name
	if err := r.c.Patch(ctx, target, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) || apierrors.IsInvalid(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	return answer, nil
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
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

// rewrapPatch is the JSON patch that puts the wrapping w in place of the
// one sec holds. Its first operation sets the resourceVersion sec was read
// at, which makes the whole patch conditional on it, so a concurrent set
// cannot leave a KEK wrapped under a wrap key that is not beside it.
func rewrapPatch(sec *corev1.Secret, w encryptionkey.Wrapping, at time.Time, by string) ([]byte, error) {
	b64 := func(v []byte) string { return base64.StdEncoding.EncodeToString(v) }
	ops := []jsonPatchOp{{Op: "replace", Path: pointer("metadata", "resourceVersion"), Value: sec.ResourceVersion}}
	data := w.Data()
	for _, k := range slices.Sorted(maps.Keys(sec.Data)) {
		if _, kept := data[k]; !kept {
			ops = append(ops, jsonPatchOp{Op: "remove", Path: pointer("data", k)})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(data)) {
		ops = append(ops, jsonPatchOp{Op: "add", Path: pointer("data", k), Value: b64(data[k])})
	}
	ann := func(k, v string) jsonPatchOp {
		return jsonPatchOp{Op: "add", Path: pointer("metadata", "annotations", k), Value: v}
	}
	labels := encryptionkey.Labels()
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		ops = append(ops, jsonPatchOp{Op: "add", Path: pointer("metadata", "labels", k), Value: labels[k]})
	}
	ops = append(ops,
		ann(encryptionkey.WrapAnnotation, w.Wrap),
		ann(encryptionkey.SetAtAnnotation, at.Format(time.RFC3339)),
		ann(encryptionkey.SetByAnnotation, by),
	)
	_, hasParams := sec.Annotations[encryptionkey.WrapParamsAnnotation]
	switch {
	case w.Wrap == encryptionkey.WrapPassphrase:
		ops = append(ops, ann(encryptionkey.WrapParamsAnnotation, encryptionkey.WrapParams()))
	case hasParams:
		ops = append(ops, jsonPatchOp{Op: "remove", Path: pointer("metadata", "annotations", encryptionkey.WrapParamsAnnotation)})
	}
	return json.Marshal(ops)
}
