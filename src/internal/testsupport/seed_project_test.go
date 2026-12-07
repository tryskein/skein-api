package testsupport

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestInsertSeedProject_RedrawsATakenPrefix: the integration run shares one
// database, so the six random hex characters of a seeded prefix can equal
// the prefix of a project still alive there. The seed must then draw again
// instead of failing on idx_projects_id_prefix_lower (case-insensitive: the
// living project's prefix is stored in upper case), and must leave that
// project untouched.
func TestInsertSeedProject_RedrawsATakenPrefix(t *testing.T) {
	pool := NewTestPool(t)
	ctx := context.Background()
	owner, _ := SeedUser(t, pool, "")
	spaceID := TestSpace(t, pool)

	const namePrefix = "tsdraw"
	taken := uuid.Must(uuid.NewRandom())
	// The second draw differs from the first in its leading hex character
	// (the high nibble of byte 0, which a v4 UUID leaves random), so the two
	// prefixes are distinct by construction, not by chance.
	fresh := taken
	fresh[0] ^= 0x80
	prefixOf := func(id uuid.UUID) string { return namePrefix + id.String()[:6] }

	occupant := uuid.Must(uuid.NewRandom())
	occupantPrefix := strings.ToUpper(prefixOf(taken))
	if _, err := pool.Exec(ctx, `
INSERT INTO projects (id, name, id_prefix, default_id_mode, description, git_repos,
                      created_by, created_at, updated_at, metadata, space_id)
VALUES ($1, $2, $3, 'counter', '', '[]'::jsonb, $4, now(), now(), '{}'::jsonb, $5)`,
		occupant, "tsdraw_occupant_"+occupant.String()[:8], occupantPrefix, owner, spaceID); err != nil {
		t.Fatalf("seed the project holding the prefix: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = ANY($1)`,
			[]uuid.UUID{occupant, taken, fresh})
	})

	draws := []uuid.UUID{taken, fresh}
	next := func() uuid.UUID {
		if len(draws) == 0 {
			t.Fatal("the seed drew more ids than the test supplied")
		}
		id := draws[0]
		draws = draws[1:]
		return id
	}
	id, prefix := insertSeedProject(t, pool, owner, spaceID, namePrefix, next)

	if id != fresh || prefix != prefixOf(fresh) {
		t.Fatalf("seeded (%s, %s), want the second draw (%s, %s)", id, prefix, fresh, prefixOf(fresh))
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT id_prefix FROM projects WHERE id = $1`, fresh).Scan(&stored); err != nil {
		t.Fatalf("read the seeded project: %v", err)
	}
	if stored != prefixOf(fresh) {
		t.Errorf("stored id_prefix %q, want %q", stored, prefixOf(fresh))
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE id = $1`, taken).Scan(&n); err != nil {
		t.Fatalf("count the rejected draw: %v", err)
	}
	if n != 0 {
		t.Errorf("the draw with the taken prefix was inserted (%d rows)", n)
	}
	if err := pool.QueryRow(ctx, `SELECT id_prefix FROM projects WHERE id = $1`, occupant).Scan(&stored); err != nil {
		t.Fatalf("read the occupant: %v", err)
	}
	if stored != occupantPrefix {
		t.Errorf("occupant id_prefix %q, want %q", stored, occupantPrefix)
	}
}
