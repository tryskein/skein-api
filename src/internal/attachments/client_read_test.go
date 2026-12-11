package attachments

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/minio/minio-go/v7"
)

// TestGetObjectExact_Refusals — the read refuses before any request when
// there is no storage or the declared size is not positive, and tells a
// broken answer from an object of another size.
func TestGetObjectExact_Refusals(t *testing.T) {
	ctx := context.Background()
	const key = "imports/up/u/manifest.json"

	t.Run("no adapter", func(t *testing.T) {
		var a *S3ClientAdapter
		if _, err := a.GetObjectExact(ctx, key, 1); !errors.Is(err, ErrStorageDisabled) {
			t.Errorf("err = %v, want ErrStorageDisabled", err)
		}
	})
	t.Run("an adapter without a client", func(t *testing.T) {
		if _, err := (&S3ClientAdapter{}).GetObjectExact(ctx, key, 1); !errors.Is(err, ErrStorageDisabled) {
			t.Errorf("err = %v, want ErrStorageDisabled", err)
		}
	})
	for _, size := range []int64{0, -1} {
		t.Run("declared size "+map[int64]string{0: "zero", -1: "negative"}[size], func(t *testing.T) {
			stub := &rangeStub{statSize: 1, body: []byte("x")}
			_, err := stubAdapter(t, stub).GetObjectExact(ctx, key, size)
			if err == nil || errors.Is(err, ErrObjectSizeMismatch) {
				t.Errorf("err = %v, want the refusal of the declared size", err)
			}
			if r := stub.requests(); len(r) != 0 {
				t.Errorf("requests %v, want none", r)
			}
		})
	}
	t.Run("a Content-Range that is not a byte range", func(t *testing.T) {
		stub := &rangeStub{statSize: 2, body: []byte("xy"), contentRange: "items 0-1/2"}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, key, 2)
		if err == nil || errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("err = %v, want a read error, not a size mismatch", err)
		}
	})
	t.Run("a body cut short", func(t *testing.T) {
		stub := &rangeStub{statSize: 2, body: []byte("xy"), cut: true}
		_, err := stubAdapter(t, stub).GetObjectExact(ctx, key, 2)
		if err == nil || errors.Is(err, ErrObjectSizeMismatch) {
			t.Errorf("err = %v, want a read error, not a size mismatch", err)
		}
	})
}

// TestContentRangeTotal — the whole size named by a Content-Range.
func TestContentRangeTotal(t *testing.T) {
	for _, tc := range []struct {
		cr   string
		want int64
		ok   bool
	}{
		{cr: "bytes 0-1/5", want: 5, ok: true},
		{cr: "bytes 0-1/*", want: -1, ok: true},
		{cr: "bytes 0-0/0", want: 0, ok: true},
		{cr: "bytes 0-1/9223372036854775807", want: 9223372036854775807, ok: true},
		{cr: "items 0-1/5"},
		{cr: "bytes 0-1"},
		{cr: "bytes 0-1/x"},
		{cr: "bytes 0-1/-3"},
		{cr: "bytes 0-1/-1"},
	} {
		got, err := contentRangeTotal(tc.cr)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("%q: %d, %v; want %d", tc.cr, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("%q: %d, want an error", tc.cr, got)
		}
	}
}

// TestReadError — a missing object and an empty one are told apart by the
// code or by the status alone; any other failure keeps its cause.
func TestReadError(t *testing.T) {
	other := minio.ErrorResponse{Code: "InternalError", StatusCode: http.StatusInternalServerError}
	for _, tc := range []struct {
		name string
		err  minio.ErrorResponse
		want error
	}{
		{"NoSuchKey with another status", minio.ErrorResponse{Code: "NoSuchKey", StatusCode: http.StatusOK}, ErrObjectNotFound},
		{"404 with another code", minio.ErrorResponse{Code: "AccessDenied", StatusCode: http.StatusNotFound}, ErrObjectNotFound},
		{"InvalidRange with another status", minio.ErrorResponse{Code: "InvalidRange", StatusCode: http.StatusOK}, ErrObjectSizeMismatch},
		{"416 with another code", minio.ErrorResponse{Code: "AccessDenied", StatusCode: http.StatusRequestedRangeNotSatisfiable}, ErrObjectSizeMismatch},
		{"another failure", other, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readError("k", tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Errorf("readError = %v, want %v", got, tc.want)
				}
				return
			}
			if errors.Is(got, ErrObjectNotFound) || errors.Is(got, ErrObjectSizeMismatch) {
				t.Errorf("readError = %v, want the cause kept", got)
			}
			var r minio.ErrorResponse
			if !errors.As(got, &r) || r.Code != other.Code {
				t.Errorf("readError = %v, want the cause %v wrapped", got, other)
			}
		})
	}
}
