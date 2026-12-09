// Package imports is the issue-tree import: a manifest of items and edges
// applied to a project as one operation (skein_import and /api/v1/imports).
package imports

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"skein-api/internal/errcode"
)

// catalogueJSON is the published catalogue of codes, served as is at
// /agent/v1/schemas/skein-import/errors.json.
//
//go:embed assets/errors.json
var catalogueJSON []byte

// CatalogueJSON returns the bytes of the published catalogue of codes. The
// slice is a copy.
func CatalogueJSON() []byte {
	out := make([]byte, len(catalogueJSON))
	copy(out, catalogueJSON)
	return out
}

// The classes of the catalogue (FR-010).
const (
	ClassInput     = "input"
	ClassFormat    = "format"
	ClassSemantic  = "semantic"
	ClassConflict  = "conflict"
	ClassExecution = "execution"
	ClassWarning   = "warning"
)

// The warnings of the import: reported in the response, never a refusal, so
// they are not codes of errcode.
const (
	WarningDupCheckDegraded     = "dup_check_degraded"
	WarningExternalRefDuplicate = "external_ref_duplicate"
)

// Entry is one code of the catalogue.
type Entry struct {
	Code      string `json:"code"`
	Class     string `json:"class"`
	Retryable bool   `json:"retryable"`
	Action    string `json:"action"`
}

type catalogueDoc struct {
	Schema  string            `json:"schema"`
	Classes map[string]string `json:"classes"`
	Codes   []Entry           `json:"codes"`
}

// codes is every errcode code the import answers with, its own and those it
// shares with the other operations. The catalogue lists exactly these plus
// the warnings.
var codes = []errcode.Code{
	errcode.DryRunRequiresFile,
	errcode.UploadNotFound,
	errcode.UploadMissing,
	errcode.UploadSnapshotGone,
	errcode.UploadSizeMismatch,
	errcode.UploadProjectMismatch,
	errcode.UploadLimitExceeded,
	errcode.ImportTooLarge,
	errcode.ImportRateLimited,
	errcode.Sha256Mismatch,
	errcode.ProjectMismatch,
	errcode.ImportNotFound,
	errcode.ResultNotFound,
	errcode.AttachmentImportPending,
	errcode.ProjectNotFound,
	errcode.InsufficientScope,
	errcode.Forbidden,
	errcode.AttachmentLimitExceeded,
	errcode.SchemaUnsupported,
	errcode.UnknownField,
	errcode.DuplicateJSONField,
	errcode.ValidationError,
	errcode.ImportRejected,
	errcode.ParentCycle,
	errcode.UnitOrderCycle,
	errcode.GateNotAllowed,
	errcode.DependencySelfReference,
	errcode.DuplicateEdge,
	errcode.CloseTargetConflict,
	errcode.IDNotAllowed,
	errcode.IDRequired,
	errcode.IDTaken,
	errcode.ParentNotFound,
	errcode.IssueNotFound,
	errcode.ParentClosed,
	errcode.NestedStandingForbidden,
	errcode.BlockerTargetStanding,
	errcode.DependencyCycle,
	errcode.CloseOutcomeLinkRequired,
	errcode.AssigneeNotAllowed,
	errcode.ComponentsWrongProject,
	errcode.ImportInProgress,
	errcode.ImportIDConflict,
	errcode.ImportOptionsConflict,
	errcode.ImportFailed,
	errcode.ImportTimeout,
	errcode.ImportPrecheckTimeout,
	errcode.ImportGrantRevoked,
	errcode.StorageQuotaExceeded,
	errcode.TargetDeleted,
	errcode.LinkChangedAfterImport,
	errcode.ResultUnavailable,
	errcode.ImportAdmissionClosed,
}

var warnings = []string{WarningDupCheckDegraded, WarningExternalRefDuplicate}

var (
	seamMu sync.Mutex
	// outside holds codes a test adds to the import's set without a
	// catalogue entry (WithCodeOutsideCatalogue).
	outside []errcode.Code
)

// Codes returns every errcode code the import answers with. The slice is a
// copy.
func Codes() []errcode.Code {
	seamMu.Lock()
	defer seamMu.Unlock()
	out := make([]errcode.Code, 0, len(codes)+len(outside))
	out = append(out, codes...)
	return append(out, outside...)
}

// Warnings returns the warning codes of the import. The slice is a copy.
func Warnings() []string {
	return append([]string(nil), warnings...)
}

// WithCodeOutsideCatalogue adds c to the set Codes returns until the returned
// function is called. It exists for tests: with it MustCoverCatalogue, and the
// registration that calls it, must panic.
func WithCodeOutsideCatalogue(c errcode.Code) (restore func()) {
	seamMu.Lock()
	defer seamMu.Unlock()
	outside = append(outside, c)
	return func() {
		seamMu.Lock()
		defer seamMu.Unlock()
		for i := len(outside) - 1; i >= 0; i-- {
			if outside[i] == c {
				outside = append(outside[:i], outside[i+1:]...)
				return
			}
		}
	}
}

// Catalogue parses the embedded catalogue. It panics when the embedded file
// does not parse: the file ships with the binary.
func Catalogue() []Entry {
	var doc catalogueDoc
	if err := json.Unmarshal(catalogueJSON, &doc); err != nil {
		panic(fmt.Sprintf("imports: catalogue does not parse: %v", err))
	}
	return doc.Codes
}

// MustCoverCatalogue panics unless the catalogue and the codes of the import
// agree: every code of Codes has exactly one entry, with a class of the
// catalogue other than warning, an action and retryable equal to the
// transience of the code; every warning of Warnings has an entry of class
// warning; and the catalogue has no other entry.
//
// Panic, not an error return, like mcptools.MustCoverKeyRights: it runs once
// at process start, from the registration of the MCP surface.
func MustCoverCatalogue() {
	if err := checkCatalogue(Catalogue(), Codes(), Warnings()); err != nil {
		panic("imports: " + err.Error())
	}
}

func checkCatalogue(entries []Entry, set []errcode.Code, warns []string) error {
	byCode := make(map[string]Entry, len(entries))
	for _, e := range entries {
		if _, dup := byCode[e.Code]; dup {
			return fmt.Errorf("catalogue lists %q twice", e.Code)
		}
		if e.Action == "" {
			return fmt.Errorf("catalogue entry %q has no action", e.Code)
		}
		switch e.Class {
		case ClassInput, ClassFormat, ClassSemantic, ClassConflict, ClassExecution, ClassWarning:
		default:
			return fmt.Errorf("catalogue entry %q has class %q outside the catalogue classes", e.Code, e.Class)
		}
		byCode[e.Code] = e
	}

	expected := make(map[string]bool, len(set)+len(warns))
	for _, c := range set {
		name := c.String()
		expected[name] = true
		e, ok := byCode[name]
		if !ok {
			return fmt.Errorf("code %q of the import has no catalogue entry", name)
		}
		if e.Class == ClassWarning {
			return fmt.Errorf("code %q is an error but the catalogue classes it as a warning", name)
		}
		if e.Retryable != c.Transient() {
			return fmt.Errorf("catalogue entry %q has retryable=%t, errcode transience says %t", name, e.Retryable, c.Transient())
		}
	}
	for _, w := range warns {
		expected[w] = true
		e, ok := byCode[w]
		if !ok {
			return fmt.Errorf("warning %q has no catalogue entry", w)
		}
		if e.Class != ClassWarning {
			return fmt.Errorf("warning %q has class %q in the catalogue", w, e.Class)
		}
	}

	var extra []string
	for name := range byCode {
		if !expected[name] {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return fmt.Errorf("catalogue lists codes the import does not answer with: %v", extra)
	}
	return nil
}
