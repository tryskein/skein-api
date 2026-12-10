package imports

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Prometheus metrics of the import of issue trees. Every series counts an
// event once it is committed: an event decided inside a transaction is
// counted by the caller after the transaction commits, so a retried or
// rolled-back attempt counts nothing. No label carries a body, a token, an
// importId or another identifier: the label values are closed sets.
var (
	// @metric description Import outcomes. A terminal pass of an import record counts once by the state it ended in (succeeded, partial, failed), whoever ended it: its executor, the janitor or a repeat that found the executor's lease lost; a per-node import that a continuation completes counts each of its passes. A call refused with a report of findings counts rejected, a dry run without findings counts valid.
	// @metric calculation Incremented after the terminal transaction of a pass commits (imports.Executor.Start for the passes its executions end, imports.JanitorPass for the passes the janitor ends, imports.Terminalize for the passes a repeat ends) and after the transaction that stores the rejection or dry-run report of a call commits (imports.Intake.storeAttempt).
	// @label outcome Values: "succeeded", "partial", "failed", "rejected", "valid"
	importOutcomesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "skein_import_outcomes_total",
			Help: "Import outcomes: terminal passes by state, rejected calls and valid dry runs",
		},
		[]string{"outcome"},
	)

	// @metric description Duration of the phases of an import in seconds. pin reads or pins the file of a call, the read of the copy of a used upload a continuation parses included, precheck checks the manifest against the database, slot_wait is an execution waiting for a pass slot, write is an execution writing its pass up to its end, render renders a result for a reader.
	// @metric calculation Observed once per phase that ran to its end: pin and precheck in imports.Intake (acceptance and continuation; pin once per call, the first, even when a call classified again reads or pins its upload again), slot_wait and write in imports.Executor.run, render in imports.Results.Issue. A phase cut short by an error is observed too; a phase that did not start is not.
	// @label phase Values: "pin", "precheck", "slot_wait", "write", "render"
	importPhaseSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "skein_import_phase_duration_seconds",
			Help:    "Duration of the phases of an import in seconds",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120},
		},
		[]string{"phase"},
	)

	// @metric description Size in bytes of the manifest files the import calls parse: one observation per call whose file reaches the parse, whatever its outcome, the copy of a used upload a continuation parses included. A repeat without a file, a call whose upload became a record it does not continue and a call refused for its sha256 parse no file and are not observed.
	// @metric calculation Observed right before the call's file is parsed, in imports.Intake.enter or, for the copy of a used upload, in imports.Intake.continueFile; once per call even when the call is classified again.
	importManifestBytes = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "skein_import_manifest_bytes",
			Help:    "Size in bytes of the manifest files read by import calls",
			Buckets: prometheus.ExponentialBuckets(1024, 4, 8),
		},
	)

	// @metric description Events of the report slots of import calls (INV-25). admitted — a call with a file took a slot; refused — the call was refused with import_rate_limited (the hourly count or the ceiling of held slots); released — a call ended without a record or a report and freed its slot; expired — an admitted slot past its deadline was freed (its replica died).
	// @metric calculation admitted and refused in imports.Admit after its transaction ends; released in imports.Admission.Release when it removed the slot; expired by the rows removed in imports.Admit and in the term sweep of imports.Cleaner, after their transactions commit. Slots given to a record or a report end with them and are not counted here.
	// @label event Values: "admitted", "refused", "released", "expired"
	importSlotEventsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "skein_import_report_slot_events_total",
			Help: "Events of the report slots of import calls",
		},
		[]string{"event"},
	)

	// @metric description Events of the storage reservations of import passes. reserved — the acceptance or a continuation reserved quota for the snapshot of its pass; refused — the reservation was refused at the storage quota of the space; released — the terminal transaction of a pass released its reservation; abandoned — the term sweep removed the reservation of a pass that ended without releasing it.
	// @metric calculation reserved after the transaction of the acceptance (imports.Intake.accept) or of the continuation (imports.Intake.acceptContinuation) commits; refused when that transaction ends with the quota refusal; released with the outcome of each terminal pass, whoever ended it (executor, janitor or repeat); abandoned by the rows the term sweep of imports.Cleaner removed, after its transaction commits.
	// @label event Values: "reserved", "refused", "released", "abandoned"
	importReservationEventsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "skein_import_storage_reservation_events_total",
			Help: "Events of the storage reservations of import passes",
		},
		[]string{"event"},
	)

	// @metric description Result renderings issued with a result link. rendered — a new rendering was stored (and charged to the space for a snapshot); reused — the same rendering was stored already and the new link reads it.
	// @metric calculation Incremented in imports.Results.Issue after the transaction that issues the token commits, by whether that transaction inserted the rendering.
	// @label result Values: "rendered", "reused"
	importRenderingsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "skein_import_result_renderings_total",
			Help: "Result renderings issued with a result link, new or reused",
		},
		[]string{"result"},
	)
)

// Phases of skein_import_phase_duration_seconds.
const (
	phasePin      = "pin"
	phasePrecheck = "precheck"
	phaseSlotWait = "slot_wait"
	phaseWrite    = "write"
	phaseRender   = "render"
)

// observePhase records the duration of phase since start.
func observePhase(phase string, start time.Time) {
	importPhaseSeconds.WithLabelValues(phase).Observe(time.Since(start).Seconds())
}

// countPassEnd counts a committed terminal pass: its outcome and the
// release of its reservation, which the terminal transaction of every pass
// makes.
func countPassEnd(state string) {
	if state == "" {
		return
	}
	importOutcomesTotal.WithLabelValues(state).Inc()
	importReservationEventsTotal.WithLabelValues("released").Inc()
}
