package session

import (
	"encoding/json"
	"reflect"
	"strings"

	ss "github.com/sageox/ox/pkg/sessionsummary"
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

// oxWrittenKeys hold what ox writes about a recording, never what was said:
// a header's metadata, an import header's _meta, a footer's native session
// sightings and trace capture. Every key under them, at any depth, is shape:
// a rule for "id" must not rename a native session's id, which its reader
// binds by name. Their values are redacted like any other.
var oxWrittenKeys = map[string]bool{"metadata": true, "_meta": true, "native_sessions": true, "trace_capture": true}

// shapeScope reports whether a JSON object key belongs to the document's schema
// (kept as-is) or user content (redacted like a value).
type shapeScope interface {
	child(key string) shapeScope
	inList() shapeScope
	keeps(key string) bool
}

// keyScope says whose keys an object holds: the line's (shape, kept) or the
// conversation's (what was said, redacted like a value).
type keyScope int

const (
	scopeContent keyScope = iota // tool input, content blocks, anything nested deeper
	scopeWrapper                 // one level inside a wrapped entry's data
	scopeLine                    // the line itself
	scopeOx                      // anywhere under an ox-written field
)

// child is the scope of the value under key in an object of scope s.
func (s keyScope) child(key string) shapeScope {
	switch {
	case s == scopeOx, s == scopeLine && oxWrittenKeys[key]:
		return scopeOx
	case s == scopeLine && key == "data":
		return scopeWrapper
	}
	return scopeContent
}

// inList is the scope of an item in a list of scope s.
func (s keyScope) inList() shapeScope {
	if s == scopeOx {
		return scopeOx
	}
	return scopeContent
}

func (s keyScope) keeps(key string) bool {
	return s == scopeOx || s != scopeContent && lineSchemaKeys[key]
}

// schemaNode describes the known JSON field names of a Go struct tree (such as
// SummarizeResponse and its nested structs). Keys present in fields are schema
// shape and are never renamed by redaction rules; values and unknown/map keys
// are redacted normally.
type schemaNode struct {
	fields map[string]*schemaNode
	elem   *schemaNode
}

var summarySchemaScope shapeScope = buildSchemaNode(reflect.TypeOf(ss.SummarizeResponse{}))

func buildSchemaNode(t reflect.Type) *schemaNode {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if elem := buildSchemaNode(t.Elem()); elem != nil {
			return &schemaNode{elem: elem}
		}
		return nil
	case reflect.Struct:
		fields := make(map[string]*schemaNode)
		for _, field := range reflect.VisibleFields(t) {
			if field.Anonymous {
				continue
			}
			if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "" && name != "-" {
				fields[name] = buildSchemaNode(field.Type)
			}
		}
		if len(fields) == 0 {
			return nil
		}
		return &schemaNode{fields: fields}
	default:
		return nil
	}
}

func (n *schemaNode) child(key string) shapeScope {
	if n == nil || n.fields == nil {
		return (*schemaNode)(nil)
	}
	return n.fields[key]
}

func (n *schemaNode) inList() shapeScope {
	if n == nil {
		return (*schemaNode)(nil)
	}
	return n.elem
}

func (n *schemaNode) keeps(key string) bool {
	if n == nil || n.fields == nil {
		return false
	}
	_, ok := n.fields[key]
	return ok
}

// shapeKeySpans returns where each of the line's own schema keys lies in
// encoded, as json.Marshal writes a line (no whitespace, the same escaping for
// a key on its own). Text inside a string value (embedded JSON in tool_input)
// is a value, not a key.
func shapeKeySpans(encoded string) [][2]int {
	return shapeKeySpansWithScope(encoded, scopeLine)
}

func shapeKeySpansWithScope(encoded string, root shapeScope) [][2]int {
	dec := json.NewDecoder(strings.NewReader(encoded))
	dec.UseNumber() // a number past float64 must not end the walk early
	type container struct {
		object, wantKey bool
		scope           shapeScope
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
				scope := root
				if n := len(stack); n > 0 && stack[n-1].object {
					scope = stack[n-1].scope.child(stack[n-1].key)
				} else if n > 0 {
					scope = stack[n-1].scope.inList()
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
