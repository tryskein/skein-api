package main

// public_counter_arbitration_test.go — matrix row 31b (NFR L on the
// published route, write timeout ≥ 2L): an ordinary create through
// POST /api/v1/projects/{project}/issues under a parent whose child counter
// two imports into two other projects are reserving ranges of. The
// neighbour takes the counter shared between the two importers, its id
// lies strictly between their ranges, and it answers 201.
//
// The stand is the wiring of main: config.Load → publicAPIServer →
// srv.Handler. Waits are observed in pg_locks.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

const arbitrationStep = 15 * time.Second

// advisoryWaiters lists the backends waiting for an advisory lock of mode,
// on the key name when name is not empty.
func advisoryWaiters(t *testing.T, pool *pgxpool.Pool, name, mode string) []int32 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
WITH k AS (SELECT hashtextextended($1, 0) AS h)
SELECT l.pid FROM pg_locks l, k
 WHERE l.locktype = 'advisory' AND NOT l.granted AND l.mode = $2
   AND ($1 = '' OR (l.objsubid = 1
        AND l.classid::text::bigint = ((k.h >> 32) & 4294967295)
        AND l.objid::text::bigint = (k.h & 4294967295)))`, name, mode)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	defer rows.Close()
	var pids []int32
	for rows.Next() {
		var pid int32
		if err := rows.Scan(&pid); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(arbitrationStep)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting until %s", what)
}

type reserved struct {
	r   issues.IDRange
	err error
}

// TestPublicCreate_BetweenTwoImporters — row 31b.
func TestPublicCreate_BetweenTwoImporters(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "")
	targetA, _ := testsupport.SeedProject(t, pool, owner, "arba")
	targetB, _ := testsupport.SeedProject(t, pool, owner, "arbb")
	parentProject, prefix := testsupport.SeedProject(t, pool, owner, "arbp")
	parent := testsupport.SeedIssue(t, pool, parentProject, owner, prefix+"-1", "shared parent", "open", 2)
	key := issues.ChildCounterKey(parent)

	srv, err := publicAPIServer(chainWiringEnv(t, ""), pool, classDeps(pool), slog.New(&recordingHandler{}))
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v %v", srv, err)
	}
	apiKey := (&classWorld{t: t, pool: pool}).key(owner, levelKey(apikeys.LevelManage))
	poolA, poolB := testsupport.NewTestPool(t), testsupport.NewTestPool(t)

	// (1) A holds P_A, Q and K exclusive; B holds P_B and waits for Q.
	enteredA, releaseA := make(chan struct{}), make(chan struct{})
	enteredB, releaseB := make(chan struct{}), make(chan struct{})
	releasedB := false
	defer func() {
		if !releasedB {
			close(releaseB)
		}
	}()
	hold := func(entered chan<- struct{}, release <-chan struct{}) func(ctx context.Context) {
		return func(ctx context.Context) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	aDone, bDone := make(chan reserved, 1), make(chan reserved, 1)
	go func() {
		r, err := issues.ReserveChildRange(context.Background(), poolA, targetA, parent, 3,
			issues.ReserveOptions{Budget: time.Minute, WhileHeld: hold(enteredA, releaseA)})
		aDone <- reserved{r, err}
	}()
	select {
	case <-enteredA:
	case <-time.After(arbitrationStep):
		t.Fatal("A never held its segment")
	}
	go func() {
		r, err := issues.ReserveChildRange(context.Background(), poolB, targetB, parent, 3,
			issues.ReserveOptions{Budget: time.Minute, WhileHeld: hold(enteredB, releaseB)})
		bDone <- reserved{r, err}
	}()
	eventually(t, "B waits for the queue of the counter", func() bool {
		return len(advisoryWaiters(t, pool, "", "ExclusiveLock")) == 1
	})

	// (2) The POST arrives and waits for K shared while A holds K.
	body, _ := json.Marshal(map[string]any{"title": "neighbour", "type": "task", "parentId": parent})
	type answer struct {
		code int
		body string
	}
	posted := make(chan answer, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+parentProject.String()+"/issues", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.HeaderAPIKey, apiKey)
		req.RemoteAddr = "192.0.2.31:4000"
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		posted <- answer{rec.Code, rec.Body.String()}
	}()
	var postPID int32
	eventually(t, "the POST waits for K shared", func() bool {
		w := advisoryWaiters(t, pool, key.LockName(), "ShareLock")
		if len(w) == 1 {
			postPID = w[0]
			return true
		}
		return false
	})

	// (3) A releases; (4) the answer and B's entry into its hold, in either
	// order. At B's entry the POST no longer waits for K.
	close(releaseA)
	var got *answer
	bEntered := false
	for got == nil || !bEntered {
		select {
		case a := <-posted:
			got = &a
			if bEntered {
				close(releaseB)
				releasedB = true
			}
		case <-enteredB:
			bEntered = true
			for _, pid := range advisoryWaiters(t, pool, key.LockName(), "ShareLock") {
				if pid == postPID {
					t.Fatal("B holds K while the POST still waits for it: B overtook the neighbour")
				}
			}
			if got != nil {
				close(releaseB)
				releasedB = true
			}
			enteredB = nil
		case <-time.After(arbitrationStep):
			t.Fatalf("timed out: answer %v, B entered %v", got, bEntered)
		}
	}

	// (5) 201, and the id strictly between A's range and B's.
	if got.code != http.StatusCreated {
		t.Fatalf("POST: %d %s, want 201", got.code, got.body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(got.body), &created); err != nil {
		t.Fatalf("decode %s: %v", got.body, err)
	}
	a, b := <-aDone, <-bDone
	if a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
	k, err := strconv.Atoi(created.ID[strings.LastIndex(created.ID, ".")+1:])
	if err != nil || !strings.HasPrefix(created.ID, parent+".") {
		t.Fatalf("created %q is not a child of %s", created.ID, parent)
	}
	if !(a.r.Last < k && k < b.r.First) {
		t.Errorf("A %v, neighbour %s, B %v: want A < neighbour < B", a.r, created.ID, b.r)
	}
}
