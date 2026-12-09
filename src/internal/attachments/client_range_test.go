package attachments

// client_range_test.go — matrix row 35 (INV-23, the bounded read, size
// only): the real S3ClientAdapter over a storage.S3Client aimed at an S3
// stub in the process. The stub records the Range header and can answer
// more bytes than were asked for. No external network, no database.

import (
	"bytes"
	"context"
	"errors"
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

// rangeStub serves one object: HEAD reports statSize, GET answers body
// whatever the Range asked for.
type rangeStub struct {
	statSize int64
	body     []byte

	mu     sync.Mutex
	ranges []string
}

func (s *rangeStub) handler(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Last-Modified", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat))
	h.Set("ETag", `"0123456789abcdef0123456789abcdef"`)
	h.Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodHead:
		h.Set("Content-Length", strconv.FormatInt(s.statSize, 10))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.mu.Lock()
		s.ranges = append(s.ranges, r.Header.Get("Range"))
		s.mu.Unlock()
		h.Set("Content-Length", strconv.Itoa(len(s.body)))
		h.Set("Content-Range", "bytes 0-"+strconv.Itoa(len(s.body)-1)+"/"+strconv.FormatInt(s.statSize, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(s.body)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (s *rangeStub) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ranges...)
}

func stubAdapter(t *testing.T, stub *rangeStub) *S3ClientAdapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(stub.handler))
	t.Cleanup(srv.Close)
	cl, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds:  credentials.NewStaticV4("key", "secret", ""),
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}
	return &S3ClientAdapter{C: &storage.S3Client{Internal: cl, Public: cl, Bucket: "skein-attachments"}}
}

// TestGetObjectExact_ReadsExactlyTheDeclaredSize — row 35.
func TestGetObjectExact_ReadsExactlyTheDeclaredSize(t *testing.T) {
	const n = 64
	payload := bytes.Repeat([]byte("x"), n)
	ctx := context.Background()

	t.Run("exactly n: asks for n bytes and reads them", func(t *testing.T) {
		stub := &rangeStub{statSize: n, body: payload}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if err != nil {
			t.Fatalf("GetObjectExact: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("read %d bytes, want the %d of the object", len(got), n)
		}
		if r := stub.recorded(); len(r) != 1 || r[0] != "bytes=0-"+strconv.Itoa(n-1) {
			t.Errorf("Range headers %q, want exactly bytes=0-%d", r, n-1)
		}
	})

	t.Run("n-1: upload_size_mismatch", func(t *testing.T) {
		stub := &rangeStub{statSize: n - 1, body: payload[:n-1]}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if !errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("an object of n-1 bytes: %v, want upload_size_mismatch", err)
		}
	})

	t.Run("n+1 served: refused, never more than n+1 read", func(t *testing.T) {
		// The stub says n on HEAD, then answers more than asked for.
		over := append(append([]byte(nil), payload...), bytes.Repeat([]byte("y"), 4*n)...)
		stub := &rangeStub{statSize: n, body: over}
		got, err := stubAdapter(t, stub).GetObjectExact(ctx, "imports/up/u/manifest.json", n)
		if err == nil {
			t.Fatalf("an answer longer than asked passed: %d bytes", len(got))
		}
		if len(got) > n+1 {
			t.Errorf("returned %d bytes, want none past n+1", len(got))
		}
	})
}
