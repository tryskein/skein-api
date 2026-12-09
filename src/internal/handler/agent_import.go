package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"skein-api/internal/errcode"
	"skein-api/internal/imports"
)

// ImportDescriptorReader reads the upload form a descriptor token names
// (imports.Uploads.Descriptor).
type ImportDescriptorReader interface {
	Descriptor(ctx context.Context, token string) (imports.Descriptor, error)
}

// ImportResultReader reads the rendering a result token points at
// (imports.Results.Read).
type ImportResultReader interface {
	Read(ctx context.Context, token string) ([]byte, error)
}

// The fixed answers of the two token routes. A missing, malformed, unknown,
// expired or foreign token gets the same status and the same body, so a
// caller learns nothing about why a token does not open anything (INV-21).
const (
	importUploadNotFoundMessage = "the upload form is not available for this token"
	importResultNotFoundMessage = "the import result is not available for this token"
	importResultUnavailableMsg  = "the import result cannot be read now; download it again later"
	importUploadUnavailableMsg  = "the upload form cannot be read now; request it again later"
)

// AgentImportUpload serves GET /agent/v1/import-upload.
type AgentImportUpload struct {
	Uploads ImportDescriptorReader
}

// ServeHTTP handles GET /agent/v1/import-upload.
//
// @Summary      Serve the upload form of an import manifest
// @Description  Returns the signed storage form of one upload, for the script
// @Description  that posts the manifest file straight to storage. The
// @Description  descriptor token the upload permission of skein_import
// @Description  returned is sent in the X-Skein-Import-Token header; it is
// @Description  never read from the URL, from Authorization or from
// @Description  X-Skein-Api-Key, and an API key is not a descriptor token.
// @Description  The token reads the form of its own upload only, while the
// @Description  upload waits for its file and the form has not expired.
// @Description
// @Description  The answer is the storage address (url), the fields of the
// @Description  form (fields) and the moment the form expires (expiresAt).
// @Description  The file is posted to url as multipart/form-data with every
// @Description  field and the file last. The request changes nothing; it may
// @Description  be repeated until the form expires. Responses are not cached.
// @Description
// @Description  A missing, malformed, unknown or expired token, a token of
// @Description  an upload that no longer waits for its file, a token
// @Description  outside the header and the header sent more than once all
// @Description  get the same answer: 422 with code
// @Description  upload_not_found. Served by the MCP listener; GET only.
// @Tags         agent-import
// @Produce      json
// @Security     ImportTokenAuth
// @Param        X-Skein-Import-Token  header  string  true  "descriptor token of the upload (sku_ followed by 43 characters)"
// @Success      200  {object}  imports.Descriptor  "the upload form"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Failure      422  {object}  map[string]any  "no upload form for this token (code upload_not_found)"
// @Failure      503  {object}  map[string]any  "the form cannot be read now (code database_unavailable, retryable)"
// @Router       /agent/v1/import-upload [get]
func (h AgentImportUpload) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	d, err := h.Uploads.Descriptor(r.Context(), importToken(r))
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, d)
	case errors.Is(err, imports.ErrUploadNotFound):
		writeProblem(w, http.StatusUnprocessableEntity, errcode.UploadNotFound.String(), importUploadNotFoundMessage, nil)
	default:
		slog.ErrorContext(r.Context(), "import upload descriptor: read failed", "error", err.Error())
		writeProblem(w, http.StatusServiceUnavailable, errcode.DatabaseUnavailable.String(), importUploadUnavailableMsg,
			map[string]any{"retryable": true})
	}
}

// AgentImportResult serves GET /agent/v1/import-result.
type AgentImportResult struct {
	Results ImportResultReader
}

// ServeHTTP handles GET /agent/v1/import-result.
//
// @Summary      Serve the result file of an import
// @Description  Returns the result file or report of an import: the snapshot
// @Description  of one pass, rendered for the caller the link was issued to
// @Description  when skein_import issued it. The result token is sent in the
// @Description  X-Skein-Import-Token header; it is never read from the URL,
// @Description  from Authorization or from X-Skein-Api-Key, and an API key
// @Description  is not a result token.
// @Description
// @Description  A token always returns the same document until it expires:
// @Description  a later pass, a later change of visibility or a later call of
// @Description  skein_import does not change what an issued token returns.
// @Description  The request changes nothing. Responses are not cached.
// @Description
// @Description  A missing, malformed, unknown or expired token, a token
// @Description  outside the header and the header sent more than once all
// @Description  get the same answer: 422 with code
// @Description  result_not_found. When the stored result cannot be read at
// @Description  the moment, the answer is 503 with code result_unavailable
// @Description  and retryable true; the same token works again once it can.
// @Description  Served by the MCP listener; GET only.
// @Tags         agent-import
// @Produce      json
// @Security     ImportTokenAuth
// @Param        X-Skein-Import-Token  header  string  true  "result token (skr_ followed by 43 characters)"
// @Success      200  {object}  object  "result file (schema skein-import-result/v1)"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Failure      422  {object}  map[string]any  "no result for this token (code result_not_found)"
// @Failure      503  {object}  map[string]any  "the result cannot be read now (code result_unavailable, retryable)"
// @Router       /agent/v1/import-result [get]
func (h AgentImportResult) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	doc, err := h.Results.Read(r.Context(), importToken(r))
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, werr := w.Write(doc); werr != nil {
			slog.WarnContext(r.Context(), "import result: write response failed", "error", werr.Error())
		}
	case errors.Is(err, imports.ErrResultTokenInvalid):
		writeProblem(w, http.StatusUnprocessableEntity, errcode.ResultNotFound.String(), importResultNotFoundMessage, nil)
	default:
		slog.ErrorContext(r.Context(), "import result: read failed", "error", err.Error())
		writeProblem(w, http.StatusServiceUnavailable, errcode.ResultUnavailable.String(), importResultUnavailableMsg,
			map[string]any{"retryable": true})
	}
}

// importToken is the token of X-Skein-Import-Token when the header is sent
// exactly once; sent more than once it is no token, and the request gets
// the same answer as one with a missing or wrong token.
func importToken(r *http.Request) string {
	values := r.Header.Values(imports.TokenHeader)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}
