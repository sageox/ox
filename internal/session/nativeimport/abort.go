package nativeimport

import (
	"encoding/json"
	"path"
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

// abortCall is one `ox agent session abort` command a tool call ran.
type abortCall struct {
	agentID string // the agent the command named, or "" when ox resolved it
	name    string // the recording it aborted by name, or "" for the caller's own
}

// abortCallsIn returns every abort command a shell command line runs. Quoted
// text and comments are arguments, never commands, so a command that only
// prints or mentions an abort runs none; a shell's -c script is read as the
// commands it runs.
func abortCallsIn(command string) []abortCall {
	return abortCallsInScript(command, 0)
}

func abortCallsInScript(script string, depth int) []abortCall {
	var out []abortCall
	for _, words := range shellCommands(script) {
		out = append(out, abortCallsOf(words, depth)...)
	}
	return out
}

// abortCallsOf returns the abort a simple command runs, given its words: ox
// itself in command position, or a shell running a -c script.
func abortCallsOf(words []string, depth int) []abortCall {
	for len(words) > 0 && (isEnvAssignment(words[0]) || commandWrappers[words[0]] || shellKeywords[words[0]]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return nil
	}
	switch program := path.Base(words[0]); {
	case program == "ox":
		if call, ok := parseAbortArgs(words[1:]); ok {
			return []abortCall{call}
		}
	case shells[program] && depth < 3:
		for i := 1; i+1 < len(words); i++ {
			flag := words[i]
			if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") {
				break
			}
			if strings.Contains(flag, "c") {
				return abortCallsInScript(words[i+1], depth+1)
			}
		}
	}
	return nil
}

var (
	shells          = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true}
	commandWrappers = map[string]bool{"env": true, "command": true, "exec": true, "time": true, "nohup": true, "sudo": true}
	// shellKeywords put the command after them in command position.
	shellKeywords = map[string]bool{"if": true, "then": true, "elif": true, "else": true, "do": true, "while": true, "until": true, "!": true, "{": true}
	envAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

func isEnvAssignment(word string) bool { return envAssignment.MatchString(word) }

// parseAbortArgs reads the arguments after `ox`: `agent [<id>] session abort
// [<name>] [flags]`, where --agent-id may name the agent instead.
func parseAbortArgs(args []string) (abortCall, bool) {
	if len(args) == 0 || args[0] != "agent" {
		return abortCall{}, false
	}
	var call abortCall
	i := 1
	for ; i < len(args); i++ {
		switch word := args[i]; {
		case agentIDFormat.MatchString(word) && call.agentID == "":
			call.agentID = word
		case word == "--agent-id" && i+1 < len(args):
			call.agentID = args[i+1]
			i++
		case strings.HasPrefix(word, "--agent-id="):
			call.agentID = strings.TrimPrefix(word, "--agent-id=")
		default:
			goto subcommand
		}
	}
subcommand:
	if i+1 >= len(args) || args[i] != "session" || args[i+1] != "abort" {
		return abortCall{}, false
	}
	for i += 2; i < len(args); i++ {
		switch word := args[i]; {
		case word == "--agent-id" && i+1 < len(args):
			call.agentID = args[i+1]
			i++
		case strings.HasPrefix(word, "--agent-id="):
			call.agentID = strings.TrimPrefix(word, "--agent-id=")
		case strings.HasPrefix(word, "-"):
		case call.name == "":
			call.name = word
		}
	}
	if call.agentID != "" && !agentIDFormat.MatchString(call.agentID) {
		return abortCall{}, false // ox refuses a malformed agent ID
	}
	return call, true
}

// shellCommands splits a shell command line into its simple commands' words.
// It follows quoting and escapes, drops comments and redirections, and splits
// at control operators and subshell or substitution boundaries. It is not a
// shell: it reads only as much as recognizing a command needs.
func shellCommands(line string) [][]string {
	var (
		commands [][]string
		words    []string
		word     strings.Builder
		inWord   bool // a word has started, possibly as an empty quoted one
		dropNext bool // the next word is a redirection target
	)
	endWord := func() {
		if inWord {
			if dropNext {
				dropNext = false
			} else {
				words = append(words, word.String())
			}
		}
		word.Reset()
		inWord = false
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			commands = append(commands, words)
		}
		words = nil
		dropNext = false
	}
	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\\' && i+1 < len(runes):
			i++
			if runes[i] != '\n' {
				word.WriteRune(runes[i])
				inWord = true
			}
		case c == '\'':
			inWord = true
			for i++; i < len(runes) && runes[i] != '\''; i++ {
				word.WriteRune(runes[i])
			}
		case c == '"':
			inWord = true
			for i++; i < len(runes) && runes[i] != '"'; i++ {
				switch {
				case runes[i] == '\\' && i+1 < len(runes) && strings.ContainsRune("\"\\$`", runes[i+1]):
					i++
				case runes[i] == '$' && i+1 < len(runes) && runes[i+1] == '(':
					// a command substitution runs even inside double quotes
					end := substitutionEnd(runes, i+2)
					commands = append(commands, shellCommands(string(runes[i+2:end]))...)
					word.WriteString(string(runes[i:min(end+1, len(runes))]))
					i = min(end, len(runes)-1)
					continue
				case runes[i] == '`':
					inner, end := backtickBody(runes, i+1)
					commands = append(commands, shellCommands(inner)...)
					word.WriteString(string(runes[i:min(end+1, len(runes))]))
					i = min(end, len(runes)-1)
					continue
				}
				word.WriteRune(runes[i])
			}
		case c == '#' && !inWord:
			for i+1 < len(runes) && runes[i+1] != '\n' {
				i++
			}
		case c == ' ' || c == '\t':
			endWord()
		case strings.ContainsRune(";&|\n()`", c):
			endCommand()
		case c == '<' || c == '>':
			if inWord && strings.Trim(word.String(), "0123456789") == "" {
				word.Reset() // a file descriptor number, as in 2>&1
				inWord = false
			}
			endWord()
			for i+1 < len(runes) && strings.ContainsRune("<>&", runes[i+1]) {
				i++
			}
			dropNext = true
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	endCommand()
	return commands
}

// substitutionEnd returns the index of the ) that closes the command
// substitution whose body starts at runes[start], or len(runes) when none
// does. Quotes, escapes and nested parentheses inside the body do not close it.
func substitutionEnd(runes []rune, start int) int {
	depth := 1
	for i := start; i < len(runes); i++ {
		switch runes[i] {
		case '\\':
			i++
		case '\'':
			for i++; i < len(runes) && runes[i] != '\''; i++ {
			}
		case '"':
			for i++; i < len(runes) && runes[i] != '"'; i++ {
				switch {
				case runes[i] == '\\':
					i++
				case runes[i] == '$' && i+1 < len(runes) && runes[i+1] == '(':
					i = substitutionEnd(runes, i+2)
				case runes[i] == '`':
					_, i = backtickBody(runes, i+1)
				}
			}
		case '`':
			_, i = backtickBody(runes, i+1)
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(runes)
}

// backtickBody returns the command text of the backtick substitution whose
// body starts at runes[start], with its escapes removed, and the index of the
// closing backtick (len(runes) when none closes it).
func backtickBody(runes []rune, start int) (string, int) {
	var body strings.Builder
	i := start
	for ; i < len(runes) && runes[i] != '`'; i++ {
		if runes[i] == '\\' && i+1 < len(runes) && strings.ContainsRune("`\\$", runes[i+1]) {
			i++
		}
		body.WriteRune(runes[i])
	}
	return body.String(), i
}

// abortsIn reads ox's abort results from the output of a tool call that ran
// calls. Only a successful result counts, and only for an agent a call named,
// so a failed abort, or one for another agent's recording, leaves no abort.
//
// The result names the agent that ran the command. An abort of the caller's
// own recording discarded that agent's recording; an abort by name discarded
// the recording it names, which ends with the agent that recorded it.
func abortsIn(value any, calls []abortCall, at time.Time) []Abort {
	if len(calls) == 0 {
		return nil
	}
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
					if a, ok := abortOfResult(calls, result.AgentID, result.SessionName, at); ok {
						out = append(out, a)
					}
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

// abortOfResult attributes one successful result to the call that printed it:
// an abort by name whose name the result's recording holds, else an abort of
// the caller's own recording, else any abort by name for that agent.
func abortOfResult(calls []abortCall, agentID, sessionName string, at time.Time) (Abort, bool) {
	ran := func(c abortCall) bool { return c.agentID == "" || c.agentID == agentID }
	named := func() Abort {
		a := Abort{SessionName: sessionName, At: at}
		if m := sessionNameAgent.FindStringSubmatch(sessionName); m != nil {
			a.AgentID = m[1]
		}
		return a
	}
	for _, c := range calls {
		if ran(c) && c.name != "" && sessionName != "" && strings.Contains(sessionName, c.name) {
			return named(), sessionName != ""
		}
	}
	for _, c := range calls {
		if ran(c) && c.name == "" {
			return Abort{AgentID: agentID, SessionName: sessionName, At: at}, true
		}
	}
	for _, c := range calls {
		if ran(c) && c.name != "" {
			a := named()
			return a, a.AgentID != "" || a.SessionName != ""
		}
	}
	return Abort{}, false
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
