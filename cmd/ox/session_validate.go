package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
)

// sessionValidation holds the result of validating processed session data.
type sessionValidation struct {
	Warnings []string       `json:"warnings,omitempty"`
	Errors   []string       `json:"errors,omitempty"`
	Counts   map[string]int `json:"counts"` // entry type counts
}

// hasIssues returns true if there are any errors or warnings.
func (v *sessionValidation) hasIssues() bool {
	return len(v.Errors) > 0 || len(v.Warnings) > 0
}

// summary returns a one-line summary of the validation result.
func (v *sessionValidation) summary() string {
	if !v.hasIssues() {
		return ""
	}
	parts := make([]string, 0, 2)
	if len(v.Errors) > 0 {
		parts = append(parts, fmt.Sprintf("%d errors", len(v.Errors)))
	}
	if len(v.Warnings) > 0 {
		parts = append(parts, fmt.Sprintf("%d warnings", len(v.Warnings)))
	}
	return "session data issues: " + strings.Join(parts, ", ")
}

// validSessionEntryTypes are types the web viewer can display.
var validSessionEntryTypes = map[string]bool{
	"user":      true,
	"assistant": true,
	"system":    true,
	"tool":      true,
	// names the session rather than being shown in it
	string(session.EntryTypeTitle): true,
}

// invalidLeakedTypes are internal Claude Code types that should never appear
// in processed session data. Their presence indicates an adapter bug.
var invalidLeakedTypes = map[string]bool{
	"queue-operation":       true,
	"file-history-snapshot": true,
	"progress":              true,
	"summary":               true,
	"last-prompt":           true,
}

// validateMaskInvariant verifies that ApplySegmentMask correctly removed
// every entry that should have been excluded by the lifecycle timeline.
//
// Called by processSession AFTER mask application. Returns an error string
// if the post-mask count doesn't match what CountMaskedEntries computed
// against the pre-mask slice — that mismatch indicates the mask was
// bypassed or malformed and paused work would otherwise leak to upload.
//
// See ADR-020 client-side validator.
func validateMaskInvariant(originalCount, postMaskCount int, lifecycle []session.LifecycleEvent) string {
	if len(lifecycle) == 0 {
		if originalCount != postMaskCount {
			return fmt.Sprintf("mask invariant: no lifecycle events but %d entries dropped", originalCount-postMaskCount)
		}
		return ""
	}

	// Compute how many entries SHOULD be excluded directly from the count —
	// avoid allocating `originalCount` SessionEntry values just to drive a
	// counting loop. Sessions on the upload path can be tens of thousands
	// of entries; the allocation is pure GC pressure.
	expectedMasked := session.CountMaskedEntriesByTotal(originalCount, lifecycle)
	actualMasked := originalCount - postMaskCount

	if expectedMasked != actualMasked {
		return fmt.Sprintf("mask invariant: lifecycle expects %d masked entries but %d were dropped (paused range may leak to upload)", expectedMasked, actualMasked)
	}
	return ""
}

// validateMaskPositions is the check the counts alone cannot make: that exactly
// the entries inside a paused range were withheld, by position. retained[i]
// says whether entry i was published. The ranges are walked here from the
// lifecycle's own events, not taken from the mask that decided what to retain,
// so an entry that is outside every paused range but was dropped (or one inside
// that leaked) is found even when the two counts agree.
func validateMaskPositions(retained []bool, lifecycle []session.LifecycleEvent) string {
	excluded := make([]bool, len(retained))
	exclude := func(from, to int) {
		for i := max(from, 0); i < to && i < len(excluded); i++ {
			excluded[i] = true
		}
	}
	open := -1
	for _, event := range lifecycle {
		switch event.Action {
		case session.LifecycleActionPause:
			if open < 0 {
				open = event.Seq
			}
		case session.LifecycleActionResume, session.LifecycleActionStop, session.LifecycleActionClearFinalize, session.LifecycleActionExpired:
			if open >= 0 {
				exclude(open, event.Seq)
				open = -1
			}
		}
	}
	if open >= 0 {
		exclude(open, len(excluded))
	}
	for i := range retained {
		if retained[i] == excluded[i] {
			state := "leaked into"
			if !excluded[i] {
				state = "was withheld from"
			}
			return fmt.Sprintf("mask invariant: entry %d %s the published session", i, state)
		}
	}
	return ""
}

// validateEntries checks processed session entries for data quality issues.
// Runs after the adapter has converted raw entries but before upload.
func validateEntries(entries []session.Entry) *sessionValidation {
	v := &sessionValidation{
		Counts: make(map[string]int),
	}

	for _, entry := range entries {
		t := string(entry.Type)
		v.Counts[t]++

		// check for leaked internal types
		if invalidLeakedTypes[t] {
			v.Errors = append(v.Errors,
				fmt.Sprintf("internal type %q leaked through adapter (should be filtered)", t))
			if len(v.Errors) > 20 {
				break
			}
			continue
		}

		// check for unknown types
		if !validSessionEntryTypes[t] {
			v.Warnings = append(v.Warnings,
				fmt.Sprintf("unexpected entry type %q (web viewer may not display it)", t))
		}
	}

	// check for missing user messages (a session should have at least one)
	if v.Counts["user"] == 0 && len(entries) > 5 {
		v.Warnings = append(v.Warnings,
			"no user messages found — session may be missing human prompts")
	}

	// check for missing assistant messages
	if v.Counts["assistant"] == 0 && len(entries) > 5 {
		v.Warnings = append(v.Warnings,
			"no assistant messages found — session may be missing AI responses")
	}

	return v
}

// validateRawJSONLFile checks a written raw.jsonl file for data quality issues.
// Used by session upload to validate before uploading to the ledger.
func validateRawJSONLFile(path string) *sessionValidation {
	v := &sessionValidation{
		Counts: make(map[string]int),
	}

	// check for LFS pointer
	if lfs.IsPointerFile(path) {
		v.Errors = append(v.Errors, "raw.jsonl is an LFS stub (not actual content)")
		return v
	}

	f, err := os.Open(path)
	if err != nil {
		v.Errors = append(v.Errors, fmt.Sprintf("cannot read raw.jsonl: %s", err))
		return v
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	totalEntries := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			v.Errors = append(v.Errors, fmt.Sprintf("invalid JSON in raw.jsonl: %s", err))
			if len(v.Errors) > 5 {
				break
			}
			continue
		}

		entryType, _ := entry["type"].(string)

		// skip structural entries
		if entryType == "header" || entryType == "footer" {
			continue
		}
		if _, hasMeta := entry["_meta"]; hasMeta {
			continue
		}

		totalEntries++
		v.Counts[entryType]++

		// check for leaked internal types
		if invalidLeakedTypes[entryType] {
			v.Errors = append(v.Errors,
				fmt.Sprintf("internal type %q in raw.jsonl (adapter did not filter it)", entryType))
			if len(v.Errors) > 20 {
				break
			}
		}

		// check for unknown types
		if !validSessionEntryTypes[entryType] && !invalidLeakedTypes[entryType] {
			v.Warnings = append(v.Warnings,
				fmt.Sprintf("unexpected entry type %q in raw.jsonl", entryType))
		}
	}

	if err := scanner.Err(); err != nil {
		v.Errors = append(v.Errors, fmt.Sprintf("error reading raw.jsonl: %s", err))
	}

	if totalEntries == 0 {
		v.Errors = append(v.Errors, "raw.jsonl has no entries")
	}

	if v.Counts["user"] == 0 && totalEntries > 5 {
		v.Warnings = append(v.Warnings,
			"no user messages in raw.jsonl — session may be missing human prompts")
	}

	return v
}
