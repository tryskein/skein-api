package issues

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// syncFilters are the filters a client synchronising its copy of the list
// uses: the time window of updated_at and created_at (…Since inclusive,
// …Before exclusive), a set of ids and the exact author. Both issue lists
// (ListIssues, ListAllIssues) and their counts apply them through clauses,
// so every path of a list sees the same predicates.
type syncFilters struct {
	UpdatedSince, UpdatedBefore *time.Time
	CreatedSince, CreatedBefore *time.Time
	IDs                         []string
	CreatedByUser               *uuid.UUID
}

// clauses is the WHERE clauses of the filters that are set, none for a
// zero syncFilters.
func (f syncFilters) clauses(addParam func(any) string) []string {
	var out []string
	if f.UpdatedSince != nil {
		out = append(out, fmt.Sprintf("i.updated_at >= %s", addParam(*f.UpdatedSince)))
	}
	if f.UpdatedBefore != nil {
		out = append(out, fmt.Sprintf("i.updated_at < %s", addParam(*f.UpdatedBefore)))
	}
	if f.CreatedSince != nil {
		out = append(out, fmt.Sprintf("i.created_at >= %s", addParam(*f.CreatedSince)))
	}
	if f.CreatedBefore != nil {
		out = append(out, fmt.Sprintf("i.created_at < %s", addParam(*f.CreatedBefore)))
	}
	if f.IDs != nil {
		out = append(out, fmt.Sprintf("i.id = ANY(%s)", addParam(f.IDs)))
	}
	if f.CreatedByUser != nil {
		out = append(out, fmt.Sprintf("i.created_by = %s", addParam(*f.CreatedByUser)))
	}
	return out
}

// direction is the SQL of a walk's order: the ORDER BY keyword and the
// comparison that reads the rows strictly after a cursor position.
type direction struct {
	sql   string
	after string
}

// walkDirection is the direction of order: "asc" walks the oldest first;
// anything else ("" or "desc") the newest first, as the lists always have.
func walkDirection(order string) direction {
	if order == OrderAsc {
		return direction{sql: "ASC", after: ">"}
	}
	return direction{sql: "DESC", after: "<"}
}

// CountIssues is the number of issues ListIssues returns over all its
// pages for args: the same WHERE clauses, without the cursor, the limit
// and the order. The ranked mode (ProjectIDs) has no count.
func (s *Store) CountIssues(ctx context.Context, args ListIssuesArgs) (int, error) {
	if args.ProjectIDs != nil {
		return 0, errors.New("counting issues: the ranked mode has no count")
	}
	h, err := s.horizon(ctx)
	if err != nil {
		return 0, err
	}
	var params []any
	addParam := func(v any) string {
		params = append(params, v)
		return fmt.Sprintf("$%d", len(params))
	}
	clauses, _ := listIssuesWhere(ctx, args, addParam, readerBlockedBinder(h, addParam))
	return s.countListIssues(ctx, clauses, params)
}

// CountAllIssues is the number of issues ListAllIssues returns over all
// its pages for args — the caller's visibility within the key's scope and
// the same filters, without the cursor, the limit and the order. A search
// (Q) has no count here: its walk adds the semantic rows, which only the
// list reads.
func (s *Store) CountAllIssues(ctx context.Context, args ListAllIssuesArgs) (int, error) {
	if strings.TrimSpace(args.Q) != "" {
		return 0, errors.New("counting all issues: a search has no count")
	}
	h, err := s.horizon(ctx)
	if err != nil {
		return 0, err
	}
	scopeU, scopeV, err := args.Scope.Bind(ctx, s.pool)
	if err != nil {
		return 0, err
	}
	clauses, params := buildAllIssuesWhere(h, readerHorizon{unrestricted: scopeU, visible: scopeV}, args)
	return s.countAllIssues(ctx, clauses, params)
}
