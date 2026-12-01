package session

import (
	"encoding/json"
	"reflect"
	"strings"
)

// lineSchemaKeys are the field names that give a raw.jsonl line its shape:
// every field the writers marshal (SessionEntry, StoreMeta) plus the envelope
// fields the published line schema (schema/v1/raw-jsonl.schema.json) adds for
// titles, wrapped entries, headers, footers and imports. A redaction rule
// names words to hide in what was said, and must never rename these. A test
// holds this set to the published schema, so a new field fails CI rather
// than becoming redactable.
var lineSchemaKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, v := range []any{SessionEntry{}, StoreMeta{}} {
		for _, field := range reflect.VisibleFields(reflect.TypeOf(v)) {
			if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "" && name != "-" {
				keys[name] = true
			}
		}
	}
	for _, name := range []string{
		"timestamp", "seq", "eid", "role", "title", "source", "tool", "data",
		"metadata", "_meta", "closed_at", "entry_count", "schema_version", "started_at", "ox_username",
	} {
		keys[name] = true
	}
	return keys
}()

// lineWrapperKeys hold a nested object whose own keys are line schema too: a
// wrapped entry's data, a header's metadata, an import header's _meta.
var lineWrapperKeys = map[string]bool{"data": true, "metadata": true, "_meta": true}

// keyScope says whose keys an object holds: the line's (shape, kept) or the
// conversation's (what was said, redacted like a value).
type keyScope int

const (
	scopeContent keyScope = iota // tool input, content blocks, anything nested deeper
	scopeWrapper                 // one level inside data, metadata or _meta
	scopeLine                    // the line itself
)

func (s keyScope) child(key string) keyScope {
	if s == scopeLine && lineWrapperKeys[key] {
		return scopeWrapper
	}
	return scopeContent
}

func (s keyScope) keeps(key string) bool {
	return s != scopeContent && lineSchemaKeys[key]
}

// shapeKeySpans returns where each of the line's own schema keys lies in
// encoded, as json.Marshal writes a line (no whitespace, the same escaping for
// a key on its own). Text inside a string value (embedded JSON in tool_input)
// is a value, not a key.
func shapeKeySpans(encoded string) [][2]int {
	dec := json.NewDecoder(strings.NewReader(encoded))
	type container struct {
		object, wantKey bool
		scope           keyScope
		key             string // the last key read, which names the next value
	}
	var stack []container
	var spans [][2]int
	for {
		tok, err := dec.Token()
		if err != nil {
			return spans
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				scope := scopeLine
				if n := len(stack); n > 0 {
					scope = stack[n-1].scope.child(stack[n-1].key)
					if !stack[n-1].object {
						scope = scopeContent
					}
				}
				stack = append(stack, container{object: delim == '{', wantKey: delim == '{', scope: scope})
				continue
			}
			stack = stack[:len(stack)-1] // a closed container is a value of its parent
		} else if key, ok := tok.(string); ok && len(stack) > 0 && stack[len(stack)-1].wantKey {
			top := &stack[len(stack)-1]
			top.key, top.wantKey = key, false
			if top.scope.keeps(key) {
				quoted, _ := json.Marshal(key)
				end := int(dec.InputOffset())
				spans = append(spans, [2]int{end - len(quoted), end})
			}
			continue
		}
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].wantKey = true
		}
	}
}
