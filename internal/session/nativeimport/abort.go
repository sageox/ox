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

// abortRan matches a tool call's text that runs `ox agent session abort`, in
// any form the call can take: a shell line, a shell's -c script, an argv array
// or code mode's JavaScript. It is deliberately loose, like the `ox agent
// prime` check beside it. The proof an abort happened is ox's own result in the
// call's output, and only for the session's own agent; the call text only
// rules out output some other command merely printed, so a call that quotes
// the words without running them can at worst mark a session aborted that the
// coworker had already aborted, which is the safe side to err on.
var abortRan = regexp.MustCompile(`\bsession[\s"',\\]+abort\b`)

// abortsIn reads ox's abort results from the output of a tool call whose text
// ran an abort. Only a successful result counts, so a failed abort leaves no
// abort.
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
			}
			dec := json.NewDecoder(strings.NewReader(text[i:]))
			if dec.Decode(&result) == nil {
				if result.Success && result.Type == "session_abort" && agentIDFormat.MatchString(result.AgentID) {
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
