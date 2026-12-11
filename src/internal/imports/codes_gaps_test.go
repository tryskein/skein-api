package imports

import (
	"testing"

	"skein-api/internal/errcode"
)

// codesGapsShipped is the shipped catalogue as the start check reads it.
func codesGapsShipped(t *testing.T) []Entry {
	t.Helper()
	entries := Catalogue()
	if len(entries) == 0 {
		t.Fatal("the shipped catalogue lists no codes")
	}
	return entries
}

// codesGapsIndex is the position of code in entries.
func codesGapsIndex(t *testing.T, entries []Entry, code string) int {
	t.Helper()
	for i, e := range entries {
		if e.Code == code {
			return i
		}
	}
	t.Fatalf("the shipped catalogue has no entry %q", code)
	return -1
}

// codesGapsPanics reports whether f panics.
func codesGapsPanics(f func()) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	f()
	return false
}

// TestCheckCatalogue_RefusesEachDisagreement — FR-010: the start check
// accepts the shipped catalogue with the codes and the warnings of the
// import, and refuses it when any one rule of MustCoverCatalogue breaks: a
// code listed twice, an entry without an action, a code of the import
// classed as a warning or with retryable other than its transience, a
// warning missing or of another class, a code the import does not answer
// with.
func TestCheckCatalogue_RefusesEachDisagreement(t *testing.T) {
	// import_failed is a transient code of the import (retryable in the
	// specification), validation_error a permanent one.
	transient, permanent := errcode.ImportFailed.String(), errcode.ValidationError.String()
	cases := []struct {
		name   string
		change func(t *testing.T, entries []Entry) []Entry
	}{
		{"a code listed twice", func(t *testing.T, e []Entry) []Entry {
			return append(e, e[codesGapsIndex(t, e, permanent)])
		}},
		{"an entry without an action", func(t *testing.T, e []Entry) []Entry {
			e[codesGapsIndex(t, e, permanent)].Action = ""
			return e
		}},
		{"a code of the import classed as a warning", func(t *testing.T, e []Entry) []Entry {
			e[codesGapsIndex(t, e, permanent)].Class = ClassWarning
			return e
		}},
		{"a transient code not retryable", func(t *testing.T, e []Entry) []Entry {
			e[codesGapsIndex(t, e, transient)].Retryable = false
			return e
		}},
		{"a permanent code retryable", func(t *testing.T, e []Entry) []Entry {
			e[codesGapsIndex(t, e, permanent)].Retryable = true
			return e
		}},
		{"a warning missing", func(t *testing.T, e []Entry) []Entry {
			i := codesGapsIndex(t, e, WarningPossibleDuplicate)
			return append(e[:i:i], e[i+1:]...)
		}},
		{"a warning of an error class", func(t *testing.T, e []Entry) []Entry {
			e[codesGapsIndex(t, e, WarningPossibleDuplicate)].Class = ClassInput
			return e
		}},
		{"one code the import does not answer with", func(t *testing.T, e []Entry) []Entry {
			return append(e, Entry{Code: errcode.ReminderNotFound.String(), Class: ClassInput, Action: "none"})
		}},
	}

	if err := checkCatalogue(codesGapsShipped(t), Codes(), Warnings()); err != nil {
		t.Fatalf("the shipped catalogue is refused: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := tc.change(t, codesGapsShipped(t))
			if err := checkCatalogue(entries, Codes(), Warnings()); err == nil {
				t.Errorf("the catalogue with %s is accepted", tc.name)
			}
		})
	}
}

// TestCatalogue_EmbeddedFileChecked — FR-010: the catalogue the binary
// carries is checked at start: a file that does not parse stops the start,
// and so does a file that parses but lists none of the codes of the import.
func TestCatalogue_EmbeddedFileChecked(t *testing.T) {
	t.Run("a file that does not parse", func(t *testing.T) {
		setSeam(t, &catalogueJSON, []byte(`{"codes":[`))
		if !codesGapsPanics(func() { Catalogue() }) {
			t.Error("Catalogue returns for a catalogue that does not parse")
		}
	})
	t.Run("a file without the codes of the import", func(t *testing.T) {
		setSeam(t, &catalogueJSON, []byte(`{"schema":"x","classes":{},"codes":[]}`))
		if !codesGapsPanics(MustCoverCatalogue) {
			t.Error("MustCoverCatalogue returns for a catalogue without the codes of the import")
		}
	})
}
