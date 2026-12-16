package publicapi

// agenda_caller_test.go — getAgenda when the owner of the key is gone by the
// time the handler reads him (deleted after the key was authenticated): the
// answer is the 404 user_not_found the operation documents, never a summary
// of a user with no name, email or role.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/agenda"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// TestGetAgenda_CallerGoneIsUserNotFound — the request carries a user id and
// a key id, as the key chain leaves them, but no users row has that id.
func TestGetAgenda_CallerGoneIsUserNotFound(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	issuesStore := issues.NewStore(pool)
	a := &agendaAPI{
		issuesAPI: &issuesAPI{pool: pool, issues: issuesStore},
		sections:  agenda.NewDeps(pool, issuesStore, dependencies.NewStore(pool)),
	}
	ctx := auth.WithAPIKeyID(auth.WithUserID(context.Background(), uuid.New()), uuid.New())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/me/agenda", nil)
	rec := httptest.NewRecorder()

	a.getAgenda(rec, req)

	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &problem)
	if rec.Code != http.StatusNotFound || problem.Code != "user_not_found" {
		t.Errorf("getAgenda of a caller with no users row = %d %.400s, want 404 user_not_found", rec.Code, rec.Body.String())
	}
}
