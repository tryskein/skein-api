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
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/projects"
	"skein-api/internal/signals"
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
// the stored one), its key and size.
type Pinned struct {
	Bytes  []byte
	SHA256 [32]byte
	Key    string
	Size   int64
	// Won — this call's attempt pinned the upload.
	Won bool
	// Used — an accepted import already used the upload: the call repeats
	// that import's record (INV-32). expectedSha256 is not compared and
	// Bytes is nil; ReadPinned reads them when the repeat needs them (a
	// continuation, dryRun).
	Used bool
}

// pinReadSeam, when set by a test, runs after an attempt has read the
// uploaded object and before it checks or writes anything.
var pinReadSeam func(uploadID uuid.UUID)

// pinTxSeam, when set by a test, runs first in every try of the winner's
// transaction, inside it; an error it returns is the try's error.
var pinTxSeam func(ctx context.Context, tx pgx.Tx, try int) error

// Pin pins the upload of caller, or reads the snapshot another call pinned.
// expected, when not nil, is compared with the stored sha256 before any
// write of this call. A used upload is answered with Used and its snapshot
// unread, expected not compared. ctx is the window of the call: when it
// ends — its deadline or its cancellation — before the call has its
// answer, at whatever step, the answer is ErrPinTimeout
// (import_precheck_timeout, INV-19).
//
// Refusals: ErrUploadNotFound, ErrUploadMissing, ErrSha256Mismatch,
// attachments.ErrObjectSizeMismatch (upload_size_mismatch),
// ErrUploadSnapshotGone, ErrPinTimeout, ErrPinStorage (which wraps the
// error of the storage), and on path (a) ErrStorageQuotaExceeded and, for
// a caller who lost the write right in the meantime,
// projects.ErrProjectNotVisible or projects.ErrProjectActionForbidden.
func (p *Pinner) Pin(ctx context.Context, uploadID, caller uuid.UUID, expected *[32]byte, actor attachments.Actor) (Pinned, error) {
	got, err := p.pin(ctx, uploadID, caller, expected, actor)
	if err != nil {
		return Pinned{}, callError(ctx, err)
	}
	return got, nil
}

// refusals are the answers of Pin that name a state of the upload; they
// stand even when the window ends as they are found.
var refusals = []error{ErrUploadNotFound, ErrUploadMissing, ErrSha256Mismatch,
	attachments.ErrObjectSizeMismatch, ErrUploadSnapshotGone, ErrStorageQuotaExceeded, ErrPinTimeout,
	projects.ErrProjectNotVisible, projects.ErrProjectActionForbidden}

// callError is the answer of a call for the error of one of its steps: a
// refusal is itself; any other error after the end of the window, or
// caused by it, is ErrPinTimeout and keeps the error it wraps.
func callError(ctx context.Context, err error) error {
	for _, r := range refusals {
		if errors.Is(err, r) {
			return err
		}
	}
	if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return err
	}
	// The end of the window is the cause, whatever step reported it: the
	// error keeps the context error and only the text of the step, so a
	// read cut by the window is not a storage failure.
	cause := ctx.Err()
	switch {
	case cause != nil:
	case errors.Is(err, context.Canceled):
		cause = context.Canceled
	default:
		cause = context.DeadlineExceeded
	}
	return fmt.Errorf("%w: %w: %v", ErrPinTimeout, cause, err)
}

func (p *Pinner) pin(ctx context.Context, uploadID, caller uuid.UUID, expected *[32]byte, actor attachments.Actor) (Pinned, error) {
	for {
		up, err := FindUpload(ctx, p.Pool, uploadID, caller)
		if err != nil {
			return Pinned{}, err
		}
		switch up.State {
		case "used":
			return usedPin(up, snapshotRef{key: up.SnapshotKey, sha: up.SnapshotSHA256}), nil
		case "pinned":
			return p.readWinner(ctx, up, snapshotRef{key: up.SnapshotKey, sha: up.SnapshotSHA256}, expected)
		case "waiting":
			// Path (a) after the sweeper removed its pending attachment:
			// the upload has nothing to confirm, and its object is not
			// read (INV-23).
			if up.Kind == UploadKindAttachment && up.AttachmentID == nil {
				return Pinned{}, ErrUploadMissing
			}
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

// readWinner compares expected with the stored sha256, then reads the
// pinned copy.
func (p *Pinner) readWinner(ctx context.Context, up Upload, snap snapshotRef, expected *[32]byte) (Pinned, error) {
	if expected != nil && *expected != snap.sha {
		return Pinned{}, ErrSha256Mismatch
	}
	pin := Pinned{SHA256: snap.sha, Key: snap.key, Size: up.SizeBytes}
	data, err := p.readPinned(ctx, pin)
	if err != nil {
		return Pinned{}, err
	}
	pin.Bytes = data
	return pin, nil
}

// ReadPinned reads the snapshot of pin and keeps it only when its sha256 is
// the stored one: a missing or changed snapshot is ErrUploadSnapshotGone.
// ctx is the window of the call, as for Pin: a read the window ends or cuts
// is ErrPinTimeout (import_precheck_timeout, INV-19), not a storage
// failure; ErrPinStorage wraps any other error of the storage.
func (p *Pinner) ReadPinned(ctx context.Context, pin Pinned) ([]byte, error) {
	data, err := p.readPinned(ctx, pin)
	if err != nil {
		return nil, callError(ctx, err)
	}
	return data, nil
}

func (p *Pinner) readPinned(ctx context.Context, pin Pinned) ([]byte, error) {
	data, err := p.IO.GetObjectExact(ctx, pin.Key, pin.Size)
	switch {
	case errors.Is(err, attachments.ErrObjectNotFound), errors.Is(err, attachments.ErrObjectSizeMismatch):
		return nil, ErrUploadSnapshotGone
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrPinStorage, err)
	}
	if sha256.Sum256(data) != pin.SHA256 {
		return nil, ErrUploadSnapshotGone
	}
	return data, nil
}

// attempt runs one attempt. retry is true when the attempt ran out of its
// term before its copy was written and another may start. The attempt
// reads and checks the uploaded bytes before it writes anything: a refusal
// of the read or of expectedSha256 leaves no row of its own (INV-23).
func (p *Pinner) attempt(ctx context.Context, up Upload, caller uuid.UUID, expected *[32]byte, actor attachments.Actor) (Pinned, bool, error) {
	// 1. The bounded read of exactly the declared size and its sha256.
	data, err := p.IO.GetObjectExact(ctx, up.UploadKey, up.SizeBytes)
	if err != nil {
		switch {
		case errors.Is(err, attachments.ErrObjectNotFound):
			return Pinned{}, false, ErrUploadMissing
		case errors.Is(err, attachments.ErrObjectSizeMismatch):
			return Pinned{}, false, err
		}
		return Pinned{}, false, fmt.Errorf("%w: %w", ErrPinStorage, err)
	}
	if pinReadSeam != nil {
		pinReadSeam(up.ID)
	}
	sum := sha256.Sum256(data)

	// Another call may have pinned meanwhile: then its copy is the one
	// this call parses, and this attempt writes nothing.
	if state, snap, err := p.state(ctx, up.ID); err != nil {
		return Pinned{}, false, err
	} else if state != "waiting" {
		switch state {
		case "expired":
			return Pinned{}, false, ErrUploadMissing
		case "used":
			return usedPin(up, snap), false, nil
		}
		got, err := p.readWinner(ctx, up, snap, expected)
		return got, false, err
	}
	if expected != nil && *expected != sum {
		return Pinned{}, false, ErrSha256Mismatch
	}

	// 2. The attempt row, writing, with its deadline.
	attemptID := uuid.New()
	key := SnapshotKeyPrefix + up.ID.String() + "/" + attemptID.String()
	var deadline time.Time
	if err := p.Pool.QueryRow(ctx, `
INSERT INTO import_pin_attempts (id, upload_id, object_key, deadline)
VALUES ($1, $2, $3, now() + make_interval(secs => $4))
RETURNING deadline`, attemptID, up.ID, key, PinAttemptTerm.Seconds()).Scan(&deadline); err != nil {
		return Pinned{}, false, fmt.Errorf("inserting the pin attempt: %w", err)
	}

	// 3. The copy under the attempt's own key, bounded by its deadline,
	// then writing → written while the attempt is still in its term.
	wctx, cancel := context.WithDeadline(ctx, deadline)
	err = p.IO.PutObject(wctx, key, data, UploadContentType)
	cancel()
	if err != nil {
		p.settle(ctx, attemptID, "abandoned")
		if errors.Is(err, context.DeadlineExceeded) || time.Now().After(deadline) {
			return Pinned{}, true, nil
		}
		if ctx.Err() != nil {
			return Pinned{}, false, ErrPinTimeout
		}
		return Pinned{}, false, fmt.Errorf("%w: %w", ErrPinStorage, err)
	}
	tag, err := p.Pool.Exec(ctx, `
UPDATE import_pin_attempts SET state = 'written', state_changed_at = now()
 WHERE id = $1 AND state = 'writing' AND deadline > now()`, attemptID)
	if err != nil {
		return Pinned{}, false, fmt.Errorf("marking the pin attempt written: %w", err)
	}
	if tag.RowsAffected() == 0 {
		p.settle(ctx, attemptID, "abandoned")
		return Pinned{}, true, nil
	}

	// 4. The winner's transaction, as the ordinary confirm runs its own.
	won := false
	err = p.winnerTx(ctx, func(tx pgx.Tx) error {
		won = false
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
		// R runs from the pinning itself, not from the start of the
		// transaction: both marks are one reading of the clock (INV-32).
		if _, err := tx.Exec(ctx, `
WITH pinned AS (SELECT clock_timestamp() AS at)
UPDATE import_uploads
   SET state = 'pinned', snapshot_key = $2, snapshot_sha256 = $3, pinned_at = pinned.at,
       retry_until = pinned.at + make_interval(secs => $4)
  FROM pinned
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
		p.settle(ctx, attemptID, "lost")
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
		return Pinned{Bytes: data, SHA256: sum, Key: key, Size: up.SizeBytes, Won: true}, false, nil
	}

	// 5. Another attempt won, or the sweeper expired the upload.
	p.settle(ctx, attemptID, "lost")
	state, snap, err := p.state(ctx, up.ID)
	if err != nil {
		return Pinned{}, false, err
	}
	switch state {
	case "pinned":
	case "used":
		return usedPin(up, snap), false, nil
	default:
		return Pinned{}, false, ErrUploadMissing
	}
	got, err := p.readWinner(ctx, up, snap, expected)
	return got, false, err
}

// winnerTx runs fn as Confirm runs its transaction: serializable, opened by
// signals.BeginTxFunc so the announcement of the confirmed attachment
// reaches the watchers after commit. A serialization failure or a deadlock
// — such as a cycle of locks with the delete of the attachment — is
// retried while the window of the call lasts; fn reads the state of the
// upload again on every try, so a retry ends in the confirm or in a
// refusal (upload_missing), never in the raw error.
func (p *Pinner) winnerTx(ctx context.Context, fn func(pgx.Tx) error) error {
	for try := 1; ; try++ {
		err := signals.BeginTxFunc(ctx, p.Pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			if pinTxSeam != nil {
				if err := pinTxSeam(ctx, tx, try); err != nil {
					return err
				}
			}
			return fn(tx)
		})
		if err == nil || !retryableTx(err) {
			return err
		}
		pause := min(time.Duration(try)*10*time.Millisecond, 100*time.Millisecond) +
			time.Duration(rand.Int64N(int64(10*time.Millisecond)))
		select {
		case <-ctx.Done():
			return fmt.Errorf("retrying the pin transaction: %w", ctx.Err())
		case <-time.After(pause):
		}
	}
}

// retryableTx tells a serialization failure (40001) and a deadlock
// (40P01): the transaction may succeed when run again.
func retryableTx(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01")
}

// usedPin answers a call on a used upload: the snapshot unread, expected
// not compared (INV-32).
func usedPin(up Upload, snap snapshotRef) Pinned {
	return Pinned{SHA256: snap.sha, Key: snap.key, Size: up.SizeBytes, Used: true}
}

// state reads the state of the upload and its snapshot. A waiting upload of
// path (a) whose pending attachment the sweeper removed reads as expired:
// it has nothing left to confirm.
func (p *Pinner) state(ctx context.Context, uploadID uuid.UUID) (string, snapshotRef, error) {
	var (
		state string
		key   *string
		sha   []byte
	)
	if err := p.Pool.QueryRow(ctx, `
SELECT CASE WHEN state = 'waiting' AND kind = $2 AND attachment_id IS NULL THEN 'expired' ELSE state END,
       snapshot_key, snapshot_sha256
  FROM import_uploads WHERE id = $1`, uploadID, UploadKindAttachment).Scan(&state, &key, &sha); err != nil {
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
// sweeper removes its copy. It runs within the window of the call and never
// delays the answer past it: after the window, or when the update fails,
// the attempt keeps writing/written and the sweeper settles it by its
// stored deadline.
func (p *Pinner) settle(ctx context.Context, attemptID uuid.UUID, to string) {
	if ctx.Err() != nil {
		return
	}
	if _, err := p.Pool.Exec(ctx, `
UPDATE import_pin_attempts SET state = $2, state_changed_at = now()
 WHERE id = $1 AND state IN ('writing', 'written')`, attemptID, to); err != nil {
		// The attempt keeps writing/written; the sweeper settles it when its
		// deadline passes.
		slog.WarnContext(ctx, "import pin: settling an attempt failed", "attemptId", attemptID.String(), "to", to,
			"error", err.Error())
	}
}
