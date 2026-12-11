package attachments

// client_range_test.go — matrix row 35 (INV-23, the bounded read, size
// only): the real S3ClientAdapter over a storage.S3Client aimed at an S3
// stub in the process. The stub records the Range header and can answer
// more bytes than were asked for. No external network, no database.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"skein-api/internal/storage"
)

// rangeStub serves one object. HEAD reports statSize — a stale size, when
// the object changed since — and GET serves the requested range of the
// current body. missing answers GET with NoSuchKey. partial, when positive,
// cuts a partial answer to that many bytes (RFC 9110 §15.3.7), with the
// total size in Content-Range. whole ignores Range and returns 200 with
// the whole body and no Content-Range. contentRange, when set, replaces the
// Content-Range of a partial answer; cut declares a Content-Length longer
// than the body served, so the read of the body breaks off.
type rangeStub struct {
	statSize     int64
	body         []byte
	missing      bool
	partial      int
	whole        bool
	contentRange string
	cut          bool
	bytesRead    int

	mu      sync.Mutex
	ranges  []string
	methods []string
}

func (s *rangeStub) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.methods = append(s.methods, r.Method)
	s.mu.Unlock()
	h := w.Header()
	h.Set("Last-Modified", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat))
	h.Set("ETag", `"0123456789abcdef0123456789abcdef"`)
	switch r.Method {
	case http.MethodHead:
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", strconv.FormatInt(s.statSize, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.mu.Lock()
		s.ranges = append(s.ranges, r.Header.Get("Range"))
		s.mu.Unlock()
		if s.missing {
			h.Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code>` +
				`<Message>The specified key does not exist.</Message></Error>`))
			return
		}
		if s.whole {
			h.Set("Content-Type", "application/json")
			h.Set("Content-Length", strconv.Itoa(len(s.body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(s.body)
			return
		}
		served := s.body
		var last int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=0-%d", &last); err == nil && last+1 < len(served) {
			served = served[:last+1]
		}
		if s.partial > 0 && s.partial < len(served) {
			served = served[:s.partial]
		}
		h.Set("Content-Type", "application/json")
		declared := len(served)
		if s.cut {
			declared += 5
		}
		h.Set("Content-Length", strconv.Itoa(declared))
		cr := "bytes 0-" + strconv.Itoa(len(served)-1) + "/" + strconv.Itoa(len(s.body))
		if s.contentRange != "" {
			cr = s.contentRange
		}
		h.Set("Content-Range", cr)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(served)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (s *rangeStub) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ranges...)
}

func (s *rangeStub) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods...)
}

type rangeReadTransport struct {
	http.RoundTripper
	bytesRead *int
}

func (tr rangeReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := tr.RoundTripper.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusOK && r.Method == http.MethodGet {
		resp.Body = &rangeReadBody{ReadCloser: resp.Body, bytesRead: tr.bytesRead}
	}
	return resp, err
}

type rangeReadBody struct {
	io.ReadCloser
	bytesRead *int
}

func (b *rangeReadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	*b.bytesRead += n
	return n, err
}

func stubAdapter(t *testing.T, stub *rangeStub) *S3ClientAdapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	t.Cleanup(srv.Close)
	cl, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds:     credentials.NewStaticV4("key", "secret", ""),
		Region:    "us-east-1",
		Transport: rangeReadTransport{RoundTripper: srv.Client().Transport, bytesRead: &stub.bytesRead},
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}
	return &S3ClientAdapter{C: &storage.S3Client{Internal: cl, Public: cl, Bucket: "skein-attachments"}}
}

// TestGetObjectExact_ReadsExactlyTheDeclaredSize — row 35: one GET of n+1
// bytes and nothing else; exactly n bytes pass, fewer or more are
// upload_size_mismatch, and an endpoint serving more than asked is read no
// further than n+1.
func TestGetObjectExact_ReadsExactlyTheDeclaredSize(t *testing.T) {
	const n = 64
	payload := bytes.Repeat([]byte("x"), n)
	ctx := context.Background()

	t.Run("one byte: one GET of two bytes, one read", func(t *testing.T) {
		want := []byte("x")
		stub := &rangeStub{statSize: 1, body: want}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", 1)
		if err != nil {
			t.Fatalf("GetObjectExact: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("read %q, want %q", got, want)
		}
		if r := stub.recorded(); len(r) != 1 || r[0] != "bytes=0-1" {
			t.Errorf("Range headers %q, want exactly bytes=0-1", r)
		}
		if m := stub.requests(); len(m) != 1 || m[0] != http.MethodGet {
			t.Errorf("requests %q, want one GET", m)
		}
	})

	t.Run("n-1: upload_size_mismatch", func(t *testing.T) {
		stub := &rangeStub{statSize: n - 1, body: payload[:n-1]}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("an object of n-1 bytes: %v, want upload_size_mismatch", err)
		}
	})

	t.Run("n+1: upload_size_mismatch", func(t *testing.T) {
		stub := &rangeStub{statSize: n + 1, body: append(append([]byte(nil), payload...), 'y')}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("an object of n+1 bytes: %v, want upload_size_mismatch", err)
		}
	})

	t.Run("more served than asked: refused, never more than n+1 read", func(t *testing.T) {
		over := append(append([]byte(nil), payload...), bytes.Repeat([]byte("y"), 4*n)...)
		stub := &rangeStub{statSize: n, body: over, whole: true}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) || len(got) != 0 {
			t.Errorf("an oversized answer returned %d bytes and %v, want no bytes and size mismatch", len(got), err)
		}
		if stub.bytesRead != n+1 {
			t.Errorf("read %d bytes of the oversized answer, want %d", stub.bytesRead, n+1)
		}
	})
}

// TestGetObjectExact_OneVersion — row 35 (INV-23: the size read is the size
// of the bytes read): the object changed after its size was last known is
// judged by the version the one read returns, and an object gone by the
// read is ErrObjectNotFound, not a storage failure.
func TestGetObjectExact_OneVersion(t *testing.T) {
	const n = 64
	payload := bytes.Repeat([]byte("x"), n)
	ctx := context.Background()

	t.Run("replaced by a longer version: upload_size_mismatch", func(t *testing.T) {
		// A stat would still say n; the object now is n+5 bytes.
		stub := &rangeStub{statSize: n, body: append(append([]byte(nil), payload...), []byte("zzzzz")...)}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("a replaced object: %d bytes, %v; want upload_size_mismatch", len(got), err)
		}
		for _, m := range stub.requests() {
			if m != http.MethodGet {
				t.Errorf("request %s: want only the one GET, no separate stat", m)
			}
		}
	})

	t.Run("a partial answer of exactly n bytes of a longer object: upload_size_mismatch", func(t *testing.T) {
		// Content-Range: bytes 0-63/69 — the body has the declared size,
		// the object does not.
		long := append(append([]byte(nil), payload...), []byte("zzzzz")...)
		stub := &rangeStub{statSize: n, body: long, partial: n}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("an object of %d bytes answered with %d of them: %d bytes, %v; want upload_size_mismatch",
				len(long), n, len(got), err)
		}
	})

	t.Run("a whole answer ignoring the range: judged by the object read", func(t *testing.T) {
		stub := &rangeStub{statSize: n, body: payload, whole: true}
		if got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n); err != nil || !bytes.Equal(got, payload) {
			t.Errorf("an object of n bytes answered whole: %d bytes, %v; want its n bytes", len(got), err)
		}
		longer := &rangeStub{statSize: n, body: append(append([]byte(nil), payload...), 'y'), whole: true}
		if _, err := stubAdapter(t, longer).GetObjectExact(ctx, "imports/up/u/manifest.json", n); !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("an object of n+1 bytes answered whole: %v, want upload_size_mismatch", err)
		}
	})

	t.Run("deleted before the read: ErrObjectNotFound", func(t *testing.T) {
		stub := &rangeStub{statSize: n, body: payload, missing: true}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectNotFound) {
			t.Errorf("a deleted object: %v, want ErrObjectNotFound", err)
		}
	})
}
