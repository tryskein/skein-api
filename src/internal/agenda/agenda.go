// Package agenda computes the start-of-work agenda of a user: the tasks in
// progress, the tasks ready to take, the blocked tasks and the recent
// activity around them, plus a one-line summary. It is the one source of the
// sections for every channel that serves them (the MCP tool skein_prime, the
// public API operation getAgenda); a channel resolves and checks its
// arguments (the project handle, the component) and renders the rows.
//
// The sections are not predicates of this package: each is a call of the
// store function that already defines it — ListIssues for the assignee
// sections, ListReadyRanked for readiness, RecentEventsForUser for the
// activity — so a section reads the same here as on every other surface.
package agenda

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
)

// Section names one section of the agenda.
type Section int

const (
	// InProgress — the caller's tasks in status in_progress.
	InProgress Section = iota
	// Ready — the caller's open tasks no blocker holds.
	Ready
	// Blocked — the caller's open, in-progress or deferred tasks a visible
	// blocker holds.
	Blocked
	// Activity — the recent events of tasks the caller acted on, holds or
	// created.
	Activity
)

// sections is every section, in the order of the summary.
var sections = [...]Section{InProgress, Ready, Blocked, Activity}

// String is the section's name in logs.
func (s Section) String() string {
	switch s {
	case InProgress:
		return "in-progress"
	case Ready:
		return "ready"
	case Blocked:
		return "blocked"
	case Activity:
		return "recent events"
	}
	return fmt.Sprintf("section(%d)", int(s))
}

// ErrCandidates marks the error of a task section that could not run
// because the candidate projects could not be listed: the three task
// sections then fail with the same cause.
var ErrCandidates = errors.New("listing the candidate projects")

// Candidates lists the projects the task sections walk when no project is
// named: the projects of the horizon holding a task not closed assigned to
// assignee, the most recently changed first.
type Candidates interface {
	CandidateProjects(ctx context.Context, horizon authz.Scope, assignee string) ([]uuid.UUID, error)
}

// AssignedLister is the ranked issue list (issues.Store.ListIssues with
// ProjectIDs) — the source of the in-progress and blocked sections.
type AssignedLister interface {
	ListIssues(ctx context.Context, args issues.ListIssuesArgs) (*issues.ListResult, error)
}

// ReadyLister is the ranked ready list (dependencies.Store.ListReadyRanked)
// — the source of the ready section.
type ReadyLister interface {
	ListReadyRanked(ctx context.Context, projectIDs []uuid.UUID, filters dependencies.ReadyFilters, limit int) ([]dependencies.IssueSummary, error)
}

// EventReader is the activity of a user (issues.Store.RecentEventsForUser)
// — the source of the activity section.
type EventReader interface {
	RecentEventsForUser(ctx context.Context, userID uuid.UUID, scope authz.Scope, projectID *uuid.UUID, limit int) ([]issues.UserEventDTO, error)
}

// Deps are the sources of the sections. The product passes the stores
// (NewDeps); a test may wrap one of them.
type Deps struct {
	Projects Candidates
	Assigned AssignedLister
	Ready    ReadyLister
	Events   EventReader
}

// NewDeps is Deps over the product's stores.
func NewDeps(pool *pgxpool.Pool, issuesStore *issues.Store, depsStore *dependencies.Store) Deps {
	return Deps{
		Projects: PoolCandidates{Pool: pool},
		Assigned: issuesStore,
		Ready:    depsStore,
		Events:   issuesStore,
	}
}

// Input is what the agenda is computed for. The channel has resolved and
// checked every field: the explicit project is visible, the component is
// visible and lies in the explicit project when both are given, Limit is in
// the channel's range.
type Input struct {
	UserID   uuid.UUID
	Username string
	// ExplicitProjectID is the project the caller named, and only that:
	// the project of ComponentID is never put here. It narrows all four
	// sections.
	ExplicitProjectID *uuid.UUID
	// ComponentID narrows the three task sections, not the activity.
	ComponentID *uuid.UUID
	// Limit is the most rows of each section.
	Limit int
}

// Result is the agenda. A section whose source failed is empty and its
// error is in Err; the other sections are whole.
type Result struct {
	InProgress []issues.IssueSummary
	Ready      []dependencies.IssueSummary
	Blocked    []issues.IssueSummary
	Activity   []issues.UserEventDTO
	// Summary is the one-line summary of the rows given out.
	Summary string

	errs [len(sections)]error
}

// Err is the error of section s; nil when it was read.
func (r Result) Err(s Section) error {
	if int(s) < 0 || int(s) >= len(r.errs) {
		return fmt.Errorf("agenda: no section %d", int(s))
	}
	return r.errs[s]
}

// Compute reads the four sections of the agenda of in.UserID, in the
// horizon of the request (authz.FromContext: the user's visible projects
// within the scope of the request's key).
//
// The task sections walk the candidate projects (the explicit project
// alone when one is named, Candidates otherwise) in their order and fill
// each section project by project up to Limit, the rows of a project in
// the order of the section's list; one statement per section, whatever the
// number of projects. The activity is narrowed by the explicit project
// only. The sections are read in parallel; the failure of one does not
// touch the others.
func Compute(ctx context.Context, deps Deps, in Input) Result {
	horizon := authz.FromContext(ctx)
	var (
		res Result
		wg  sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		items, err := deps.Events.RecentEventsForUser(ctx, in.UserID, horizon, in.ExplicitProjectID, in.Limit)
		if err != nil {
			res.errs[Activity] = fmt.Errorf("reading the recent events: %w", err)
			return
		}
		res.Activity = items
	}()

	projectIDs, err := candidateProjects(ctx, deps.Projects, horizon, in)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrCandidates, err)
		res.errs[InProgress], res.errs[Ready], res.errs[Blocked] = err, err, err
	} else {
		wg.Add(3)
		go func() {
			defer wg.Done()
			items, err := assigned(ctx, deps.Assigned, projectIDs, in, []string{issues.StatusInProgress}, nil)
			if err != nil {
				res.errs[InProgress] = fmt.Errorf("listing the tasks in progress: %w", err)
				return
			}
			res.InProgress = items
		}()
		go func() {
			defer wg.Done()
			items, err := ready(ctx, deps.Ready, projectIDs, in)
			if err != nil {
				res.errs[Ready] = fmt.Errorf("listing the ready tasks: %w", err)
				return
			}
			res.Ready = items
		}()
		go func() {
			defer wg.Done()
			// blocked is the derived flag of the list row (sk-31), over
			// the statuses a task can be held in: a closed or standing task
			// is not blocked, whatever points at it.
			isBlocked := true
			items, err := assigned(ctx, deps.Assigned, projectIDs, in,
				[]string{issues.StatusOpen, issues.StatusInProgress, issues.StatusDeferred}, &isBlocked)
			if err != nil {
				res.errs[Blocked] = fmt.Errorf("listing the blocked tasks: %w", err)
				return
			}
			res.Blocked = items
		}()
	}
	wg.Wait()

	if res.InProgress == nil {
		res.InProgress = []issues.IssueSummary{}
	}
	if res.Ready == nil {
		res.Ready = []dependencies.IssueSummary{}
	}
	if res.Blocked == nil {
		res.Blocked = []issues.IssueSummary{}
	}
	if res.Activity == nil {
		res.Activity = []issues.UserEventDTO{}
	}
	res.Summary = Summarize(len(res.InProgress), len(res.Ready), len(res.Blocked), res.Activity)
	return res
}

// candidateProjects is the explicit project alone, or the candidates of the
// horizon. A caller without a username holds no task, so it has none.
func candidateProjects(ctx context.Context, c Candidates, horizon authz.Scope, in Input) ([]uuid.UUID, error) {
	if in.ExplicitProjectID != nil {
		return []uuid.UUID{*in.ExplicitProjectID}, nil
	}
	if in.Username == "" {
		return []uuid.UUID{}, nil
	}
	ids, err := c.CandidateProjects(ctx, horizon, in.Username)
	if err != nil {
		return nil, err
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return ids, nil
}

// assigned is a ranked list of the caller's tasks of the given statuses.
func assigned(ctx context.Context, src AssignedLister, projectIDs []uuid.UUID, in Input, statuses []string, isBlocked *bool) ([]issues.IssueSummary, error) {
	if in.Username == "" || len(projectIDs) == 0 {
		return []issues.IssueSummary{}, nil
	}
	username := in.Username
	res, err := src.ListIssues(ctx, issues.ListIssuesArgs{
		ProjectIDs:  projectIDs,
		Statuses:    statuses,
		Assignee:    &username,
		ComponentID: in.ComponentID,
		IsBlocked:   isBlocked,
		Limit:       in.Limit,
	})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

// ready is the ranked ready list of the caller's tasks.
func ready(ctx context.Context, src ReadyLister, projectIDs []uuid.UUID, in Input) ([]dependencies.IssueSummary, error) {
	if len(projectIDs) == 0 {
		return []dependencies.IssueSummary{}, nil
	}
	filters := dependencies.ReadyFilters{ComponentID: in.ComponentID}
	if in.Username != "" {
		username := in.Username
		filters.Assignee = &username
	}
	return src.ListReadyRanked(ctx, projectIDs, filters, in.Limit)
}

// PoolCandidates lists the candidate projects with one statement on the
// assignee index: every project of the horizon holding a task not closed
// assigned to the user (the three task sections all filter on the
// assignee, so no other project can contribute a row and none of these is
// left out), by the latest change of those tasks, then by project id.
type PoolCandidates struct {
	Pool *pgxpool.Pool
}

// CandidateProjects implements Candidates.
func (c PoolCandidates) CandidateProjects(ctx context.Context, horizon authz.Scope, assignee string) ([]uuid.UUID, error) {
	unrestricted, visible, err := horizon.Bind(ctx, c.Pool)
	if err != nil {
		return nil, fmt.Errorf("binding the visible set: %w", err)
	}
	rows, err := c.Pool.Query(ctx, `
SELECT i.project_id
  FROM issues i
 WHERE i.assignee = $1
   AND i.status <> 'closed'
   AND `+authz.ProjectVisibleExpr("i", "$2", "$3")+`
 GROUP BY i.project_id
 ORDER BY max(i.updated_at) DESC, i.project_id`, assignee, unrestricted, visible)
	if err != nil {
		return nil, fmt.Errorf("listing the projects: %w", err)
	}
	defer rows.Close()
	out := []uuid.UUID{}
	for rows.Next() {
		var pid uuid.UUID
		if err := rows.Scan(&pid); err != nil {
			return nil, fmt.Errorf("scanning a project: %w", err)
		}
		out = append(out, pid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the projects: %w", err)
	}
	return out, nil
}

// Summarize is the deterministic one-line summary of the sections: the
// counts of the three task sections given out, then the latest event. Same
// input, same text; the clock is never read. A channel that drops rows of a
// section after Compute counts what it gives out.
func Summarize(inProgress, ready, blocked int, events []issues.UserEventDTO) string {
	var b strings.Builder
	b.Grow(128)
	fmt.Fprintf(&b, "You have %d in-progress, %d ready, %d blocked.",
		inProgress, ready, blocked)
	if len(events) > 0 {
		latest := events[0]
		fmt.Fprintf(&b, " Latest activity: %s on %s",
			latest.Type, latest.IssueID)
		if latest.Title != "" {
			fmt.Fprintf(&b, " (%s)", latest.Title)
		}
		fmt.Fprintf(&b, " by %s at %s.",
			latest.Actor, latest.OccurredAt.UTC().Format(time.RFC3339))
	} else {
		b.WriteString(" No recent activity.")
	}
	return b.String()
}
