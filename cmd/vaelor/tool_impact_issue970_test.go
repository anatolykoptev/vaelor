package main

import (
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/impact"
)

func TestValueReferenceNoteIssue970OnlyWhenNoTrueCallers(t *testing.T) {
	t.Parallel()
	withReference := &impact.Result{
		Symbol:           "callback",
		ReferenceCallers: []impact.AffectedSymbol{{Name: "registry", File: "/r/registry.py"}},
	}
	note := valueReferenceNote(withReference)
	if note == "" || !strings.Contains(note, "used as a value") {
		t.Fatalf("value-reference note = %q, want an explanation", note)
	}
	body := formatImpactCounts(impactOutput{Result: withReference, Notes: []string{note}})
	if !strings.Contains(body, note) {
		t.Fatalf("impact counts rendering dropped the value-reference note: %s", body)
	}

	withReference.TotalAffected = 1
	if got := valueReferenceNote(withReference); got != "" {
		t.Fatalf("note with a true caller = %q, want empty", got)
	}
}
