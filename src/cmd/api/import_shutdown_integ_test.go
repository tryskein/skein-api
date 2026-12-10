package main

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

type importStopFunc func(context.Context) error

func (stop importStopFunc) Stop(ctx context.Context) error { return stop(ctx) }

// TestAfterSignal_ImportEndsBeforeStopServers — matrix row 75 (INV-20): the
// sequence main runs after the signal ends a live atomic import (failed, in
// the database) before stopServers begins.
func TestAfterSignal_ImportEndsBeforeStopServers(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	alice, _ := testsupport.SeedUser(t, pool, "")
	project, _ := testsupport.SeedProject(t, pool, alice, "imsd")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM imports WHERE project_id = $1`, project)
	})
	_, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	grant := apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{project}}}
	key, err := apikeys.New(pool).Create(ctx, apikeys.NewKey{UserID: alice, Label: "import shutdown", Prefix: prefix, Hash: hash, Grant: grant},
		testsupport.KeyTTLPolicy)
	if err != nil {
		t.Fatal(err)
	}
	call := auth.WithUserID(ctx, alice)
	call = auth.WithUserRole(call, "user")
	call = auth.WithAPIKeyID(call, key.ID)
	call = auth.WithKeyGrant(call, grant)
	call = auth.WithSessionID(call, "mcp-session-import-shutdown")

	executor := imports.NewExecutor(pool, issues.NewStore(pool), apikeys.New(pool), imports.SystemClock{})
	intake := &imports.Intake{Pool: pool, Clock: imports.SystemClock{}, Executor: executor,
		Checker: imports.DBChecker{Pool: pool, Projects: projects.NewStore(pool), Deps: dependencies.NewStore(pool)}}
	data := []byte(`{"schema":"skein-import/v1","importId":"shutdown-75","project":"` + project.String() +
		`","items":[{"key":"a","type":"task","title":"T"},{"key":"b","parent":"a","type":"task","title":"T"}]}`)
	out, err := intake.Run(call, imports.Call{UserID: alice, Bytes: data, Window: imports.ResponseWindow,
		Options: imports.CallOptions{Atomic: "all", DupCheck: "off", Kind: "agent_directed"}})
	if err != nil || out.Kind != imports.OutcomeAccepted {
		t.Fatalf("the import call: %v %+v", err, out)
	}

	// Hold the import: its write transaction waits for the item rows of its
	// record, which the test locks.
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT 1 FROM import_items WHERE import_record_id = $1 FOR UPDATE`, out.RecordID); err != nil {
		t.Fatal(err)
	}
	execution := executor.Start(call, out)
	deadline := time.Now().Add(60 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted AND locktype IN ('transactionid', 'tuple')`).
			Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the import never waited for the held rows")
		}
		time.Sleep(50 * time.Millisecond)
	}

	var stateAtStop string
	var executionEnded bool
	internal := &seamStopper{shutdown: func(context.Context) error {
		select {
		case <-execution.Done():
			executionEnded = true
		default:
		}
		return pool.QueryRow(ctx, `SELECT state FROM imports WHERE id = $1`, out.RecordID).Scan(&stateAtStop)
	}}
	const documentedStopBudget = 5 * time.Second
	start := time.Now()
	stop := importStopFunc(func(stopCtx context.Context) error {
		deadline, hasDeadline := stopCtx.Deadline()
		if !hasDeadline || deadline.Before(start.Add(documentedStopBudget)) || deadline.After(time.Now().Add(documentedStopBudget)) {
			t.Errorf("the import stop has deadline %v (set: %v), want a %s budget", deadline, hasDeadline, documentedStopBudget)
		}
		return executor.Stop(stopCtx)
	})
	result := afterSignal(stop, internal, nil, nil, func() {})
	if result != shutdownClean {
		t.Errorf("afterSignal answered %v, want clean", result)
	}
	if !executionEnded || stateAtStop != "failed" {
		t.Errorf("when stopServers began the execution ended %v and the record was %q, want ended and failed",
			executionEnded, stateAtStop)
	}
	if res := execution.Result(); res.State != imports.ResultFailed {
		t.Errorf("the execution ended %+v", res)
	}
}
