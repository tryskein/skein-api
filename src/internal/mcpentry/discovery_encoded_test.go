package mcpentry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"skein-api/internal/oauthmeta"
)

var resourceMetadataParam = regexp.MustCompile(`resource_metadata="([^"]+)"`)

// TestDiscovery_EncodedBasePathIsServedWhereTheChallengePoints — a client
// follows the discovery from the 401 of /mcp to the document: the challenge
// names the metadata URL with the base path as the operator wrote it
// (percent-encoded), and a GET of exactly that URL is answered with the
// document. Go decodes such a path before routing, so the listener must
// match the document in the form the path reaches routing in, whatever
// characters that form holds.
func TestDiscovery_EncodedBasePathIsServedWhereTheChallengePoints(t *testing.T) {
	for _, base := range []string{
		"https://edge.test/agent%20gw",  // decodes to a space: routed decoded
		"https://edge.test/agent%2Fgw",  // an encoded slash: routed raw
		"https://edge.test/plain/gw",    // no encoding at all
		"https://edge.test/caf%C3%A9/x", // UTF-8 bytes
		"https://edge.test/a%7Bb%7D",    // decodes to braces, a chi parameter
		"https://edge.test/all*/x",      // an asterisk, a chi wildcard
	} {
		t.Run(base, func(t *testing.T) {
			r := NewRouter(stubDeps(t, base))

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("POST /mcp without credentials = %d, want 401; body %s", rec.Code, rec.Body.String())
			}
			m := resourceMetadataParam.FindStringSubmatch(rec.Header().Get("WWW-Authenticate"))
			if m == nil {
				t.Fatalf("401 has no resource_metadata: %q", rec.Header().Get("WWW-Authenticate"))
			}
			metadataURL := m[1]

			rec = httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, metadataURL, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s (from the challenge) = %d, want 200; body %s", metadataURL, rec.Code, rec.Body.String())
			}
			var doc struct {
				Resource string `json:"resource"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("document: %v; body %s", err, rec.Body.String())
			}
			if want := base + "/mcp"; doc.Resource != want {
				t.Errorf("resource = %q, want %q", doc.Resource, want)
			}
		})
	}

	// An encoded slash is routed raw, as chi routes it: the same path with a
	// plain slash is another path, and so is any other path written with an
	// encoding Go keeps raw. Both are 404, not the document.
	t.Run("another encoding is another path", func(t *testing.T) {
		const base = "https://edge.test/agent%2Fgw"
		desc, err := oauthmeta.Describe(base, []string{"https://iden.test/realms/skein"})
		if err != nil {
			t.Fatal(err)
		}
		r := NewRouter(stubDeps(t, base))
		for _, path := range []string{strings.ReplaceAll(desc.WellKnownPath, "%2F", "/"), "/unknown%2Fpath"} {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s next to the document %s = %d, want 404; body %s",
					path, desc.WellKnownPath, rec.Code, rec.Body.String())
			}
		}
	})
}
