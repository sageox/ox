package plan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/paths"
	"github.com/stretchr/testify/require"
)

// A section heading that names a timeline earns ox's own waterfall viz hint, whose
// catalog param skeleton carries phases[].key. The secret guard reads a JSON field
// named "key" as a credential, so persisting that skeleton refused every such save.
func TestSaveAcceptsOxGeneratedVizHints(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	in := Parse("# Replay talks\n\n## Timeline and format\n\nProposals open in October and close in January.\n")
	hints := computeVizHints(in)
	require.NotEmpty(t, hints, "fixture must earn a viz hint")
	require.Contains(t, hints[0].Param, `"key"`, "fixture must carry the field the guard misreads")

	dir, _, err := Save("/fake/root", in, Result{VizHints: hints}, nil, Meta{Topic: "Replay talks"})
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, annotationsFile))
	require.NoError(t, err)
	var saved Result
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Len(t, saved.VizHints, len(hints), "the hint itself is kept")
	require.Equal(t, hints[0].PatternID, saved.VizHints[0].PatternID)
	require.Empty(t, saved.VizHints[0].Param, "the static catalog skeleton is not persisted")
}

// An author who pins a dated slug ("2026-11-30-topic") must not get a
// "<date>-<date>-topic" directory.
func TestSaveDatedSlugDoesNotDoubleTheDate(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	created := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	in := Parse("# Replay talks\n\nThree proposals.\n")

	dir, kind, err := Save("/fake/root", in, Result{}, nil, Meta{Topic: "Replay talks", Slug: "2026-11-30-replay-talks", CreatedAt: created})
	require.NoError(t, err)
	require.Equal(t, EventCreated, kind)
	require.Equal(t, "2026-11-30-replay-talks", filepath.Base(dir))
	saved, err := readMeta(dir)
	require.NoError(t, err)
	require.Equal(t, "2026-11-30-replay-talks", saved.Slug, "the pinned slug is kept as given")

	// re-saving with the same pinned slug revises the same plan
	again, kind, err := Save("/fake/root", in, Result{}, nil, Meta{Topic: "Replay talks", Slug: "2026-11-30-replay-talks"})
	require.NoError(t, err)
	require.Equal(t, EventRevised, kind)
	require.Equal(t, dir, again)
}

// A dated pin must never resolve to an older, unrelated plan saved under the
// bare slug: that would overwrite its page under its existing plan ID.
func TestSaveDatedSlugNeverRevisesBareSlugPlan(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	in := Parse("# Replay talks\n")

	older, _, err := Save("/fake/root", in, Result{}, nil, Meta{Topic: "Replay talks", Slug: "replay-talks", CreatedAt: time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	require.Equal(t, "2026-11-15-replay-talks", filepath.Base(older))

	for _, pin := range []string{"2026-11-30-replay-talks", "2026-11-29-other-day"} {
		dir, kind, err := Save("/fake/root", in, Result{}, nil, Meta{Topic: "Replay talks", Slug: pin, CreatedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)})
		require.NoError(t, err)
		require.Equal(t, EventCreated, kind, pin)
		require.NotEqual(t, older, dir, pin)
	}
	kept, err := readMeta(older)
	require.NoError(t, err)
	require.Equal(t, "replay-talks", kept.Slug)
	events, err := LoadEvents(older)
	require.NoError(t, err)
	require.Len(t, events, 1, "the older plan was never revised")
}

// Plans already saved under a doubled-date directory keep revising in place.
func TestSaveDatedSlugKeepsLegacyDoubledDir(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)
	legacy := filepath.Join(paths.LedgerPlansDir(ledger), "2026-11-30-2026-11-30-replay-talks")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	meta, err := json.Marshal(Meta{Topic: "Replay talks", Slug: "2026-11-30-replay-talks", CreatedAt: time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(legacy, planMetaFile), meta, 0o644))

	dir, _, err := Save("/fake/root", Parse("# Replay talks\n"), Result{}, nil, Meta{Topic: "Replay talks", Slug: "2026-11-30-replay-talks"})
	require.NoError(t, err)
	require.Equal(t, legacy, dir)

	entries, err := os.ReadDir(paths.LedgerPlansDir(ledger))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{"2026-11-30-2026-11-30-replay-talks"}, names, "no second plan: "+strings.Join(names, ","))
}
