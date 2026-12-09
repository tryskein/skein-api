package main

// import_pernode_channels_integ_test.go — matrix row 121: atomic=per-node
// through both channels of one stand (channelStand): MCP — the production
// /mcp with the tools of mcpRegisterToolsFn; REST — publicAPIServer over the
// same import service. A unit fails through a hook of the database: a
// trigger that turns the target of a waits-for edge of a later unit into a
// standing issue when the unit before it inserts its item, so the later
// unit is refused with blocker_target_standing while the first commits.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/google/uuid"

	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

// pnChannel is one channel of the stand for a per-node import of a file.
type pnChannel struct {
	name string
	// call imports data with atomic=per-node; again repeats importID
	// without a file. Both return the answer and its raw form.
	call  func(data []byte) (importAnswer, []byte)
	again func(importID string) (importAnswer, []byte)
}

// pnStand is the stand of row 121 with its user.
type pnStand struct {
	*channelStand
	u      *channelUser
	prefix string
}

func newPNStand(t *testing.T) *pnStand {
	st := newChannelStand(t)
	u := st.user("pnch")
	return &pnStand{channelStand: st, u: u, prefix: u.mcp.prefix}
}

func (s *pnStand) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

// hook makes the insert of an issue titled title turn target standing,
// until the test ends.
func (s *pnStand) hook(title, target string) {
	s.t.Helper()
	name := "pn121_hook_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	s.exec(fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  IF NEW.title = %[2]s THEN
    UPDATE issues SET status = 'standing' WHERE id = %[3]s;
  END IF;
  RETURN NEW;
END $f$`, name, quoteSQL(title), quoteSQL(target)))
	s.exec(fmt.Sprintf(`CREATE TRIGGER %[1]s AFTER INSERT ON issues FOR EACH ROW EXECUTE FUNCTION %[1]s()`, name))
	s.t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s ON issues`, name))
		_, _ = s.pool.Exec(context.Background(), fmt.Sprintf(`DROP FUNCTION IF EXISTS %[1]s()`, name))
	})
}

func quoteSQL(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// manifest is a per-node tree of the user's project: roots a and b, c under
// a waiting for target, and edges[0] b related a written with the roots.
func (s *pnStand) manifest(importID, target string) []byte {
	return []byte(fmt.Sprintf(`{"schema":%q,"importId":%q,"project":%q,"items":[`+
		`{"key":"a","type":"task","title":"Root %[2]s"},{"key":"b","type":"task","title":"Other %[2]s"},`+
		`{"key":"c","parent":"a","type":"task","title":"Child %[2]s"}],"edges":[`+
		`{"from":"b","to":"a","type":"related"},{"from":"c","toId":%[4]q,"type":"waits-for"}]}`,
		imports.SchemaV1, importID, s.u.project.String(), target))
}

func (s *pnStand) channels() []pnChannel {
	m := s.u.mcp
	mcpAnswer := func(args map[string]any) (importAnswer, []byte) {
		res := m.tool(args)
		if res.isError {
			s.t.Fatalf("MCP answered an error: %s", res.text)
		}
		return decodeAnswer(s.t, res), []byte(res.text)
	}
	rest := func(path, ct string, body []byte) (importAnswer, []byte) {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", ct)
		req.Header.Set(auth.HeaderAPIKey, s.u.k2)
		rec := httptest.NewRecorder()
		s.rest.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			s.t.Fatalf("REST %s answered %d %s", path, rec.Code, rec.Body.Bytes())
		}
		// The 200 of REST is the result document with its link.
		var doc imports.ResultDocument
		var link struct {
			ResultURL   string `json:"resultUrl"`
			ResultToken string `json:"resultToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			s.t.Fatal(err)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
			s.t.Fatal(err)
		}
		warnings := len(doc.Warnings)
		return importAnswer{State: doc.State, ImportID: doc.ImportID, Warnings: &warnings, ErrorCodes: codesOf(doc),
			ResultURL: link.ResultURL, ResultToken: link.ResultToken}, rec.Body.Bytes()
	}
	uploads := map[string]string{}
	return []pnChannel{
		{name: "MCP",
			call: func(data []byte) (importAnswer, []byte) {
				key := string(data)
				if uploads[key] == "" {
					uploads[key] = m.upload(data)
				}
				return mcpAnswer(m.importArgs(uploads[key], map[string]any{"atomic": imports.AtomicPerNode}))
			},
			again: func(importID string) (importAnswer, []byte) {
				return mcpAnswer(map[string]any{"action": "import", "project": s.u.project.String(), "importId": importID})
			}},
		{name: "REST",
			call: func(data []byte) (importAnswer, []byte) {
				ct, body := importMultipart(s.t, `{"kind":"directed","atomic":"per-node"}`, data)
				return rest("/api/v1/imports", ct, body)
			},
			again: func(importID string) (importAnswer, []byte) {
				body, _ := json.Marshal(map[string]string{"project": s.u.project.String(), "importId": importID})
				return rest("/api/v1/imports/retry", "application/json", body)
			}},
	}
}

// file downloads the result file of answer a.
func (s *pnStand) file(a importAnswer) imports.ResultDocument {
	s.t.Helper()
	return s.u.mcp.result(a.ResultURL, a.ResultToken)
}

// codesOf counts the findings of a file by code.
func codesOf(d imports.ResultDocument) map[string]int {
	out := map[string]int{}
	for _, e := range d.Errors {
		out[e.Code]++
	}
	return out
}

func equalCodes(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// sameAsFile checks the answer of a channel against the file its link
// reads: the REST document whole (but the link), the MCP answer by the
// fields it carries.
func (s *pnStand) sameAsFile(ch pnChannel, a importAnswer, raw []byte, f imports.ResultDocument) {
	s.t.Helper()
	if ch.name == "REST" {
		var got map[string]any
		_ = json.Unmarshal(raw, &got)
		for _, k := range []string{"resultUrl", "resultToken", "resultExpiresAt"} {
			delete(got, k)
		}
		var want map[string]any
		_ = json.Unmarshal(mustJSONMain(s.t, f), &want)
		if g, w := mustJSONMain(s.t, got), mustJSONMain(s.t, want); !bytes.Equal(g, w) {
			s.t.Errorf("REST: the document %s differs from the file %s", g, w)
		}
		return
	}
	var summary imports.ResultSummary
	_ = json.Unmarshal(a.SummaryRaw, &summary)
	if a.State != f.State || a.ImportID != f.ImportID || !bytes.Equal(mustJSONMain(s.t, summary), mustJSONMain(s.t, f.Summary)) ||
		a.Warnings == nil || *a.Warnings != len(f.Warnings) || !equalCodes(a.ErrorCodes, codesOf(f)) {
		s.t.Errorf("MCP: the answer %s does not match the file %+v", raw, f)
	}
}

func mustJSONMain(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestImportPerNode_Channels — matrix row 121.
func TestImportPerNode_Channels(t *testing.T) {
	s := newPNStand(t)
	// The targets are seeded before any import: a seeded id moves the
	// counter of the project past it, so the imports never take one.
	chans := s.channels()
	targets := make([]string, 2*len(chans))
	for i := range targets {
		targets[i] = testsupport.SeedIssue(t, s.pool, s.u.project, s.u.id, fmt.Sprintf("%s-%d", s.prefix, 7100+i), "target", "open", 2)
	}
	for i, ch := range chans {
		t.Run(ch.name+": a failed unit, then the continuation", func(t *testing.T) {
			importID := "pn121f-" + strings.ToLower(ch.name)
			target := targets[2*i]
			s.hook("Root "+importID, target)
			data := s.manifest(importID, target)
			a, raw := ch.call(data)
			f := s.file(a)
			want := map[string]int{errcode.BlockerTargetStanding.String(): 1}
			if a.State != imports.ResultPartial || !equalCodes(a.ErrorCodes, want) {
				t.Errorf("the first pass answered %s, want partial with %v", raw, want)
			}
			if f.Partial == nil || !slices.Equal(f.Partial.Committed, []string{"a", "b"}) ||
				len(f.Partial.Failed) != 1 || f.Partial.Failed[0].Key != "c" {
				t.Errorf("the file details %+v", f.Partial)
			}
			s.sameAsFile(ch, a, raw, f)

			s.exec(`UPDATE issues SET status = 'open' WHERE id = $1`, target)
			a, raw = ch.call(data)
			if a.State != imports.ResultSucceeded || len(a.ErrorCodes) != 0 {
				t.Errorf("the continuation answered %s, want succeeded", raw)
			}
			s.sameAsFile(ch, a, raw, s.file(a))
		})

		t.Run(ch.name+": a link changed", func(t *testing.T) {
			importID := "pn121l-" + strings.ToLower(ch.name)
			target := targets[2*i+1]
			s.hook("Root "+importID, target)
			data := s.manifest(importID, target)
			first, _ := ch.call(data)
			firstFile := s.file(first)
			ids := map[string]string{}
			for _, it := range firstFile.Items {
				ids[it.Key] = it.ID
			}
			s.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'related'`, ids["b"], ids["a"])
			s.exec(`UPDATE issues SET status = 'open' WHERE id = $1`, target)

			want := map[string]int{errcode.LinkChangedAfterImport.String(): 1}
			oneFinding := func(cell string, f imports.ResultDocument) {
				t.Helper()
				if len(f.Errors) != 1 || f.Errors[0].Code != errcode.LinkChangedAfterImport.String() || f.Errors[0].Path != "edges[0]" {
					t.Errorf("%s: the file has findings %+v, want one %s at edges[0]", cell, f.Errors, errcode.LinkChangedAfterImport)
				}
			}
			a, raw := ch.call(data)
			if a.State != imports.ResultPartial || !equalCodes(a.ErrorCodes, want) {
				t.Errorf("the continuation answered %s, want partial with %v", raw, want)
			}
			f := s.file(a)
			oneFinding("the continuation", f)
			s.sameAsFile(ch, a, raw, f)

			testsupport.SeedDep(t, s.pool, ids["b"], ids["a"], dependencies.DepRelated, s.u.id)
			for _, other := range s.channels() {
				r, rraw := other.again(importID)
				if r.State != imports.ResultPartial || !equalCodes(r.ErrorCodes, want) {
					t.Errorf("the repeat through %s answered %s, want the stored %v", other.name, rraw, want)
				}
				oneFinding("the repeat through "+other.name, s.file(r))
			}
			for _, e := range s.file(first).Errors {
				if e.Code == errcode.LinkChangedAfterImport.String() {
					t.Errorf("the file of the first pass changed: %+v", e)
				}
			}
		})
	}

	t.Run("the published value", func(t *testing.T) {
		_, list, err := s.u.mcp.rpc(context.Background(), "tools/list", map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		result, _ := list["result"].(map[string]any)
		tools, _ := result["tools"].([]any)
		for _, tool := range tools {
			m, _ := tool.(map[string]any)
			if m["name"] != "skein_import" {
				continue
			}
			schema, _ := m["inputSchema"].(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			atomic, _ := props["atomic"].(map[string]any)
			enum, _ := atomic["enum"].([]any)
			found = slices.Contains(enum, any(imports.AtomicPerNode))
		}
		if !found {
			t.Errorf("tools/list does not offer atomic=%s", imports.AtomicPerNode)
		}

		_, h := servedDocumentBytes(t)
		doc := servedDocument(t, h)
		var rt publicapi.Route
		for _, r := range publicapi.ProductRoutes(publicapi.Deps{}) {
			if r.OperationID == publicapi.OperationImportIssues {
				rt = r
			}
		}
		validate := func(atomic string) error {
			body := `{"uploadId":"` + uuid.NewString() + `","atomic":"` + atomic + `"}`
			req := httptest.NewRequest(rt.Method, rt.Path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			return openapi3filter.ValidateRequest(context.Background(), &openapi3filter.RequestValidationInput{
				Request: req,
				Route: &routers.Route{Spec: doc, Path: rt.Path, PathItem: doc.Paths.Value(rt.Path), Method: rt.Method,
					Operation: documentOperation(doc, rt.Method, rt.Path)},
				Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
			})
		}
		if err := validate(imports.AtomicPerNode); err != nil {
			t.Errorf("a request with atomic=per-node fails the validation of the served document: %v", err)
		}
		if err := validate("piecewise"); err == nil {
			t.Error("a request with an unknown atomic passes the validation: the check sees nothing")
		}
	})
}
