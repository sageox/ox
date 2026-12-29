package consultscan

import (
	"encoding/json"
	"runtime"
	"testing"
)

// TestReadTarget_RecognisesEveryHarnessReadShape checks the one place a
// PostToolUse hook asks "did this read open a SageOx file, and which one".
// Failure prevented: a plan or discussion read by Claude Code's Read or by
// Antigravity CLI's read_file (whose path key is "Path", sometimes holding a
// JSON-encoded string) never reaches the status line, or a sibling directory
// sharing a root's prefix is mistaken for the root.
func TestReadTarget_RecognisesEveryHarnessReadShape(t *testing.T) {
	agyLiteral, _ := json.Marshal(map[string]any{
		"Path": `"/x/team/discussions/d1/transcript.vtt"`, "StartLine": `1`, "EndLine": `40`,
	})
	tests := []struct {
		name        string
		tool, input string
		roots       Roots
		wantOK      bool
		wantRoot    string
		wantRel     string
		wantRefType string
	}{
		{name: "claude code Read of a plan", tool: "Read", input: readInput("/x/ledger/data/plans/2026-07-01-foo/plan.md"),
			roots: testRoots(), wantOK: true, wantRoot: "/x/ledger", wantRel: "data/plans/2026-07-01-foo/plan.md", wantRefType: "plan"},
		{name: "agy read_file with plain Path", tool: "read_file", input: `{"Path":"/x/team/discussions/d1/transcript.vtt","StartLine":1}`,
			roots: testRoots(), wantOK: true, wantRoot: "/x/team", wantRel: "discussions/d1/transcript.vtt", wantRefType: "discussion"},
		{name: "agy read_file with JSON-literal Path", tool: "read_file", input: string(agyLiteral),
			roots: testRoots(), wantOK: true, wantRoot: "/x/team", wantRel: "discussions/d1/transcript.vtt", wantRefType: "discussion"},
		{name: "dot segments are resolved before matching", tool: "Read", input: readInput("/x/ledger/data/plans/p/../q/plan.md"),
			roots: testRoots(), wantOK: true, wantRoot: "/x/ledger", wantRel: "data/plans/q/plan.md", wantRefType: "plan"},
		{name: "non-read tool", tool: "Bash", input: readInput("/x/ledger/data/plans/p/plan.md"), roots: testRoots()},
		{name: "write tool", tool: "Write", input: readInput("/x/ledger/data/plans/p/plan.md"), roots: testRoots()},
		{name: "path outside every root", tool: "Read", input: readInput("/home/devon/project/plan.md"), roots: testRoots()},
		{name: "no path key", tool: "read_file", input: `{"StartLine":1}`, roots: testRoots()},
		{name: "sibling with the root as prefix", tool: "Read", input: readInput("/a/bc/data/plans/p/plan.md"),
			roots: Roots{Ledger: "/a/b"}},
		{name: "same path under the real root", tool: "Read", input: readInput("/a/b/data/plans/p/plan.md"),
			roots: Roots{Ledger: "/a/b"}, wantOK: true, wantRoot: "/a/b", wantRel: "data/plans/p/plan.md", wantRefType: "plan"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, rel, refType, ok := ReadTarget(tt.tool, tt.input, tt.roots)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (root=%q rel=%q)", ok, tt.wantOK, root, rel)
			}
			if !ok {
				if root != "" || rel != "" || refType != "" {
					t.Fatalf("a miss returned values: root=%q rel=%q refType=%q", root, rel, refType)
				}
				return
			}
			if root != tt.wantRoot || rel != tt.wantRel || refType != tt.wantRefType {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", root, rel, refType, tt.wantRoot, tt.wantRel, tt.wantRefType)
			}
		})
	}
}

// TestExtractPath_KeysIgnoreCaseAndUnwrapLiterals pins the path extraction
// the stop-time scan shares with ReadTarget.
// Failure prevented: Antigravity CLI reads ("Path", JSON-literal values) are
// never tagged as consultations, or a real path that merely starts with a
// quote character is mangled.
func TestExtractPath_KeysIgnoreCaseAndUnwrapLiterals(t *testing.T) {
	tests := []struct {
		name, input, want string
	}{
		{"file_path", `{"file_path":"/p/a.md"}`, "/p/a.md"},
		{"Path", `{"Path":"/p/a.md"}`, "/p/a.md"},
		{"FILE_PATH", `{"FILE_PATH":"/p/a.md"}`, "/p/a.md"},
		{"exact key wins over folded key", `{"PATH":"/p/folded.md","path":"/p/exact.md"}`, "/p/exact.md"},
		{"json literal", `{"Path":"\"/p/a.md\""}`, "/p/a.md"},
		{"quote that is not a whole literal stays", `{"path":"\"/p/a.md\" trailing"}`, `"/p/a.md" trailing`},
		{"non-string path ignored", `{"path":42}`, ""},
		{"bare path", "/p/a.md", "/p/a.md"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractPath(tt.input); got != tt.want {
				t.Fatalf("extractPath(%s) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// TestReadTarget_ClassifiesNativeWindowsPaths reads a plan and a discussion by
// their native Windows paths. Failure prevented: on Windows the relative path
// keeps its backslashes, so a plan or discussion is classified as a generic
// doc and never reaches the status line. Windows only: elsewhere a backslash
// is an ordinary file-name character, so the case cannot be expressed.
func TestReadTarget_ClassifiesNativeWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows separators exist only on Windows")
	}
	roots := Roots{Ledger: `C:\x\ledger`, TeamContext: []string{`C:\x\team`}}
	tests := []struct {
		name, path, wantRel, wantRefType string
	}{
		{"plan", `C:\x\ledger\data\plans\2026-11-02-p\plan.md`, "data/plans/2026-11-02-p/plan.md", "plan"},
		{"discussion", `C:\x\team\discussions\d1\transcript.vtt`, "discussions/d1/transcript.vtt", "discussion"},
		{"session", `C:\x\ledger\sessions\s1\raw.jsonl`, "sessions/s1/raw.jsonl", "session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, rel, refType, ok := ReadTarget("Read", readInput(tt.path), roots)
			if !ok || rel != tt.wantRel || refType != tt.wantRefType {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, true)", rel, refType, ok, tt.wantRel, tt.wantRefType)
			}
		})
	}
}
