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
	AgentID     string    // the ox agent that recorded the aborted recording, when known
	SessionName string    // the recording abort discarded, when it printed one
	At          time.Time // when the result was recorded, UTC
}

// sessionNameAgent is the agent ID a recording's name ends with.
var sessionNameAgent = regexp.MustCompile(`-(Ox[0-9A-Za-z]{4})$`)

// abortRan matches a tool call's text that mentions `ox agent session abort`,
// in any form the call can take: a shell line, a shell's -c script, an argv
// array or code mode's JavaScript. It is deliberately loose, like the `ox agent
// prime` check beside it, and only picks the calls whose output to read: a
// comment or a quoted string that names the command matches too. What proves an
// abort is ox's own result in that output, for one of the session's own
// recordings. A saved copy of such a result still counts, because ox printed it
// when it discarded that recording.
var abortRan = regexp.MustCompile(`\bsession[\s"',\\]+abort\b`)

// abortMessage starts the message of every successful abort result. An abort
// that also removed a published draft placeholder adds that after it.
const abortMessage = "session aborted and discarded"

// abortsIn reads ox's abort results from the output of a tool call whose text
// mentions an abort. Only a successful result counts, so a failed abort leaves
// no abort. Every ox release starts the result's message with abortMessage, so
// JSON without it is not ox's.
//
// The result names the agent that ran the command and the recording it
// discarded. A recording's name ends with the agent that recorded it, so an
// abort of another agent's recording marks that agent, not the caller. A name
// that ends with no agent marks the recording by name; a result with no name
// is the caller's own recording.
func abortsIn(value any, at time.Time) []Abort {
	var out []Abort
	WalkStrings(value, func(text string) {
		if !strings.Contains(text, `"session_abort"`) {
			return
		}
		for i := strings.IndexByte(text, '{'); i >= 0 && i < len(text); {
			var result struct {
				Success     bool   `json:"success"`
				Type        string `json:"type"`
				AgentID     string `json:"agent_id"`
				SessionName string `json:"session_name"`
				Message     string `json:"message"`
			}
			dec := json.NewDecoder(strings.NewReader(text[i:]))
			if dec.Decode(&result) == nil {
				if result.Success && result.Type == "session_abort" && strings.HasPrefix(result.Message, abortMessage) && agentIDFormat.MatchString(result.AgentID) {
					a := Abort{SessionName: result.SessionName, At: at}
					if m := sessionNameAgent.FindStringSubmatch(result.SessionName); m != nil {
						a.AgentID = m[1]
					} else if result.SessionName == "" {
						a.AgentID = result.AgentID
					}
					out = append(out, a)
				}
				i += int(dec.InputOffset())
			} else {
				i++
			}
			next := strings.IndexByte(text[i:], '{')
			if next < 0 {
				return
			}
			i += next
		}
	})
	return out
}

// AbortedRecording returns the abort of one of this session's own
// recordings: an abort of a recording whose agent, or whose name link, a
// marker of the session carries.
func (s Session) AbortedRecording() (Abort, bool) {
	for _, a := range s.Aborts {
		for _, m := range s.Markers {
			if (a.AgentID != "" && m.AgentID == a.AgentID) ||
				(a.SessionName != "" && m.SessionName() == a.SessionName) {
				return a, true
			}
		}
	}
	return Abort{}, false
}
