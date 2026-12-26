package session

import (
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// HistorySourceAdapterImport is the source marker for adapter-imported history.
const HistorySourceAdapterImport = "adapter_import"

// MapRoleToEntryType converts an adapter role string to a session EntryType.
func MapRoleToEntryType(role string) EntryType {
	switch role {
	case "user":
		return EntryTypeUser
	case "assistant":
		return EntryTypeAssistant
	case "system":
		return EntryTypeSystem
	case "tool":
		return EntryTypeTool
	case adapterprotocol.RoleMedia:
		return EntryTypeMedia
	case adapterprotocol.RoleTitle:
		// never the system default: that would show the title as a message
		return EntryTypeTitle
	default:
		return EntryTypeSystem
	}
}

// ConvertRawEntries converts adapter raw entries to session entries. A title
// is trimmed only, so the writer can redact all of it before shortening it;
// one that is blank or over the adapter bound is dropped, so every writer can
// rely on a title entry holding a title.
func ConvertRawEntries(rawEntries []adapters.RawEntry) []Entry {
	entries := make([]Entry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		if raw.Role == adapterprotocol.RoleTitle {
			title, ok := adapterprotocol.RawTitle(raw.Content)
			if !ok {
				continue
			}
			raw.Content = title
		}
		entry := Entry{
			Timestamp:  raw.Timestamp,
			Content:    raw.Content,
			ToolName:   raw.ToolName,
			ToolInput:  raw.ToolInput,
			ToolOutput: raw.ToolOutput,
			IsError:    raw.IsError,
			CallID:     raw.CallID,
		}
		entry.Type = MapRoleToEntryType(raw.Role)
		entry.SourceStart, entry.SourceEnd = recordStart(raw), raw.End
		entry.CaptureFrom = raw.CaptureFrom
		if raw.Media != nil {
			applyMedia(&entry, raw.Media)
		}
		entries = append(entries, entry)
	}
	return entries
}

// applyMedia fills a media entry from its adapter ref. An image the adapter or
// the staging step refused becomes a gap entry instead, naming why.
func applyMedia(entry *Entry, m *adapterprotocol.MediaRef) {
	if m.Skipped != "" {
		entry.Type = EntryTypeGap
		entry.Reason = "media_" + m.Skipped
		entry.LostEntries = 1
		entry.MIME, entry.Size = m.MIME, m.Size
		return
	}
	pos := m.Position
	entry.SHA256, entry.MIME, entry.Size, entry.Position = m.SHA256, m.MIME, m.Size, &pos
}

// ConvertProtocolEntriesToHistory converts adapter protocol RawEntry values into
// a CapturedHistory suitable for storage via the capture-prior pipeline. This
// bridges the adapter protocol (which returns []adapterprotocol.RawEntry) and
// the session history format used by the ledger.
//
// Each RawEntry maps 1:1 to a HistoryEntry. Seq numbers are auto-assigned.
func ConvertProtocolEntriesToHistory(entries []adapterprotocol.RawEntry, agentID, agentType string) *CapturedHistory {
	meta := NewHistoryMeta(agentID, HistorySourceAdapterImport)
	meta.CapturedAt = time.Now()
	meta.AgentType = agentType

	history := &CapturedHistory{
		Meta:    meta,
		Entries: make([]HistoryEntry, 0, len(entries)),
	}

	for i, raw := range entries {
		if raw.Role == adapterprotocol.RoleMedia || raw.Role == adapterprotocol.RoleTitle {
			continue // neither is a turn; Seq stays tied to position
		}
		ts := time.Time{}
		if raw.Timestamp != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, raw.Timestamp); err == nil {
				ts = parsed
			} else if parsed, err := time.Parse(time.RFC3339, raw.Timestamp); err == nil {
				ts = parsed
			}
		}

		entry := HistoryEntry{
			Seq:        i + 1,
			Type:       mapRoleToHistoryType(raw.Role),
			Content:    raw.Content,
			Timestamp:  ts,
			Source:     HistorySourceAdapterImport,
			ToolName:   raw.ToolName,
			ToolInput:  raw.ToolInput,
			ToolOutput: raw.ToolOutput,
			IsError:    raw.IsError,
			CallID:     raw.CallID,
		}

		history.Entries = append(history.Entries, entry)
	}

	history.Meta.TimeRange = history.ComputeTimeRange()
	history.Meta.MessageCount = len(history.Entries)

	return history
}

// mapRoleToHistoryType converts an adapter protocol role to a history entry type string.
func mapRoleToHistoryType(role string) string {
	switch role {
	case adapterprotocol.RoleUser:
		return "user"
	case adapterprotocol.RoleAssistant:
		return "assistant"
	case adapterprotocol.RoleSystem:
		return "system"
	case adapterprotocol.RoleTool:
		return "tool"
	default:
		return "system"
	}
}

// recordStart is where raw's record begins, or its end (an empty span: not
// known) when the adapter did not say. Only a known start places an entry
// against a pause; a record's end says nothing of when it was begun.
func recordStart(raw adapters.RawEntry) int64 {
	if raw.Start != nil {
		return *raw.Start
	}
	return raw.End
}
