package claude

import (
	"encoding/json"
	"fmt"
	"strings"
)

// HookType is the standard hook type for command-based hooks.
const HookType = "command"

// Hook represents a single hook configuration.
type Hook struct {
	Command string `json:"command"`
	Type    string `json:"type"`

	// extra holds every other field of the hook (timeout, statusMessage,
	// args, ...) as a compact JSON object, "" when there are none. ox rewrites
	// the whole hooks block when it installs its own hooks, and a coworker's
	// hook must come back out with the fields ox does not model. A string
	// keeps Hook comparable with ==.
	extra string
}

// UnmarshalJSON reads command and type and keeps all other fields.
func (h *Hook) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	// command and type go through the struct decoder, as they did before Hook
	// kept other fields: it matches keys without regard to case and, when two
	// spellings disagree, the later one in the file wins. Picking from the map
	// instead would choose by map order and could change a hook between runs.
	var known struct {
		Command string `json:"command"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(data, &known); err != nil {
		return fmt.Errorf("hook: %w", err)
	}
	hook := Hook{Command: known.Command, Type: known.Type}
	for key := range fields {
		if strings.EqualFold(key, "command") || strings.EqualFold(key, "type") {
			delete(fields, key)
		}
	}
	if len(fields) > 0 {
		// every value was just parsed out of data, so encoding them cannot fail
		extra, _ := marshalNoHTMLEscape(fields)
		hook.extra = string(extra)
	}
	*h = hook
	return nil
}

// MarshalJSON writes command and type together with the fields UnmarshalJSON
// kept.
func (h Hook) MarshalJSON() ([]byte, error) {
	fields := map[string]any{}
	if h.extra != "" {
		var kept map[string]json.RawMessage
		if err := json.Unmarshal([]byte(h.extra), &kept); err != nil {
			return nil, fmt.Errorf("hook fields kept for %q: %w", h.Command, err)
		}
		for key, value := range kept {
			fields[key] = value
		}
	}
	fields["command"] = h.Command
	fields["type"] = h.Type
	return marshalNoHTMLEscape(fields)
}

// HookEntry represents an entry in the hooks array.
type HookEntry struct {
	Hooks   []Hook `json:"hooks"`
	Matcher string `json:"matcher"`
}

// Settings represents the structure of a Claude settings file (hooks section).
type Settings struct {
	Hooks map[string][]HookEntry `json:"hooks,omitempty"`
}
