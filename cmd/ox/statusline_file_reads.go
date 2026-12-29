package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/oxactivity"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/consultscan"
	"github.com/sageox/ox/internal/session/contextuse"
)

// An AI coworker often opens a plan or a discussion as a file, straight from
// a Ledger or Team Context checkout, with its file-reading tool instead of an
// ox command. recordTeamFileRead counts that read on the status line, under
// the same name `ox plan view <slug>` or `ox conversation show <id>` counts
// it, so the item reached both ways counts once. Shell reads (`cat plan.md`),
// metadata files on their own and directory listings are not counted. The
// stop-time consult scan already traces these reads, so nothing is added to
// the usage trace here.

// teamItemMetaMaxBytes bounds the metadata read: the hook runs on every tool
// call, and a plan's or discussion's metadata is a few hundred bytes.
const teamItemMetaMaxBytes = 64 << 10

// recordTeamFileRead counts a plan or discussion the AI coworker opened as a
// file. Best-effort: every failure is logged at debug and counts nothing. A
// read the harness reports as failed (Antigravity sets ToolError) counts
// nothing: the AI coworker never received the content.
func recordTeamFileRead(projectRoot, agentID string, input *agentx.HookInput) {
	if input == nil || input.ToolError != "" || projectRoot == "" || agentID == "" {
		return
	}
	// Cheap exit: decided from the tool call alone, before any config,
	// recording-state or disk read, because the hook runs on every tool call.
	path, ok := consultscan.ReadPath(input.ToolName, string(input.ToolInput))
	if !ok {
		return
	}
	// Cleaned first, as ReadTarget cleans it, so data/./plans or data//plans
	// is not dropped here and recognized there.
	slashed := strings.ReplaceAll(filepath.Clean(path), `\`, "/")
	if !strings.Contains(slashed, "/data/plans/") && !strings.Contains(slashed, "/discussions/") {
		return
	}

	refType, ref, err := teamFileReadItem(projectRoot, input)
	if err != nil {
		slog.Debug("statusline: team file read not counted", "agent_id", agentID, "err", err)
		return
	}
	if ref == "" || !statuslineEnabled() {
		return
	}
	// Bound to the live recording, as recordStatuslineRetrieval does.
	recordingID := ""
	if state, err := session.LoadRecordingStateForAgent(projectRoot, agentID); err == nil && state != nil {
		recordingID = state.SessionID
	}
	if err := oxactivity.RecordInfluenceIn(projectRoot, agentID, input.SessionID, recordingID, refType, ref); err != nil {
		slog.Debug("statusline: record influence failed", "agent_id", agentID, "ref_type", refType, "err", err)
	}
}

// teamFileReadItem names the plan or discussion a read opened: its kind and
// the ref it is counted under. An empty ref with a nil error means the file
// belongs to no countable item; an error means the item's metadata could not
// be read or did not name it.
func teamFileReadItem(projectRoot string, input *agentx.HookInput) (refType, ref string, err error) {
	for _, roots := range teamFileReadRoots(projectRoot, input) {
		root, rel, kind, ok := consultscan.ReadTarget(input.ToolName, string(input.ToolInput), roots)
		if !ok {
			continue
		}
		metaPath, key := teamItemMetaPath(root, rel, kind)
		if metaPath == "" {
			return "", "", nil
		}
		raw, err := readTeamItemMetaField(metaPath, key)
		if err != nil {
			return "", "", err
		}
		ref := teamItemRef(kind, raw)
		if ref == "" {
			// The rejected value stays out: the error is logged, and a
			// malformed field may hold anything, a pasted credential included.
			return "", "", fmt.Errorf("%s in %s is not a valid ref", key, filepath.Base(metaPath))
		}
		return kind, ref, nil
	}
	return "", "", nil
}

// teamFileReadRoots are the checkouts a read may belong to: this project's
// Ledger and Team Context (consultRoots), then the Ledger and Team Context
// checkout the path itself lies in. An AI coworker in one repo reads plans
// from another repo's Ledger, so this project's Ledger alone is not enough.
// The checkout is taken from the path, never by listing directories.
func teamFileReadRoots(projectRoot string, input *agentx.HookInput) []consultscan.Roots {
	all := []consultscan.Roots{consultRoots(projectRoot)}
	ep := endpoint.GetForProject(projectRoot)
	if ep == "" {
		return all // the data-dir helpers panic on an empty endpoint
	}
	path, _ := consultscan.ReadPath(input.ToolName, string(input.ToolInput))
	other := consultscan.Roots{Ledger: checkoutUnder(paths.LedgersDataDir("", ep), path)}
	if tc := checkoutUnder(paths.TeamsDataDir(ep), path); tc != "" {
		other.TeamContext = []string{tc}
	}
	if other.Ledger != "" || len(other.TeamContext) > 0 {
		all = append(all, other)
	}
	return all
}

// checkoutUnder returns the checkout directly under base that path lies in,
// or "" when path is not inside one.
func checkoutUnder(base, path string) string {
	// base is a data-dir helper's absolute path and path a cleaned, non-empty
	// read path, so a clean rel that is not "." and does not climb out names
	// the checkout in its first element.
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return ""
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return filepath.Join(base, first)
}

// teamItemMetaPath returns the metadata file naming the item a read opened,
// and the field holding its ref, or "" when the file is no item's content:
//   - plan: plan.md or plan.html directly in data/plans/<dir>/; meta.json's slug.
//   - discussion: any file under discussions/<dir>/ but its metadata.json;
//     metadata.json's recording_id.
//
// Files directly in data/plans/ or discussions/ (INDEX.json, AGENTS.md)
// belong to no item.
func teamItemMetaPath(root, rel, refType string) (metaPath, key string) {
	parts := strings.Split(rel, "/")
	switch refType {
	case "plan":
		if len(parts) == 4 && parts[0] == "data" && parts[1] == "plans" && (parts[3] == "plan.md" || parts[3] == "plan.html") {
			return filepath.Join(paths.LedgerPlansDir(root), parts[2], "meta.json"), "slug"
		}
	case "discussion":
		if len(parts) >= 3 && parts[0] == "discussions" && (len(parts) > 3 || parts[2] != "metadata.json") {
			return filepath.Join(root, "discussions", parts[1], "metadata.json"), "recording_id"
		}
	}
	return "", ""
}

// readTeamItemMetaField reads one string field of an item's metadata file.
// Unknown fields are ignored. A missing, oversized, non-regular or malformed
// file, or a missing or non-string field, is an error, never an empty ref.
func readTeamItemMetaField(metaPath, key string) (string, error) {
	info, err := os.Stat(metaPath)
	if err != nil {
		return "", err
	}
	// A FIFO would block the hook; a directory cannot be read.
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", filepath.Base(metaPath))
	}
	// One size check, on what was read: it also holds for a file that grew
	// after the Stat.
	f, err := os.Open(metaPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, teamItemMetaMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > teamItemMetaMaxBytes {
		return "", fmt.Errorf("%s is larger than %d bytes", filepath.Base(metaPath), teamItemMetaMaxBytes)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", fmt.Errorf("parse %s: %w", filepath.Base(metaPath), err)
	}
	raw, ok := fields[key]
	if !ok {
		return "", fmt.Errorf("%s has no %s", filepath.Base(metaPath), key)
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", errors.New(filepath.Base(metaPath) + ": " + key + " is not a string")
	}
	return v, nil
}

// teamItemRef validates a metadata value as the ref the item is counted
// under, or returns "". A plan is named as `ox plan view` names it
// (oxactivity.PlanRef). A discussion's recording_id must be exactly one
// conversation id; RecordInfluenceIn then counts rec_<uuid> under cnv_<uuid>,
// the id `ox conversation show` is counted under.
func teamItemRef(refType, raw string) string {
	raw = strings.TrimSpace(raw)
	switch refType {
	case "plan":
		return oxactivity.PlanRef(raw)
	case "discussion":
		// FindConversationID matches anywhere in raw; equal length means the
		// match is all of raw (canonicalising only lowercases the uuid).
		if id := contextuse.FindConversationID(raw); id != "" && len(id) == len(raw) {
			return raw
		}
	}
	return ""
}
