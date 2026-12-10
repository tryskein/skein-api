package imports

// present.go — the answer of an import call as both entries give it (MCP
// skein_import and the public REST API): «in progress», or the outcome read
// from the rendering of a fresh link issued to the caller (R-5), with the
// refusal code and the retryability of a failure decided here once, so the
// two adapters shape one decision and never decide it twice.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"skein-api/internal/errcode"
)

// Presentation is the answer of an outcome.
type Presentation struct {
	// Running — the record runs: ImportID and RetryAfter are the answer,
	// nothing else is set.
	Running    bool
	ImportID   string
	RetryAfter time.Duration
	// Document is the rendering the link reads, byte for byte as the result
	// file serves it; Doc is the same decoded.
	Document []byte
	Doc      ResultDocument
	// Link is the fresh link to Document issued to the reader.
	Link ResultToken
	// Refused tells a refusal with a report: Code is its code
	// (import_rejected, import_failed, sha256_mismatch, import_id_conflict,
	// import_options_conflict, or the refusal of the project). A result
	// (succeeded, partial) and a valid dry run are not refused.
	Refused bool
	Code    errcode.Code
	// Retryable is set for import_failed only: whether the same call may
	// succeed when it is sent again unchanged (FailureRetryable over the
	// codes of every finding of the snapshot).
	Retryable *bool
}

// Present answers out to reader: «in progress» as it is, any other outcome
// through a fresh link to its rendering — the rendering the token was
// issued from, as stored, so the answer and the file the link reads say
// the same without reading it again (INV-31). An error of Link is returned
// as it is (a refusal of RefusalOf or a failure).
func (e *Intake) Present(ctx context.Context, out Outcome, reader Reader) (Presentation, error) {
	if out.Kind == OutcomeRunning {
		return Presentation{Running: true, ImportID: out.ImportID, RetryAfter: out.RetryAfter}, nil
	}
	link, err := e.Link(ctx, out, reader)
	if err != nil {
		return Presentation{}, err
	}
	body := link.Document
	p := Presentation{Document: body, Link: link}
	if err := json.Unmarshal(body, &p.Doc); err != nil {
		return Presentation{}, fmt.Errorf("decoding the import result: %w", err)
	}
	p.ImportID = p.Doc.ImportID
	switch p.Doc.State {
	case ResultSucceeded, ResultPartial, ResultValid:
		return p, nil
	}
	p.Refused = true
	switch {
	case p.Doc.State == ResultFailed:
		p.Code = errcode.ImportFailed
		// Every finding of the failure decides, not the ones the rendering
		// carries.
		r := FailureRetryable(link.FindingCodes)
		p.Retryable = &r
	case out.Code != "":
		c, ok := errcode.Lookup(out.Code)
		if !ok {
			return Presentation{}, fmt.Errorf("the import answered with code %q outside errcode", out.Code)
		}
		p.Code = c
	default:
		p.Code = errcode.ImportRejected
	}
	return p, nil
}

// errNoResults — the intake was built without the results that issue links.
var errNoResults = errors.New("the import intake has no results to issue links")

// Message is the message of a refusal with a report, for a human.
func (p Presentation) Message() string {
	switch p.Code {
	case errcode.ImportFailed:
		return fmt.Sprintf("the import failed with %s; nothing of it is left", errorsCount(p.Doc.ErrorCount))
	case errcode.ImportRejected:
		return fmt.Sprintf("the manifest has %s; nothing was written", errorsCount(p.Doc.ErrorCount))
	}
	return "the call was refused; nothing was written"
}

// errorsCount is n with the word error, singular for one.
func errorsCount(n int) string {
	if n == 1 {
		return "1 error"
	}
	return fmt.Sprintf("%d errors", n)
}
