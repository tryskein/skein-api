package handler_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/mcpentry"
)

// importStaticRouter is the MCP listener's router with stub receivers: the
// documents of the import format are served by the router itself, so the
// stubs only fill the required dependencies. The pool is closed and never
// reached on these routes.
func importStaticRouter(t *testing.T) http.Handler {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://import-static:import-static@127.0.0.1:1/import-static?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	pool.Close()
	stub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	return mcpentry.NewRouter(mcpentry.Deps{
		Pool:          pool,
		BcryptCost:    auth.MinBcryptCost,
		MCP:           stub,
		MonitorToken:  func(http.Handler) http.Handler { return stub },
		MonitorLoader: stub,
		MonitorScript: stub,
		MonitorPoll:   stub,
		ImportUpload:  stub,
		ImportResult:  stub,
		Inflight:      mcpentry.NewInflight(),
	})
}

var importDocuments = []struct {
	path string
	file string
}{
	{"/agent/v1/schemas/skein-import/v1/manifest.schema.json", "../imports/assets/schema/skein-import/v1/manifest.schema.json"},
	{"/agent/v1/schemas/skein-import/v1/example.json", "../imports/assets/schema/skein-import/v1/example.json"},
	{"/agent/v1/schemas/skein-import/errors.json", "../imports/assets/errors.json"},
}

// TestAgentImportStatic_ServesRepositoryFiles — INV-16, FR-019: each document
// of the import format is served without a credential, and its body is the
// file of the repository byte for byte.
func TestAgentImportStatic_ServesRepositoryFiles(t *testing.T) {
	r := importStaticRouter(t)
	for _, d := range importDocuments {
		t.Run(d.path, func(t *testing.T) {
			want, err := os.ReadFile(filepath.FromSlash(d.file))
			if err != nil {
				t.Fatalf("read %s: %v", d.file, err)
			}
			if len(want) == 0 {
				t.Fatalf("%s is empty", d.file)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, d.path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", d.path, rec.Code)
			}
			if !bytes.Equal(rec.Body.Bytes(), want) {
				t.Errorf("GET %s does not serve %s byte for byte (%d bytes, file %d)",
					d.path, d.file, rec.Body.Len(), len(want))
			}
		})
	}
}

// TestAgentImportStatic_IgnoresCredentials — INV-16: the documents are public;
// a request carrying an Authorization header and an API key gets the same 200
// and the same body as one without.
func TestAgentImportStatic_IgnoresCredentials(t *testing.T) {
	r := importStaticRouter(t)
	for _, d := range importDocuments {
		t.Run(d.path, func(t *testing.T) {
			want, err := os.ReadFile(filepath.FromSlash(d.file))
			if err != nil {
				t.Fatalf("read %s: %v", d.file, err)
			}
			req := httptest.NewRequest(http.MethodGet, d.path, nil)
			req.Header.Set("Authorization", "Bearer ska_not-a-key")
			req.Header.Set("X-Skein-Api-Key", "ska_not-a-key")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s with credentials = %d, want 200", d.path, rec.Code)
			}
			if !bytes.Equal(rec.Body.Bytes(), want) {
				t.Errorf("GET %s with credentials does not serve %s byte for byte", d.path, d.file)
			}
		})
	}
}

// TestAgentImportStatic_UnknownVersion — a version of the format the server
// does not have is 404.
func TestAgentImportStatic_UnknownVersion(t *testing.T) {
	r := importStaticRouter(t)
	for _, path := range []string{
		"/agent/v1/schemas/skein-import/v2/manifest.schema.json",
		"/agent/v1/schemas/skein-import/v2/example.json",
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

// TestAgentImportStatic_OtherMethods — the documents are GET only: POST,
// PUT, DELETE and a method chi does not route are 405 with GET in Allow and no
// document in the body.
func TestAgentImportStatic_OtherMethods(t *testing.T) {
	r := importStaticRouter(t)
	for _, d := range importDocuments {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, "PROPFIND"} {
			t.Run(method+" "+d.path, func(t *testing.T) {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(method, d.path, nil))
				if rec.Code != http.StatusMethodNotAllowed {
					t.Fatalf("%s %s = %d, want 405", method, d.path, rec.Code)
				}
				if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
					t.Errorf("%s %s: Allow %q, want GET in it", method, d.path, allow)
				}
				if rec.Body.Len() != 0 {
					t.Errorf("%s %s: body of %d bytes, want none", method, d.path, rec.Body.Len())
				}
			})
		}
	}
}

// TestAgentImportStatic_ServesUploadHelper — matrix row 94 (US-0, FR-019):
// GET /agent/v1/import-helper without a credential returns the upload helper
// of the repository byte for byte, as a Python script; a request carrying
// credentials gets the same bytes.
func TestAgentImportStatic_ServesUploadHelper(t *testing.T) {
	const helperFile = "../imports/assets/helper/skein-import-upload.py"
	want, err := os.ReadFile(filepath.FromSlash(helperFile))
	if err != nil {
		t.Fatalf("read %s: %v", helperFile, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s is empty", helperFile)
	}
	r := importStaticRouter(t)
	for _, creds := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, mcpentry.PathImportHelper, nil)
		if creds {
			req.Header.Set("Authorization", "Bearer ska_not-a-key")
			req.Header.Set("X-Skein-Api-Key", "ska_not-a-key")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s (credentials %v) = %d, want 200", mcpentry.PathImportHelper, creds, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/x-python") {
			t.Errorf("GET %s: Content-Type %q, want text/x-python", mcpentry.PathImportHelper, ct)
		}
		if !bytes.Equal(rec.Body.Bytes(), want) {
			t.Errorf("GET %s (credentials %v) does not serve %s byte for byte (%d bytes, file %d)",
				mcpentry.PathImportHelper, creds, helperFile, rec.Body.Len(), len(want))
		}
	}
}
