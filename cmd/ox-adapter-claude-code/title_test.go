package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// titlesFixture is a Claude Code transcript as Claude Code writes ai-title
// records: one before any timed record, repeats after nearly every record,
// whitespace to collapse, one real change, and a blank one.
const titlesFixture = "testdata/titles/session.jsonl"

const (
	firstTitle  = "Fix login redirect"
	secondTitle = "Fix login redirect loop on expired sessions"
	// rawFirstTitle is the fixture's first ai-title as the adapter sends it:
	// trimmed, never collapsed, so redaction sees what Claude Code wrote
	rawFirstTitle = "Fix   login\nredirect"
)

// wantTitleRead is what one read of the whole fixture returns: a title once per
// change of its raw value, in file order, timed by the record next to it and
// placed (Start, End) on its own ai-title record. The whitespace variant and
// its collapsed repeat are two values here; the recording writes them as one
// line.
var wantTitleRead = []adapterprotocol.RawEntry{
	onFixtureLine(0, "2026-11-30T20:41:07.123Z", adapterprotocol.RoleTitle, rawFirstTitle),
	onFixtureLine(1, "2026-11-30T20:41:07.123Z", adapterprotocol.RoleUser, "Fix the login redirect"),
	onFixtureLine(3, "2026-11-30T20:41:07.123Z", adapterprotocol.RoleTitle, firstTitle),
	onFixtureLine(4, "2026-11-30T20:41:09Z", adapterprotocol.RoleAssistant, "Looking at the auth handler."),
	onFixtureLine(6, "2026-11-30T20:41:09Z", adapterprotocol.RoleTitle, secondTitle),
	onFixtureLine(7, "2026-11-30T20:41:15.5Z", adapterprotocol.RoleAssistant, "Found it: the session check runs after the redirect."),
	onFixtureLine(10, "2026-11-30T20:41:20Z", adapterprotocol.RoleUser, "Ship it"),
}

// onFixtureLine is an entry read from the fixture's line n (0-based).
func onFixtureLine(n int, ts, role, content string) adapterprotocol.RawEntry {
	start := int64(0)
	if n > 0 {
		start = fixtureLineEnd(n - 1)
	}
	return adapterprotocol.RawEntry{Timestamp: ts, Role: role, Content: content, Start: &start, End: fixtureLineEnd(n)}
}

// fixtureLineEnd is the byte offset just past the fixture's line n (0-based).
func fixtureLineEnd(n int) int64 {
	data, err := os.ReadFile(titlesFixture)
	if err != nil {
		panic(err)
	}
	var end int64
	for i, line := range bytes.SplitAfter(data, []byte("\n")) {
		end += int64(len(line))
		if i == n {
			return end
		}
	}
	panic("fixture has no such line")
}

func copyFixture(t *testing.T, keep func(line []byte) bool) string {
	t.Helper()
	data, err := os.ReadFile(titlesFixture)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(line) > 0 && (keep == nil || keep(line)) {
			out.Write(line)
		}
	}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func isAITitleLine(line []byte) bool {
	var rec claudeCodeEntry
	return json.Unmarshal(line, &rec) == nil && rec.Type == aiTitleType
}

func TestAITitlesBecomeOneTitleEntryPerChange(t *testing.T) {
	t.Parallel()
	path := copyFixture(t, nil)

	whole, _, err := readSessionFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page, next, err := readFromOffset(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if next != info.Size() {
		t.Fatalf("cursor = %d, want the end of the transcript at %d", next, info.Size())
	}
	for name, got := range map[string][]adapterprotocol.RawEntry{"read": whole, "read-from-offset": page} {
		if !reflect.DeepEqual(got, wantTitleRead) {
			t.Errorf("%s returned:\n%v\nwant:\n%v", name, got, wantTitleRead)
		}
	}
}

// Titles only add entries: every turn reads exactly as it does from the same
// transcript without them.
func TestAITitlesLeaveTurnEntriesUnchanged(t *testing.T) {
	t.Parallel()
	with, _, err := readSessionFile(copyFixture(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	without, _, err := readSessionFile(copyFixture(t, func(line []byte) bool { return !isAITitleLine(line) }))
	if err != nil {
		t.Fatal(err)
	}
	turns := slices.DeleteFunc(slices.Clone(with), func(e adapterprotocol.RawEntry) bool { return e.Role == adapterprotocol.RoleTitle })
	// positions differ by construction: the ai-title lines were removed
	for _, entries := range [][]adapterprotocol.RawEntry{turns, without} {
		for i := range entries {
			entries[i].Start, entries[i].End = nil, 0
		}
	}
	if !slices.Equal(turns, without) {
		t.Fatalf("turns with titles:\n%v\nwithout:\n%v", turns, without)
	}
	if slices.ContainsFunc(without, func(e adapterprotocol.RawEntry) bool { return e.Role == adapterprotocol.RoleTitle }) {
		t.Fatal("a transcript with no ai-title records produced a title")
	}
}

// keepTitleChanges drops a title equal to the last one kept, as the recording
// does when it commits a batch.
func keepTitleChanges(entries []adapterprotocol.RawEntry) []adapterprotocol.RawEntry {
	var out []adapterprotocol.RawEntry
	last := ""
	for _, e := range entries {
		if e.Role == adapterprotocol.RoleTitle {
			if e.Content == last {
				continue
			}
			last = e.Content
		}
		out = append(out, e)
	}
	return out
}

// Paged reads start mid-transcript, where a title may wait for a record time
// the page then leaves for the next read. Whatever the page size, the pages
// together carry every title change, in order, never untimed or out of order.
func TestPagedReadsCarryEveryTitleChange(t *testing.T) {
	t.Parallel()
	path := copyFixture(t, nil)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// the smallest page that never has to blank a record
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var largest, end int64
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		end += int64(len(line))
		entries, err := parseLine(bytes.TrimSpace(line))
		if err != nil {
			t.Fatal(err)
		}
		placeAt(entries, end-int64(len(line)), end) // as the reader places them: positions are bytes too
		largest = max(largest, responseBytes(entries))
	}
	want := keepTitleChanges(wantTitleRead)
	for limit := largest + responseFramingBytes; limit <= info.Size()*4; limit += 3 {
		var got []adapterprotocol.RawEntry
		pages := 0
		for offset := int64(0); offset < info.Size(); pages++ {
			entries, next, err := readPage(path, offset, limit)
			if err != nil {
				t.Fatalf("limit %d: %v", limit, err)
			}
			if next <= offset {
				t.Fatalf("limit %d: page at %d did not advance", limit, offset)
			}
			got, offset = append(got, entries...), next
		}
		deduped := keepTitleChanges(got)
		if len(deduped) != len(want) {
			t.Fatalf("limit %d (%d pages):\n%v\nwant:\n%v", limit, pages, deduped, want)
		}
		var prev time.Time
		for i, e := range deduped {
			if e.Role != want[i].Role || e.Content != want[i].Content || e.End != want[i].End || *e.Start != *want[i].Start {
				t.Fatalf("limit %d (%d pages): entry %d = %+v, want %+v", limit, pages, i, e, want[i])
			}
			at, err := time.Parse(time.RFC3339, e.Timestamp)
			if err != nil || at.Before(prev) {
				t.Fatalf("limit %d (%d pages): entry %d timestamp %q is missing or before %v", limit, pages, i, e.Timestamp, prev)
			}
			prev = at
		}
	}
}

// strictTitleLine is the live stream's title line, decoded so that any other
// field fails the decode.
type strictTitleLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Title     string `json:"title"`
	Source    string `json:"source"`
}

// The whole hop, transcript to the bytes the live stream spools: the real
// adapter binary read through the daemon's ExternalAdapter, converted, and
// committed by the recording, twice, the second read starting mid-transcript
// and resending the title the recording already has.
func TestAITitleReachesTheStreamOncePerChange(t *testing.T) {
	data, err := os.ReadFile(titlesFixture)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	dir := t.TempDir()
	transcript := filepath.Join(dir, "session.jsonl")
	// the first read ends after the first prompt; the second opens on a
	// repeat of the title the first one sent
	if err := os.WriteFile(transcript, bytes.Join(lines[:3], nil), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, ".recording.json")
	state, err := json.Marshal(session.RecordingState{CommandRedactionVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, state, 0o600); err != nil {
		t.Fatal(err)
	}
	rawPath := filepath.Join(dir, "raw.jsonl")

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv(runAsAdapterEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ea := adapters.NewExternalAdapterWithInfo(exe, &adapterprotocol.InfoResponse{
		Name: adapterName, RequiredEnv: []string{runAsAdapterEnv},
	})
	var spooled []byte
	commit := func(from int64) int64 {
		t.Helper()
		entries, next, err := ea.ReadFromOffsetWithContext(t.Context(), transcript, from, time.Minute)
		if err != nil {
			t.Fatalf("read from %d: %v", from, err)
		}
		w, err := session.NewRawWriter(rawPath, "")
		if err != nil {
			t.Fatal(err)
		}
		batch, err := w.AppendRecordingBatch(statePath, session.ConvertRawEntries(entries), next, session.TranscriptCheck{})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		spooled = append(spooled, batch.Bytes...)
		return next
	}
	cursor := commit(0)
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Join(lines[3:], nil)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	commit(cursor)

	var types []string
	var titles []strictTitleLine
	for _, line := range bytes.Split(bytes.TrimSpace(spooled), []byte("\n")) {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			t.Fatalf("spooled line is not JSON: %s", line)
		}
		types = append(types, head.Type)
		if head.Type != string(session.EntryTypeTitle) {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		var title strictTitleLine
		if err := dec.Decode(&title); err != nil {
			t.Fatalf("title line %s: %v", line, err)
		}
		titles = append(titles, title)
	}
	wantTypes := []string{"title", "user", "assistant", "title", "assistant", "user"}
	if !slices.Equal(types, wantTypes) {
		t.Fatalf("spooled line types = %v, want %v", types, wantTypes)
	}
	wantTitles := []strictTitleLine{
		{Type: "title", Timestamp: "2026-11-30T20:41:07.123Z", Title: firstTitle, Source: "agent"},
		{Type: "title", Timestamp: "2026-11-30T20:41:09Z", Title: secondTitle, Source: "agent"},
	}
	if !slices.Equal(titles, wantTitles) {
		t.Fatalf("title lines = %+v, want %+v", titles, wantTitles)
	}

	committed, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var after session.RecordingState
	if err := json.Unmarshal(committed, &after); err != nil {
		t.Fatal(err)
	}
	if after.EntryCount != len(wantTypes) {
		t.Fatalf("entry count = %d, want the %d lines written", after.EntryCount, len(wantTypes))
	}
}

// A cursor that is not on a record boundary (a start offset taken while Claude
// Code was mid-write) makes the read rewind to the transcript's first byte.
// Titles read that way still carry where they were written, so ox can tell
// those before the recording's start from those after it.
func TestRewoundReadPlacesTitlesWhereTheyWereWritten(t *testing.T) {
	t.Parallel()
	path := copyFixture(t, nil)
	midRecord := fixtureLineEnd(4) - 7
	entries, _, err := readFromOffset(path, midRecord)
	if err != nil {
		t.Fatal(err)
	}
	var ends []int64
	for _, e := range entries {
		if e.Role == adapterprotocol.RoleTitle {
			ends = append(ends, e.End)
		}
	}
	want := []int64{fixtureLineEnd(0), fixtureLineEnd(3), fixtureLineEnd(6)}
	if !slices.Equal(ends, want) {
		t.Fatalf("title positions after a rewound read = %v, want %v", ends, want)
	}
}

type roleContent struct{ role, content string }

func rolesAndContents(entries []adapterprotocol.RawEntry) []roleContent {
	out := make([]roleContent, 0, len(entries))
	for _, e := range entries {
		out = append(out, roleContent{e.Role, e.Content})
	}
	return out
}

// A line that is not JSON (a stray byte, a torn record) is skipped by both
// readers; the titles around it still come once per change.
func TestReadersSkipAGarbledLineAndKeepTheirTitles(t *testing.T) {
	t.Parallel()
	path := copyFixture(t, nil)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	garbled := append(append(append([]byte{}, bytes.Join(lines[:3], nil)...), []byte("{not json\n")...), bytes.Join(lines[3:], nil)...)
	if err := os.WriteFile(path, garbled, 0o600); err != nil {
		t.Fatal(err)
	}
	want := rolesAndContents(wantTitleRead)
	whole, _, err := readSessionFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := readFromOffset(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]adapterprotocol.RawEntry{"read": whole, "read-from-offset": page} {
		if !slices.Equal(rolesAndContents(got), want) {
			t.Errorf("%s around a garbled line:\n%v\nwant:\n%v", name, rolesAndContents(got), want)
		}
	}
}

// An ai-title past the adapter bound is not a title: it is not sent, and the
// title before it stays in effect.
func TestOverlongAITitleIsNotSent(t *testing.T) {
	t.Parallel()
	overlong := strings.Repeat("x", adapterprotocol.MaxRawTitleBytes+1)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	content := `{"type":"ai-title","aiTitle":"Fix login redirect","sessionId":"s1"}` + "\n" +
		`{"type":"user","timestamp":"2026-11-30T20:41:07.123Z","message":{"role":"user","content":"go"}}` + "\n" +
		`{"type":"ai-title","aiTitle":"` + overlong + `","sessionId":"s1"}` + "\n" +
		`{"type":"ai-title","aiTitle":"Fix login redirect","sessionId":"s1"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, _, err := readSessionFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, e := range entries {
		if e.Role == adapterprotocol.RoleTitle {
			titles = append(titles, e.Content)
		}
	}
	if !slices.Equal(titles, []string{"Fix login redirect"}) {
		t.Fatalf("titles = %q, want only the one before the overlong title", titles)
	}
}
