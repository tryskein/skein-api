package publicapi

// agenda.go — getAgenda (US-1): the start-of-work summary of the key's
// owner, the sections of the MCP tool skein_prime from the same domain
// package (agenda.Compute), answered whole or not at all (R-3).

import (
	"errors"
	"net/http"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/agenda"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
)

// OperationGetAgenda is the operationId of the summary.
const OperationGetAgenda = "getAgenda"

// agendaLimit is the range of limit= of getAgenda: rows per section.
var agendaLimit = Limit{Min: 1, Max: 25, Default: 10}

// agendaAPI serves getAgenda.
type agendaAPI struct {
	*issuesAPI
	// sections are the sources of the sections (agenda.NewDeps in the
	// product).
	sections agenda.Deps
}

// Agenda is the start-of-work summary of the key's owner.
type Agenda struct {
	// User is the key's owner.
	User AgendaUser `json:"user"`
	// Executor is who runs the request: the key, and the worker of
	// X-Skein-Worker-Id when the request names one.
	Executor AgendaExecutor `json:"executor"`
	// Scope is the project and the component the summary was narrowed to;
	// null when neither was given.
	Scope *AgendaScope `json:"scope" extensions:"x-nullable"`
	// MyInProgress are the owner's issues in progress.
	MyInProgress []issues.IssueSummary `json:"myInProgress"`
	// ReadyForMe are the owner's issues ready to start, in the order of
	// readiness: priority, then freshness, then id. Their rows carry no
	// labels member: readiness does not read the labels, and an absent
	// member says "not given", not "no labels".
	ReadyForMe []AgendaReadyRow `json:"readyForMe"`
	// Blocked are the owner's open, in-progress and deferred issues with a
	// blocker he sees.
	Blocked []issues.IssueSummary `json:"blocked"`
	// RecentActivity are the latest events of the issues the owner acted
	// on, holds or created, newest first.
	RecentActivity []issues.UserEventDTO `json:"recentActivity"`
	// Summary is one line: the counts of the sections and the latest event.
	Summary string `json:"summary"`
}

// SectionRowType is the row of the three issue sections: fields= names its
// fields.
func (Agenda) SectionRowType() reflect.Type { return reflect.TypeFor[issues.IssueSummary]() }

// SectionNames are the issue sections fields= projects.
func (Agenda) SectionNames() []string { return []string{"myInProgress", "readyForMe", "blocked"} }

// AgendaUser is the key's owner.
type AgendaUser struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Email   string    `json:"email"`
	IsAdmin bool      `json:"isAdmin"`
}

// AgendaExecutor is the executor of the request.
type AgendaExecutor struct {
	// KeyID is the API key of the request.
	KeyID uuid.UUID `json:"keyId"`
	// WorkerID is X-Skein-Worker-Id of the request; null without it.
	WorkerID *string `json:"workerId" extensions:"x-nullable"`
}

// AgendaScope is what the summary was narrowed to.
type AgendaScope struct {
	// Project is the project given, or the project of the component when
	// only the component was given.
	Project *AgendaScopeProject `json:"project" extensions:"x-nullable"`
	// Component is the component given; null without one.
	Component *AgendaScopeComponent `json:"component" extensions:"x-nullable"`
}

// AgendaScopeProject names the project of the scope.
type AgendaScopeProject struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	IDPrefix string    `json:"idPrefix"`
}

// AgendaScopeComponent names the component of the scope.
type AgendaScopeComponent struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// AgendaReadyRow is a row of the ready section: the issue's summary without
// its labels.
type AgendaReadyRow struct {
	issues.IssueSummary
	// Labels is never sent in this section: readiness does not read the
	// labels (it shadows the member of the summary, left unset).
	Labels []string `json:"labels,omitempty"`
}

// getAgenda answers the start-of-work summary of the key's owner.
//
// @Summary Start-of-work summary
// @Description Returns, in one call, who the key's owner is, the executor of the request, and his issues: in progress, ready to start, blocked, and the recent activity of his issues, with a one-line summary — the same sections as the MCP tool skein_prime, chosen by the same rules within the key's scope.
// @Description
// @Description Without project the issue sections walk the projects where the owner has an issue that is not closed, freshest first, and fill each section project by project up to limit; there is no global re-sort. With project only that project is read, in every section. A component narrows the three issue sections to its issues and does not narrow the recent activity; with a component alone its project is echoed in scope. An issue is ready when it is open and no blocks or waits-for link points to an issue that still blocks — any status but closed and standing, hidden ones included; it is blocked when it is open, in progress or deferred and blocked by an issue the owner sees, so an issue whose only blocker is hidden is in neither section. The rows of readyForMe carry no labels member.
// @Description
// @Description The summary is answered whole: when any section cannot be read the request fails with 500, never with an empty section. fields= projects the rows of the three issue sections (id always stays); user, executor, scope, recentActivity and summary are not projected. Read-only.
// @Tags Me
// @Produce json
// @Security SkeinApiKey[read]
// @Param project query string false "Project handle: UUID, prefix, alias or name of a project within reach. Narrows every section"
// @Param component query string false "Component UUID: narrows the three issue sections to its issues"
// @Param limit query int false "Rows per section, 1..25 (default 10); a value outside the range is refused, never clamped" minimum(1) maximum(25) default(10)
// @Param fields query string false "Comma-separated fields of each row of the issue sections to return (plus id)"
// @Param X-Skein-Worker-Id header string false "The worker of the key running the request, echoed in executor.workerId"
// @Success 200 {object} Agenda "The summary"
// @Failure 400 {object} ProblemDocument "Unknown or repeated parameter, limit out of range, a component that is not a UUID or not of the given project (field component), an unknown field in fields (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "The user of the API key no longer exists (code user_not_found)"
// @Failure 422 {object} ProblemDocument "The project is not within reach (code project_not_found) or ambiguous (code ambiguous_project); the component does not exist, is archived or is not within reach of the key (code component_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error, a section included (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/me/agenda [get]
// @ID getAgenda
func (a *agendaAPI) getAgenda(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "project", "component", "limit") {
		return
	}
	limit, err := ParseLimit(r, agendaLimit)
	if err != nil {
		WriteParseError(w, err)
		return
	}
	q := &query{w: w, r: r}
	handle, withProject := q.one("project")
	rawComponent, withComponent := q.one("component")
	if q.bad {
		return
	}
	var componentID uuid.UUID
	if withComponent {
		componentID, err = uuid.Parse(rawComponent)
		if err != nil {
			q.failField("component", "component must be a UUID")
			return
		}
	}
	ctx := r.Context()
	callerID := callerOf(r)
	horizon := authz.FromContext(ctx)

	var scope *AgendaScope
	var explicitProject *uuid.UUID
	if withProject {
		projectID, ok := a.referencedProject(w, r, handle)
		if !ok {
			return
		}
		explicitProject = &projectID
		scope = &AgendaScope{Project: &AgendaScopeProject{ID: projectID}}
	}
	var componentArg *uuid.UUID
	if withComponent {
		component, ok := a.visibleComponent(w, r, horizon, componentID)
		if !ok {
			return
		}
		if explicitProject != nil && *explicitProject != component.projectID {
			q.failField("component", "component does not belong to the given project")
			return
		}
		if scope == nil {
			scope = &AgendaScope{Project: &AgendaScopeProject{ID: component.projectID}}
		}
		scope.Component = &AgendaScopeComponent{ID: componentID, Name: component.name}
		componentArg = &componentID
	}
	if scope != nil {
		if err := a.pool.QueryRow(ctx, `SELECT name, id_prefix FROM projects WHERE id = $1`, scope.Project.ID).
			Scan(&scope.Project.Name, &scope.Project.IDPrefix); err != nil {
			WriteInternalError(w, r, "reading the project of the scope", err)
			return
		}
	}

	var user AgendaUser
	var username, role string
	var external bool
	err = a.pool.QueryRow(ctx, `SELECT username, name, email, role, is_external FROM users WHERE id = $1`, callerID).
		Scan(&username, &user.Name, &user.Email, &role, &external)
	if errors.Is(err, pgx.ErrNoRows) {
		writeCode(w, errcode.UserNotFound, OriginPath, "the user of the API key no longer exists", nil)
		return
	}
	if err != nil {
		WriteInternalError(w, r, "loading the caller", err)
		return
	}
	user.ID = callerID
	user.IsAdmin = auth.IsAdminRole(role, external)

	keyID, ok := auth.APIKeyIDFrom(ctx)
	if !ok {
		WriteInternalError(w, r, "reading the API key of the request", errors.New("the request carries no API key id"))
		return
	}
	executor := AgendaExecutor{KeyID: keyID}
	if worker, present, _ := workerIDOf(r); present {
		executor.WorkerID = &worker
	}

	res := agenda.Compute(ctx, a.sections, agenda.Input{
		UserID:            callerID,
		Username:          username,
		ExplicitProjectID: explicitProject,
		ComponentID:       componentArg,
		Limit:             limit,
	})
	for _, section := range []agenda.Section{agenda.InProgress, agenda.Ready, agenda.Blocked, agenda.Activity} {
		if err := res.Err(section); err != nil {
			WriteInternalError(w, r, "reading the "+section.String()+" section", err)
			return
		}
	}
	ready, err := a.readyRows(r, callerID, horizon, res)
	if err != nil {
		WriteInternalError(w, r, "reading the rows of the ready section", err)
		return
	}
	WriteJSON(w, r, http.StatusOK, Agenda{
		User:           user,
		Executor:       executor,
		Scope:          scope,
		MyInProgress:   res.InProgress,
		ReadyForMe:     ready,
		Blocked:        res.Blocked,
		RecentActivity: res.Activity,
		Summary:        agenda.Summarize(len(res.InProgress), len(ready), len(res.Blocked), res.Activity),
	})
}

// readyRows reads the rows of the ready section in the order of readiness,
// in one statement that also decides their visibility: an issue that went
// out of reach after the section chose it is left out.
func (a *agendaAPI) readyRows(r *http.Request, caller uuid.UUID, horizon authz.Scope, res agenda.Result) ([]AgendaReadyRow, error) {
	ids := make([]string, 0, len(res.Ready))
	for _, it := range res.Ready {
		ids = append(ids, it.ID)
	}
	rows, err := a.issues.SummariesForIDsVisible(r.Context(), ids, caller, horizon)
	if err != nil {
		return nil, err
	}
	out := make([]AgendaReadyRow, 0, len(ids))
	for _, id := range ids {
		if row, ok := rows[id]; ok {
			out = append(out, AgendaReadyRow{IssueSummary: row})
		}
	}
	return out, nil
}

// agendaComponent is a component the summary may be narrowed to.
type agendaComponent struct {
	projectID uuid.UUID
	name      string
}

// visibleComponent reads a component that is not archived and whose project
// the caller sees within the key's scope. Any other component — missing,
// archived, out of reach of the owner or of the key — is the same 422
// component_not_found, which names neither the component nor its project.
func (a *agendaAPI) visibleComponent(w http.ResponseWriter, r *http.Request, horizon authz.Scope, id uuid.UUID) (agendaComponent, bool) {
	ctx := r.Context()
	notFound := func() (agendaComponent, bool) {
		writeCode(w, errcode.ComponentNotFound, OriginBody, "component does not exist or is not visible",
			map[string]any{"componentId": id.String()})
		return agendaComponent{}, false
	}
	var c agendaComponent
	err := a.pool.QueryRow(ctx, `SELECT project_id, name FROM components WHERE id = $1 AND archived_at IS NULL`, id).
		Scan(&c.projectID, &c.name)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound()
	}
	if err != nil {
		WriteInternalError(w, r, "reading a component", err)
		return agendaComponent{}, false
	}
	if _, err := authz.ProjectAccess(ctx, a.pool, horizon, c.projectID); err != nil {
		if errors.Is(err, authz.ErrNotVisible) {
			return notFound()
		}
		WriteInternalError(w, r, "checking a component's project", err)
		return agendaComponent{}, false
	}
	return c, true
}
