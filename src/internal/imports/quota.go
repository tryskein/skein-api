package imports

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/spaces"
)

// Quota is the storage quota of the spaces, as the attachments have it
// (attachments.Store.SetStorageQuotas): nil — no limit.
type Quota struct {
	SpaceBytes    *int64
	PersonalBytes *int64
}

// ErrQuotaReservation — a reservation of no bytes or of a pass already
// reserved; a defect of the caller.
var ErrQuotaReservation = errors.New("an import storage reservation needs a positive size and a pass without one")

// Reserve reserves, inside tx, bytes of the quota of the space of project for
// the result snapshot of pass passNo of record recordID, before the pass
// writes anything (the acceptance, each continuation). The quota is soft, as
// for attachments: the reservation is granted while the space's charged
// bytes plus its active reservations are below the quota, even if these
// bytes take it over; otherwise ErrStorageQuotaExceeded wrapping the
// *attachments.ErrStorageQuota with the figures, and nothing is reserved.
//
// Reservations of one space are serialized by a transaction lock of the
// space, so two reservations at the edge of the quota cannot both pass;
// other spaces are not held. caller is the user the figures may be shown to
// (a participant of the space).
func (q Quota) Reserve(ctx context.Context, tx pgx.Tx, project, recordID uuid.UUID, passNo int, bytes int64, caller uuid.UUID) error {
	if bytes <= 0 || passNo < 1 {
		return ErrQuotaReservation
	}
	var (
		space       uuid.UUID
		spaceShort  string
		personal    bool
		participant bool
	)
	if err := tx.QueryRow(ctx, `
SELECT s.id, s.short_id, s.kind = 'personal',
       EXISTS (SELECT 1 FROM space_members sm WHERE sm.space_id = s.id AND sm.user_id = $2)
  FROM projects p JOIN spaces s ON s.id = p.space_id
 WHERE p.id = $1`, project, caller).Scan(&space, &spaceShort, &personal, &participant); err != nil {
		return fmt.Errorf("reading the space of project %s: %w", project, err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skein.import_quota:' || $1::text, 0))`,
		space); err != nil {
		return fmt.Errorf("locking the import quota of space %s: %w", space, err)
	}
	quota := q.SpaceBytes
	if personal {
		quota = q.PersonalBytes
	}
	if quota != nil {
		var used, reserved int64
		if err := tx.QueryRow(ctx, `
SELECT `+spaces.UsedBytesExpr("$1::uuid")+`,
       COALESCE((SELECT sum(r.bytes) FROM import_storage_reservations r WHERE r.space_id = $1 AND NOT r.charged), 0)`,
			space).Scan(&used, &reserved); err != nil {
			return fmt.Errorf("reading the storage of space %s: %w", space, err)
		}
		if used+reserved >= *quota {
			return fmt.Errorf("%w: %w", ErrStorageQuotaExceeded, &attachments.ErrStorageQuota{
				SpaceID: spaceShort, StorageUsedBytes: used, StorageQuotaBytes: *quota, Disclosable: participant})
		}
	}
	tag, err := tx.Exec(ctx, `
INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes)
VALUES ($1, $2, $3, $4)
ON CONFLICT (import_record_id, pass_no) DO NOTHING`, space, recordID, passNo, bytes)
	if err != nil {
		return fmt.Errorf("reserving import storage: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrQuotaReservation
	}
	return nil
}

// ReleaseReservation removes, inside tx, the reservation of pass passNo of
// record recordID: the terminalization of the pass, whether it charged a
// snapshot or not, and the cleanup of an abandoned pass. Removing a
// reservation that is not there is not an error.
func ReleaseReservation(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, passNo int) error {
	if _, err := tx.Exec(ctx,
		`DELETE FROM import_storage_reservations WHERE import_record_id = $1 AND pass_no = $2`,
		recordID, passNo); err != nil {
		return fmt.Errorf("releasing the import storage reservation: %w", err)
	}
	return nil
}

// SettleCharges moves the charges held by charged reservations (of record
// recordID, or of any record for uuid.Nil) to the storage counters of
// their spaces, each once, in one short transaction: at most cleanupBatch
// of them, oldest first. It returns how many it moved. A charge held by a transaction that has not committed is not
// seen; one another call is moving is skipped.
func SettleCharges(ctx context.Context, pool *pgxpool.Pool, recordID uuid.UUID) (int, error) {
	var n int
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
WITH charged AS (
    DELETE FROM import_storage_reservations r
     WHERE r.id IN (SELECT id FROM import_storage_reservations
                     WHERE charged AND ($1::uuid IS NULL OR import_record_id = $1)
                     ORDER BY created_at LIMIT $2 FOR UPDATE SKIP LOCKED)
    RETURNING r.space_id, r.bytes
), by_space AS (
    SELECT space_id, sum(bytes)::bigint AS bytes FROM charged GROUP BY space_id
), moved AS (
    INSERT INTO space_storage_usage (space_id, bytes, updated_at)
    SELECT space_id, bytes, now() FROM by_space
    ON CONFLICT (space_id) DO UPDATE
       SET bytes = space_storage_usage.bytes + EXCLUDED.bytes, updated_at = now()
    RETURNING 1
)
SELECT (SELECT count(*) FROM charged)::int`, nilUUID(recordID), cleanupBatch).Scan(&n)
	})
	if err != nil {
		return 0, fmt.Errorf("moving the held import storage charges: %w", err)
	}
	return n, nil
}

func nilUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
