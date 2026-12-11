package imports

// effects_gaps_test.go — a failed statement of the effects of a pass is the
// answer of WritePassEffects, with its cause: no event, no summary intent
// and no later step stands in for it.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestEffectsGaps_StatementFailures(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	record := e.seedRecord(e.p, "efg", RecordSucceeded, e.docP("efg", "a"))
	a := e.issue(e.p, e.pPrefix, "efga", "open")
	b := e.issue(e.p, e.pPrefix, "efgb", "open")
	in := PassEffects{RecordID: record, PassNo: 1, Project: e.p, ImportID: "efg", State: RecordSucceeded,
		Created: []CreatedIssue{
			{IssueID: a, Status: "open", Assignee: ptr(e.bob), Node: a},
			{IssueID: b, Status: "open", Assignee: ptr(e.carol), Node: b},
		},
		Caller: e.alice, Actor: e.actorOf(e.alice)}
	for _, step := range []struct {
		name string
		rule injRule
	}{
		{"the lock of the record", injRule{sql: "FOR UPDATE"}},
		{"reading the event of the pass", injRule{sql: "SELECT id FROM events"}},
		{"writing import.completed", injRule{sql: "INSERT INTO events"}},
		{"reading the push preference", injRule{sql: "FROM user_notification_reason_prefs"}},
		{"writing the first summary", injRule{sql: "INSERT INTO notifications"}},
		{"writing the second summary", injRule{sql: "INSERT INTO notifications", nth: 1}},
		{"writing the content of a summary", injRule{sql: "INSERT INTO import_summaries"}},
	} {
		t.Run(step.name, func(t *testing.T) {
			failure := errors.New("a failure injected into " + step.name)
			step.rule.err = failure
			db := newInjDB(e.pool, step.rule)
			var (
				eventID int64
				written bool
			)
			err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{}, func(tx pgx.Tx) error {
				var err error
				eventID, written, err = WritePassEffects(ctx, tx, in)
				return err
			})
			db.st.wantFired(t)
			if !errors.Is(err, failure) || eventID != 0 || written {
				t.Errorf("WritePassEffects with a failure of %s = %d, %v, %v; want that failure as its cause",
					step.name, eventID, written, err)
			}
			if n := countOf(t, e.pool, `SELECT count(*) FROM events WHERE type = 'import.completed' AND new_data->>'recordId' = $1`,
				record.String()); n != 0 {
				t.Errorf("after a failure of %s %d events of the pass are stored, want none", step.name, n)
			}
			if n := countOf(t, e.pool, `SELECT count(*) FROM notifications WHERE project_id = $1 AND reason = 'import_summary'`,
				e.p); n != 0 {
				t.Errorf("after a failure of %s %d summary intents are stored, want none", step.name, n)
			}
		})
	}
}
