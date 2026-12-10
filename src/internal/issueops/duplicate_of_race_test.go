package issueops

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
)

// TestMapDuplicateOfEdgeError_LostRace — the duplicates edge of duplicateOf
// that kept losing its serialization races answers the retryable
// serialization_retry, as every other inline edge does, not internal_error.
func TestMapDuplicateOfEdgeError_LostRace(t *testing.T) {
	race := fmt.Errorf("%w: %w", dependencies.ErrSerializationRetry, fmt.Errorf("SQLSTATE 40001"))
	err := &issues.ErrInlineDepFailed{Index: 2, ToID: "demo-7", Type: dependencies.DepDuplicates, Err: race}
	f := MapDuplicateOfEdgeError(context.Background(), err, 2, "demo-7", uuid.New())
	if f == nil || f.Code != ErrCodeSerializationRetry || f.Fields["duplicateOf"] != "demo-7" {
		t.Errorf("the lost race of the duplicates edge maps to %+v, want %s naming duplicateOf", f, ErrCodeSerializationRetry)
	}
}
