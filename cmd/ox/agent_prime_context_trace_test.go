package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/contexttrace"
	"github.com/sageox/ox/internal/teamdocs"
)

func TestEmitProvidedContextTrace_FullContext(t *testing.T) {
	dir := t.TempDir()

	teamCtx := &prime.TeamContextInfo{
		TeamName:        "SageOx",
		SoulHint:        "/path/to/SOUL.md",
		TeamHint:        "/path/to/TEAM.md",
		HasAgentContext: true,
		TeamDocs: []teamdocs.TeamDoc{
			{Name: "glossary.md"},
			{Name: "principles.md"},
		},
	}
	teamInstructions := &prime.TeamInstructions{
		TeamName: "SageOx",
		Files:    []string{"AGENTS.md", "CLAUDE.md"},
		Tokens:   1500,
	}

	emitProvidedContextTrace(dir, teamCtx, teamInstructions)

	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}

	// expected: instructions(1) + soul(1) + team(1) + agent-context(1) + docs(2) = 6
	if len(events) != 6 {
		t.Fatalf("got %d events, want 6", len(events))
	}

	// first event should be team instructions
	if events[0].Source != contexttrace.SourceTeamContext || len(events[0].Docs) != 2 {
		t.Errorf("event[0]: source=%q, docs=%v", events[0].Source, events[0].Docs)
	}
	if events[0].InlineTokens != 1500 {
		t.Errorf("event[0]: inline_tokens=%d, want 1500", events[0].InlineTokens)
	}

	// SOUL.md is a reference pointer: provided, read on demand, nothing inlined
	if events[1].Source != contexttrace.SourceTeamMemory || events[1].Doc != "SOUL.md" || !events[1].ReadOnDemand {
		t.Errorf("event[1]: source=%q, doc=%q, read_on_demand=%v", events[1].Source, events[1].Doc, events[1].ReadOnDemand)
	}
	for i, ev := range events {
		if ev.Doc == "MEMORY.md" {
			t.Errorf("event[%d]: the retired MEMORY.md must not be recorded as provided", i)
		}
	}

	// all events should have timestamps
	for i, ev := range events {
		if ev.Timestamp == "" {
			t.Errorf("event[%d]: missing timestamp", i)
		}
	}
}

func TestEmitProvidedContextTrace_NilTeamCtx(t *testing.T) {
	dir := t.TempDir()

	teamInstructions := &prime.TeamInstructions{
		TeamName: "SageOx",
		Files:    []string{"AGENTS.md"},
		Tokens:   800,
	}

	emitProvidedContextTrace(dir, nil, teamInstructions)

	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}

	// only team instructions event
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Source != contexttrace.SourceTeamContext {
		t.Errorf("source = %q, want team-context", events[0].Source)
	}
}

// TestEmitProvidedContextTrace_EmptySessionDir verifies an absent session
// directory writes nothing anywhere, checked from an empty working directory.
//
// Failure prevented: the writer joins paths onto sessionDir. Without the empty
// guard, "" makes every path relative, so the trace lands in whatever directory
// the agent happened to be run from — inside the user's repo.
func TestEmitProvidedContextTrace_EmptySessionDir(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)

	// SoulHint must be non-empty: it is what makes the writer append an
	// event at all. With an empty struct nothing is ever written and the test
	// passes even with the sessionDir guard removed.
	emitProvidedContextTrace("", &prime.TeamContextInfo{
		TeamName: "test",
		SoulHint: "/path/to/SOUL.md",
	}, nil)

	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatalf("read working directory: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("empty sessionDir wrote %v into the working directory, want nothing", names)
	}
}

func TestEmitProvidedContextTrace_NoInstructions(t *testing.T) {
	dir := t.TempDir()

	teamCtx := &prime.TeamContextInfo{
		TeamName: "SageOx",
		SoulHint: "/path/to/SOUL.md",
	}

	emitProvidedContextTrace(dir, teamCtx, nil)

	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}

	// only the SOUL.md pointer (no instructions, no team/agent-ctx/docs)
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Doc != "SOUL.md" {
		t.Errorf("doc = %q, want SOUL.md", events[0].Doc)
	}
}

func TestEmitProvidedContextTrace_WithTeamDocs(t *testing.T) {
	dir := t.TempDir()

	teamCtx := &prime.TeamContextInfo{
		TeamName: "SageOx",
		TeamDocs: []teamdocs.TeamDoc{
			{Name: "glossary.md"},
			{Name: "principles.md"},
			{Name: "onboarding.md"},
		},
	}

	emitProvidedContextTrace(dir, teamCtx, nil)

	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}

	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}

	for i, ev := range events {
		if ev.Source != contexttrace.SourceTeamDocs {
			t.Errorf("event[%d]: source=%q, want team-docs", i, ev.Source)
		}
		if !ev.ReadOnDemand {
			t.Errorf("event[%d]: expected read_on_demand=true", i)
		}
	}

	// verify doc names
	names := []string{"glossary.md", "principles.md", "onboarding.md"}
	for i, name := range names {
		if events[i].Doc != name {
			t.Errorf("event[%d]: doc=%q, want %q", i, events[i].Doc, name)
		}
	}
}

// Failure prevented: prime's provided docs sit outside the seq frame every
// other trace writer uses, so "used after surfaced" comparisons go wrong, and
// team docs from nested folders collapse to an ambiguous bare filename.
func TestEmitProvidedContextTrace_SeqTitleAndRelativeRefs(t *testing.T) {
	teamRoot := filepath.Join(t.TempDir(), "team-ctx")
	teamCtx := &prime.TeamContextInfo{
		TeamName:        "SageOx",
		Path:            teamRoot,
		HasAgentContext: true,
		TeamDocs: []teamdocs.TeamDoc{
			{Name: "principles.md", Path: filepath.Join(teamRoot, "docs", "eng", "principles.md")},
			{Name: "glossary.md"}, // no path: keeps the name
			{Name: "outside.md", Path: filepath.Join(t.TempDir(), "outside.md")},
		},
	}
	instructions := &prime.TeamInstructions{TeamName: "SageOx", Files: []string{"AGENTS.md"}}

	cases := []struct {
		name    string
		setup   func(t *testing.T) string
		wantSeq int
	}{
		{"recording dir carries entry count", func(t *testing.T) string {
			dir := t.TempDir()
			data, err := json.Marshal(session.RecordingState{AgentID: "OxPrm", SessionPath: dir, EntryCount: 11})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".recording.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}, 11},
		{"cache dir without recording is seq 0", func(t *testing.T) string { return t.TempDir() }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			emitProvidedContextTrace(dir, teamCtx, instructions)
			events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
			if err != nil {
				t.Fatal(err)
			}
			// instructions + agent context + 3 docs
			if len(events) != 5 {
				t.Fatalf("got %d events, want 5", len(events))
			}
			for i, ev := range events {
				if ev.Seq != tc.wantSeq {
					t.Errorf("event[%d] seq=%d want %d", i, ev.Seq, tc.wantSeq)
				}
			}
			wantDocs := []struct{ doc, title string }{
				{"", "AGENTS.md"},
				{"distilled-discussions.md", "distilled-discussions.md"},
				{"docs/eng/principles.md", "principles.md"},
				{"glossary.md", "glossary.md"},
				{"outside.md", "outside.md"},
			}
			for i, w := range wantDocs {
				if events[i].Doc != w.doc || events[i].Title != w.title {
					t.Errorf("event[%d] doc=%q title=%q, want doc=%q title=%q", i, events[i].Doc, events[i].Title, w.doc, w.title)
				}
			}
		})
	}
}

func TestEmitProvidedContextTrace_MultiFileInstructionsHaveNoTitle(t *testing.T) {
	dir := t.TempDir()
	emitProvidedContextTrace(dir, nil, &prime.TeamInstructions{Files: []string{"AGENTS.md", "CLAUDE.md"}})
	events, err := contexttrace.ReadEvents(contexttrace.NewWriter(dir).Path())
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%v err=%v", events, err)
	}
	if events[0].Title != "" {
		t.Errorf("a title for one of two docs would mislabel the other: got %q", events[0].Title)
	}
}
