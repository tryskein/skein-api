package handler

import (
	"log/slog"
	"net/http"

	"skein-api/internal/imports"
)

// The documents of the issue-tree import format, served by the MCP listener
// without a credential. Each is a file of the repository embedded once in
// internal/imports; the handlers write those bytes unchanged, so the published
// document and the file are the same.

// AgentImportManifestSchema handles GET
// /agent/v1/schemas/skein-import/v1/manifest.schema.json.
//
// @Summary      Serve the JSON Schema of the import manifest, version 1
// @Description  Returns the JSON Schema (draft 2020-12) of a skein-import/v1
// @Description  manifest: the members of the manifest, of an item and of an
// @Description  edge, their types and formats. A member whose value is null
// @Description  counts as absent. Rules that join several members (keys,
// @Description  parents, cycles, close targets, the gate of an edge, ids in
// @Description  custom projects) are checked by the import and reported with
// @Description  the codes of the catalogue (errors.json). The body is the
// @Description  file of the server build, the same bytes for every caller.
// @Description  The route is public: it needs no credential and ignores any
// @Description  it is sent. Served by the MCP listener; GET only.
// @Tags         agent-import
// @Produce      json
// @Success      200  {object}  object  "JSON Schema of the manifest"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Router       /agent/v1/schemas/skein-import/v1/manifest.schema.json [get]
func AgentImportManifestSchema(w http.ResponseWriter, r *http.Request) {
	writeImportDocument(w, r, imports.ManifestSchemaV1())
}

// AgentImportExample handles GET /agent/v1/schemas/skein-import/v1/example.json.
//
// @Summary      Serve an example import manifest, version 1
// @Description  Returns a valid skein-import/v1 manifest: a tree under an
// @Description  existing parent, an item closed as superseded with a close
// @Description  target, and edges to an item of the manifest and to an
// @Description  existing issue. The body is the file of the server build. The
// @Description  route is public: it needs no credential and ignores any it is
// @Description  sent. Served by the MCP listener; GET only.
// @Tags         agent-import
// @Produce      json
// @Success      200  {object}  object  "example manifest"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Router       /agent/v1/schemas/skein-import/v1/example.json [get]
func AgentImportExample(w http.ResponseWriter, r *http.Request) {
	writeImportDocument(w, r, imports.ExampleV1())
}

// AgentImportErrors handles GET /agent/v1/schemas/skein-import/errors.json.
//
// @Summary      Serve the catalogue of import codes
// @Description  Returns every error and warning code of the issue-tree
// @Description  import with its class (input, format, semantic, conflict,
// @Description  execution, warning), whether a repeat of the same call may
// @Description  succeed (retryable) and the action the client takes. Codes
// @Description  are stable and the catalogue is only extended. The body is
// @Description  the file of the server build. The route is public: it needs
// @Description  no credential and ignores any it is sent. Served by the MCP
// @Description  listener; GET only.
// @Tags         agent-import
// @Produce      json
// @Success      200  {object}  object  "catalogue of codes"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Router       /agent/v1/schemas/skein-import/errors.json [get]
func AgentImportErrors(w http.ResponseWriter, r *http.Request) {
	writeImportDocument(w, r, imports.CatalogueJSON())
}

func writeImportDocument(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		slog.WarnContext(r.Context(), "import document: write response failed", "path", r.URL.Path, "error", err)
	}
}
