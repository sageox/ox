package plan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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
