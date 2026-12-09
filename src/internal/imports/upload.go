package imports

// upload.go — the "permission" action of skein_import (R-3, R-4, INV-21,
// INV-23): an upload of a manifest that bypasses the model and skein-api.
//
// Path (b) creates an upload under a project, bound to the project and to
// the uploading user. Path (a) creates a pending attachment of an issue
// whose object is the upload; only the import confirms it. Both sign a
// storage POST form for exactly the declared size, one object key under
// imports/up/ and the JSON content type, and return a narrow short-lived
// descriptor token that reads that form only. The token is stored as its
// sha256 digest; the plaintext leaves this package once, in the answer.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
	"skein-api/internal/projects"
)

// Published limits of the upload (FR-012).
const (
	// MaxWaitingUploads is the most uploads without an issue one user has
	// waiting for their bytes in one project at a time.
	MaxWaitingUploads = 10
	// UploadContentType is the one content type the upload form accepts.
	UploadContentType = "application/json"
	// UploadFilenameMaxLength is the longest filename of a permission.
	UploadFilenameMaxLength = 100
	// DescriptorTokenTag prefixes every descriptor token: it is neither an
	// API key (ska_) nor a monitor token (skm_), so it authenticates
	// nowhere else.
	DescriptorTokenTag = "sku_"
	// descriptorTokenRandomBytes is the entropy of a descriptor token.
	descriptorTokenRandomBytes = 32
	// DescriptorTokenLength is the fixed length of a descriptor token.
	DescriptorTokenLength = len(DescriptorTokenTag) + (descriptorTokenRandomBytes*8+5)/6
)

// UploadKeyPrefix is the prefix of the object key of every upload; the
// upload id follows it.
const UploadKeyPrefix = attachments.ImportKeyPrefix + "up/"

// TokenHeader is the request header that carries a descriptor token or a
// result token. The token is never accepted from the URL or from
// Authorization, and the header reaches only the two routes that read it.
const TokenHeader = "X-Skein-Import-Token"

// Paths of the agent listener the permission names.
const (
	descriptorPath = "/agent/v1/import-upload"
	helperPath     = "/agent/v1/import-helper"
)

// The kinds of an upload (import_uploads.kind).
const (
	UploadKindProject    = "project"
	UploadKindAttachment = "attachment"
)

var uploadFilenameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Refusals of the permission.
var (
	// ErrUploadFilename — the filename is outside the rules of the
	// permission (validation_error).
	ErrUploadFilename = errors.New("filename must be 1 to 100 characters of A-Z, a-z, 0-9, '.', '_' and '-', and not an executable type")
	// ErrUploadSize — sizeBytes is not positive (validation_error).
	ErrUploadSize = errors.New("sizeBytes must be a positive integer")
	// ErrUploadTooLarge — sizeBytes is past the file limit (import_too_large).
	ErrUploadTooLarge = fmt.Errorf("the file is larger than the limit of %d bytes", MaxManifestBytes)
	// ErrUploadLimit — the user already has MaxWaitingUploads uploads
	// waiting in the project (upload_limit_exceeded).
	ErrUploadLimit = fmt.Errorf("%d uploads are already waiting for their files in this project", MaxWaitingUploads)
	// ErrUploadTarget — neither or both of project and issue were named
	// (validation_error).
	ErrUploadTarget = errors.New("name either a project or an issue")
	// ErrUploadNotFound — no upload of this id is the caller's
	// (upload_not_found): missing and another user's are one answer.
	ErrUploadNotFound = errors.New("upload not found")
)

// Uploads is the permission service. Build one at startup.
type Uploads struct {
	Pool *pgxpool.Pool
	// S3 signs the form; nil when the instance has no file storage
	// (attachments.ErrStorageDisabled).
	S3     attachments.S3Access
	Bucket string
	// FormTTL is the lifetime of the form and of the descriptor token: the
	// lifetime of the instance's attachment links.
	FormTTL time.Duration
	// AgentPublicURL is the public origin of the agent listener.
	AgentPublicURL string
	// now is the clock of the form deadline; nil is the system clock.
	now func() time.Time
}

// PermitInput is one permission. Exactly one of ProjectID (path b) and
// IssueID (path a) is set.
type PermitInput struct {
	UserID    uuid.UUID
	ProjectID *uuid.UUID
	IssueID   string
	Filename  string
	SizeBytes int64
}

// Permit is the answer of a permission: what the model gets. Token is the
// plaintext descriptor token, shown once.
type Permit struct {
	UploadID      uuid.UUID `json:"uploadId"`
	DescriptorURL string    `json:"descriptorUrl"`
	Token         string    `json:"token"`
	ExpiresAt     time.Time `json:"expiresAt"`
	HelperURL     string    `json:"helperUrl"`
}

// Upload is a stored upload as the import reads it.
type Upload struct {
	ID           uuid.UUID
	Kind         string
	ProjectID    uuid.UUID
	AttachmentID *uuid.UUID
	CreatedBy    uuid.UUID
	Filename     string
	SizeBytes    int64
	State        string
	UploadKey    string
	FormExpires  time.Time
	// SnapshotKey and SnapshotSHA256 name the pinned snapshot of a pinned
	// or used upload; empty and zero before pinning.
	SnapshotKey    string
	SnapshotSHA256 [32]byte
}

// storedForm is the signed form as the descriptor serves it.
type storedForm struct {
	URL    string            `json:"url"`
	Fields map[string]string `json:"fields"`
}

// CheckUploadFilename applies the filename rules of a permission (FR-004):
// 1…100 characters of [A-Za-z0-9._-], and the attachment rules (no
// executable type).
func CheckUploadFilename(name string) error {
	if !uploadFilenameRe.MatchString(name) || name == "." || name == ".." {
		return ErrUploadFilename
	}
	if _, err := attachments.ValidateFilename(name); err != nil {
		return ErrUploadFilename
	}
	return nil
}

// Permit creates an upload and signs its form. The checks run before any
// write: the target, the filename, the size (import_too_large), the storage;
// then, in one transaction, the right to create issues in the project
// (INV-7), the waiting uploads of the user in the project (path b) or the
// attachment cap of the issue (path a). Refusals: ErrUploadTarget,
// ErrUploadFilename, ErrUploadSize, ErrUploadTooLarge,
// attachments.ErrStorageDisabled, projects.ErrProjectNotVisible,
// projects.ErrProjectActionForbidden, attachments.ErrIssueNotFound,
// *attachments.ErrLimitExceeded, ErrUploadLimit.
func (u *Uploads) Permit(ctx context.Context, in PermitInput) (Permit, error) {
	var none Permit
	if (in.ProjectID == nil) == (strings.TrimSpace(in.IssueID) == "") {
		return none, ErrUploadTarget
	}
	if err := CheckUploadFilename(in.Filename); err != nil {
		return none, err
	}
	if in.SizeBytes <= 0 {
		return none, ErrUploadSize
	}
	if in.SizeBytes > MaxManifestBytes {
		return none, ErrUploadTooLarge
	}
	if u.S3 == nil {
		return none, attachments.ErrStorageDisabled
	}

	uploadID := uuid.New()
	key := UploadKeyPrefix + uploadID.String()
	now := time.Now
	if u.now != nil {
		now = u.now
	}
	// The database keeps microseconds: the permit names the same moment the
	// stored form names.
	expires := now().UTC().Add(u.FormTTL).Truncate(time.Microsecond)
	policy, err := u.S3.PresignedPostPolicy(ctx, key, UploadContentType, in.SizeBytes, u.FormTTL)
	if err != nil {
		return none, fmt.Errorf("signing the upload form: %w", err)
	}
	form, err := json.Marshal(storedForm{URL: policy.URL, Fields: policy.Fields})
	if err != nil {
		return none, fmt.Errorf("encoding the upload form: %w", err)
	}
	token, digest, err := newDescriptorToken()
	if err != nil {
		return none, err
	}

	err = pgx.BeginTxFunc(ctx, u.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		kind := UploadKindProject
		var (
			projectID    uuid.UUID
			attachmentID *uuid.UUID
		)
		if in.ProjectID != nil {
			projectID = *in.ProjectID
			if _, err := projects.EnsureProjectAction(ctx, tx, projectID, in.UserID, authz.ActionWrite); err != nil {
				return err
			}
			// One lock per (user, project): the count and the insert of
			// concurrent permissions do not interleave.
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
				"skein.import_uploads:"+in.UserID.String()+":"+projectID.String()); err != nil {
				return fmt.Errorf("locking the waiting uploads: %w", err)
			}
			var waiting int
			if err := tx.QueryRow(ctx, `
SELECT count(*) FROM import_uploads
 WHERE created_by = $1 AND project_id = $2 AND kind = 'project' AND state = 'waiting'`,
				in.UserID, projectID).Scan(&waiting); err != nil {
				return fmt.Errorf("counting the waiting uploads: %w", err)
			}
			if waiting >= MaxWaitingUploads {
				return ErrUploadLimit
			}
		} else {
			kind = UploadKindAttachment
			issueID := strings.TrimSpace(in.IssueID)
			err := tx.QueryRow(ctx, `SELECT project_id FROM issues WHERE id = $1`, issueID).Scan(&projectID)
			if errors.Is(err, pgx.ErrNoRows) {
				return attachments.ErrIssueNotFound
			}
			if err != nil {
				return fmt.Errorf("loading the issue of the upload: %w", err)
			}
			if _, err := projects.EnsureProjectAction(ctx, tx, projectID, in.UserID, authz.ActionWrite); err != nil {
				if errors.Is(err, projects.ErrProjectNotVisible) {
					return attachments.ErrIssueNotFound
				}
				return err
			}
			id, err := attachments.InsertImportPending(ctx, tx, issueID, in.Filename, UploadContentType,
				in.SizeBytes, u.Bucket, key, in.UserID)
			if err != nil {
				return err
			}
			attachmentID = &id
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO import_uploads (id, kind, project_id, attachment_id, created_by, filename, size_bytes,
                            upload_key, descriptor_token_digest, form, form_expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			uploadID, kind, projectID, attachmentID, in.UserID, in.Filename, in.SizeBytes,
			key, digest[:], form, expires); err != nil {
			return fmt.Errorf("inserting the upload: %w", err)
		}
		return nil
	})
	if err != nil {
		return none, err
	}
	base := strings.TrimRight(u.AgentPublicURL, "/")
	return Permit{
		UploadID:      uploadID,
		DescriptorURL: base + descriptorPath,
		Token:         token,
		ExpiresAt:     expires,
		HelperURL:     base + helperPath,
	}, nil
}

// newDescriptorToken draws a descriptor token and its sha256 digest.
func newDescriptorToken() (string, [32]byte, error) {
	buf := make([]byte, descriptorTokenRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", [32]byte{}, fmt.Errorf("descriptor token entropy: %w", err)
	}
	plaintext := DescriptorTokenTag + base64.RawURLEncoding.EncodeToString(buf)
	return plaintext, sha256.Sum256([]byte(plaintext)), nil
}

// DescriptorDigest is the stored digest of a descriptor token.
func DescriptorDigest(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

// Descriptor is the upload form a descriptor token reads: the storage
// address the file is posted to, the fields of the signed form, and the
// moment the form expires.
type Descriptor struct {
	URL       string            `json:"url"`
	Fields    map[string]string `json:"fields"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

// Descriptor returns the form of the upload the descriptor token token
// names, while the upload waits for its file and its form has not expired
// by the clock of the database. A malformed or unknown token, an expired
// form and an upload that is no longer waiting are all ErrUploadNotFound,
// one answer for every cause (INV-21). Nothing is written.
func (u *Uploads) Descriptor(ctx context.Context, token string) (Descriptor, error) {
	if len(token) != DescriptorTokenLength || token[:len(DescriptorTokenTag)] != DescriptorTokenTag {
		return Descriptor{}, ErrUploadNotFound
	}
	digest := DescriptorDigest(token)
	var (
		raw     []byte
		expires time.Time
	)
	err := u.Pool.QueryRow(ctx, `
SELECT form, form_expires_at FROM import_uploads
 WHERE descriptor_token_digest = $1 AND state = 'waiting' AND form_expires_at > now()`, digest[:]).Scan(&raw, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Descriptor{}, ErrUploadNotFound
	}
	if err != nil {
		return Descriptor{}, fmt.Errorf("reading the upload form: %w", err)
	}
	var form storedForm
	if err := json.Unmarshal(raw, &form); err != nil {
		return Descriptor{}, fmt.Errorf("decoding the upload form: %w", err)
	}
	return Descriptor{URL: form.URL, Fields: form.Fields, ExpiresAt: expires.UTC()}, nil
}

// FindUpload loads the upload id of caller: its owner, state, retry window
// and snapshot in one read. Any upload that is not the caller's — missing,
// another user's, another user's pending attachment — is
// ErrUploadNotFound, one answer for all (INV-21, INV-32); so is a pinned
// or used upload past its retry window R, by the clock of the database,
// whether or not its rows and snapshot are still stored.
func FindUpload(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, id, caller uuid.UUID) (Upload, error) {
	var (
		up       Upload
		snapKey  *string
		snapSHA  []byte
		retryOut bool
	)
	err := q.QueryRow(ctx, `
SELECT id, kind, project_id, attachment_id, created_by, filename, size_bytes, state,
       upload_key, form_expires_at, snapshot_key, snapshot_sha256,
       state IN ('pinned', 'used') AND (retry_until IS NULL OR retry_until <= now())
  FROM import_uploads
 WHERE id = $1 AND created_by = $2`, id, caller).Scan(
		&up.ID, &up.Kind, &up.ProjectID, &up.AttachmentID, &up.CreatedBy, &up.Filename,
		&up.SizeBytes, &up.State, &up.UploadKey, &up.FormExpires, &snapKey, &snapSHA, &retryOut)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrUploadNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("loading the upload: %w", err)
	}
	if retryOut {
		return Upload{}, ErrUploadNotFound
	}
	up.FormExpires = up.FormExpires.UTC()
	if snapKey != nil && len(snapSHA) == len(up.SnapshotSHA256) {
		up.SnapshotKey = *snapKey
		copy(up.SnapshotSHA256[:], snapSHA)
	}
	return up, nil
}
