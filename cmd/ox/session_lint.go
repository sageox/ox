package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/ui"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/spf13/cobra"
)

// lintResult holds the outcome of linting a session's raw.jsonl.
type lintResult struct {
	SessionName string         `json:"session_name"`
	Valid       bool           `json:"valid"`
	Errors      []string       `json:"errors,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
	EntryCount  int            `json:"entry_count"`
	TypeCounts  map[string]int `json:"type_counts"`
	HasHeader   bool           `json:"has_header"`
	HasFooter   bool           `json:"has_footer"`
}

// strField extracts a string field from a JSON map, returning "" if absent or wrong type.
func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

var sessionLintCmd = &cobra.Command{
	Use:   "lint [session-name]",
	Short: "Validate session raw.jsonl for web viewer compatibility",
	Long: `Validate that a session's raw.jsonl is correctly formatted for the web viewer.

Checks that every entry has a valid type (user, assistant, system, tool),
required fields are present, and the format matches what the web viewer
parser expects.

Use --file to lint a standalone JSONL file instead of a ledger session.
Use --all to lint all sessions in the ledger.

Examples:
  ox session lint OxRvKb
  ox session lint 2026-03-11T22-13-rsnodgrass-OxRvKb
  ox session lint --file /tmp/raw.jsonl
  ox session lint --all
  ox session lint --all --skip-eid`,
	RunE: func(cmd *cobra.Command, args []string) error {
		jsonOutput, _ := cmd.Flags().GetBool("json")
		filePath, _ := cmd.Flags().GetString("file")
		all, _ := cmd.Flags().GetBool("all")
		skipEID, _ := cmd.Flags().GetBool("skip-eid")

		opts := lintOptions{SkipEID: skipEID}

		if filePath != "" {
			result := lintRawJSONLFile(filePath, filepath.Base(filePath), opts)
			return printLintResults(cmd.OutOrStdout(), []lintResult{result}, jsonOutput)
		}

		ledgerPath, err := resolveLedgerPath()
		if err != nil {
			return err
		}

		sessionsDir := filepath.Join(ledgerPath, "sessions")

		if all {
			return lintAllSessions(cmd.OutOrStdout(), sessionsDir, jsonOutput, opts)
		}

		if len(args) == 0 {
			return fmt.Errorf("provide a session name, --file path, or --all")
		}

		sessionName, err := resolveSessionInDir(sessionsDir, args[0])
		if err != nil {
			return err
		}

		// Cache-only resolver: hydrates on demand, never writes in-place.
		// See openSessionContent for the load-bearing invariant.
		projectRoot, projErr := requireProjectRoot()
		if projErr != nil {
			return projErr
		}
		rawPath, openErr := openSessionContent(projectRoot, ledgerPath, sessionName, "raw.jsonl")
		if openErr != nil {
			result := lintResult{
				SessionName: sessionName,
				Valid:       false,
				Errors:      []string{fmt.Sprintf("raw.jsonl not available: %v", openErr)},
			}
			return printLintResults(cmd.OutOrStdout(), []lintResult{result}, jsonOutput)
		}

		result := lintRawJSONLFile(rawPath, sessionName, opts)
		return printLintResults(cmd.OutOrStdout(), []lintResult{result}, jsonOutput)
	},
}

func init() {
	sessionCmd.AddCommand(sessionLintCmd)
	sessionLintCmd.Flags().String("file", "", "lint a standalone JSONL file instead of a ledger session")
	sessionLintCmd.Flags().Bool("all", false, "lint all sessions in the ledger")
	sessionLintCmd.Flags().Bool("skip-eid", false, "skip missing-eid warnings (for older sessions without entry IDs)")
}

// lintOptions controls optional lint checks.
type lintOptions struct {
	SkipEID bool // skip missing-eid warnings (for older sessions)
}

// lintRawJSONLFile validates a raw.jsonl file for web viewer compatibility.
func lintRawJSONLFile(path, name string, opts ...lintOptions) lintResult {
	var opt lintOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	result := lintResult{
		SessionName: name,
		Valid:       true,
		Errors:      make([]string, 0),
		Warnings:    make([]string, 0),
		TypeCounts:  make(map[string]int),
	}

	f, err := os.Open(path)
	if err != nil {
		result.Valid = false
		result.Errors = append(result.Errors, fmt.Sprintf("cannot open file: %s", err))
		return result
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	lineNum := 0
	lastSeq := 0

	for scanner.Scan() {
		line := scanner.Bytes()
		lineNum++

		if len(line) == 0 {
			continue
		}

		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			result.Valid = false
			result.Errors = append(result.Errors, fmt.Sprintf("line %d: invalid JSON: %s", lineNum, err))
			continue
		}

		entryType, _ := entry["type"].(string)

		// skip header/footer (valid structural entries)
		if entryType == "header" {
			result.HasHeader = true
			continue
		}
		if entryType == "footer" {
			result.HasFooter = true
			continue
		}

		// skip _meta entries (capture-prior format)
		if _, hasMeta := entry["_meta"]; hasMeta {
			continue
		}

		result.EntryCount++
		result.TypeCounts[entryType]++

		// validate entry fields using shared protocol validation.
		// raw.jsonl uses "type" on disk; the protocol uses "role" — map it.
		timestamp, _ := entry["timestamp"].(string)
		if timestamp == "" {
			timestamp, _ = entry["ts"].(string)
		}
		content := strField(entry, "content")
		if entryType == adapterprotocol.RoleTitle {
			content = strField(entry, "title") // a title line keeps its text there
		}
		re := adapterprotocol.RawEntry{
			Role:       entryType, // on-disk "type" maps to protocol "role"
			Timestamp:  timestamp,
			Content:    content,
			ToolName:   strField(entry, "tool_name"),
			ToolInput:  strField(entry, "tool_input"),
			ToolOutput: strField(entry, "tool_output"),
		}
		for _, issue := range lintLineIssues(entry, entryType, re, lineNum) {
			if issue.IsError {
				result.Valid = false
				result.Errors = append(result.Errors, fmt.Sprintf("line %d: %s", lineNum, issue.Message))
				if len(result.Errors) > 20 {
					result.Errors = append(result.Errors, "... (truncated, too many errors)")
					break
				}
			} else {
				result.Warnings = append(result.Warnings, fmt.Sprintf("line %d: %s", lineNum, issue.Message))
			}
		}

		// validate timestamp presence (on-disk can use "ts" or "timestamp")
		if _, hasTS := entry["ts"]; !hasTS {
			if _, hasTimestamp := entry["timestamp"]; !hasTimestamp {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("line %d: missing ts/timestamp field", lineNum))
			}
		}

		// warn if eid is missing (older sessions won't have it)
		if !opt.SkipEID {
			if _, hasEID := entry["eid"]; !hasEID {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("line %d: missing eid field", lineNum))
			}
		}

		// validate seq ordering (file-level concern, not per-entry)
		if seqVal, hasSeq := entry["seq"]; hasSeq {
			var seq int
			switch v := seqVal.(type) {
			case float64:
				seq = int(v)
			}
			if seq > 0 && seq <= lastSeq {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("line %d: seq=%d not monotonically increasing (last=%d)", lineNum, seq, lastSeq))
			}
			if seq > 0 {
				lastSeq = seq
			}
		}

		// cap warnings
		if len(result.Warnings) > 50 {
			result.Warnings = append(result.Warnings, "... (truncated)")
			break
		}
	}

	if err := scanner.Err(); err != nil {
		result.Valid = false
		result.Errors = append(result.Errors, fmt.Sprintf("read error: %s", err))
	}

	if result.EntryCount == 0 && result.Valid {
		result.Valid = false
		result.Errors = append(result.Errors, "no entries found in file")
	}

	return result
}

// lintAllSessions validates all sessions in the ledger, writing results to w.
func lintAllSessions(w io.Writer, sessionsDir string, jsonOutput bool, opts ...lintOptions) error {
	var opt lintOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return fmt.Errorf("read sessions dir: %w", err)
	}

	var results []lintResult
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		rawPath := filepath.Join(sessionsDir, entry.Name(), "raw.jsonl")
		if _, err := os.Stat(rawPath); os.IsNotExist(err) {
			continue
		}

		if lfs.IsPointerFile(rawPath) {
			results = append(results, lintResult{
				SessionName: entry.Name(),
				Valid:       false,
				Errors:      []string{"raw.jsonl is an LFS pointer (not hydrated)"},
			})
			continue
		}

		results = append(results, lintRawJSONLFile(rawPath, entry.Name(), opt))
	}

	return printLintResults(w, results, jsonOutput)
}

// printLintResults outputs lint results to w as JSON or human-readable text.
func printLintResults(w io.Writer, results []lintResult, jsonOutput bool) error {
	if jsonOutput {
		return cli.PrintJSONTo(w, results)
	}

	allValid := true
	for _, r := range results {
		if !r.Valid {
			allValid = false
		}
		printLintResult(w, r)
	}

	if len(results) > 1 {
		valid := 0
		for _, r := range results {
			if r.Valid {
				valid++
			}
		}
		fmt.Fprintf(w, "\n%d/%d sessions valid\n", valid, len(results))
	}

	if !allValid {
		return fmt.Errorf("lint failed")
	}
	return nil
}

func printLintResult(w io.Writer, r lintResult) {
	if r.Valid {
		fmt.Fprintf(w, "%s %s  %d entries", ui.RenderPassIcon(), r.SessionName, r.EntryCount)
		if len(r.TypeCounts) > 0 {
			var parts []string
			for _, t := range []string{"user", "assistant", "tool", "system"} {
				if c, ok := r.TypeCounts[t]; ok {
					parts = append(parts, fmt.Sprintf("%s:%d", t, c))
				}
			}
			fmt.Fprintf(w, "  (%s)", strings.Join(parts, " "))
		}
		fmt.Fprintln(w)
	} else {
		fmt.Fprintf(w, "%s %s\n", ui.RenderFailIcon(), r.SessionName)
		for _, e := range r.Errors {
			fmt.Fprintf(w, "    %s\n", e)
		}
	}

	if len(r.Warnings) > 0 {
		for _, warn := range r.Warnings {
			fmt.Fprintf(w, "    %s %s\n", ui.RenderWarnIcon(), warn)
		}
	}
}

// lintLineIssues checks one raw.jsonl line. Most lines are an adapter's
// entries and pass its role validation. gap and media are lines ox writes
// itself (a declared loss; a pasted image named by digest): they are not
// adapter roles, so they are checked against their own shape.
func lintLineIssues(entry map[string]any, entryType string, re adapterprotocol.RawEntry, lineNum int) []adapterprotocol.EntryIssue {
	var issues []adapterprotocol.EntryIssue
	switch entryType {
	case string(session.EntryTypeGap):
		if strField(entry, "reason") == "" {
			issues = append(issues, adapterprotocol.EntryIssue{Index: lineNum, Field: "reason", IsError: true, Message: "gap line does not say what was lost"})
		}
	case string(session.EntryTypeMedia):
		// the live stream uploads the image under this digest, so anything
		// but 64 lowercase hex names an object that cannot exist
		if !mediaDigest.MatchString(strField(entry, "sha256")) {
			issues = append(issues, adapterprotocol.EntryIssue{Index: lineNum, Field: "sha256", IsError: true, Message: "media line's sha256 is not 64 lowercase hex"})
		}
		if strField(entry, "mime") == "" {
			issues = append(issues, adapterprotocol.EntryIssue{Index: lineNum, Field: "mime", IsError: true, Message: "media line has no mime type"})
		}
	default:
		return re.Check(lineNum)
	}
	if ts := strField(entry, "timestamp"); ts != "" && !validLintTimestamp(ts) {
		issues = append(issues, adapterprotocol.EntryIssue{Index: lineNum, Field: "timestamp", IsError: true, Message: fmt.Sprintf("not valid RFC3339: %s", ts)})
	}
	return issues
}

var mediaDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validLintTimestamp accepts what RawEntry.Check accepts for adapter lines.
func validLintTimestamp(ts string) bool {
	if _, err := time.Parse(time.RFC3339, ts); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, ts)
	return err == nil
}
