package imports

// upload_gaps_test.go — the refusals of a permission before any write, the
// failures of its statements, the one answer for an issue the caller cannot
// reach, and the reads of an upload that fail or meet a checksum without a
// snapshot key.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/testsupport"
)

// signFailure is an attachments.S3Access whose signing of a form fails.
type signFailure struct {
	formStub
	err error
}

func (s *signFailure) PresignedPostPolicy(context.Context, string, string, int64, time.Duration) (attachments.PostPolicy, error) {
	return attachments.PostPolicy{}, s.err
}

// uploadAttachmentsOf is the number of attachment rows of issue.
func uploadAttachmentsOf(t *testing.T, pool *pgxpool.Pool, issue string) int {
	t.Helper()
	return countOf(t, pool, `SELECT count(*) FROM attachments WHERE issue_id = $1`, issue)
}

// TestUploadGaps_RefusedBeforeAnyWrite — a permission with no target or
// two, a filename of one dot, a size of no bytes, no storage, or a form the
// storage fails to sign is refused with its own cause: no form is signed
// after the refusal of the request and no upload or attachment is written.
func TestUploadGaps_RefusedBeforeAnyWrite(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	issue := e.issue(e.p, e.pPrefix, "1", "open")
	signFail := errors.New("the storage failed to sign the form")
	for _, c := range []struct {
		name    string
		in      PermitInput
		storage func(*formStub) attachments.S3Access
		want    error
		signed  int
	}{
		{name: "no target", in: PermitInput{UserID: e.alice, Filename: "plan.json", SizeBytes: 10},
			want: ErrUploadTarget},
		{name: "a project and an issue", in: PermitInput{UserID: e.alice, ProjectID: &e.p, IssueID: issue,
			Filename: "plan.json", SizeBytes: 10}, want: ErrUploadTarget},
		{name: "a filename of one dot", in: projectPermit(e.alice, e.p, ".", 10), want: ErrUploadFilename},
		{name: "a filename of two dots", in: projectPermit(e.alice, e.p, "..", 10), want: ErrUploadFilename},
		{name: "a size of no bytes", in: projectPermit(e.alice, e.p, "plan.json", 0), want: ErrUploadSize},
		{name: "a negative size", in: projectPermit(e.alice, e.p, "plan.json", -1), want: ErrUploadSize},
		{name: "no storage", in: projectPermit(e.alice, e.p, "plan.json", 10),
			storage: func(*formStub) attachments.S3Access { return nil }, want: attachments.ErrStorageDisabled},
		{name: "a form the storage fails to sign", in: projectPermit(e.alice, e.p, "plan.json", 10),
			storage: func(*formStub) attachments.S3Access { return &signFailure{err: signFail} }, want: signFail},
	} {
		t.Run(c.name, func(t *testing.T) {
			up, stub := newUploads(e)
			if c.storage != nil {
				up.S3 = c.storage(stub)
			}
			uploads, atts := e.uploadsOf(e.alice), uploadAttachmentsOf(t, e.pool, issue)
			got, err := up.Permit(ctx, c.in)
			if !errors.Is(err, c.want) || got != (Permit{}) {
				t.Errorf("Permit(%s) = %+v, %v; want no permission and %v", c.name, got, err, c.want)
			}
			if n := len(stub.forms); n != 0 {
				t.Errorf("Permit(%s) signed %d forms, want none", c.name, n)
			}
			if n := e.uploadsOf(e.alice) - uploads; n != 0 {
				t.Errorf("Permit(%s) wrote %d uploads, want none", c.name, n)
			}
			if n := uploadAttachmentsOf(t, e.pool, issue) - atts; n != 0 {
				t.Errorf("Permit(%s) wrote %d attachments, want none", c.name, n)
			}
		})
	}
}

// TestUploadGaps_IssueOutOfReach — an issue that does not exist and an
// issue of a project the caller does not see are one answer,
// ErrIssueNotFound, with no attachment and no upload written.
func TestUploadGaps_IssueOutOfReach(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	up, _ := newUploads(e)
	hidden := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.hPrefix+"-1", "Seeded hidden", "open", 2)
	for _, c := range []struct{ name, issue string }{
		{"a missing issue", e.pPrefix + "-404"},
		{"an issue of a project the caller does not see", hidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			uploads, atts := e.uploadsOf(e.alice), uploadAttachmentsOf(t, e.pool, c.issue)
			_, err := up.Permit(ctx, PermitInput{UserID: e.alice, IssueID: c.issue, Filename: "plan.json", SizeBytes: 10})
			if !errors.Is(err, attachments.ErrIssueNotFound) {
				t.Errorf("Permit on %s = %v, want ErrIssueNotFound", c.name, err)
			}
			if n := e.uploadsOf(e.alice) - uploads; n != 0 {
				t.Errorf("Permit on %s wrote %d uploads, want none", c.name, n)
			}
			if n := uploadAttachmentsOf(t, e.pool, c.issue) - atts; n != 0 {
				t.Errorf("Permit on %s wrote %d attachments, want none", c.name, n)
			}
		})
	}
}

// uploadCancelled runs call while another transaction holds what hold
// takes, cancels the statement of call that waits on it (its SQL contains
// waiting) and returns the answer of call.
func uploadCancelled(t *testing.T, pool *pgxpool.Pool, hold string, holdArgs []any, waiting string,
	call func() error) error {
	t.Helper()
	ctx := context.Background()
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, hold, holdArgs...); err != nil {
		t.Fatalf("%s: %v", hold, err)
	}
	answer := make(chan error, 1)
	go func() { answer <- call() }()
	for deadline := time.Now().Add(30 * time.Second); ; {
		select {
		case err := <-answer:
			t.Fatalf("the call answered %v before its statement %q waited", err, waiting)
		default:
		}
		var cancelled int
		if err := pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM pg_stat_activity
 WHERE wait_event_type = 'Lock' AND pid <> pg_backend_pid() AND strpos(query, $1) > 0`, waiting).
			Scan(&cancelled); err != nil {
			t.Fatalf("cancelling the statement %q: %v", waiting, err)
		}
		if cancelled > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the statement %q did not come to wait", waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = holder.Rollback(ctx)
	select {
	case err := <-answer:
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not answer after its statement %q was cancelled", waiting)
	}
	return nil
}

// TestUploadGaps_StatementFailures — a statement of a permission that fails
// is the answer, with its cause (the cancelled statement), not a later
// failure of the transaction it broke; nothing of the permission stays.
func TestUploadGaps_StatementFailures(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	up, _ := newUploads(e)
	n := 0
	for _, c := range []struct {
		name, hold, waiting string
		holdArgs            []any
		attachment          bool
	}{
		{name: "the lock of the waiting uploads", hold: `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			holdArgs: []any{"skein.import_uploads:" + e.alice.String() + ":" + e.p.String()},
			waiting:  "pg_advisory_xact_lock(hashtextextended($1, 0))"},
		{name: "counting the waiting uploads", hold: `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`,
			waiting: "SELECT count(*) FROM import_uploads"},
		{name: "reading the issue", hold: `LOCK TABLE issues IN ACCESS EXCLUSIVE MODE`,
			waiting: "SELECT project_id FROM issues WHERE id = $1", attachment: true},
		{name: "inserting the upload", hold: `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`,
			waiting: "INSERT INTO import_uploads", attachment: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			n++
			issue := e.issue(e.p, e.pPrefix, "s"+string(rune('0'+n)), "open")
			in := projectPermit(e.alice, e.p, "plan.json", 10)
			if c.attachment {
				in = PermitInput{UserID: e.alice, IssueID: issue, Filename: "plan.json", SizeBytes: 10}
			}
			uploads, atts := e.uploadsOf(e.alice), uploadAttachmentsOf(t, e.pool, issue)
			var got Permit
			err := uploadCancelled(t, e.pool, c.hold, c.holdArgs, c.waiting, func() error {
				var err error
				got, err = up.Permit(ctx, in)
				return err
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "57014" || got != (Permit{}) {
				t.Errorf("Permit with a failure of %s = %+v, %v; want no permission and the cancelled statement as its cause",
					c.name, got, err)
			}
			if n := e.uploadsOf(e.alice) - uploads; n != 0 {
				t.Errorf("Permit with a failure of %s wrote %d uploads, want none", c.name, n)
			}
			if n := uploadAttachmentsOf(t, e.pool, issue) - atts; n != 0 {
				t.Errorf("Permit with a failure of %s wrote %d attachments, want none", c.name, n)
			}
		})
	}
}

// TestUploadGaps_FindUpload — a failed read of an upload is answered with
// its cause, not as a missing upload nor as an empty one; a waiting upload
// that has a checksum but no snapshot key yet names no snapshot.
func TestUploadGaps_FindUpload(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	up, _ := newUploads(e)
	got, err := up.Permit(ctx, projectPermit(e.alice, e.p, "plan.json", 10))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a failed read", func(t *testing.T) {
		failure := errors.New("a failure injected into the read of the upload")
		db := newInjDB(e.pool, injRule{sql: "FROM import_uploads", err: failure})
		u, err := FindUpload(ctx, db, got.UploadID, e.alice)
		db.st.wantFired(t)
		if !errors.Is(err, failure) || errors.Is(err, ErrUploadNotFound) || u.ID != uuid.Nil {
			t.Errorf("FindUpload with a failed read = %+v, %v; want that failure as its cause", u, err)
		}
	})

	t.Run("a checksum without a snapshot key", func(t *testing.T) {
		sum := make([]byte, 32)
		sum[0] = 7
		e.exec(`UPDATE import_uploads SET snapshot_sha256 = $2, snapshot_key = NULL WHERE id = $1`, got.UploadID, sum)
		u, err := FindUpload(ctx, e.pool, got.UploadID, e.alice)
		if err != nil {
			t.Fatalf("FindUpload: %v", err)
		}
		if u.ID != got.UploadID || u.State != "waiting" || u.SnapshotKey != "" || u.SnapshotSHA256 != ([32]byte{}) {
			t.Errorf("FindUpload of a waiting upload with a checksum and no key = %+v; want it waiting with no snapshot", u)
		}
	})
}
