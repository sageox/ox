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
	var hook Hook
	// encoding/json matches a struct's keys without regard to case, and Hook
	// was read that way before it kept other fields, so "Command" still counts
	for key, raw := range fields {
		var into *string
		switch {
		case strings.EqualFold(key, "command"):
			into = &hook.Command
		case strings.EqualFold(key, "type"):
			into = &hook.Type
		default:
			continue
		}
		if err := json.Unmarshal(raw, into); err != nil {
			return fmt.Errorf("hook %s: %w", key, err)
		}
		delete(fields, key)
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
