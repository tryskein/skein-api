package imports

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/testsupport"
)

// TestRender_FindingTargetsInTheHorizon — the projects the findings of a
// snapshot name are in the reader's horizon even when no written edge
// names them: a reader who sees them gets the findings unmasked, every
// one of them, in errors and in the failed items and refused edges of a
// per-node pass.
func TestRender_FindingTargetsInTheHorizon(t *testing.T) {
	e := newResultEnv(t)
	var qs [4]uuid.UUID
	for i := range qs {
		qs[i], _ = testsupport.SeedProject(t, e.pool, e.alice, "rft")
	}
	m := &Manifest{ImportID: "rft-import", Items: []Item{{Key: "a"}, {Key: "b"}}}
	cycle := errcode.DependencyCycle.String()
	s := e.snapshot(SnapshotInput{ImportID: "rft-import", Project: e.p, State: ResultPartial, Manifest: m,
		IssueIDs: []string{"", ""}, EdgeStates: []string{},
		Errors: []Diagnostic{{Code: cycle, Path: "items[0]", Key: "a"}, {Code: cycle, Path: "items[1]", Key: "b"}}})
	s.Errors[0].TargetProject, s.Errors[1].TargetProject = &qs[0], &qs[1]
	s.Partial = &SnapshotPartial{Committed: []string{}, NotStarted: []string{},
		Failed:       []PartialFinding{{Key: "a", Code: cycle, Path: "items[0]", TargetProject: &qs[2]}},
		WaitingEdges: []string{},
		RefusedEdges: []PartialFinding{{Path: "edges[0]", Code: cycle, TargetProject: &qs[3]}}}

	d := e.render(s, authz.ForUser(e.alice))
	if len(d.Errors) != 2 || d.Errors[0].Code != cycle || d.Errors[1].Code != cycle {
		t.Errorf("errors %+v, want both unmasked", d.Errors)
	}
	if d.Partial == nil || len(d.Partial.Failed) != 1 || d.Partial.Failed[0].Code != cycle ||
		len(d.Partial.RefusedEdges) != 1 || d.Partial.RefusedEdges[0].Code != cycle {
		t.Errorf("partial %+v, want the failed item and the refused edge unmasked", d.Partial)
	}
}

// attemptReport stores an attempt report of author and returns its id.
func (e *renderEnv) attemptReport(author uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `
INSERT INTO import_attempts (created_by, state, report, expires_at)
VALUES ($1, 'rejected', '{}'::jsonb, now() + interval '1 hour') RETURNING id`, author).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_renderings WHERE attempt_id = $1`, id)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_attempts WHERE id = $1`, id)
	})
	return id
}

// TestResults_IssueSources — a result source names exactly one of a
// snapshot and an attempt; an unknown snapshot, an unknown attempt and the
// attempt of another author are not there; the author gets the report of
// an attempt.
func TestResults_IssueSources(t *testing.T) {
	e := newRenderEnv(t)
	ctx := context.Background()
	alice := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
	snap := e.recorded(1, "")
	attempt := e.attemptReport(e.alice)

	for name, src := range map[string]ResultSource{
		"neither": {},
		"both":    {SnapshotID: snap, AttemptID: attempt},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := e.results.Issue(ctx, src, alice)
			if err == nil || errors.Is(err, ErrResultSourceNotFound) {
				t.Errorf("Issue answered %v, want the refusal of the source", err)
			}
		})
	}
	t.Run("an unknown snapshot", func(t *testing.T) {
		if _, err := e.results.Issue(ctx, ResultSource{SnapshotID: uuid.New()}, alice); !errors.Is(err, ErrResultSourceNotFound) {
			t.Errorf("Issue answered %v, want ErrResultSourceNotFound", err)
		}
	})
	t.Run("an unknown attempt", func(t *testing.T) {
		if _, err := e.results.Issue(ctx, ResultSource{AttemptID: uuid.New()}, alice); !errors.Is(err, ErrResultSourceNotFound) {
			t.Errorf("Issue answered %v, want ErrResultSourceNotFound", err)
		}
	})
	t.Run("the attempt of another author", func(t *testing.T) {
		carol := Reader{UserID: e.carol, Scope: authz.ForUser(e.carol)}
		if _, err := e.results.Issue(ctx, ResultSource{AttemptID: attempt}, carol); !errors.Is(err, ErrResultSourceNotFound) {
			t.Errorf("Issue answered %v, want ErrResultSourceNotFound", err)
		}
	})
	t.Run("a failed read of the attempt", func(t *testing.T) {
		_, err := failRead(t, e.pool, "", []string{"import_attempts"}, func() (Outcome, error) {
			_, err := e.results.Issue(ctx, ResultSource{AttemptID: attempt}, alice)
			return Outcome{}, err
		})
		if err == nil || errors.Is(err, ErrResultSourceNotFound) {
			t.Errorf("Issue answered %v, want the error of the read", err)
		}
	})
	t.Run("the attempt of its author", func(t *testing.T) {
		tok, err := e.results.Issue(ctx, ResultSource{AttemptID: attempt}, alice)
		if err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if doc, err := e.results.Read(ctx, tok.Token); err != nil || len(doc) == 0 {
			t.Errorf("Read answered %d bytes, %v", len(doc), err)
		}
	})
}

// TestResults_ReadRefusals — a token shorter than its tag is malformed,
// and a failed read of a well-formed token is an error, not an empty
// result.
func TestResults_ReadRefusals(t *testing.T) {
	e := newRenderEnv(t)
	ctx := context.Background()
	if _, err := e.results.Read(ctx, "x"); !errors.Is(err, ErrResultTokenInvalid) {
		t.Errorf("Read of a short token: %v, want ErrResultTokenInvalid", err)
	}
	tok, err := e.results.Issue(ctx, ResultSource{SnapshotID: e.recorded(1, "")},
		Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	var doc []byte
	_, err = failRead(t, e.pool, "", []string{"import_result_tokens"}, func() (Outcome, error) {
		var err error
		doc, err = e.results.Read(ctx, tok.Token)
		return Outcome{}, err
	})
	if err == nil || errors.Is(err, ErrResultTokenInvalid) || doc != nil {
		t.Errorf("a failed read answered %d bytes, %v; want the error of the read", len(doc), err)
	}
}

// TestSweepRenderings_CountsEveryGroup — the sweep counts the renderings it
// removes over every project it gives bytes back to, and a rendering of an
// attempt report, charged to no project, too.
func TestSweepRenderings_CountsEveryGroup(t *testing.T) {
	e := newRenderEnv(t)
	ctx := context.Background()
	alice := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
	if _, err := e.results.Issue(ctx, ResultSource{SnapshotID: e.recorded(1, "")}, alice); err != nil {
		t.Fatalf("Issue of the snapshot: %v", err)
	}
	if _, err := e.results.Issue(ctx, ResultSource{AttemptID: e.attemptReport(e.alice)}, alice); err != nil {
		t.Fatalf("Issue of the attempt: %v", err)
	}
	now := time.Now().Add(e.results.LinkTTL + time.Minute)
	var idle int
	if err := e.pool.QueryRow(ctx, `
SELECT count(*) FROM import_renderings r
 WHERE NOT EXISTS (SELECT 1 FROM import_result_tokens t WHERE t.rendering_id = r.id AND t.expires_at > $1)`,
		now).Scan(&idle); err != nil {
		t.Fatal(err)
	}
	if idle < 2 {
		t.Fatalf("%d idle renderings before the sweep, want at least the two issued", idle)
	}
	var removed int
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		var err error
		removed, err = SweepRenderings(ctx, tx, now)
		return err
	}); err != nil {
		t.Fatalf("SweepRenderings: %v", err)
	}
	if removed != idle {
		t.Errorf("the sweep counted %d renderings, want the %d it removed", removed, idle)
	}
}
