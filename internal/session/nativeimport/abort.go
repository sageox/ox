package nativeimport

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Abort is ox's own result of `ox agent <id> session abort`, kept in the
// native transcript. An ox released before abort kept a record for the import
// left only this behind, so the transcript itself says the coworker discarded
// the recording.
type Abort struct {
	AgentID     string    // the ox agent whose recording was aborted
	SessionName string    // the recording abort discarded, when it printed one
	At          time.Time // when the result was recorded, UTC
}

// abortCommand is the command that aborts an agent's recording, however the
// shell around it was spelled.
var abortCommand = regexp.MustCompile(`\bagent\s+(Ox[0-9A-Za-z]{4})\s+session\s+abort\b`)

// abortCallAgent returns the agent an abort command names, or "".
func abortCallAgent(command string) string {
	if match := abortCommand.FindStringSubmatch(command); match != nil {
		return match[1]
	}
	return ""
}

// abortsIn reads ox's abort result from the output of an abort command run
// for agentID. Only a successful result for that same agent counts, so a
// failed abort, or one for another agent's recording, leaves no abort.
func abortsIn(value any, agentID string, at time.Time) []Abort {
	if agentID == "" {
		return nil
	}
	var out []Abort
	WalkStrings(value, func(text string) {
		if !strings.Contains(text, `"session_abort"`) {
			return
		}
		for i := strings.IndexByte(text, '{'); i >= 0; {
			var result struct {
				Success     bool   `json:"success"`
				Type        string `json:"type"`
				AgentID     string `json:"agent_id"`
				SessionName string `json:"session_name"`
			}
			if json.NewDecoder(strings.NewReader(text[i:])).Decode(&result) == nil &&
				result.Success && result.Type == "session_abort" && result.AgentID == agentID {
				out = append(out, Abort{AgentID: agentID, SessionName: result.SessionName, At: at})
				return
			}
			next := strings.IndexByte(text[i+1:], '{')
			if next < 0 {
				return
			}
			i += next + 1
		}
	})
	return out
}

// AbortedRecording returns the abort of one of this session's own
// recordings: an abort for an agent whose marker the session carries.
func (s Session) AbortedRecording() (Abort, bool) {
	for _, a := range s.Aborts {
		for _, m := range s.Markers {
			if m.AgentID == a.AgentID {
				return a, true
			}
		}
	}
	return Abort{}, false
}
