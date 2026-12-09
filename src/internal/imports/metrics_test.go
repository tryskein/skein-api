package imports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"skein-api/internal/authz"
)

// importSeries are the series of the import metrics as a scrape of the
// default registry sees them: "name{label=value}" → the value of a counter or
// the number of observations of a histogram.
type importSeries map[string]float64

// scrapeImports gathers the default registry and keeps the series of the
// import metrics.
func scrapeImports(t *testing.T) (importSeries, []*dto.MetricFamily) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gathering the metrics: %v", err)
	}
	out := importSeries{}
	var kept []*dto.MetricFamily
	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), "skein_import_") {
			continue
		}
		kept = append(kept, f)
		for _, m := range f.GetMetric() {
			key := f.GetName()
			for _, l := range m.GetLabel() {
				key += fmt.Sprintf("{%s=%s}", l.GetName(), l.GetValue())
			}
			switch {
			case m.GetCounter() != nil:
				out[key] = m.GetCounter().GetValue()
			case m.GetHistogram() != nil:
				out[key] = float64(m.GetHistogram().GetSampleCount())
			}
		}
	}
	return out, kept
}

// movedBy runs step and returns every series it moved, by how much.
func movedBy(t *testing.T, step func()) importSeries {
	t.Helper()
	before, _ := scrapeImports(t)
	step()
	after, _ := scrapeImports(t)
	moved := importSeries{}
	for key, v := range after {
		if d := v - before[key]; d != 0 {
			moved[key] = d
		}
	}
	return moved
}

func wantMoved(t *testing.T, cell string, got, want importSeries) {
	t.Helper()
	for key, d := range want {
		if got[key] != d {
			t.Errorf("%s: %s moved by %v, want %v", cell, key, got[key], d)
		}
	}
	for key, d := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("%s: %s moved by %v, want unmoved", cell, key, d)
		}
	}
}

// TestImportMetrics_EachSeriesMoves — matrix row 124 (observability): each
// series of the import metrics moves by exactly its events, and no label
// carries a body, a token or an identifier.
func TestImportMetrics_EachSeriesMoves(t *testing.T) {
	e := newXEnv(t)
	ok := tree("m124-ok", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	var succeeded uuid.UUID

	t.Run("a successful import by an upload", func(t *testing.T) {
		got := movedBy(t, func() {
			c := e.byUpload(e.projectUpload(ok))
			c.Options = xOptions()
			out, err := e.run(c)
			if err != nil || out.Kind != OutcomeAccepted {
				t.Fatalf("the call: kind %d, %v; want accepted", out.Kind, err)
			}
			if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
				t.Fatalf("the execution ended %+v, want succeeded", res)
			}
			succeeded = out.RecordID
		})
		wantMoved(t, "a successful import", got, importSeries{
			"skein_import_outcomes_total{outcome=succeeded}":                1,
			"skein_import_report_slot_events_total{event=admitted}":         1,
			"skein_import_storage_reservation_events_total{event=reserved}": 1,
			"skein_import_storage_reservation_events_total{event=released}": 1,
			"skein_import_manifest_bytes":                                   1,
			"skein_import_phase_duration_seconds{phase=pin}":                1,
			"skein_import_phase_duration_seconds{phase=precheck}":           1,
			"skein_import_phase_duration_seconds{phase=slot_wait}":          1,
			"skein_import_phase_duration_seconds{phase=write}":              1,
		})
	})

	t.Run("a repeat of the same file frees its slot", func(t *testing.T) {
		got := movedBy(t, func() {
			c := e.byBytes(ok)
			c.Options = xOptions()
			out, err := e.run(c)
			if err != nil || out.Kind != OutcomeResult {
				t.Fatalf("the repeat: kind %d, %v; want the stored result", out.Kind, err)
			}
		})
		wantMoved(t, "a repeat", got, importSeries{
			"skein_import_report_slot_events_total{event=admitted}": 1,
			"skein_import_report_slot_events_total{event=released}": 1,
			"skein_import_manifest_bytes":                           1,
		})
	})

	t.Run("a rejected manifest", func(t *testing.T) {
		got := movedBy(t, func() {
			out, err := e.run(e.byBytes([]byte(`{"schema":`)))
			if err != nil || out.Kind != OutcomeRejected {
				t.Fatalf("the call: kind %d, %v; want rejected", out.Kind, err)
			}
		})
		wantMoved(t, "a rejected manifest", got, importSeries{
			"skein_import_outcomes_total{outcome=rejected}":         1,
			"skein_import_report_slot_events_total{event=admitted}": 1,
			"skein_import_manifest_bytes":                           1,
		})
	})

	t.Run("a failed import", func(t *testing.T) {
		setSeam(t, &allInsertSeam, func(_ context.Context, _ uuid.UUID, inserted int) error {
			if inserted == 1 {
				return errors.New("a failure forced after the first insert")
			}
			return nil
		})
		got := movedBy(t, func() {
			_, res := e.execute(tree("m124-failed", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
			if res.State != ResultFailed {
				t.Fatalf("the execution ended %+v, want failed", res)
			}
		})
		wantMoved(t, "a failed import", got, importSeries{
			"skein_import_outcomes_total{outcome=failed}":                   1,
			"skein_import_report_slot_events_total{event=admitted}":         1,
			"skein_import_storage_reservation_events_total{event=reserved}": 1,
			"skein_import_storage_reservation_events_total{event=released}": 1,
			"skein_import_manifest_bytes":                                   1,
			"skein_import_phase_duration_seconds{phase=precheck}":           1,
			"skein_import_phase_duration_seconds{phase=slot_wait}":          1,
			"skein_import_phase_duration_seconds{phase=write}":              1,
		})
	})

	t.Run("a new rendering, then the same one from the store", func(t *testing.T) {
		if succeeded == uuid.Nil {
			t.Fatal("no successful record to render")
		}
		results := &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}
		src := ResultSource{SnapshotID: e.snapshotOf(succeeded)}
		reader := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
		issue := func() {
			if _, err := results.Issue(context.Background(), src, reader); err != nil {
				t.Fatalf("issuing a result link: %v", err)
			}
		}
		wantMoved(t, "the first link", movedBy(t, issue), importSeries{
			"skein_import_result_renderings_total{result=rendered}": 1,
			"skein_import_phase_duration_seconds{phase=render}":     1,
		})
		wantMoved(t, "the second link", movedBy(t, issue), importSeries{
			"skein_import_result_renderings_total{result=reused}": 1,
			"skein_import_phase_duration_seconds{phase=render}":   1,
		})
	})

	t.Run("the labels are closed sets", func(t *testing.T) {
		allowed := map[string][]string{
			"outcome": {ResultSucceeded, ResultPartial, ResultFailed, ResultRejected, ResultValid},
			"phase":   {"pin", "precheck", "slot_wait", "write", "render"},
			"event":   {"admitted", "refused", "released", "expired", "reserved", "abandoned"},
			"result":  {"rendered", "reused"},
		}
		_, families := scrapeImports(t)
		if len(families) == 0 {
			t.Fatal("no import metric was scraped")
		}
		for _, f := range families {
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					values, known := allowed[l.GetName()]
					if !known {
						t.Errorf("%s has the label %s outside the documented ones", f.GetName(), l.GetName())
						continue
					}
					found := false
					for _, v := range values {
						found = found || v == l.GetValue()
					}
					if !found {
						t.Errorf("%s carries %s=%q, outside its closed set", f.GetName(), l.GetName(), l.GetValue())
					}
				}
			}
		}
	})
}
