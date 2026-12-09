package issues

// close_target_import_test.go — matrix row 25 (INV-24): the close link of an
// issue the import creates closed as a duplicate or as superseded. Exactly
// the triple an ordinary close with that outcome inserts, exactly once; the
// manifest's own edge with that triple is that link; an edge of the same
// type the other way is close_target_conflict.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"skein-api/internal/dependencies"
)

func (e *tsEnv) linkImport(issueID, targetID, outcome string) (CloseLinkState, error) {
	e.t.Helper()
	var state CloseLinkState
	err := pgx.BeginTxFunc(context.Background(), e.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		var lerr error
		state, lerr = LinkImportCloseTarget(context.Background(), tx, issueID, targetID, outcome,
			DependenciesCaller{UserID: e.alice, Role: "user"}, e.actor())
		return lerr
	})
	return state, err
}

func (e *tsEnv) manifestEdge(fromID, toID, depType string) {
	e.t.Helper()
	err := pgx.BeginTxFunc(context.Background(), e.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		_, err := dependencies.CreateInTx(context.Background(), tx, fromID,
			dependencies.CreateDepInput{ToID: toID, Type: depType, AcyclicProven: true},
			dependencies.CallerAccess{UserID: e.alice, Role: "user"},
			dependencies.HumanActor(e.alice, e.aName))
		return err
	})
	if err != nil {
		e.t.Fatalf("manifest edge %s -> %s (%s): %v", fromID, toID, depType, err)
	}
}

// edgesBetween counts the edges of depType between a and b in each
// direction, and the dependency.created events of each.
func (e *tsEnv) edgesBetween(a, b, depType string) (ab, ba, abEvents, baEvents int) {
	e.t.Helper()
	err := e.pool.QueryRow(context.Background(), `
SELECT (SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3),
       (SELECT count(*) FROM dependencies WHERE from_id = $2 AND to_id = $1 AND type = $3),
       (SELECT count(*) FROM events WHERE event_type = 'dependency.created'
           AND new_data->>'fromId' = $1 AND new_data->>'toId' = $2 AND new_data->>'type' = $3),
       (SELECT count(*) FROM events WHERE event_type = 'dependency.created'
           AND new_data->>'fromId' = $2 AND new_data->>'toId' = $1 AND new_data->>'type' = $3)`,
		a, b, depType).Scan(&ab, &ba, &abEvents, &baEvents)
	if err != nil {
		e.t.Fatalf("count edges: %v", err)
	}
	return ab, ba, abEvents, baEvents
}

// TestLinkImportCloseTarget — row 25.
func TestLinkImportCloseTarget(t *testing.T) {
	e := newTSEnv(t)
	closedAs := func(outcome string) string {
		return e.mustCreate("imported "+outcome, &ImportCreate{ImportID: "imp-link", Status: StatusClosed,
			CloseOutcome: outcome, ClosedReason: "imported"}, nil)
	}

	t.Run("duplicate: closed -> target, duplicates", func(t *testing.T) {
		target, closed := e.mustCreate("original", nil, nil), closedAs(CloseOutcomeDuplicate)
		state, err := e.linkImport(closed, target, CloseOutcomeDuplicate)
		if err != nil || state != CloseLinkCreated {
			t.Fatalf("link: %v, %v; want created", state, err)
		}
		if ab, ba, abEv, baEv := e.edgesBetween(closed, target, dependencies.DepDuplicates); ab != 1 || ba != 0 || abEv != 1 || baEv != 0 {
			t.Errorf("closed->target %d (events %d), target->closed %d (events %d); want 1 (1) and 0 (0)", ab, abEv, ba, baEv)
		}
	})

	t.Run("superseded: target -> closed, supersedes", func(t *testing.T) {
		target, closed := e.mustCreate("replacement", nil, nil), closedAs(CloseOutcomeSuperseded)
		state, err := e.linkImport(closed, target, CloseOutcomeSuperseded)
		if err != nil || state != CloseLinkCreated {
			t.Fatalf("link: %v, %v; want created", state, err)
		}
		if ab, ba, abEv, baEv := e.edgesBetween(target, closed, dependencies.DepSupersedes); ab != 1 || ba != 0 || abEv != 1 || baEv != 0 {
			t.Errorf("target->closed %d (events %d), closed->target %d (events %d); want 1 (1) and 0 (0)", ab, abEv, ba, baEv)
		}
	})

	t.Run("the manifest's edge with the same triple is the link", func(t *testing.T) {
		for _, outcome := range []string{CloseOutcomeDuplicate, CloseOutcomeSuperseded} {
			target, closed := e.mustCreate("same triple", nil, nil), closedAs(outcome)
			from, to, depType := closeLinkEdge(closed, target, outcome)
			e.manifestEdge(from, to, depType)
			state, err := e.linkImport(closed, target, outcome)
			if err != nil || state != CloseLinkExisted {
				t.Fatalf("%s: link %v, %v; want existed", outcome, state, err)
			}
			if ab, ba, abEv, baEv := e.edgesBetween(from, to, depType); ab != 1 || ba != 0 || abEv != 1 || baEv != 0 {
				t.Errorf("%s: %d edges (%d events) along, %d (%d) against; want one edge and one event", outcome, ab, abEv, ba, baEv)
			}
		}
	})

	t.Run("an edge of the same type the other way is close_target_conflict", func(t *testing.T) {
		for _, outcome := range []string{CloseOutcomeDuplicate, CloseOutcomeSuperseded} {
			target, closed := e.mustCreate("against", nil, nil), closedAs(outcome)
			from, to, depType := closeLinkEdge(closed, target, outcome)
			e.manifestEdge(to, from, depType)
			_, err := e.linkImport(closed, target, outcome)
			var conflict *ErrCloseTargetConflict
			if !errors.As(err, &conflict) {
				t.Fatalf("%s: link %v, want close_target_conflict", outcome, err)
			}
			if ab, ba, _, _ := e.edgesBetween(from, to, depType); ab != 0 || ba != 1 {
				t.Errorf("%s: %d edges along, %d against after the refusal; want 0 and the 1 that was there", outcome, ab, ba)
			}
		}
	})
}
