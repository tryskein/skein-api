package imports

// upload_test.go — matrix rows 37 and 38: the "permission" action of the
// import (R-3, R-4, INV-21, INV-23, SC-019). Path (b) is an upload under a
// project bound to the project and to the uploading user; path (a) is a
// pending attachment of an issue. The storage is a stub that records the
// arguments of the form it signs.

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/attachments"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

type signedForm struct {
	key, contentType string
	size             int64
	ttl              time.Duration
}

// formStub implements attachments.S3Access: it records every form it signs.
type formStub struct {
	mu    sync.Mutex
	forms []signedForm
}

func (s *formStub) PresignedPostPolicy(_ context.Context, key, contentType string, size int64, ttl time.Duration) (attachments.PostPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forms = append(s.forms, signedForm{key, contentType, size, ttl})
	return attachments.PostPolicy{URL: "https://storage.test/bucket", Fields: map[string]string{"key": key, "policy": "p"}}, nil
}
func (s *formStub) PresignedGetURL(context.Context, string, string, time.Duration) (string, error) {
	return "", errors.New("not used")
}
func (s *formStub) RemoveObject(context.Context, string) error { return errors.New("not used") }
func (s *formStub) StatObject(context.Context, string) error   { return errors.New("not used") }
func (s *formStub) ListKeys(context.Context, string, func(string) error) error {
	return errors.New("not used")
}

func (s *formStub) last() signedForm {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forms[len(s.forms)-1]
}

const testAgentURL = "https://agents.test"

func newUploads(e *dbEnv) (*Uploads, *formStub) {
	stub := &formStub{}
	return &Uploads{Pool: e.pool, S3: stub, Bucket: "skein-attachments", FormTTL: 15 * time.Minute,
		AgentPublicURL: testAgentURL}, stub
}

func (e *dbEnv) uploadsOf(user uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM import_uploads WHERE created_by = $1`, user).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func projectPermit(user, project uuid.UUID, name string, size int64) PermitInput {
	return PermitInput{UserID: user, ProjectID: &project, Filename: name, SizeBytes: size}
}

// TestPermit_ProjectPath — row 37.
func TestPermit_ProjectPath(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	up, stub := newUploads(e)

	t.Run("no right", func(t *testing.T) {
		_, err := up.Permit(ctx, projectPermit(e.carol, e.p, "plan.json", 100))
		if !errors.Is(err, projects.ErrProjectNotVisible) {
			t.Errorf("a user outside the project: %v, want a refusal", err)
		}
		if n := e.uploadsOf(e.carol); n != 0 {
			t.Errorf("refused permission wrote %d uploads", n)
		}
	})

	t.Run("filename", func(t *testing.T) {
		for _, name := range []string{strings.Repeat("a", 101), "plan one.json", "plan/one.json", "plän.json", "", "..", "run.exe"} {
			if _, err := up.Permit(ctx, projectPermit(e.alice, e.p, name, 100)); !errors.Is(err, ErrUploadFilename) {
				t.Errorf("filename %q: %v, want validation_error", name, err)
			}
		}
		if err := CheckUploadFilename(strings.Repeat("a", 95) + ".json"); err != nil {
			t.Errorf("a filename of 100 characters: %v", err)
		}
	})

	t.Run("too large before any write", func(t *testing.T) {
		before := e.uploadsOf(e.alice)
		_, err := up.Permit(ctx, projectPermit(e.alice, e.p, "plan.json", MaxManifestBytes+1))
		if !errors.Is(err, ErrUploadTooLarge) {
			t.Errorf("sizeBytes past the limit: %v, want import_too_large", err)
		}
		if n := e.uploadsOf(e.alice); n != before {
			t.Errorf("import_too_large wrote uploads: %d → %d", before, n)
		}
	})

	t.Run("answer, stored digest and the signed form", func(t *testing.T) {
		now := time.Date(2026, 1, 2, 3, 4, 5, 987654321, time.UTC)
		setSeam(t, &up.now, func() time.Time { return now })
		wantExpiry := now.Add(up.FormTTL).Truncate(time.Microsecond)
		got, err := up.Permit(ctx, projectPermit(e.bob, e.p, "plan.json", MaxManifestBytes))
		if err != nil {
			t.Fatalf("Permit: %v", err)
		}
		if got.UploadID == uuid.Nil || got.DescriptorURL != testAgentURL+"/agent/v1/import-upload" ||
			got.HelperURL != testAgentURL+"/agent/v1/import-helper" ||
			!got.ExpiresAt.Equal(wantExpiry) {
			t.Errorf("answer: upload %s, descriptor %q, helper %q, expiry %s",
				got.UploadID, got.DescriptorURL, got.HelperURL, got.ExpiresAt)
		}
		if !strings.HasPrefix(got.Token, DescriptorTokenTag) || len(got.Token) != 47 {
			t.Errorf("descriptor token length %d, want the %s prefix and 43 encoded characters", len(got.Token), DescriptorTokenTag)
		}
		var digest []byte
		var row string
		var storedExpiry time.Time
		if err := e.pool.QueryRow(ctx, `
SELECT descriptor_token_digest, row_to_json(u)::text, form_expires_at FROM import_uploads u WHERE id = $1`,
			got.UploadID).Scan(&digest, &row, &storedExpiry); err != nil {
			t.Fatal(err)
		}
		if !storedExpiry.Equal(wantExpiry) {
			t.Errorf("stored expiry %s, want %s", storedExpiry, wantExpiry)
		}
		want := sha256.Sum256([]byte(got.Token))
		if string(digest) != string(want[:]) {
			t.Error("the stored digest is not the sha256 of the token")
		}
		if strings.Contains(row, got.Token) || strings.Contains(row, strings.TrimPrefix(got.Token, DescriptorTokenTag)) {
			t.Error("the plaintext token is stored")
		}
		f := stub.last()
		if f.key != "imports/up/"+got.UploadID.String() || f.contentType != "application/json" || f.size != MaxManifestBytes {
			t.Errorf("signed form %+v", f)
		}
	})

	t.Run("waiting uploads per user in a project", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, e.pool, "")
		testsupport.AddProjectMember(t, e.pool, e.p, u, "member")
		other, _ := testsupport.SeedUser(t, e.pool, "")
		testsupport.AddProjectMember(t, e.pool, e.p, other, "member")
		second, _ := testsupport.SeedProject(t, e.pool, u, "impsec")
		const waitingLimit = 10
		for i := 0; i < waitingLimit; i++ {
			if _, err := up.Permit(ctx, projectPermit(u, e.p, "plan.json", 10)); err != nil {
				t.Fatalf("permission %d of %d: %v", i+1, waitingLimit, err)
			}
		}
		if _, err := up.Permit(ctx, projectPermit(u, e.p, "plan.json", 10)); !errors.Is(err, ErrUploadLimit) {
			t.Errorf("permission %d: %v, want upload_limit_exceeded", waitingLimit+1, err)
		}
		if _, err := up.Permit(ctx, projectPermit(other, e.p, "plan.json", 1)); err != nil {
			t.Errorf("another user in the same project: %v", err)
		}
		if _, err := up.Permit(ctx, projectPermit(u, second, "plan.json", 10)); err != nil {
			t.Errorf("the same user in another project: %v", err)
		}
	})
}

// TestPermit_BoundUploads — row 38.
func TestPermit_BoundUploads(t *testing.T) {
	e := newDBEnv(t)
	ctx := context.Background()
	up, stub := newUploads(e)

	t.Run("path (a) is a pending attachment of the issue", func(t *testing.T) {
		issue := e.issue(e.p, e.pPrefix, "1", "open")
		got, err := up.Permit(ctx, PermitInput{UserID: e.alice, IssueID: issue, Filename: "plan.json", SizeBytes: 77})
		if err != nil {
			t.Fatalf("Permit: %v", err)
		}
		var (
			status, key, kind string
			attachmentID      uuid.UUID
		)
		if err := e.pool.QueryRow(ctx, `
SELECT a.status, a.s3_key, u.kind, a.id
  FROM import_uploads u JOIN attachments a ON a.id = u.attachment_id
 WHERE u.id = $1 AND a.issue_id = $2`, got.UploadID, issue).Scan(&status, &key, &kind, &attachmentID); err != nil {
			t.Fatalf("the attachment of the upload: %v", err)
		}
		if status != attachments.StatusPending || key != "imports/up/"+got.UploadID.String() || kind != UploadKindAttachment {
			t.Errorf("attachment %s %s kind %s", status, key, kind)
		}
		if f := stub.last(); f.key != key {
			t.Errorf("signed key %s, attachment key %s", f.key, key)
		}

		// Another user's pending attachment is not found for him.
		if _, err := FindUpload(ctx, e.pool, got.UploadID, e.bob); !errors.Is(err, ErrUploadNotFound) {
			t.Errorf("bob reading alice's pending attachment upload: %v, want upload_not_found", err)
		}
		if u, err := FindUpload(ctx, e.pool, got.UploadID, e.alice); err != nil || u.AttachmentID == nil || *u.AttachmentID != attachmentID {
			t.Errorf("alice reading her upload: %+v, %v", u, err)
		}
	})

	t.Run("path (a) at the attachment cap of the issue", func(t *testing.T) {
		issue := e.issue(e.p, e.pPrefix, "2", "open")
		for i := 0; i < attachments.HardPerIssueCap; i++ {
			testsupport.SeedAttachment(t, e.pool, issue, e.alice, attachments.StatusReady)
		}
		_, err := up.Permit(ctx, PermitInput{UserID: e.alice, IssueID: issue, Filename: "plan.json", SizeBytes: 77})
		var lim *attachments.ErrLimitExceeded
		if !errors.As(err, &lim) {
			t.Errorf("at the cap: %v, want attachment_limit_exceeded", err)
		}
	})

	t.Run("path (b) of one user is not found for another", func(t *testing.T) {
		got, err := up.Permit(ctx, projectPermit(e.alice, e.p, "plan.json", 10))
		if err != nil {
			t.Fatalf("Permit: %v", err)
		}
		_, other := FindUpload(ctx, e.pool, got.UploadID, e.bob)
		_, missing := FindUpload(ctx, e.pool, uuid.New(), e.bob)
		if !errors.Is(other, ErrUploadNotFound) || !errors.Is(missing, ErrUploadNotFound) || other.Error() != missing.Error() {
			t.Errorf("another user's upload %v, a missing one %v: want one upload_not_found", other, missing)
		}
		if u, err := FindUpload(ctx, e.pool, got.UploadID, e.alice); err != nil || u.ProjectID != e.p || u.Kind != UploadKindProject {
			t.Errorf("alice reading her upload: %+v, %v", u, err)
		}
	})
}
