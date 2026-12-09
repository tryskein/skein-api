package main

// public_import_contract_test.go — the contract of the import operations in
// the served OpenAPI document (FR-021): their errors are
// application/problem+json, the 422 of importIssues and retryImport has two
// forms that exclude each other, and the multipart part file is described
// by the version 1 manifest schema, the same schema the agent listener
// serves. The live answers of both forms are checked against this document
// by TestPublicResponsesMatchOpenAPI.

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
)

// manifestComponent is the component the part file of importIssues refers
// to.
const manifestComponent = "ImportManifestV1"

// refusalForm is one alternative of the oneOf of a 422 of the imports,
// named by the component it refers to.
type refusalForm struct {
	name   string
	schema *openapi3.SchemaRef
}

// importRefusalForms are the alternatives of the 422 of the operation of rt
// in doc, each named by its component. Fatal when the 422 is not a oneOf of
// component references.
func importRefusalForms(t *testing.T, doc *openapi3.T, rt publicapi.Route) []refusalForm {
	t.Helper()
	op := documentOperation(doc, rt.Method, rt.Path)
	if op == nil {
		t.Fatalf("no operation %s %s in the document", rt.Method, rt.Path)
	}
	resp := op.Responses.Status(http.StatusUnprocessableEntity)
	if resp == nil || resp.Value == nil {
		t.Fatalf("%s: no 422 in the document", rt.OperationID)
	}
	media := resp.Value.Content.Get(publicapi.ProblemContentType)
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		t.Fatalf("%s: the 422 has no %s schema", rt.OperationID, publicapi.ProblemContentType)
	}
	var forms []refusalForm
	for _, alt := range media.Schema.Value.OneOf {
		ref := alt.Ref
		if ref == "" && alt.Value != nil && len(alt.Value.AllOf) == 1 {
			ref = alt.Value.AllOf[0].Ref
		}
		name, ok := strings.CutPrefix(ref, "#/components/schemas/")
		if !ok {
			t.Fatalf("%s: an alternative of the 422 is not a component reference", rt.OperationID)
		}
		forms = append(forms, refusalForm{name: name, schema: alt})
	}
	return forms
}

// servedDocumentBytes is the document the public server answers, without a
// database: the server is never started.
func servedDocumentBytes(t *testing.T) ([]byte, http.Handler) {
	t.Helper()
	srv, err := publicServer(publicConfig(true, "0", ""), nil, publicapi.Deps{}, slog.New(&recordingHandler{}))
	if err != nil || srv == nil {
		t.Fatalf("publicServer = %v, %v; want a server", srv, err)
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, publicapi.OpenAPIPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", publicapi.OpenAPIPath, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes(), srv.Handler
}

// TestPublicImportContract_ContentTypes — every error of createImportUpload,
// importIssues and retryImport is declared application/problem+json only,
// every success application/json only; the 422 of importIssues and
// retryImport is a oneOf of ImportRefusal (with a report) and ImportProblem
// (without one, with retryAfter), and the 422 of importIssues declares
// Retry-After. Red when an error is declared as application/json or a form
// of the 422 is lost.
func TestPublicImportContract_ContentTypes(t *testing.T) {
	_, h := servedDocumentBytes(t)
	doc := servedDocument(t, h)
	routes := map[string]publicapi.Route{}
	for _, rt := range publicapi.ProductRoutes(publicapi.Deps{}) {
		routes[rt.OperationID] = rt
	}
	for _, id := range []string{publicapi.OperationCreateImportUpload, publicapi.OperationImportIssues, publicapi.OperationRetryImport} {
		rt, ok := routes[id]
		if !ok {
			t.Fatalf("%s is not a route", id)
		}
		op := documentOperation(doc, rt.Method, rt.Path)
		if op == nil {
			t.Fatalf("%s is not in the document", id)
		}
		for status, resp := range op.Responses.Map() {
			if resp.Value == nil || len(resp.Value.Content) == 0 {
				continue
			}
			want := "application/json"
			if !strings.HasPrefix(status, "2") {
				want = publicapi.ProblemContentType
			}
			if got := slices.Sorted(func(yield func(string) bool) {
				for k := range resp.Value.Content {
					if !yield(k) {
						return
					}
				}
			}); !slices.Equal(got, []string{want}) {
				t.Errorf("%s %s: content %v, want only %s", id, status, got, want)
			}
		}
	}
	for _, id := range []string{publicapi.OperationImportIssues, publicapi.OperationRetryImport} {
		var names []string
		for _, f := range importRefusalForms(t, doc, routes[id]) {
			names = append(names, f.name)
		}
		if !slices.Equal(names, []string{"publicapi.ImportRefusal", "publicapi.ImportProblem"}) {
			t.Errorf("%s: the forms of the 422 are %v, want ImportRefusal and ImportProblem", id, names)
		}
	}
	problem := doc.Components.Schemas["publicapi.ImportProblem"]
	if problem == nil || problem.Value.Properties["retryAfter"] == nil {
		t.Error("ImportProblem does not declare retryAfter")
	}
	rt := routes[publicapi.OperationImportIssues]
	resp := documentOperation(doc, rt.Method, rt.Path).Responses.Status(http.StatusUnprocessableEntity)
	if resp.Value.Headers["Retry-After"] == nil {
		t.Error("the 422 of importIssues does not declare Retry-After")
	}
}

// TestPublicImportContract_ManifestSchema — the part file of importIssues
// is a JSON part described by the component ImportManifestV1, and that
// component is the manifest schema the agent listener serves, whole (its
// $schema and $id dropped, its references pointing into the component). A
// JSON Schema 2020-12 validator over the document accepts the served
// example manifest and refuses an item or an edge with an attribute the
// schema does not have. Red when an attribute of an item or an edge is
// missing from the document or the part loses its schema.
func TestPublicImportContract_ManifestSchema(t *testing.T) {
	raw, h := servedDocumentBytes(t)
	doc := servedDocument(t, h)
	op := documentOperation(doc, http.MethodPost, "/api/v1/imports")
	if op == nil || op.RequestBody == nil {
		t.Fatal("importIssues with a body is not in the document")
	}
	form := op.RequestBody.Value.Content.Get("multipart/form-data")
	if form == nil || form.Schema == nil {
		t.Fatal("importIssues has no multipart body")
	}
	file := form.Schema.Value.Properties["file"]
	if file == nil || file.Ref != "#/components/schemas/"+manifestComponent {
		t.Fatalf("the part file is not %s: %+v", manifestComponent, file)
	}
	if enc := form.Encoding["file"]; enc == nil || enc.ContentType != "application/json" {
		t.Errorf("the encoding of the part file is %+v, want application/json", enc)
	}

	var served struct {
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatalf("the served document is not JSON: %v", err)
	}
	var want map[string]any
	if err := json.Unmarshal(imports.ManifestSchemaV1(), &want); err != nil {
		t.Fatalf("the manifest schema is not JSON: %v", err)
	}
	delete(want, "$schema")
	delete(want, "$id")
	want = rebased(want, "#/components/schemas/"+manifestComponent).(map[string]any)
	if got := served.Components.Schemas[manifestComponent]; !reflect.DeepEqual(got, any(want)) {
		t.Errorf("%s is not the served manifest schema:\n got %v\nwant %v", manifestComponent, got, want)
	}

	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the served document is not JSON: %v", err)
	}
	const docURL = "https://example.invalid/openapi.json"
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(docURL, parsed); err != nil {
		t.Fatalf("add the document: %v", err)
	}
	schema, err := c.Compile(docURL + "#/components/schemas/" + manifestComponent)
	if err != nil {
		t.Fatalf("compile %s: %v", manifestComponent, err)
	}
	example, err := jsonschema.UnmarshalJSON(bytes.NewReader(imports.ExampleV1()))
	if err != nil {
		t.Fatalf("the example manifest is not JSON: %v", err)
	}
	if err := schema.Validate(example); err != nil {
		t.Errorf("the served example manifest does not match %s: %v", manifestComponent, err)
	}
	// The body of the whole request: the part params (its text) and the
	// part file, the manifest as the object its JSON encoding carries.
	body, err := c.Compile(docURL + "#/paths/~1api~1v1~1imports/post/requestBody/content/multipart~1form-data/schema")
	if err != nil {
		t.Fatalf("compile the multipart body of importIssues: %v", err)
	}
	request := func(manifest any) any {
		return map[string]any{"params": `{"dryRun":true}`, "file": manifest}
	}
	if err := body.Validate(request(example)); err != nil {
		t.Errorf("a request with the example manifest in file does not match the body: %v", err)
	}
	if err := body.Validate(request(string(imports.ExampleV1()))); err == nil {
		t.Error("a request with the manifest as a string in file matches the body: the part is not the parsed object")
	}
	// Each manifest is valid as it is, alone and as the part file of a
	// request, and refused both ways with the attribute nosuchattribute
	// added to its last item or edge.
	for _, c := range []struct {
		name, manifest, list string
	}{
		{"an item", `{"schema":"skein-import/v1","importId":"x","project":"p",
 "items":[{"key":"a","type":"task","title":"A"}]}`, "items"},
		{"an edge", `{"schema":"skein-import/v1","importId":"x","project":"p",
 "items":[{"key":"a","type":"task","title":"A"},{"key":"b","type":"task","title":"B"}],
 "edges":[{"from":"a","to":"b","type":"blocks"}]}`, "edges"},
	} {
		v, err := jsonschema.UnmarshalJSON(strings.NewReader(c.manifest))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err := schema.Validate(v); err != nil {
			t.Fatalf("%s: the manifest is refused before the change: %v", c.name, err)
		}
		if err := body.Validate(request(v)); err != nil {
			t.Fatalf("%s: the request is refused before the change: %v", c.name, err)
		}
		list := v.(map[string]any)[c.list].([]any)
		list[len(list)-1].(map[string]any)["nosuchattribute"] = json.Number("1")
		if err := schema.Validate(v); err == nil {
			t.Errorf("%s with an attribute the schema does not have is accepted", c.name)
		}
		if err := body.Validate(request(v)); err == nil {
			t.Errorf("a request whose manifest has %s with an attribute the schema does not have is accepted", c.name)
		}
	}
}

// rebased is v with every internal reference "#/…" moved under base, as the
// generator of the document carries a served schema.
func rebased(v any, base string) any {
	switch n := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, m := range n {
			if ref, ok := m.(string); ok && k == "$ref" && strings.HasPrefix(ref, "#/") {
				out[k] = base + ref[1:]
				continue
			}
			out[k] = rebased(m, base)
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, m := range n {
			out[i] = rebased(m, base)
		}
		return out
	}
	return v
}
