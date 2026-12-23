// SPDX-License-Identifier: Apache-2.0

package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/klog/v2"
	cosiapi "sigs.k8s.io/container-object-storage-interface-api/apis"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/credentials/account"
)

const (
	// objectURLTTL is how long a signed download or upload link can be
	// started. The UI asks for a link right before it uses it, so the
	// window only has to cover that round trip.
	objectURLTTL = 5 * time.Minute

	// maxObjectKeyBytes is the S3 limit on a key.
	maxObjectKeyBytes = 1024

	// maxListLimit is the S3 limit on one listing page, and the default.
	maxListLimit = 1000

	// maxUploadRequestBytes bounds the body of an upload request, which
	// carries a key and nothing else.
	maxUploadRequestBytes = 16 << 10

	// storeTimeout bounds one call to the object store.
	storeTimeout = 20 * time.Second
)

// Reasons the subresource reports in status.details.causes[0].reason of a
// 409, for a client to tell them apart without reading the message.
const (
	// ReasonKeysNotIssued: the account holds no keys to act with; a mint
	// issues them.
	ReasonKeysNotIssued = "KeysNotIssued"
	// ReasonReadOnlyAccount: the account may read the bucket, not change it.
	ReasonReadOnlyAccount = "ReadOnlyAccount"
	// ReasonStorageRefused: the object store answered with an error of
	// its own; the message names its S3 error code.
	ReasonStorageRefused = "StorageRefused"
)

// ObjectList is the answer to a listing: the "folders" (common prefixes)
// and the objects directly under Prefix.
type ObjectList struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"apiVersion"`
	// Prefix is the listed prefix as requested.
	Prefix string `json:"prefix"`
	// Folders are the common prefixes under Prefix, each a full key
	// prefix ending in "/".
	Folders []string `json:"folders"`
	Objects []Object `json:"objects"`
	// Continue is the token of the next page, empty on the last one.
	Continue string `json:"continue,omitempty"`
	// Writable tells whether uploads and deletions can be served: the
	// account is not read-only.
	Writable bool `json:"writable"`
}

// Object is one object of a listing.
type Object struct {
	Key          string      `json:"key"`
	Size         int64       `json:"size"`
	LastModified metav1.Time `json:"lastModified"`
	ETag         string      `json:"etag,omitempty"` //nolint:tagliatelle // "etag" is one word, as in the HTTP header.
}

// ObjectURL is a signed link to download or upload one object straight
// from or to the object store.
type ObjectURL struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"apiVersion"`
	Key        string `json:"key"`
	// Method is the HTTP method the URL is signed for.
	Method    string      `json:"method"`
	URL       string      `json:"url"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// uploadRequest is the body of a POST.
type uploadRequest struct {
	Key string `json:"key"`
}

// ObjectsREST is the objects subresource of a Credential that stands for a
// bucket account, the bucket browser of the dashboard:
//
//	GET    ?prefix=&continue=&limit=  one page of a delimited listing
//	GET    ?key=                      a signed download link of one object
//	POST   {"key": ...}               a signed upload link for one object
//	DELETE ?key=                      removes one object
//
// The API server acts in the object store as the account, with the keys
// the COSI driver issued it; the keys are never returned. Object bodies
// do not pass through the API server: the browser exchanges them with the
// store over the signed links. Authorization on the subresource (get,
// create, delete) is enforced before Connect, and the store enforces the
// account's own policy: a read-only account cannot write whatever the
// caller's role.
type ObjectsREST struct {
	parent *REST
	open   func(objectAccess) (objectStore, error)
	now    func() time.Time
}

// NewObjectsREST returns the objects subresource of a credentials registry.
func NewObjectsREST(parent *REST) *ObjectsREST {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: storeTimeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
	}

	return &ObjectsREST{
		parent: parent,
		open:   func(a objectAccess) (objectStore, error) { return newS3Store(a, transport) },
		now:    func() time.Time { return parent.now() },
	}
}

var (
	_ rest.Connecter = &ObjectsREST{}
	_ rest.Storage   = &ObjectsREST{}
	_ rest.Scoper    = &ObjectsREST{}
)

// New returns an empty Credential, the kind the subresource belongs to.
func (r *ObjectsREST) New() runtime.Object { return &corev1alpha1.Credential{} }

// NamespaceScoped is true, as for the Credential itself.
func (r *ObjectsREST) NamespaceScoped() bool { return true }

// Destroy releases nothing.
func (r *ObjectsREST) Destroy() {}

// ConnectMethods advertises the verbs: GET is authorized as get, POST as
// create and DELETE as delete on credentials/objects.
func (r *ObjectsREST) ConnectMethods() []string {
	return []string{http.MethodGet, http.MethodPost, http.MethodDelete}
}

// NewConnectOptions returns nil: query parameters are read in the handler.
func (r *ObjectsREST) NewConnectOptions() (runtime.Object, bool, string) {
	return nil, false, ""
}

// Connect returns the handler of one request.
func (r *ObjectsREST) Connect(ctx context.Context, name string, _ runtime.Object, responder rest.Responder) (http.Handler, error) {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reqCtx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()

		stop := context.AfterFunc(req.Context(), cancel) //nolint:contextcheck // propagate client disconnect
		defer stop()

		code, out, err := r.serve(reqCtx, name, req)
		if err != nil {
			responder.Error(err)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		// A signed link is a capability: keep it out of any cache.
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)

		if err := json.NewEncoder(w).Encode(out); err != nil {
			klog.ErrorS(err, "objects response write failed", "credential", name)
		}
	}), nil
}

func (r *ObjectsREST) serve(ctx context.Context, name string, req *http.Request) (int, any, error) {
	query := req.URL.Query()

	switch req.Method {
	case http.MethodGet:
		if query.Has("key") {
			out, err := r.download(ctx, name, query.Get("key"))

			return http.StatusOK, out, err
		}

		limit, err := listLimit(query.Get("limit"))
		if err != nil {
			return 0, nil, err
		}

		out, err := r.list(ctx, name, query.Get("prefix"), query.Get("continue"), limit)

		return http.StatusOK, out, err
	case http.MethodPost:
		body := uploadRequest{}

		raw, err := io.ReadAll(io.LimitReader(req.Body, maxUploadRequestBytes+1))
		if err != nil || len(raw) > maxUploadRequestBytes || json.Unmarshal(raw, &body) != nil {
			return 0, nil, apierrors.NewBadRequest(`the body must be a JSON object {"key": "<object key>"}`)
		}

		out, err := r.upload(ctx, name, body.Key)

		return http.StatusCreated, out, err
	case http.MethodDelete:
		err := r.remove(ctx, name, query.Get("key"))

		return http.StatusOK, &metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusSuccess,
		}, err
	default:
		return 0, nil, apierrors.NewMethodNotSupported(schema.GroupResource{Group: corev1alpha1.GroupName, Resource: "credentials/objects"}, req.Method)
	}
}

func (r *ObjectsREST) list(ctx context.Context, name, prefix, token string, limit int) (*ObjectList, error) {
	if err := validateKey("prefix", prefix, true); err != nil {
		return nil, err
	}

	store, writable, err := r.storeFor(ctx, name, false)
	if err != nil {
		return nil, err
	}

	page, err := store.List(ctx, prefix, token, limit)
	if err != nil {
		return nil, storeError(name, "list", err)
	}

	out := &ObjectList{
		Kind: "BucketObjectList", APIVersion: objectsAPIVersion,
		Prefix: prefix, Folders: page.Folders, Objects: make([]Object, 0, len(page.Objects)),
		Continue: page.Continue, Writable: writable,
	}

	if out.Folders == nil {
		out.Folders = []string{}
	}

	for _, o := range page.Objects {
		out.Objects = append(out.Objects, Object{
			Key: o.Key, Size: o.Size, LastModified: metav1.NewTime(o.LastModified.UTC()), ETag: o.ETag,
		})
	}

	return out, nil
}

func (r *ObjectsREST) download(ctx context.Context, name, key string) (*ObjectURL, error) {
	if err := validateKey("key", key, false); err != nil {
		return nil, err
	}

	store, _, err := r.storeFor(ctx, name, false)
	if err != nil {
		return nil, err
	}

	signed, err := store.PresignGet(ctx, key, objectURLTTL)
	if err != nil {
		return nil, storeError(name, "sign a download", err)
	}

	return r.objectURL(key, http.MethodGet, signed), nil
}

func (r *ObjectsREST) upload(ctx context.Context, name, key string) (*ObjectURL, error) {
	if err := validateKey("key", key, false); err != nil {
		return nil, err
	}

	store, _, err := r.storeFor(ctx, name, true)
	if err != nil {
		return nil, err
	}

	signed, err := store.PresignPut(ctx, key, objectURLTTL)
	if err != nil {
		return nil, storeError(name, "sign an upload", err)
	}

	return r.objectURL(key, http.MethodPut, signed), nil
}

func (r *ObjectsREST) remove(ctx context.Context, name, key string) error {
	if err := validateKey("key", key, false); err != nil {
		return err
	}

	store, _, err := r.storeFor(ctx, name, true)
	if err != nil {
		return err
	}

	if err := store.Delete(ctx, key); err != nil {
		return storeError(name, "delete", err)
	}

	return nil
}

func (r *ObjectsREST) objectURL(key, method, signed string) *ObjectURL {
	return &ObjectURL{
		Kind: "BucketObjectURL", APIVersion: objectsAPIVersion,
		Key: key, Method: method, URL: signed,
		ExpiresAt: metav1.NewTime(r.now().Add(objectURLTTL).UTC().Truncate(time.Second)),
	}
}

// apiVersion is the group version the documents of the subresource name.
const objectsAPIVersion = corev1alpha1.GroupName + "/v1alpha1"

// storeFor opens the object store of the bucket the named Credential is
// an account of, with the account's keys. It also tells whether the
// account may write.
func (r *ObjectsREST) storeFor(ctx context.Context, name string, write bool) (objectStore, bool, error) {
	namespace, err := nsFrom(ctx)
	if err != nil {
		return nil, false, err
	}

	res, err := r.parent.resolve(ctx, r.parent.c, namespace, name)
	if err != nil {
		return nil, false, err
	}

	grant := res.tmpl.Spec.BucketAccess
	if grant == nil {
		return nil, false, apierrors.NewBadRequest(fmt.Sprintf("credential %s is not an account of a bucket", name))
	}

	notIssued := conflict(r.parent.gvr.GroupResource(), name, ReasonKeysNotIssued,
		"the account has no keys; mint the credential to issue them")

	// A BucketAccess of the account's name that is not the account's own
	// grants somebody else's access: its keys are not this account's.
	if meta.IsStatusConditionTrue(res.tmpl.Status.Conditions, cozyv1alpha1.CredentialTemplateBucketAccessConflict) {
		return nil, false, notIssued
	}

	readOnly := strings.HasSuffix(grant.BucketAccessClassName, readOnlyClassSuffix)
	if write && readOnly {
		return nil, false, conflict(r.parent.gvr.GroupResource(), name, ReasonReadOnlyAccount,
			"the account is read-only; use an account that is not to change the bucket")
	}

	access, err := r.access(ctx, res.tmpl)
	if err != nil {
		klog.ErrorS(err, "bucket account unreadable", "namespace", namespace, "credential", name)

		return nil, false, apierrors.NewServiceUnavailable(unavailableMessage)
	}

	if access == nil {
		return nil, false, notIssued
	}

	store, err := r.open(*access)
	if err != nil {
		klog.ErrorS(err, "bucket object store unusable", "namespace", namespace, "credential", name)

		return nil, false, apierrors.NewServiceUnavailable(unavailableMessage)
	}

	return store, !readOnly, nil
}

// bucketInfoKey is the data key of the Secret the COSI sidecar writes for
// a BucketAccess.
const bucketInfoKey = "BucketInfo"

// readOnlyClassSuffix ends the name of the BucketAccessClass the bucket
// chart gives a read-only user.
const readOnlyClassSuffix = "-readonly"

// access reads where the account's bucket is and the keys to sign with;
// nil while the account holds none. The keys come from the account Secret,
// where cozystack-controller stores those of the account's own grant, and
// the bucket's endpoint and name from the Secret the COSI sidecar wrote
// for that grant. Both are read uncached, so revoked keys stop being used
// at once.
func (r *ObjectsREST) access(ctx context.Context, tmpl *cozyv1alpha1.CredentialTemplate) (*objectAccess, error) {
	keys := &corev1.Secret{}

	err := r.parent.direct.Get(ctx, types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Name + account.SecretSuffix}, keys)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("get account secret: %w", err)
	}

	accessKeyID, secretKey := string(keys.Data[account.AccessKeyIDKey]), string(keys.Data[account.PasswordKey])
	if accessKeyID == "" || secretKey == "" {
		return nil, nil
	}

	issued := &corev1.Secret{}

	err = r.parent.direct.Get(ctx, types.NamespacedName{Namespace: tmpl.Namespace, Name: tmpl.Spec.BucketAccess.Name}, issued)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("get bucket access secret: %w", err)
	}

	info := cosiapi.BucketInfo{}
	if err := json.Unmarshal(issued.Data[bucketInfoKey], &info); err != nil {
		return nil, fmt.Errorf("decode %s of secret %s: %w", bucketInfoKey, issued.Name, err)
	}

	if info.Spec.S3 == nil || info.Spec.S3.Endpoint == "" || info.Spec.BucketName == "" {
		return nil, nil
	}

	return &objectAccess{
		endpoint: info.Spec.S3.Endpoint, bucketName: info.Spec.BucketName, region: info.Spec.S3.Region,
		accessKeyID: accessKeyID, secretAccessKey: secretKey,
	}, nil
}

func listLimit(raw string) (int, error) {
	if raw == "" {
		return maxListLimit, nil
	}

	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maxListLimit {
		return 0, apierrors.NewBadRequest(fmt.Sprintf("limit must be a number from 1 to %d", maxListLimit))
	}

	return limit, nil
}

// validateKey checks an object key or, with allowEmpty, a prefix.
func validateKey(what, key string, allowEmpty bool) error {
	switch {
	case key == "" && !allowEmpty:
		return apierrors.NewBadRequest(what + " is required")
	case len(key) > maxObjectKeyBytes:
		return apierrors.NewBadRequest(fmt.Sprintf("%s is longer than %d bytes", what, maxObjectKeyBytes))
	case !utf8.ValidString(key):
		return apierrors.NewBadRequest(what + " is not valid UTF-8")
	}

	return nil
}

// unavailableMessage is the fixed text of a 503: what failed names hosts
// and objects of the platform and goes to the log instead.
const unavailableMessage = "the bucket storage is unavailable"

// s3ErrorCode is the shape of an S3 error code; an answer that carries
// anything else is not repeated to the caller.
var s3ErrorCode = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

func conflict(resource schema.GroupResource, name, reason, message string) error {
	err := apierrors.NewConflict(resource, name, errors.New(message))
	err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: metav1.CauseType(reason), Message: message}}

	return err
}

// storeError turns a failure of the object store into an API error. An
// answer of the store itself becomes a 409 that names its S3 error code,
// which is a fixed vocabulary and tells the user what the store objects
// to (AccessDenied on a locked object, NoSuchBucket); anything else is a
// 503 with a fixed text.
func storeError(name, op string, err error) error {
	var refused minio.ErrorResponse
	if errors.As(err, &refused) && s3ErrorCode.MatchString(refused.Code) && refused.StatusCode >= 400 && refused.StatusCode < 500 {
		klog.InfoS("bucket object store refused a request", "credential", name, "op", op, "code", refused.Code)

		return conflict(schema.GroupResource{Group: corev1alpha1.GroupName, Resource: "credentials"}, name, ReasonStorageRefused, "the bucket storage refused to "+op+": "+refused.Code)
	}

	klog.ErrorS(err, "bucket object store request failed", "credential", name, "op", op)

	return apierrors.NewServiceUnavailable(unavailableMessage)
}
