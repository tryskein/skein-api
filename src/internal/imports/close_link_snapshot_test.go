package imports

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

// TestSnapshot_CloseLinksInTheirCanonicalDirection — INV-24, INV-33: a
// duplicate link starts at the closed item, a supersedes link at its
// target; a row of edges[] that draws the same link is one edge in the
// graph and in the snapshot. The expected edges are written out here, not
// built by the code under test.
func TestSnapshot_CloseLinksInTheirCanonicalDirection(t *testing.T) {
	e := newXEnv(t)
	old := e.issue(e.p, e.pPrefix, "cl5o", "open")
	other := e.issue(e.p, e.pPrefix, "cl5p", "open")
	out, res := e.execute(tree("x5-close", e.p, "", []string{
		it("td", ""), it("da", `"status":"closed","closeOutcome":"duplicate","closeTarget":"td"`),
		it("td2", ""), it("db", `"status":"closed","closeOutcome":"duplicate","closeTarget":"td2"`),
		it("ts", ""), it("sa", `"status":"closed","closeOutcome":"superseded","closeTarget":"ts"`),
		it("ts2", ""), it("sb", `"status":"closed","closeOutcome":"superseded","closeTarget":"ts2"`),
		it("sc", `"status":"closed","closeOutcome":"superseded","closeTargetId":`+quote(old)),
		it("de", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(old)),
		it("df", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(old)),
	}, []string{
		edge(`"from":"da","to":"td","type":"duplicates"`),
		edge(`"from":"ts","to":"sa","type":"supersedes"`),
		edge(`"from":"da","to":"td2","type":"duplicates"`),
		edge(`"from":"db","to":"td","type":"duplicates"`),
		edge(`"from":"db","to":"td2","type":"related"`),
		edge(`"from":"de","toId":` + quote(old) + `,"type":"duplicates"`),
		edge(`"from":"df","toId":` + quote(other) + `,"type":"duplicates"`),
	}))
	if res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	projects, err := visibleExternalProjects(e.ctx, e.pool, out.Manifest, e.alice)
	if want := []uuid.UUID{e.p}; err != nil || !slices.Equal(projects, want) {
		t.Errorf("the existing close target gave authority projects %v (%v), want %v", projects, err, want)
	}
	s := e.lastSnapshot(out.RecordID)

	type edgeRow struct{ path, from, typ, state string }
	want := []edgeRow{
		{"edges[0]", "da", "duplicates", EdgeWritten},
		{"edges[1]", "ts", "supersedes", EdgeWritten},
		{"edges[2]", "da", "duplicates", EdgeWritten},
		{"edges[3]", "db", "duplicates", EdgeWritten},
		{"edges[4]", "db", "related", EdgeWritten},
		{"edges[5]", "de", "duplicates", EdgeWritten},
		{"edges[6]", "df", "duplicates", EdgeWritten},
		{"items[3].closeTarget", "db", "duplicates", EdgeWritten},
		{"items[7].closeTarget", "ts2", "supersedes", EdgeWritten},
		{"items[8].closeTarget", old, "supersedes", EdgeWritten},
		{"items[10].closeTarget", "df", "duplicates", EdgeWritten},
	}
	var got []edgeRow
	for _, se := range s.Edges {
		got = append(got, edgeRow{se.Path, se.From, se.Type, se.State})
	}
	if !slices.Equal(got, want) {
		t.Errorf("the snapshot edges are\n%v\nwant\n%v", got, want)
	}

	id := map[string]string{}
	for _, it := range s.Items {
		id[it.Key] = it.ID
	}
	links := []struct{ from, to, typ string }{
		{id["da"], id["td"], "duplicates"},
		{id["db"], id["td2"], "duplicates"},
		{id["ts"], id["sa"], "supersedes"},
		{id["ts2"], id["sb"], "supersedes"},
		{old, id["sc"], "supersedes"},
		{id["da"], id["td2"], "duplicates"},
		{id["db"], id["td"], "duplicates"},
		{id["db"], id["td2"], "related"},
		{id["de"], old, "duplicates"},
		{id["df"], other, "duplicates"},
		{id["df"], old, "duplicates"},
	}
	for _, l := range links {
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`,
			l.from, l.to, l.typ); n != 1 {
			t.Errorf("%d %s links %s -> %s in the graph, want 1", n, l.typ, l.from, l.to)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2`, l.to, l.from); n != 0 {
			t.Errorf("a link %s -> %s against the direction of %s", l.to, l.from, l.typ)
		}
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_edges WHERE import_record_id = $1`, out.RecordID); n != len(want) {
		t.Errorf("the record keeps %d edge rows, want %d (seven of edges[] and four close links)", n, len(want))
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_edges WHERE import_record_id = $1 AND origin = 'close_target'
	        AND type = 'supersedes' AND from_id = $2 AND to_key = 'sc'`, out.RecordID, old); n != 1 {
		t.Errorf("the supersedes link from the existing issue is kept %d times in its direction, want 1", n)
	}
}
