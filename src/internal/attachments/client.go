package attachments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"skein-api/internal/storage"
)

// ErrStorageDisabled is surfaced when an endpoint is called but
// S3 was not configured (S3_URL empty). REST handler maps this
// to 503 attachments_unavailable.
var ErrStorageDisabled = errors.New("attachments disabled: S3 not configured")

// PostPolicy describes the data the browser needs to upload to S3.
// Mirrors UploadURLResponse but lives here so the store can produce the
// shape without importing the wire-DTO package back into itself.
type PostPolicy struct {
	URL    string
	Fields map[string]string
}

// S3Access is the narrow interface the Store + cleanup goroutine
// require from S3. Letting them depend on the interface (rather than
// *storage.S3Client directly) keeps the package testable without
// spinning up a real S3 container.
type S3Access interface {
	// PresignedPostPolicy mints a multipart-POST policy with size +
	// content-type bindings. Returns the URL the browser POSTs to and
	// the form-data fields it must include.
	PresignedPostPolicy(ctx context.Context, key, contentType string, sizeBytes int64, ttl time.Duration) (PostPolicy, error)
	// PresignedGetURL mints a presigned GET URL the browser can open
	// directly. ttl bounds the lifetime; the URL is signed with the
	// API's credentials so the bucket can stay private.
	PresignedGetURL(ctx context.Context, key, downloadFilename string, ttl time.Duration) (string, error)
	// RemoveObject hard-deletes the object. Best-effort: S3 returns
	// nil for "object not found" too, which is exactly what the cleanup
	// path wants.
	RemoveObject(ctx context.Context, key string) error
	// StatObject returns nil if the object exists, an error otherwise.
	// Used by the confirm path to verify the upload actually landed
	// before we flip status='ready'.
	StatObject(ctx context.Context, key string) error
	// ListKeys streams every object key under prefix to the callback.
	// Used by the cleanup goroutine for orphan reconciliation.
	ListKeys(ctx context.Context, prefix string, fn func(key string) error) error
}

// ObjectIO is whole-object access for the issue-tree import: reading an
// uploaded manifest of a known size and writing its pinned copy. It is
// apart from S3Access because only the import needs it.
type ObjectIO interface {
	// GetObjectExact reads the object key, which must be exactly size
	// bytes, in one request that reads at most one byte more. Any other
	// size is ErrObjectSizeMismatch; no object is ErrObjectNotFound.
	GetObjectExact(ctx context.Context, key string, size int64) ([]byte, error)
	// PutObject writes data under key. ctx must carry a deadline: the
	// write is bounded by it.
	PutObject(ctx context.Context, key string, data []byte, contentType string) error
}

// ErrObjectSizeMismatch — the object is not of the size it was declared
// with (upload_size_mismatch).
var ErrObjectSizeMismatch = errors.New("upload_size_mismatch: the object is not of the declared size")

// ErrObjectNotFound — there is no object under the key.
var ErrObjectNotFound = errors.New("object not found")

// ErrNoDeadline — a write was asked for under a context without a deadline.
var ErrNoDeadline = errors.New("an object write needs a context with a deadline")

var _ ObjectIO = (*S3ClientAdapter)(nil)

// S3ClientAdapter wraps *storage.S3Client with the S3Access
// interface. Lives here so storage.S3Client stays a generic SDK
// wrapper not coupled to the attachments domain.
type S3ClientAdapter struct {
	C *storage.S3Client
}

// PresignedPostPolicy mints a multipart-POST policy. We use the SDK's
// PostPolicy machinery to bind the key, content-type, and exact size —
// S3 rejects any POST that violates these conditions, so the browser
// cannot upload a different file than the one we authorised.
func (a *S3ClientAdapter) PresignedPostPolicy(ctx context.Context, key, contentType string, sizeBytes int64, ttl time.Duration) (PostPolicy, error) {
	if a == nil || a.C == nil {
		return PostPolicy{}, ErrStorageDisabled
	}
	policy := minio.NewPostPolicy()
	if err := policy.SetBucket(a.C.Bucket); err != nil {
		return PostPolicy{}, fmt.Errorf("policy SetBucket: %w", err)
	}
	if err := policy.SetKey(key); err != nil {
		return PostPolicy{}, fmt.Errorf("policy SetKey: %w", err)
	}
	if err := policy.SetExpires(time.Now().UTC().Add(ttl)); err != nil {
		return PostPolicy{}, fmt.Errorf("policy SetExpires: %w", err)
	}
	if err := policy.SetContentType(contentType); err != nil {
		return PostPolicy{}, fmt.Errorf("policy SetContentType: %w", err)
	}
	// Bind the EXACT size: SetContentLengthRange enforces inclusive
	// [min, max] bounds at S3. Same value top + bottom = exact-size
	// binding — defends against the browser uploading a much larger
	// file than declared (a way to bypass the API-level cap).
	if err := policy.SetContentLengthRange(sizeBytes, sizeBytes); err != nil {
		return PostPolicy{}, fmt.Errorf("policy SetContentLengthRange: %w", err)
	}
	// PresignedPostPolicy signs the policy locally — BUT only when the
	// client's `Region` is known. If Region is unset, minio-go v7 first
	// issues `GET /{bucket}/?location=` to discover the region for SigV4,
	// which means a network round-trip to the client's endpoint. For
	// `a.C.Public` that endpoint is the browser-facing host (e.g.
	// `localhost:9000`), unreachable from inside this container in dev →
	// `connection refused` → presign fails with `internal_error`.
	//
	// We pin the region (S3_REGION) on the Public client in
	// internal/storage/s3.go to keep this path 100% local. If you
	// change the client construction, preserve that invariant.
	//
	// We use the public client so the resulting URL embeds the
	// browser-reachable host (S3_PUBLIC_URL).
	rawURL, fields, err := a.C.Public.PresignedPostPolicy(ctx, policy)
	if err != nil {
		return PostPolicy{}, fmt.Errorf("minting presigned post: %w", err)
	}
	return PostPolicy{URL: rawURL.String(), Fields: fields}, nil
}

// PresignedGetURL signs a GET URL. We force a downloadable
// Content-Disposition header so the browser saves the file under the
// original filename instead of the UUID-laden S3 key.
func (a *S3ClientAdapter) PresignedGetURL(ctx context.Context, key, downloadFilename string, ttl time.Duration) (string, error) {
	if a == nil || a.C == nil {
		return "", ErrStorageDisabled
	}
	reqParams := make(url.Values)
	if downloadFilename != "" {
		// RFC 6266 / 5987: emit an ASCII-safe `filename="…"` fallback
		// AND a `filename*=UTF-8''<percent-encoded>` parameter so
		// browsers pick the percent-encoded UTF-8 form when available
		// and fall back to the ASCII version (with non-ASCII chars
		// replaced) for older clients. Without this the bare quoted
		// UTF-8 form is technically illegal and many browsers degrade
		// to the URL-final segment of the S3 key (the UUID).
		ascii := asciiFallbackFilename(downloadFilename)
		encoded := rfc5987Encode(downloadFilename)
		disposition := fmt.Sprintf(
			`attachment; filename="%s"; filename*=UTF-8''%s`,
			escapeForHeader(ascii), encoded)
		reqParams.Set("response-content-disposition", disposition)
	}
	rawURL, err := a.C.Public.PresignedGetObject(ctx, a.C.Bucket, key, ttl, reqParams)
	if err != nil {
		return "", fmt.Errorf("minting presigned get: %w", err)
	}
	return rawURL.String(), nil
}

// RemoveObject asks S3 to delete the object. Errors that indicate
// "already gone" are swallowed by the SDK, so the caller can treat any
// non-nil error as a real fault.
func (a *S3ClientAdapter) RemoveObject(ctx context.Context, key string) error {
	if a == nil || a.C == nil {
		return ErrStorageDisabled
	}
	return a.C.Internal.RemoveObject(ctx, a.C.Bucket, key, minio.RemoveObjectOptions{})
}

// GetObjectExact implements ObjectIO with one request: a GET of bytes
// 0…size, one more than declared, read through a limit of size+1. The
// length read is the check: size bytes is the object, more or fewer is
// ErrObjectSizeMismatch. A separate stat and read could see two versions
// of the object; one read cannot. An endpoint answering more than asked
// cannot make the read unbounded.
func (a *S3ClientAdapter) GetObjectExact(ctx context.Context, key string, size int64) ([]byte, error) {
	if a == nil || a.C == nil {
		return nil, ErrStorageDisabled
	}
	if size <= 0 {
		return nil, fmt.Errorf("reading %s: the declared size %d is not positive", key, size)
	}
	opts := minio.GetObjectOptions{}
	if err := opts.SetRange(0, size); err != nil {
		return nil, fmt.Errorf("range of %s: %w", key, err)
	}
	obj, _, header, err := minio.Core{Client: a.C.Internal}.GetObject(ctx, a.C.Bucket, key, opts)
	if err != nil {
		return nil, readError(key, err)
	}
	defer func() { _ = obj.Close() }()
	// A partial answer names the whole size of the object in its
	// Content-Range: a server may answer fewer bytes than the range asked
	// for (RFC 9110 §15.3.7), so the length of the body alone does not
	// tell an object of the declared size from a longer one. An answer
	// without Content-Range ignored the range and carries the whole object,
	// whose length the bounded read below measures.
	if cr := header.Get("Content-Range"); cr != "" {
		total, err := contentRangeTotal(cr)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
		if total != size {
			return nil, ErrObjectSizeMismatch
		}
	}
	data, err := io.ReadAll(io.LimitReader(obj, size+1))
	if err != nil {
		return nil, readError(key, err)
	}
	if int64(len(data)) != size {
		return nil, ErrObjectSizeMismatch
	}
	return data, nil
}

// contentRangeTotal is the whole size of the object in a Content-Range of
// a byte range ("bytes 0-63/69" → 69); an unknown size ("*") is -1, which
// no declared size equals.
func contentRangeTotal(cr string) (int64, error) {
	rest, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return 0, fmt.Errorf("content range %q is not a byte range", cr)
	}
	_, total, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, fmt.Errorf("content range %q has no size", cr)
	}
	if total == "*" {
		return -1, nil
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("content range %q has no valid size", cr)
	}
	return n, nil
}

// readError names the outcomes of a read the caller tells apart: no object
// under the key, and an empty object (no byte of the range exists), which
// is not of the declared positive size.
func readError(key string, err error) error {
	r := minio.ToErrorResponse(err)
	switch {
	case r.Code == "NoSuchKey" || r.StatusCode == http.StatusNotFound:
		return ErrObjectNotFound
	case r.Code == "InvalidRange" || r.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return ErrObjectSizeMismatch
	}
	return fmt.Errorf("read %s: %w", key, err)
}

// PutObject implements ObjectIO.
func (a *S3ClientAdapter) PutObject(ctx context.Context, key string, data []byte, contentType string) error {
	if a == nil || a.C == nil {
		return ErrStorageDisabled
	}
	if _, ok := ctx.Deadline(); !ok {
		return ErrNoDeadline
	}
	if _, err := a.C.Internal.PutObject(ctx, a.C.Bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType}); err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	return nil
}

// StatObject probes for object existence. Returns nil iff the object is
// present; any other condition (missing, denied, unreachable) is an
// error the caller can branch on.
func (a *S3ClientAdapter) StatObject(ctx context.Context, key string) error {
	if a == nil || a.C == nil {
		return ErrStorageDisabled
	}
	_, err := a.C.Internal.StatObject(ctx, a.C.Bucket, key, minio.StatObjectOptions{})
	return err
}

// ListKeys walks every object key under the prefix. The SDK returns a
// channel; we drain it to match the synchronous fn-callback shape used
// by the cleanup goroutine.
func (a *S3ClientAdapter) ListKeys(ctx context.Context, prefix string, fn func(key string) error) error {
	if a == nil || a.C == nil {
		return ErrStorageDisabled
	}
	for obj := range a.C.Internal.ListObjects(ctx, a.C.Bucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return fmt.Errorf("listing objects: %w", obj.Err)
		}
		if err := fn(obj.Key); err != nil {
			return err
		}
	}
	return nil
}

// escapeForHeader removes characters that would break a quoted-string
// HTTP header value. This is intentionally minimal: S3 enforces UTF-
// 8 in response-content-disposition but unquoted CR/LF would terminate
// the header.
func escapeForHeader(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch r {
		case '"', '\\':
			// Escape backslash + double-quote so the surrounding
			// quotes don't get terminated.
			out = append(out, '\\', r)
		case '\r', '\n':
			// Header continuation is an attack vector — drop.
			continue
		default:
			out = append(out, r)
		}
	}
	return string(out)
}

// asciiFallbackFilename builds the `filename="…"` value for old clients
// that don't grok RFC 5987. Non-ASCII runes collapse to '_' and CR/LF
// are dropped; quotes are escaped by escapeForHeader at the caller.
// Empty result falls back to "download" so we never emit an empty
// filename parameter.
func asciiFallbackFilename(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n':
			// Drop — header injection vector.
		case r >= 0x20 && r < 0x7f:
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "download"
	}
	return out
}

// rfc5987Encode percent-encodes a UTF-8 string per RFC 5987 §3.2.1.
// `attr-char` (the unreserved set for ext-value) is ALPHA / DIGIT /
// "!#$&+-.^_`|~". Everything else — including space, "*", "'", "%" —
// is percent-encoded as %HH on its UTF-8 bytes. Cannot use url.QueryEscape:
// that encodes space as "+" (wrong) and decodes "/" without escaping it.
func rfc5987Encode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isAttrChar(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}

// isAttrChar implements the RFC 5987 `attr-char` production. Returns
// true iff c is safe to emit verbatim inside an ext-value.
func isAttrChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z':
		return true
	case c >= 'A' && c <= 'Z':
		return true
	case c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}
