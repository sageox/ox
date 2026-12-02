package plan

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// planIDOf reads the pln_ id Save gave the plan in dir.
func planIDOf(t *testing.T, dir string) string {
	t.Helper()
	events, err := LoadEvents(dir)
	if err != nil || len(events) == 0 {
		t.Fatalf("LoadEvents(%s): %d events, err=%v", dir, len(events), err)
	}
	id := Fold(events).PlanID
	if !strings.HasPrefix(id, "pln_") {
		t.Fatalf("plan %s has id %q, want a pln_ id", dir, id)
	}
	return id
}

// TestResolvePlanDir_AcceptsPlanID verifies a lookup takes the pln_ id the web
// app puts in a plan's URL as well as the slug.
// Failure prevented: `ox plan review pln_...` says `plan "pln_..." not found`
// for a plan that is on disk, so the coworker must run `ox plan list` to learn
// the slug the web link already names.
func TestResolvePlanDir_AcceptsPlanID(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	plansDir := filepath.Join(ledger, "data", "plans")
	day := time.Date(2026, 9, 21, 9, 0, 0, 0, time.UTC)
	alpha := saveWithSlug(t, "alpha", day, "alpha body")
	beta := saveWithSlug(t, "beta", day, "beta body")

	tests := []struct {
		name    string
		ref     string
		wantDir string
	}{
		{"pln id of the first plan", planIDOf(t, alpha), alpha},
		{"pln id of the second plan", planIDOf(t, beta), beta},
		{"slug keeps working", "beta", beta},
		{"dated dir name keeps working", filepath.Base(alpha), alpha},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, name, err := resolvePlanDir(plansDir, tt.ref)
			if err != nil {
				t.Fatalf("resolvePlanDir(%q): %v", tt.ref, err)
			}
			if dir != tt.wantDir || name != filepath.Base(tt.wantDir) {
				t.Errorf("resolvePlanDir(%q) = %s (%s), want %s", tt.ref, dir, name, tt.wantDir)
			}
		})
	}
}

// TestResolvePlanDir_UnknownPlanIDNamesTheSlugToUse verifies a pln_ id that no
// saved plan carries fails with advice, not a bare "not found".
// Failure prevented: the coworker gets `plan "pln_..." not found` with no hint
// that `ox plan list` shows the slug and that the id may belong to another repo.
func TestResolvePlanDir_UnknownPlanIDNamesTheSlugToUse(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	plansDir := filepath.Join(ledger, "data", "plans")
	alpha := saveWithSlug(t, "alpha", time.Date(2026, 9, 21, 9, 0, 0, 0, time.UTC), "alpha body")
	// plans no pln_ id can name: one saved before plans had an event log, and
	// one whose log cannot be read. The lookup passes over both.
	writeLedgerPlan(t, ledger, "2026-01-02-legacy-plan", filepath.Join(t.TempDir(), "legacy.md"))
	broken := writeLedgerPlan(t, ledger, "2026-01-03-broken-log", filepath.Join(t.TempDir(), "broken.md"))
	if err := os.WriteFile(filepath.Join(plansDir, broken, "events.jsonl"), []byte("{not json\n"), 0o644); err != nil {
		t.Fatalf("write events: %v", err)
	}
	// the lookup must pass over them, not stop at them: a real id still resolves
	if dir, _, err := resolvePlanDir(plansDir, planIDOf(t, alpha)); err != nil || dir != alpha {
		t.Fatalf("resolvePlanDir(alpha's id) = %q, %v; want %q beside the legacy and broken plans", dir, err, alpha)
	}

	for _, ref := range []string{
		"pln_019d0000-0000-7000-8000-000000000000", // well formed, no such plan
		"pln_not-a-real-id",                        // malformed
		"missing-slug",                             // a slug, for contrast
	} {
		_, _, err := resolvePlanDir(plansDir, ref)
		if err == nil {
			t.Fatalf("resolvePlanDir(%q) = nil error, want not found", ref)
		}
		var amb *AmbiguousSlugError
		if errors.As(err, &amb) {
			t.Fatalf("resolvePlanDir(%q) = ambiguous, want not found: %v", ref, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "not found") || !strings.Contains(msg, "ox plan list") {
			t.Errorf("resolvePlanDir(%q) error = %q, want \"not found\" and a pointer to `ox plan list`", ref, msg)
		}
	}
}
