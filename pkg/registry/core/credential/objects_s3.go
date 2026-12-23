// SPDX-License-Identifier: Apache-2.0

package credential

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// objectAccess is everything needed to act on one bucket in its object
// store: where it is, what it is called there, and the key pair to sign
// with. It never leaves the apiserver.
type objectAccess struct {
	endpoint        string
	bucketName      string
	region          string
	accessKeyID     string
	secretAccessKey string
}

// objectEntry is one object of a listing.
type objectEntry struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
}

// objectPage is one page of a delimited listing.
type objectPage struct {
	Folders  []string
	Objects  []objectEntry
	Continue string
}

// objectStore is the part of S3 the objects subresource uses.
type objectStore interface {
	// List returns the objects and the common prefixes directly under
	// prefix, at most limit of them, starting at the continuation token.
	List(ctx context.Context, prefix, token string, limit int) (*objectPage, error)
	// Delete removes one object. Removing a missing object succeeds.
	Delete(ctx context.Context, key string) error
	// PresignGet signs a download of key that the browser saves under
	// the key's base name. It makes no request to the store.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// PresignPut signs an upload to key. It makes no request to the store.
	PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// defaultRegion is what S3-compatible stores that have no regions accept
// in a signature.
const defaultRegion = "us-east-1"

// s3Store talks to an S3-compatible store with one bucket user's keys.
type s3Store struct {
	core   *minio.Core
	bucket string
}

// newS3Store returns the store of one bucket. transport is shared by all
// buckets so that connections are reused.
func newS3Store(access objectAccess, transport http.RoundTripper) (objectStore, error) {
	host, secure, err := splitEndpoint(access.endpoint)
	if err != nil {
		return nil, err
	}

	region := access.region
	if region == "" {
		region = defaultRegion
	}

	// A set region keeps minio-go from asking the store for the bucket's
	// location, so presigning stays offline.
	core, err := minio.NewCore(host, &minio.Options{
		Creds:        credentials.NewStaticV4(access.accessKeyID, access.secretAccessKey, ""),
		Secure:       secure,
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    transport,
		MaxRetries:   1,
	})
	if err != nil {
		return nil, fmt.Errorf("building the S3 client: %w", err)
	}

	return &s3Store{core: core, bucket: access.bucketName}, nil
}

// splitEndpoint returns the host[:port] of an S3 endpoint and whether it
// is served over TLS. An endpoint without a scheme is taken as HTTPS; a
// path, a query or credentials in it are refused, because signatures are
// computed for the host alone.
func splitEndpoint(endpoint string) (string, bool, error) {
	raw := endpoint
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", false, errors.New("the bucket endpoint is not a URL")
	}

	if u.Scheme != "https" && u.Scheme != "http" {
		return "", false, errors.New("the bucket endpoint is neither http nor https")
	}

	if u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Trim(u.Path, "/") != "" {
		return "", false, errors.New("the bucket endpoint must be a bare host")
	}

	return u.Host, u.Scheme == "https", nil
}

func (s *s3Store) List(ctx context.Context, prefix, token string, limit int) (*objectPage, error) {
	// ListObjectsV2 of minio.Core takes no context; the transport's
	// timeouts bound it, and ctx is checked before the call.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	res, err := s.core.ListObjectsV2(s.bucket, prefix, "", token, "/", limit)
	if err != nil {
		return nil, err
	}

	page := &objectPage{}

	for _, p := range res.CommonPrefixes {
		page.Folders = append(page.Folders, p.Prefix)
	}

	for i := range res.Contents {
		o := &res.Contents[i]
		// The zero-byte marker some clients create for a "folder" is the
		// folder itself, not an object in it. A prefix that does not end
		// in the delimiter names objects, and one equal to it is listed.
		if o.Key == prefix && strings.HasSuffix(prefix, "/") {
			continue
		}

		page.Objects = append(page.Objects, objectEntry{
			Key: o.Key, Size: o.Size, LastModified: o.LastModified, ETag: strings.Trim(o.ETag, `"`),
		})
	}

	if res.IsTruncated {
		page.Continue = res.NextContinuationToken
	}

	return page, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	return s.core.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

func (s *s3Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	params := url.Values{}
	params.Set("response-content-disposition", attachment(path.Base(key)))

	u, err := s.core.PresignedGetObject(ctx, s.bucket, key, ttl, params)
	if err != nil {
		return "", err
	}

	return u.String(), nil
}

func (s *s3Store) PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error) {
	u, err := s.core.PresignedPutObject(ctx, s.bucket, key, ttl)
	if err != nil {
		return "", err
	}

	return u.String(), nil
}

// attachment is a Content-Disposition that makes the browser save the
// response under name. The name goes in the RFC 5987 form alone: every
// current browser reads it, and a quoted fallback would need its own
// escaping of quotes and non-ASCII.
func attachment(name string) string {
	return "attachment; filename*=UTF-8''" + url.PathEscape(name)
}
