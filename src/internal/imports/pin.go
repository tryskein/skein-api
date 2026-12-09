package imports

// pin.go — pinning the snapshot of an upload, the pinning side (INV-23,
// INV-32, FR-008). The first call without dryRun whose bytes match
// expectedSha256 copies the uploaded object into an immutable snapshot of
// its own key; on path (a) the pending attachment is confirmed with that
// snapshot in the same transaction. Every attempt writes its own copy and
// moves writing → written → won / lost / abandoned; at most one attempt of
// an upload wins. Whatever happens, the caller parses only the copy whose
// sha256 equals the stored one, and compares its own expectedSha256 with
// that stored sha256 before any write of its own.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
)

// SnapshotKeyPrefix is the prefix of the pinned copies; the upload id and
// the attempt id follow it.
const SnapshotKeyPrefix = attachments.ImportKeyPrefix + "snap/"

// Refusals of pinning.
var (
	// ErrSha256Mismatch — the bytes are not those of expectedSha256
	// (sha256_mismatch); nothing of the upload or the attachment changed.
	ErrSha256Mismatch = errors.New("the sha256 of the uploaded bytes is not expectedSha256")
	// ErrUploadMissing — the upload has no object, or the sweeper expired it
	// (upload_missing).
	ErrUploadMissing = errors.New("the upload has no file: it was not uploaded or it expired")
	// ErrUploadSnapshotGone — the pinned snapshot is missing or does not
	// match its stored sha256 (upload_snapshot_gone).
	ErrUploadSnapshotGone = errors.New("the pinned snapshot of the upload is gone")
	// ErrPinTimeout — no attempt wrote its copy before the window of the
	// call ended (import_precheck_timeout).
	ErrPinTimeout = errors.New("pinning the upload did not finish within the response window")
	// ErrPinStorage — the file storage failed (attachments_unavailable).
	ErrPinStorage = errors.New("the file storage is unavailable")
	// ErrStorageQuotaExceeded — on path (a) the space has no room for the
	// confirmed attachment (storage_quota_exceeded, retryable); the
	// *attachments.ErrStorageQuota it wraps carries the figures.
	ErrStorageQuotaExceeded = errors.New("the storage of the space has no room for the upload")
)

// Pinner pins uploads. Build one at startup.
type Pinner struct {
	Pool *pgxpool.Pool
	IO   attachments.ObjectIO
	// Store confirms the pending attachment of path (a) and holds the
	// storage quotas.
	Store *attachments.Store
}

// Pinned is the snapshot a call parses: its bytes, their sha256 (equal to
// the stored one) and its key.
type Pinned struct {
	Bytes  []byte
	SHA256 [32]byte
	Key    string
	// Won — this call's attempt pinned the upload.
	Won bool
}

// pinReadSeam, when set by a test, runs after an attempt has read the
// uploaded object and before it checks or writes anything.
var pinReadSeam func(uploadID uuid.UUID)

// Pin pins the upload of caller, or reads the snapshot another call pinned.
// expected, when not nil, is compared with the stored sha256 before any
// write of this call. ctx bounds the attempts: when it ends before an
// attempt wrote its copy, the answer is ErrPinTimeout.
//
// Refusals: ErrUploadNotFound, ErrUploadMissing, ErrSha256Mismatch,
// attachments.ErrObjectSizeMismatch (upload_size_mismatch),
// ErrUploadSnapshotGone, ErrPinTimeout, ErrPinStorage, and on path (a)
// ErrStorageQuotaExceeded.
func (p *Pinner) Pin(ctx context.Context, uploadID, caller uuid.UUID, expected *[32]byte, actor attachments.Actor) (Pinned, error) {
	for {
		up, snap, err := p.load(ctx, uploadID, caller)
		if err != nil {
			return Pinned{}, err
		}
		switch up.State {
		case "pinned", "used":
			return p.readWinner(ctx, up, snap, expected)
		case "waiting":
		default:
			return Pinned{}, ErrUploadMissing
		}
		got, retry, err := p.attempt(ctx, up, caller, expected, actor)
		if !retry {
			return got, err
		}
		if ctx.Err() != nil {
			return Pinned{}, ErrPinTimeout
		}
	}
}

type snapshotRef struct {
	key string
	sha [32]byte
}

func (p *Pinner) load(ctx context.Context, uploadID, caller uuid.UUID) (Upload, snapshotRef, error) {
	up, err := FindUpload(ctx, p.Pool, uploadID, caller)
	if err != nil {
		return Upload{}, snapshotRef{}, err
	}
	var (
		key *string
		sha []byte
	)
	if err := p.Pool.QueryRow(ctx, `SELECT snapshot_key, snapshot_sha256 FROM import_uploads WHERE id = $1`,
		uploadID).Scan(&key, &sha); err != nil {
		return Upload{}, snapshotRef{}, fmt.Errorf("loading the snapshot of the upload: %w", err)
	}
	var ref snapshotRef
	if key != nil && len(sha) == 32 {
		ref.key = *key
		copy(ref.sha[:], sha)
	}
	return up, ref, nil
}

// readWinner reads the pinned copy, keeps it only when its sha256 is the
// stored one, then compares expected with the stored sha256.
func (p *Pinner) readWinner(ctx context.Context, up Upload, snap snapshotRef, expected *[32]byte) (Pinned, error) {
	if expected != nil && *expected != snap.sha {
		return Pinned{}, ErrSha256Mismatch
	}
	data, err := p.IO.GetObjectExact(ctx, snap.key, up.SizeBytes)
	switch {
	case errors.Is(err, attachments.ErrObjectNotFound), errors.Is(err, attachments.ErrObjectSizeMismatch):
		return Pinned{}, ErrUploadSnapshotGone
	case err != nil:
		return Pinned{}, fmt.Errorf("%w: %v", ErrPinStorage, err)
	}
	if sha256.Sum256(data) != snap.sha {
		return Pinned{}, ErrUploadSnapshotGone
	}
	return Pinned{Bytes: data, SHA256: snap.sha, Key: snap.key}, nil
}

// attempt runs one attempt. retry is true when the attempt ran out of its
// term before its copy was written and another may start.
func (p *Pinner) attempt(ctx context.Context, up Upload, caller uuid.UUID, expected *[32]byte, actor attachments.Actor) (Pinned, bool, error) {
	attemptID := uuid.New()
	key := SnapshotKeyPrefix + up.ID.String() + "/" + attemptID.String()
	var deadline time.Time
	// 1. The attempt row, writing, with its deadline.
	if err := p.Pool.QueryRow(ctx, `
INSERT INTO import_pin_attempts (id, upload_id, object_key, deadline)
VALUES ($1, $2, $3, now() + make_interval(secs => $4))
RETURNING deadline`, attemptID, up.ID, key, PinAttemptTerm.Seconds()).Scan(&deadline); err != nil {
		return Pinned{}, false, fmt.Errorf("inserting the pin attempt: %w", err)
	}

	// 2. The bounded read of exactly the declared size, its sha256, and
	// expectedSha256 — before any write.
	data, err := p.IO.GetObjectExact(ctx, up.UploadKey, up.SizeBytes)
	if err != nil {
		p.settle(attemptID, "lost")
		switch {
		case errors.Is(err, attachments.ErrObjectNotFound):
			return Pinned{}, false, ErrUploadMissing
		case errors.Is(err, attachments.ErrObjectSizeMismatch):
			return Pinned{}, false, err
		}
		return Pinned{}, false, fmt.Errorf("%w: %v", ErrPinStorage, err)
	}
	if pinReadSeam != nil {
		pinReadSeam(up.ID)
	}
	sum := sha256.Sum256(data)

	// Another call may have pinned meanwhile: then its copy is the one
	// this call parses, and this attempt writes nothing.
	if state, snap, err := p.state(ctx, up.ID); err != nil {
		p.settle(attemptID, "lost")
		return Pinned{}, false, err
	} else if state != "waiting" {
		p.settle(attemptID, "lost")
		if state == "expired" {
			return Pinned{}, false, ErrUploadMissing
		}
		got, err := p.readWinner(ctx, up, snap, expected)
		return got, false, err
	}
	if expected != nil && *expected != sum {
		p.settle(attemptID, "lost")
		return Pinned{}, false, ErrSha256Mismatch
	}

	// 3. The copy under the attempt's own key, bounded by its deadline,
	// then writing → written while the attempt is still in its term.
	wctx, cancel := context.WithDeadline(ctx, deadline)
	err = p.IO.PutObject(wctx, key, data, UploadContentType)
	cancel()
	if err != nil {
		p.settle(attemptID, "abandoned")
		if errors.Is(err, context.DeadlineExceeded) || time.Now().After(deadline) {
			return Pinned{}, true, nil
		}
		if ctx.Err() != nil {
			return Pinned{}, false, ErrPinTimeout
		}
		return Pinned{}, false, fmt.Errorf("%w: %v", ErrPinStorage, err)
	}
	tag, err := p.Pool.Exec(ctx, `
UPDATE import_pin_attempts SET state = 'written', state_changed_at = now()
 WHERE id = $1 AND state = 'writing' AND deadline > now()`, attemptID)
	if err != nil {
		return Pinned{}, false, fmt.Errorf("marking the pin attempt written: %w", err)
	}
	if tag.RowsAffected() == 0 {
		p.settle(attemptID, "abandoned")
		return Pinned{}, true, nil
	}

	// 4. The winner's transaction.
	won := false
	err = pgx.BeginTxFunc(ctx, p.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var (
			state        string
			attachmentID *uuid.UUID
		)
		if err := tx.QueryRow(ctx, `SELECT state, attachment_id FROM import_uploads WHERE id = $1 FOR UPDATE`,
			up.ID).Scan(&state, &attachmentID); err != nil {
			return fmt.Errorf("locking the upload: %w", err)
		}
		if state != "waiting" {
			return nil
		}
		tag, err := tx.Exec(ctx, `
UPDATE import_pin_attempts SET state = 'won', state_changed_at = now()
 WHERE id = $1 AND state = 'written'`, attemptID)
		if err != nil {
			return fmt.Errorf("marking the pin attempt won: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `
UPDATE import_uploads
   SET state = 'pinned', snapshot_key = $2, snapshot_sha256 = $3, pinned_at = now(),
       retry_until = now() + make_interval(secs => $4)
 WHERE id = $1 AND state = 'waiting'`, up.ID, key, sum[:], RetryWindow.Seconds()); err != nil {
			return fmt.Errorf("pinning the upload: %w", err)
		}
		if up.Kind == UploadKindAttachment {
			if attachmentID == nil {
				return attachments.ErrImportAttachmentGone
			}
			if err := p.Store.ConfirmImported(ctx, tx, *attachmentID, key, caller, actor); err != nil {
				return err
			}
		}
		won = true
		return nil
	})
	if err != nil {
		p.settle(attemptID, "lost")
		var quota *attachments.ErrStorageQuota
		switch {
		case errors.Is(err, attachments.ErrImportAttachmentGone):
			return Pinned{}, false, ErrUploadMissing
		case errors.As(err, &quota):
			// The import names the quota with its own code (INV-23).
			return Pinned{}, false, fmt.Errorf("%w: %w", ErrStorageQuotaExceeded, err)
		}
		return Pinned{}, false, err
	}
	if won {
		return Pinned{Bytes: data, SHA256: sum, Key: key, Won: true}, false, nil
	}

	// 5. Another attempt won, or the sweeper expired the upload.
	p.settle(attemptID, "lost")
	state, snap, err := p.state(ctx, up.ID)
	if err != nil {
		return Pinned{}, false, err
	}
	if state != "pinned" && state != "used" {
		return Pinned{}, false, ErrUploadMissing
	}
	got, err := p.readWinner(ctx, up, snap, expected)
	return got, false, err
}

// state reads the state of the upload and its snapshot.
func (p *Pinner) state(ctx context.Context, uploadID uuid.UUID) (string, snapshotRef, error) {
	var (
		state string
		key   *string
		sha   []byte
	)
	if err := p.Pool.QueryRow(ctx, `
SELECT state, snapshot_key, snapshot_sha256 FROM import_uploads WHERE id = $1`, uploadID).Scan(&state, &key, &sha); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "expired", snapshotRef{}, nil
		}
		return "", snapshotRef{}, fmt.Errorf("reading the upload: %w", err)
	}
	var ref snapshotRef
	if key != nil && len(sha) == 32 {
		ref.key = *key
		copy(ref.sha[:], sha)
	}
	return state, ref, nil
}

// settle moves an attempt that did not win to lost or abandoned, so the
// sweeper removes its copy. It runs under its own short context: the call's
// context may already be over.
func (p *Pinner) settle(attemptID uuid.UUID, to string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := p.Pool.Exec(ctx, `
UPDATE import_pin_attempts SET state = $2, state_changed_at = now()
 WHERE id = $1 AND state IN ('writing', 'written')`, attemptID, to); err != nil {
		// The attempt keeps writing/written; the sweeper settles it when its
		// deadline passes.
		slog.Warn("import pin: settling an attempt failed", "attemptId", attemptID.String(), "to", to,
			"error", err.Error())
	}
}
