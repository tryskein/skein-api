package imports

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// HourlyFileCalls is the most import calls with a file one user makes in a
// sliding hour, across the instance, MCP and REST together (INV-25,
// FR-012). A repeat without a file does not count.
const HourlyFileCalls = 60

// reportSlotCeiling is the most report slots one user holds (INV-25).
var reportSlotCeiling = ReportSlotCeiling(AdmissionToReportLimit, HourlyFileCalls)

// ErrRateLimited is the refusal of an admission: the hourly limit of calls
// with a file, or the ceiling of held reports, is reached
// (import_rate_limited). RetryAfter says when a call may be admitted again.
type ErrRateLimited struct {
	RetryAfter time.Duration
}

func (e *ErrRateLimited) Error() string {
	return fmt.Sprintf("too many import calls with a file; retry after %s", e.RetryAfter)
}

// Admission is an admitted call with a file: it holds one report slot of
// its user until the call gives the slot to a record or a report, or frees
// it. A slot left admitted past its deadline (the replica died) is freed by
// the next admission of the user and by the sweep.
type Admission struct {
	SlotID uuid.UUID
	UserID uuid.UUID
}

// admissionLockKey serializes the admissions of one user.
const admissionLockKey = "skein.import_admission:"

// Admit admits a call with a file of user before any byte of the file is
// read: it frees the user's admitted slots past their deadline, refuses
// with *ErrRateLimited when the user made HourlyFileCalls calls in the last
// hour or holds the ceiling of report slots, and otherwise logs the call and
// takes an admitted slot with the deadline D (AdmissionToReportLimit). The
// admissions of one user are serialized by a transaction lock of the user,
// so two replicas at the limit admit exactly one call; other users are not
// held. Windows are read by the database clock.
func Admit(ctx context.Context, pool interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}, user uuid.UUID) (Admission, error) {
	var (
		out     Admission
		expired int64
	)
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || $2::text, 0))`,
			admissionLockKey, user); err != nil {
			return fmt.Errorf("locking the admission of user %s: %w", user, err)
		}
		tag, err := tx.Exec(ctx, `
DELETE FROM import_report_slots WHERE user_id = $1 AND state = 'admitted' AND deadline <= now()`, user)
		if err != nil {
			return fmt.Errorf("freeing expired admissions: %w", err)
		}
		expired = tag.RowsAffected()
		var (
			calls      int
			callsRetry float64
			slots      int
			slotsRetry *float64
		)
		if err := tx.QueryRow(ctx, `
SELECT count(*),
       COALESCE(extract(epoch FROM min(called_at) + interval '1 hour' - now()), 0)::float8
  FROM import_file_calls WHERE user_id = $1 AND called_at > now() - interval '1 hour'`,
			user).Scan(&calls, &callsRetry); err != nil {
			return fmt.Errorf("counting import calls: %w", err)
		}
		if calls >= HourlyFileCalls {
			return &ErrRateLimited{RetryAfter: retryAfter(seconds(callsRetry))}
		}
		if err := tx.QueryRow(ctx, `
SELECT count(*), extract(epoch FROM min(deadline) FILTER (WHERE state = 'admitted') - now())::float8
  FROM import_report_slots WHERE user_id = $1`, user).Scan(&slots, &slotsRetry); err != nil {
			return fmt.Errorf("counting report slots: %w", err)
		}
		if slots >= reportSlotCeiling {
			// The earliest admitted slot frees at its deadline; slots held
			// by records and reports free at the end of the report hold.
			wait := time.Hour
			if slotsRetry != nil {
				wait = seconds(*slotsRetry)
			}
			return &ErrRateLimited{RetryAfter: retryAfter(wait)}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO import_file_calls (user_id) VALUES ($1)`, user); err != nil {
			return fmt.Errorf("logging the import call: %w", err)
		}
		if err := tx.QueryRow(ctx, `
INSERT INTO import_report_slots (user_id, state, deadline)
VALUES ($1, 'admitted', now() + make_interval(secs => $2))
RETURNING id`, user, AdmissionToReportLimit.Seconds()).Scan(&out.SlotID); err != nil {
			return fmt.Errorf("taking a report slot: %w", err)
		}
		out.UserID = user
		return nil
	})
	var limited *ErrRateLimited
	if errors.As(err, &limited) {
		importSlotEventsTotal.WithLabelValues("refused").Inc()
	}
	if err != nil {
		return Admission{}, err
	}
	importSlotEventsTotal.WithLabelValues("expired").Add(float64(expired))
	importSlotEventsTotal.WithLabelValues("admitted").Inc()
	return out, nil
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// retryAfter rounds a wait up to whole seconds, at least one.
func retryAfter(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	return (d + time.Second - 1).Truncate(time.Second)
}

// ErrSlotGone — the slot of the admission is no longer admitted: it was
// freed past its deadline, or already given away.
var ErrSlotGone = errors.New("the report slot of the import call is no longer held")

// Release frees the slot: the call ends without a new record or report.
func (a Admission) Release(ctx context.Context, q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}) error {
	tag, err := q.Exec(ctx, `DELETE FROM import_report_slots WHERE id = $1 AND state = 'admitted'`, a.SlotID)
	if err != nil {
		return fmt.Errorf("freeing the report slot: %w", err)
	}
	importSlotEventsTotal.WithLabelValues("released").Add(float64(tag.RowsAffected()))
	return nil
}

// ToRecord gives the slot, inside tx, to the record the call accepted.
func (a Admission) ToRecord(ctx context.Context, tx pgx.Tx, recordID uuid.UUID) error {
	return a.give(ctx, tx, `UPDATE import_report_slots SET state = 'record', deadline = NULL, import_record_id = $2
 WHERE id = $1 AND state = 'admitted'`, recordID)
}

// ToReport gives the slot, inside tx, to the report of the attempt the call
// stored.
func (a Admission) ToReport(ctx context.Context, tx pgx.Tx, attemptID uuid.UUID) error {
	return a.give(ctx, tx, `UPDATE import_report_slots SET state = 'report', deadline = NULL, attempt_id = $2
 WHERE id = $1 AND state = 'admitted'`, attemptID)
}

func (a Admission) give(ctx context.Context, tx pgx.Tx, sql string, to uuid.UUID) error {
	tag, err := tx.Exec(ctx, sql, a.SlotID, to)
	if err != nil {
		return fmt.Errorf("giving the report slot away: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrSlotGone
	}
	return nil
}
