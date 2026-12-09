package imports

// ids.go — the ids the import gives the items of a manifest (FR-006):
//
//   - under an existing parent, and at the top of a project in counter
//     mode, from a range reserved on the existing counter
//     (issues.ReserveChildRange, issues.ReserveCounterRange), in manifest
//     order;
//   - under a parent the manifest itself creates, parent.(s+1) …
//     parent.(s+N) in manifest order, s being the highest suffix taken
//     under the parent (as nextChildID counts it) or named by an explicit
//     id of the manifest; the transaction that inserts the parent sets its
//     child counter to s+N (issues.InitChildCounter), so an ordinary child
//     created in between gets parent.(s+N+1);
//   - in hash mode, drawn up front; a collision is the unique violation of
//     the insert and a repeat of the pass.
//
// The plan is kept with the items of the record, so a continuation inserts
// the same ids.

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"skein-api/internal/issues"
)

// RangeIDs is the ids of a reserved range: prefix.First … prefix.Last for a
// child counter (sep "."), prefix-First … prefix-Last for a project
// counter (sep "-").
func RangeIDs(prefix, sep string, r issues.IDRange) []string {
	out := make([]string, 0, r.Last-r.First+1)
	for k := r.First; k <= r.Last; k++ {
		out = append(out, prefix+sep+strconv.Itoa(k))
	}
	return out
}

// NewParentChildIDs plans the ids of the n direct children of parentID, a
// parent the calling transaction has just inserted, and sets the parent's
// child counter past them. Call it in that transaction, right after the
// insert of the parent: the counter row cannot exist before the parent,
// and it commits or rolls back with it.
func NewParentChildIDs(ctx context.Context, tx pgx.Tx, m *Manifest, parentID string, n int) ([]string, error) {
	occupied, err := issues.OccupiedChildSuffix(ctx, tx, parentID)
	if err != nil {
		return nil, err
	}
	ids := ChildIDs(m, parentID, n, occupied)
	last := occupied
	if n > 0 {
		last, err = childSuffix(parentID, ids[n-1])
		if err != nil {
			return nil, err
		}
	}
	if err := issues.InitChildCounter(ctx, tx, parentID, last); err != nil {
		return nil, err
	}
	return ids, nil
}

// HashIDs draws n hash ids of the project prefix, distinct from each other.
func HashIDs(prefix string, n int) ([]string, error) {
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for len(out) < n {
		id, err := issues.NewHashID(prefix)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func childSuffix(parentID, id string) (int, error) {
	k, err := strconv.Atoi(id[len(parentID)+1:])
	if err != nil {
		return 0, fmt.Errorf("planned child id %q of %s has no numeric suffix: %w", id, parentID, err)
	}
	return k, nil
}
