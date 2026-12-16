package publicapi

// issues_author_test.go — resolveAuthor of listIssues: a failure to read the
// users other than "no such user" is returned as the error, not taken for
// an unknown author (an empty list) nor for a known one without an id.

import (
	"context"
	"errors"
	"testing"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
	"skein-api/internal/users"
)

// TestResolveAuthor_ReturnsAFailedRead — the context is cancelled before the
// call, so the read of the username fails and the failure is not
// users.ErrUserNotFound: the error comes back, known is false, no id.
func TestResolveAuthor_ReturnsAFailedRead(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	a := &issuesAPI{users: users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	id, known, err := a.resolveAuthor(ctx, listIssuesFilters{authorName: "someone"})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancellation of the read", err)
	}
	if errors.Is(err, users.ErrUserNotFound) {
		t.Error("a failed read is reported as an unknown user")
	}
	if known {
		t.Error("known = true for a failed read")
	}
	if id != nil {
		t.Errorf("id = %v, want none", *id)
	}
}
