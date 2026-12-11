package imports

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
)

// TestIntake_CountRefusalNamesImportID — sk-1208: a file refused for the
// count of its items or of its edges names its importId in the answer and
// in its report, as a refusal for depth does; nothing of its elements is
// read into the report.
func TestIntake_CountRefusalNamesImportID(t *testing.T) {
	e := newTEnv(t)
	keys := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = okItem(fmt.Sprintf("k%d", i))
		}
		return out
	}
	edges := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = edge(`"from":"k1","to":"k0","type":"related"`)
		}
		return out
	}
	cases := []struct {
		name, importID, path string
		items, edges         []string
	}{
		{"items", "count.items", "items", keys(MaxItems + 1), nil},
		{"edges", "count.edges", "edges", keys(2), edges(MaxEdges + 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(manifest(`"importId":`+quote(tc.importID)+`,"project":`+quote(e.p.String()), tc.items, tc.edges))
			out, err := e.run(e.byBytes(data))
			wantRejected(t, tc.name+" past the limit", out, err, errcode.ImportRejected.String())
			if out.Manifest == nil || out.Manifest.ImportID != tc.importID {
				t.Errorf("the answer names the manifest %+v, want importId %s", out.Manifest, tc.importID)
			}
			var importID string
			var items, reportEdges int
			if err := e.pool.QueryRow(context.Background(), `
SELECT report->>'importId', jsonb_array_length(report->'items'), jsonb_array_length(report->'edges')
  FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&importID, &items, &reportEdges); err != nil {
				t.Fatal(err)
			}
			if importID != tc.importID {
				t.Errorf("the report names importId %q, want %q", importID, tc.importID)
			}
			if items != 0 || reportEdges != 0 {
				t.Errorf("the report lists %d items and %d edges of a file refused unread, want none", items, reportEdges)
			}
			// The answer and the document the result link reads name it.
			pr := e.present(out)
			if pr.ImportID != tc.importID || pr.Doc.ImportID != tc.importID {
				t.Errorf("the answer names importId %q, its document %q; want %s", pr.ImportID, pr.Doc.ImportID, tc.importID)
			}
			doc, err := e.intake.Results.Read(context.Background(), pr.Link.Token)
			if err != nil {
				t.Fatalf("reading the result link: %v", err)
			}
			var served struct {
				ImportID string `json:"importId"`
			}
			if err := json.Unmarshal(doc, &served); err != nil || served.ImportID != tc.importID {
				t.Errorf("the result file names importId %q (%v), want %s", served.ImportID, err, tc.importID)
			}
			if out.ErrorCount != 1 || out.ErrorCodes[errcode.ImportTooLarge.String()] != 1 {
				t.Errorf("the refusal has %d findings %v, want one %s", out.ErrorCount, out.ErrorCodes, errcode.ImportTooLarge)
			}
		})
	}
}

// TestIntake_CountRefusalNamesKnownProject — sk-1216: the result file of a
// file refused for the count of its items or of its edges names the project
// the call is known to import into — the project of its upload — and, for a
// file sent in the call itself, whose project is not read, has no project
// at all: never the nil UUID.
func TestIntake_CountRefusalNamesKnownProject(t *testing.T) {
	e := newTEnv(t)
	keys := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = okItem(fmt.Sprintf("k%d", i))
		}
		return out
	}
	edges := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = edge(`"from":"k1","to":"k0","type":"related"`)
		}
		return out
	}
	served := func(t *testing.T, out Outcome, err error) map[string]json.RawMessage {
		t.Helper()
		wantRejected(t, "past the limit", out, err, errcode.ImportRejected.String())
		if out.ErrorCodes[errcode.ImportTooLarge.String()] != 1 {
			t.Errorf("the refusal has findings %v, want one %s", out.ErrorCodes, errcode.ImportTooLarge)
		}
		link := e.present(out).Link
		doc, err := e.intake.Results.Read(context.Background(), link.Token)
		if err != nil {
			t.Fatalf("reading the result link: %v", err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(doc, &fields); err != nil {
			t.Fatalf("the result file: %v", err)
		}
		return fields
	}
	for _, tc := range []struct {
		name         string
		items, edges []string
	}{
		{"items", keys(MaxItems + 1), nil},
		{"edges", keys(2), edges(MaxEdges + 1)},
	} {
		t.Run(tc.name+" by upload", func(t *testing.T) {
			data := []byte(manifest(`"importId":"count.project.upload.`+tc.name+`","project":`+quote(e.p.String()),
				tc.items, tc.edges))
			out, err := e.run(e.byUpload(e.projectUpload(data)))
			if p := served(t, out, err)["project"]; string(p) != quote(e.p.String()) {
				t.Errorf("the result file names project %s, want the project of the upload %s", p, e.p)
			}
		})
		t.Run(tc.name+" in the call", func(t *testing.T) {
			data := []byte(manifest(`"importId":"count.project.bytes.`+tc.name+`","project":`+quote(e.p.String()),
				tc.items, tc.edges))
			out, err := e.run(e.byBytes(data))
			if p, ok := served(t, out, err)["project"]; ok {
				t.Errorf("the result file names project %s of a file whose project was not read, want no project", p)
			}
		})
	}
}

// present is the answer of out to alice, through results issued by the
// intake of the test.
func (e *tEnv) present(out Outcome) Presentation {
	e.t.Helper()
	if e.intake.Results == nil {
		e.intake.Results = &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}
	}
	pr, err := e.intake.Present(e.ctx, out, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
	if err != nil {
		e.t.Fatalf("Present: %v", err)
	}
	return pr
}
