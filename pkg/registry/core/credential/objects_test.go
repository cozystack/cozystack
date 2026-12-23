// SPDX-License-Identifier: Apache-2.0

package credential

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/pkg/credentials/account"
)

// testSecret is the secret key of every test account; no answer may
// carry it.
const testSecret = "s3cr3t-never-shown"

type fakeStore struct {
	page    *objectPage
	err     error
	listed  []string
	deleted []string
}

func (f *fakeStore) List(_ context.Context, prefix, token string, _ int) (*objectPage, error) {
	f.listed = append(f.listed, prefix+"|"+token)

	return f.page, f.err
}

func (f *fakeStore) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)

	return f.err
}

func (f *fakeStore) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://s3.example/get/" + key + "?X-Amz-Signature=abc", f.err
}

func (f *fakeStore) PresignPut(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://s3.example/put/" + key + "?X-Amz-Signature=abc", f.err
}

type objFixture struct {
	*fixture
	rest   *ObjectsREST
	store  *fakeStore
	opened []objectAccess
}

// bucketInfo is what the COSI sidecar writes for a granted BucketAccess.
func bucketInfo(t *testing.T, endpoint string) []byte {
	t.Helper()

	raw, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"name": "bc-1"},
		"spec": map[string]any{
			"bucketName": "bucket-1234",
			"secretS3":   map[string]any{"endpoint": endpoint, "region": "", "accessKeyID": "AKsidecar", "accessSecretKey": "sidecar"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

// bucketAccount adds an account of a bucket with keys issued: its
// template, its account Secret and the Secret of its BucketAccess.
func (f *objFixture) bucketAccount(t *testing.T, user string, readonly bool) string {
	t.Helper()

	name := release + "." + user
	class := "seaweedfs"

	if readonly {
		class += readOnlyClassSuffix
	}

	tmpl := template(name, user)
	tmpl.Spec.BucketAccess = &cozyv1alpha1.CredentialTemplateBucketAccess{
		Name: release + "-" + user, BucketClaimName: release, BucketAccessClassName: class,
	}

	for _, obj := range []client.Object{
		tmpl,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + account.SecretSuffix},
			Data:       map[string][]byte{account.AccessKeyIDKey: []byte("AK" + user), account.PasswordKey: []byte(testSecret)},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: release + "-" + user},
			Data:       map[string][]byte{bucketInfoKey: bucketInfo(t, "https://s3.example")},
		},
	} {
		if err := f.c.Create(f.ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	return name
}

func newObjFixture(t *testing.T) *objFixture {
	t.Helper()

	f := &objFixture{fixture: newFixture(t), store: &fakeStore{page: &objectPage{}}}
	f.rest = NewObjectsREST(f.r)
	f.rest.open = func(a objectAccess) (objectStore, error) {
		f.opened = append(f.opened, a)

		return f.store, nil
	}

	return f
}

type errResponder struct{ err error }

func (r *errResponder) Object(int, runtime.Object) {}
func (r *errResponder) Error(err error)            { r.err = err }

// call runs one request through Connect and returns the status code, the
// body and the API error the handler reported instead, if any.
func (f *objFixture) call(t *testing.T, name, method, query, body string) (int, string, error) {
	t.Helper()

	responder := &errResponder{}

	handler, err := f.rest.Connect(f.ctx, name, nil, responder)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(f.ctx, method, "/objects?"+query, strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), testSecret) {
		t.Fatalf("the answer carries the secret key: %s", rec.Body.String())
	}

	return rec.Code, rec.Body.String(), responder.err
}

func reasonOf(t *testing.T, err error) string {
	t.Helper()

	var status *apierrors.StatusError
	if !errors.As(err, &status) {
		t.Fatalf("not an API error: %v", err)
	}

	if strings.Contains(status.Error(), testSecret) {
		t.Fatalf("the error carries the secret key: %v", err)
	}

	if status.ErrStatus.Details == nil || len(status.ErrStatus.Details.Causes) == 0 {
		return ""
	}

	return string(status.ErrStatus.Details.Causes[0].Type)
}

func TestListReturnsFoldersAndObjectsWithoutKeys(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)
	f.store.page = &objectPage{
		Folders:  []string{"photos/2026/"},
		Objects:  []objectEntry{{Key: "photos/a.jpg", Size: 42, LastModified: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ETag: "e1"}},
		Continue: "next",
	}

	code, body, err := f.call(t, app, http.MethodGet, "prefix=photos/&continue=tok", "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("code %d, err %v", code, err)
	}

	var out ObjectList
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}

	if out.Kind != "BucketObjectList" || out.Prefix != "photos/" || out.Continue != "next" || !out.Writable {
		t.Fatalf("unexpected list: %+v", out)
	}

	if len(out.Folders) != 1 || out.Folders[0] != "photos/2026/" || len(out.Objects) != 1 || out.Objects[0].Size != 42 {
		t.Fatalf("unexpected entries: %+v", out)
	}

	if len(f.store.listed) != 1 || f.store.listed[0] != "photos/|tok" {
		t.Fatalf("store asked for %v", f.store.listed)
	}

	if strings.Contains(body, "AKapp") {
		t.Fatalf("the listing names the access key: %s", body)
	}
}

func TestEmptyListingHasArraysNotNulls(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	_, body, err := f.call(t, app, http.MethodGet, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(body, `"folders":[]`) || !strings.Contains(body, `"objects":[]`) {
		t.Fatalf("empty listing must carry empty arrays: %s", body)
	}
}

// Every request is signed with the keys of the account it names, taken
// from the account Secret, against the bucket its grant points at.
func TestRequestsAreSignedAsTheNamedAccount(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)
	auditor := f.bucketAccount(t, "auditor", true)

	if _, _, err := f.call(t, auditor, http.MethodGet, "", ""); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.call(t, app, http.MethodDelete, "key=a.txt", ""); err != nil {
		t.Fatal(err)
	}

	if len(f.opened) != 2 || f.opened[0].accessKeyID != "AKauditor" || f.opened[1].accessKeyID != "AKapp" {
		t.Fatalf("signed as %+v", f.opened)
	}

	if a := f.opened[1]; a.endpoint != "https://s3.example" || a.bucketName != "bucket-1234" || a.secretAccessKey != testSecret {
		t.Fatalf("unexpected access: %+v", a)
	}
}

func TestReadOnlyAccountListsButRefusesWrites(t *testing.T) {
	f := newObjFixture(t)
	auditor := f.bucketAccount(t, "auditor", true)

	_, body, err := f.call(t, auditor, http.MethodGet, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(body, `"writable":false`) {
		t.Fatalf("a read-only account must not be writable: %s", body)
	}

	for _, write := range []struct{ method, query, body string }{
		{http.MethodDelete, "key=a.txt", ""},
		{http.MethodPost, "", `{"key":"a.txt"}`},
	} {
		_, _, err := f.call(t, auditor, write.method, write.query, write.body)
		if !apierrors.IsConflict(err) || reasonOf(t, err) != ReasonReadOnlyAccount {
			t.Fatalf("%s: want a 409 %s, got %v", write.method, ReasonReadOnlyAccount, err)
		}
	}

	if len(f.store.deleted) != 0 {
		t.Fatalf("deleted %v as a read-only account", f.store.deleted)
	}
}

// An account whose keys were never issued, or were revoked, holds no
// account Secret keys and no Secret of a BucketAccess.
func TestAccountWithoutKeysIsNotBrowsable(t *testing.T) {
	for name, strip := range map[string]func(t *testing.T, f *objFixture){
		"no account secret": func(t *testing.T, f *objFixture) {
			t.Helper()
			f.remove(t, release+".app"+account.SecretSuffix)
		},
		"no bucket access secret": func(t *testing.T, f *objFixture) {
			t.Helper()
			f.remove(t, release+"-app")
		},
		"keyless account secret": func(t *testing.T, f *objFixture) {
			t.Helper()
			sec := f.secret(t, release+".app"+account.SecretSuffix)
			delete(sec.Data, account.PasswordKey)
			if err := f.c.Update(f.ctx, sec); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newObjFixture(t)
			app := f.bucketAccount(t, "app", false)
			strip(t, f)

			_, _, err := f.call(t, app, http.MethodGet, "", "")
			if !apierrors.IsConflict(err) || reasonOf(t, err) != ReasonKeysNotIssued {
				t.Fatalf("want a 409 %s, got %v", ReasonKeysNotIssued, err)
			}

			if len(f.opened) != 0 {
				t.Fatalf("opened the store as %+v", f.opened)
			}
		})
	}
}

// A BucketAccess of the account's name that another object owns issues
// keys that are not the account's.
func TestForeignBucketAccessIsNotUsed(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	tmpl := &cozyv1alpha1.CredentialTemplate{}
	if err := f.c.Get(f.ctx, client.ObjectKey{Namespace: ns, Name: app}, tmpl); err != nil {
		t.Fatal(err)
	}

	meta.SetStatusCondition(&tmpl.Status.Conditions, metav1.Condition{
		Type: cozyv1alpha1.CredentialTemplateBucketAccessConflict, Status: metav1.ConditionTrue, Reason: "ForeignBucketAccess",
	})

	if err := f.c.Status().Update(f.ctx, tmpl); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.call(t, app, http.MethodGet, "", ""); reasonOf(t, err) != ReasonKeysNotIssued || len(f.opened) != 0 {
		t.Fatalf("want %s and no store, got %v, %+v", ReasonKeysNotIssued, err, f.opened)
	}
}

// Only an account of a bucket has objects: a database password does not.
func TestCredentialOfAnotherKindIsRefused(t *testing.T) {
	f := newObjFixture(t)
	f.seeded(t, cred, "web")

	if _, _, err := f.call(t, cred, http.MethodGet, "", ""); !apierrors.IsBadRequest(err) {
		t.Fatalf("want a 400, got %v", err)
	}
}

// The subresource reads the cluster and never writes it.
func TestBrowsingWritesNothing(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	f.mu.Lock()
	f.writes = nil
	f.mu.Unlock()

	for _, req := range []struct{ method, query, body string }{
		{http.MethodGet, "", ""}, {http.MethodGet, "key=a.txt", ""},
		{http.MethodPost, "", `{"key":"a.txt"}`}, {http.MethodDelete, "key=a.txt", ""},
	} {
		if _, _, err := f.call(t, app, req.method, req.query, req.body); err != nil {
			t.Fatal(err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.writes) != 0 {
		t.Fatalf("writes = %v, want none", f.writes)
	}
}

func (f *objFixture) remove(t *testing.T, name string) {
	t.Helper()

	if err := f.c.Delete(f.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadAndUploadAnswerWithSignedLinks(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	code, body, err := f.call(t, app, http.MethodGet, "key="+url.QueryEscape("photos/a b.jpg"), "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("code %d, err %v", code, err)
	}

	var link ObjectURL
	if err := json.Unmarshal([]byte(body), &link); err != nil {
		t.Fatal(err)
	}

	if link.Kind != "BucketObjectURL" || link.Method != http.MethodGet || link.Key != "photos/a b.jpg" ||
		!strings.HasPrefix(link.URL, "https://s3.example/get/") ||
		!link.ExpiresAt.Time.Equal(time.Date(2026, 10, 2, 9, 19, 7, 0, time.UTC)) {
		t.Fatalf("unexpected download link: %+v", link)
	}

	code, body, err = f.call(t, app, http.MethodPost, "", `{"key":"photos/new.jpg"}`)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("code %d, err %v", code, err)
	}

	if err := json.Unmarshal([]byte(body), &link); err != nil {
		t.Fatal(err)
	}

	if link.Method != http.MethodPut || !strings.HasPrefix(link.URL, "https://s3.example/put/photos/new.jpg") {
		t.Fatalf("unexpected upload link: %+v", link)
	}
}

func TestDeleteRemovesTheObject(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	code, body, err := f.call(t, app, http.MethodDelete, "key=photos/a.jpg", "")
	if err != nil || code != http.StatusOK || !strings.Contains(body, `"status":"Success"`) {
		t.Fatalf("code %d, body %s, err %v", code, body, err)
	}

	if len(f.store.deleted) != 1 || f.store.deleted[0] != "photos/a.jpg" {
		t.Fatalf("deleted %v", f.store.deleted)
	}
}

func TestBadRequests(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)
	long := strings.Repeat("k", maxObjectKeyBytes+1)

	for name, c := range map[string]struct{ method, query, body string }{
		"download without a key": {http.MethodGet, "key=", ""},
		"delete without a key":   {http.MethodDelete, "", ""},
		"upload without a key":   {http.MethodPost, "", `{}`},
		"upload without JSON":    {http.MethodPost, "", `key=a`},
		"key too long":           {http.MethodGet, "key=" + long, ""},
		"prefix too long":        {http.MethodGet, "prefix=" + long, ""},
		"prefix not UTF-8":       {http.MethodGet, "prefix=%ff", ""},
		"limit zero":             {http.MethodGet, "limit=0", ""},
		"limit too large":        {http.MethodGet, "limit=1001", ""},
		"limit not a number":     {http.MethodGet, "limit=many", ""},
	} {
		if _, _, err := f.call(t, app, c.method, c.query, c.body); !apierrors.IsBadRequest(err) {
			t.Errorf("%s: want a 400, got %v", name, err)
		}
	}

	if len(f.opened) != 0 {
		t.Fatalf("a bad request reached the object store")
	}
}

func TestUnknownCredentialIsNotFound(t *testing.T) {
	f := newObjFixture(t)

	if _, _, err := f.call(t, release+".nobody", http.MethodGet, "", ""); !apierrors.IsNotFound(err) {
		t.Fatalf("want a 404, got %v", err)
	}
}

func TestStoreRefusalNamesTheS3Code(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)
	f.store.err = minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "node-7 says no"}

	_, _, err := f.call(t, app, http.MethodDelete, "key=locked.bin", "")
	if !apierrors.IsConflict(err) || reasonOf(t, err) != ReasonStorageRefused {
		t.Fatalf("want a 409 %s, got %v", ReasonStorageRefused, err)
	}

	if !strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "node-7") {
		t.Fatalf("the error must name the code and not the store's own text: %v", err)
	}
}

func TestStoreOutageIsAFixed503(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)

	for _, failure := range []error{
		errors.New("dial tcp 10.1.2.3:443: connect: connection refused"),
		minio.ErrorResponse{StatusCode: http.StatusBadGateway, Code: "BadGateway"},
		minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "<html>10.1.2.3</html>"},
	} {
		f.store.err = failure

		_, _, err := f.call(t, app, http.MethodGet, "", "")
		if !apierrors.IsServiceUnavailable(err) || strings.Contains(err.Error(), "10.1.2.3") {
			t.Fatalf("want a 503 without the cause, got %v", err)
		}
	}
}

func TestUnusableEndpointIsA503(t *testing.T) {
	f := newObjFixture(t)
	app := f.bucketAccount(t, "app", false)
	f.rest.open = func(a objectAccess) (objectStore, error) { return newS3Store(a, http.DefaultTransport) }

	sec := f.secret(t, release+"-app")
	sec.Data[bucketInfoKey] = bucketInfo(t, "ftp://s3.example")

	if err := f.c.Update(f.ctx, sec); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.call(t, app, http.MethodGet, "", ""); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("want a 503, got %v", err)
	}
}

func TestSplitEndpoint(t *testing.T) {
	for endpoint, want := range map[string]struct {
		host   string
		secure bool
		ok     bool
	}{
		"https://s3.example":        {"s3.example", true, true},
		"https://s3.example:8443/":  {"s3.example:8443", true, true},
		"http://10.0.0.1:8333":      {"10.0.0.1:8333", false, true},
		"s3.example":                {"s3.example", true, true},
		"https://s3.example/prefix": {"", false, false},
		"https://u:p@s3.example":    {"", false, false},
		"https://s3.example?x=1":    {"", false, false},
		"ftp://s3.example":          {"", false, false},
		"":                          {"", false, false},
	} {
		host, secure, err := splitEndpoint(endpoint)
		if (err == nil) != want.ok || host != want.host || secure != want.secure {
			t.Errorf("%q: got %q, %v, %v", endpoint, host, secure, err)
		}
	}
}

// Signing makes no request to the store, and the link carries the access
// key ID and a signature, never the secret key.
func TestPresignedLinksAreSignedOffline(t *testing.T) {
	store, err := newS3Store(objectAccess{
		endpoint: "https://s3.example", bucketName: "bucket-1234",
		accessKeyID: "AKapp", secretAccessKey: testSecret,
	}, failingTransport{t})
	if err != nil {
		t.Fatal(err)
	}

	get, err := store.PresignGet(context.Background(), "photos/отчёт 1.pdf", objectURLTTL)
	if err != nil {
		t.Fatal(err)
	}

	put, err := store.PresignPut(context.Background(), "photos/new.jpg", objectURLTTL)
	if err != nil {
		t.Fatal(err)
	}

	for _, link := range []string{get, put} {
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}

		q := u.Query()
		if u.Scheme != "https" || u.Host != "s3.example" || !strings.HasPrefix(u.Path, "/bucket-1234/photos/") ||
			q.Get("X-Amz-Expires") != "300" || q.Get("X-Amz-Signature") == "" ||
			!strings.HasPrefix(q.Get("X-Amz-Credential"), "AKapp/") || !strings.Contains(q.Get("X-Amz-Credential"), "/us-east-1/s3/") {
			t.Fatalf("unexpected link: %s", link)
		}

		if strings.Contains(link, testSecret) {
			t.Fatalf("the link carries the secret key: %s", link)
		}
	}

	u, _ := url.Parse(get)
	if got, want := u.Query().Get("response-content-disposition"), "attachment; filename*=UTF-8''%D0%BE%D1%82%D1%87%D1%91%D1%82%201.pdf"; got != want {
		t.Fatalf("content disposition %q, want %q", got, want)
	}
}

type failingTransport struct{ t *testing.T }

func (f failingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Errorf("unexpected request to the object store: %s %s", req.Method, req.URL)

	return nil, errors.New("no network in this test")
}

// The listing asks the store for one delimited page and leaves out the
// marker object of the listed "folder" itself.
func TestS3ListIsDelimitedAndSkipsTheFolderMarker(t *testing.T) {
	var asked url.Values

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bucket-1234/" || r.Header.Get("Authorization") == "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}

		asked = r.URL.Query()

		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket-1234</Name><Prefix>photos/</Prefix><Delimiter>/</Delimiter>
  <IsTruncated>true</IsTruncated><NextContinuationToken>tok2</NextContinuationToken>
  <Contents><Key>photos/</Key><Size>0</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"d41d"</ETag></Contents>
  <Contents><Key>photos/a.jpg</Key><Size>42</Size><LastModified>2026-01-01T10:00:00.000Z</LastModified><ETag>"e1"</ETag></Contents>
  <CommonPrefixes><Prefix>photos/2026/</Prefix></CommonPrefixes>
</ListBucketResult>`))
	}))
	defer server.Close()

	store, err := newS3Store(objectAccess{
		endpoint: server.URL, bucketName: "bucket-1234", accessKeyID: "AKapp", secretAccessKey: testSecret,
	}, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}

	page, err := store.List(context.Background(), "photos/", "tok1", 50)
	if err != nil {
		t.Fatal(err)
	}

	if asked.Get("list-type") != "2" || asked.Get("prefix") != "photos/" || asked.Get("delimiter") != "/" ||
		asked.Get("continuation-token") != "tok1" || asked.Get("max-keys") != "50" {
		t.Fatalf("unexpected listing query: %v", asked)
	}

	if len(page.Folders) != 1 || page.Folders[0] != "photos/2026/" || page.Continue != "tok2" ||
		len(page.Objects) != 1 || page.Objects[0].Key != "photos/a.jpg" || page.Objects[0].Size != 42 || page.Objects[0].ETag != "e1" {
		t.Fatalf("unexpected page: %+v", page)
	}
}

// A prefix is not only a folder: listing by an object's own key is how a
// client asks whether the object exists, and must return it.
func TestS3ListByAnObjectKeyReturnsTheObject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket-1234</Name><Prefix>photos/a.jpg</Prefix><Delimiter>/</Delimiter><IsTruncated>false</IsTruncated>
  <Contents><Key>photos/a.jpg</Key><Size>42</Size><LastModified>2026-01-01T10:00:00.000Z</LastModified><ETag>"e1"</ETag></Contents>
</ListBucketResult>`))
	}))
	defer server.Close()

	store, err := newS3Store(objectAccess{
		endpoint: server.URL, bucketName: "bucket-1234", accessKeyID: "AKapp", secretAccessKey: testSecret,
	}, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}

	page, err := store.List(context.Background(), "photos/a.jpg", "", 1)
	if err != nil {
		t.Fatal(err)
	}

	if len(page.Objects) != 1 || page.Objects[0].Key != "photos/a.jpg" {
		t.Fatalf("unexpected page: %+v", page)
	}
}
