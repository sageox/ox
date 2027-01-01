// Package secretguard is the mandatory, dependency-light publication guard.
package secretguard

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// Gitleaks rules intentionally always follow the latest upstream automatically.
// This complete catalog is only the offline fallback; publication refreshes it,
// never a manually selected or hand-ported subset of upstream detectors.
//
//go:embed gitleaks.toml
var bundledCatalog []byte

// RuleSet is immutable after construction and safe for concurrent scans.
// All upstream regex/path rules load with the filters that define each
// detector: entropy, keywords, and the allowlists shipped inside the rule.
// Keywords gate a rule only when its expression proves no literal; a rule
// allowlist's path condition never holds, because captured content has no
// repository location. The catalog-wide allowlist is a repository-scanning
// policy, not a suppressor for captured tool output. Explicit sensitive
// environment context is always redacted, independent of entropy, unless the
// value is a syntactic placeholder.
type RuleSet struct {
	rules      []rule
	hash       string
	noBuiltins bool // a Delta: its base already ran the built-ins
}
type rule struct {
	id               string
	expression, path *regexp.Regexp
	keywords         []string // literals the expression provably contains
	gate             []string // upstream keywords, required when keywords is empty
	allowlists       []ruleAllowlist
	group            int
	entropy          float64
	fingerprint      string // every configured field; equal rules scan alike
}

// ruleAllowlist is the content side of an upstream [[rules.allowlists]] entry.
type ruleAllowlist struct {
	target    string // "secret", "match" or "line"
	all       bool   // condition AND
	located   bool   // has a path condition, which captured content never meets
	regexes   []*regexp.Regexp
	stopwords []string
}
type config struct {
	Title      string       `toml:"title"`
	MinVersion string       `toml:"minVersion"`
	Allowlist  allowlist    `toml:"allowlist"`
	Allowlists []allowlist  `toml:"allowlists"`
	Rules      []ruleConfig `toml:"rules"`
}
type allowlist struct {
	Description string   `toml:"description"`
	Condition   string   `toml:"condition"`
	Paths       []string `toml:"paths"`
	RegexTarget string   `toml:"regexTarget"`
	Regexes     []string `toml:"regexes"`
	Stopwords   []string `toml:"stopwords"`
}
type ruleConfig struct {
	ID          string      `toml:"id"`
	Description string      `toml:"description"`
	Regex       string      `toml:"regex"`
	Path        string      `toml:"path"`
	Entropy     float64     `toml:"entropy"`
	SecretGroup int         `toml:"secretGroup"`
	Keywords    []string    `toml:"keywords"`
	Allowlists  []allowlist `toml:"allowlists"`
}

// NewRules rejects unknown configuration features instead of silently dropping
// future upstream protections. Errors never include config or matched values.
func NewRules(data []byte) (*RuleSet, error) {
	var c config
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil {
		return nil, errors.New("secret guard: unsupported or malformed rule catalog")
	}
	if len(c.Rules) == 0 {
		return nil, errors.New("secret guard: empty rule catalog")
	}
	seen := map[string]bool{}
	s := &RuleSet{}
	for _, cfg := range c.Rules {
		if cfg.ID == "" || seen[cfg.ID] || cfg.Regex == "" && cfg.Path == "" {
			return nil, errors.New("secret guard: invalid rule catalog")
		}
		seen[cfg.ID] = true
		r := rule{id: cfg.ID, group: cfg.SecretGroup, entropy: cfg.Entropy}
		if raw, err := json.Marshal(cfg); err == nil {
			sum := sha256.Sum256(raw)
			r.fingerprint = hex.EncodeToString(sum[:])
		}
		var err error
		if cfg.Regex != "" {
			r.expression, err = regexp.Compile(cfg.Regex)
			if err != nil || r.group < 0 || r.group > r.expression.NumSubexp() {
				return nil, errors.New("secret guard: unsupported rule expression")
			}
		}
		if cfg.Path != "" {
			r.path, err = regexp.Compile(cfg.Path)
			if err != nil {
				return nil, errors.New("secret guard: unsupported rule path")
			}
		}
		var hints []string
		for _, k := range cfg.Keywords {
			if k != "" {
				hints = append(hints, strings.ToLower(k))
			}
		}
		if r.expression != nil {
			parsed, err := syntax.Parse(cfg.Regex, syntax.Perl)
			if err != nil {
				return nil, errors.New("secret guard: unsupported rule syntax")
			}
			// Derive mandatory literals from the expression itself. The upstream
			// keywords are only hints and sometimes absent from valid credential text.
			// This keeps large tool results cheap without introducing token omissions.
			r.keywords = requiredKeywords(parsed)
			// Without a provable literal the expression alone matches ordinary
			// text: Sourcegraph's bare alternative is any 40-hex commit SHA. Its
			// keywords are then the detector's precision gate, as upstream applies them.
			if len(r.keywords) == 0 {
				r.gate = hints
			}
		}
		for _, a := range cfg.Allowlists {
			compiled, err := newRuleAllowlist(a)
			if err != nil {
				return nil, err
			}
			r.allowlists = append(r.allowlists, compiled)
		}

		s.rules = append(s.rules, r)
	}
	h := sha256.Sum256(data)
	s.hash = hex.EncodeToString(h[:])
	return s, nil
}

// newRuleAllowlist mirrors upstream allowlist validation; unknown targets or
// conditions are refused rather than guessed.
func newRuleAllowlist(cfg allowlist) (ruleAllowlist, error) {
	unsupported := errors.New("secret guard: unsupported rule allowlist")
	a := ruleAllowlist{target: cfg.RegexTarget, located: len(cfg.Paths) > 0}
	switch a.target {
	case "":
		a.target = "secret"
	case "secret", "match", "line":
	default:
		return a, unsupported
	}
	switch strings.ToUpper(cfg.Condition) {
	case "", "OR", "||":
	case "AND", "&&":
		a.all = true
	default:
		return a, unsupported
	}
	if len(cfg.Paths) == 0 && len(cfg.Regexes) == 0 && len(cfg.Stopwords) == 0 {
		return a, unsupported
	}
	for _, p := range cfg.Paths {
		if _, err := regexp.Compile(p); err != nil {
			return a, unsupported
		}
	}
	for _, expression := range cfg.Regexes {
		re, err := regexp.Compile(expression)
		if err != nil {
			return a, unsupported
		}
		a.regexes = append(a.regexes, re)
	}
	// Upstream matches stopwords case-insensitively against the secret.
	for _, w := range cfg.Stopwords {
		if w != "" {
			a.stopwords = append(a.stopwords, strings.ToLower(w))
		}
	}
	return a, nil
}

// allows reports whether upstream would drop the finding. Regexes test the
// configured target and stopwords the secret; a path condition never holds.
func (a ruleAllowlist) allows(secret, match, line string) bool {
	target := secret
	switch a.target {
	case "match":
		target = match
	case "line":
		target = line
	}
	regex := false
	for _, re := range a.regexes {
		if target != "" && re.MatchString(target) {
			regex = true
			break
		}
	}
	stopword := false
	lower := strings.ToLower(secret)
	for _, w := range a.stopwords {
		if strings.Contains(lower, w) {
			stopword = true
			break
		}
	}
	if a.all {
		return !a.located && len(a.regexes)+len(a.stopwords) > 0 &&
			(len(a.regexes) == 0 || regex) && (len(a.stopwords) == 0 || stopword)
	}
	return regex || stopword
}

// bundled compiles the catalog on first use. That takes about 13 ms, which every
// ox command, hook and adapter paid at startup when this was a plain variable,
// and most of them scan nothing. A catalog that does not compile panics on
// every call, so no caller can go on without the rules.
var bundled = sync.OnceValue(mustBundled)

func mustBundled() *RuleSet {
	s, err := NewRules(bundledCatalog)
	if err != nil {
		panic(err)
	}
	return s
}

// CatalogHash identifies every upstream catalog byte, including future additions.
func CatalogHash() string { return bundled().hash }

// CatalogHash returns the immutable catalog fingerprint.
func (s *RuleSet) CatalogHash() string { return s.hash }

// RuleCount reports all upstream rules, including path-only rules.
func (s *RuleSet) RuleCount() int { return len(s.rules) }

// RedactText applies the complete bundled guard.
func RedactText(text string) (string, []string) { return bundled().RedactText(text) }

// PublicationScanLimit is the largest plain-Git blob the immutable publication
// scan accepts. Artifact writers must refuse larger blobs before committing them.
const PublicationScanLimit = 8 << 20

// ValidateContent rejects detected secrets without returning their values.
// Gzip content is checked both as stored and after bounded decompression.
func ValidateContent(name string, data []byte) error { return bundled().ValidateContent(name, data) }
func (s *RuleSet) ValidateContent(name string, data []byte) error {
	return s.validateContent(name, data, false)
}

// ValidateTraceContent scans a trusted, materialized OTLP trace artifact. Only
// this entry point interprets KeyValue labels as schema rather than credentials.
// A filename or gzip header alone must never select this interpretation.
func ValidateTraceContent(name string, data []byte) error {
	return bundled().ValidateTraceContent(name, data)
}
func (s *RuleSet) ValidateTraceContent(name string, data []byte) error {
	return s.validateContent(name, data, true)
}

func (s *RuleSet) validateContent(name string, data []byte, traceArtifact bool) error {
	// An empty Delta: every rule was already checked by its base.
	if s != nil && s.noBuiltins && len(s.rules) == 0 {
		return nil
	}
	if s == nil || len(s.rules) == 0 {
		return errors.New("secret guard: missing rule catalog")
	}
	for _, r := range s.rules {
		if r.expression == nil && r.path.MatchString(name) {
			return &RefusedError{msg: "secret guard: sensitive file content refused"}
		}
	}
	scan := func(data []byte) []string {
		text := string(data)
		if traceArtifact {
			text = traceTextForScan(text)
		}
		_, found := s.RedactText(text)
		return found
	}
	found := scan(data)
	decoded, err := decodeGzipForScan(data)
	if err != nil {
		return err
	}
	if decoded != nil {
		found = append(found, scan(decoded)...)
	}
	if len(found) > 0 {
		return &RefusedError{msg: fmt.Sprintf("secret guard: content contains credentials (%d detectors)", len(found))}
	}
	return nil
}

// Project OTLP KeyValue objects into ordinary JSON for the existing scanners.
// This is a scan-only copy: uploaded bytes, token rules and generic JSON string
// contents are unchanged. Invalid JSON and duplicate keys keep generic handling.
func traceTextForScan(text string) string {
	d := json.NewDecoder(strings.NewReader(text))
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	for {
		var raw json.RawMessage
		err := d.Decode(&raw)
		if err == io.EOF {
			return out.String()
		}
		if err != nil || duplicateKeys(string(raw)) {
			return text
		}
		valueDecoder := json.NewDecoder(bytes.NewReader(raw))
		valueDecoder.UseNumber()
		var value any
		if valueDecoder.Decode(&value) != nil || encoder.Encode(traceRecordForScan(value)) != nil {
			return text
		}
	}
}

var traceNameSeparators = strings.NewReplacer(".", "_", "-", "_")

// traceRecordForScan projects OTLP KeyValue objects only at canonical OTLP
// trace/log schema positions (resourceSpans / resourceLogs). Any object outside
// those schema paths is returned untouched so generic JSON credential rules
// still apply.
func traceRecordForScan(value any) any {
	top, ok := value.(map[string]any)
	if !ok || len(top) == 0 {
		return value
	}
	for k := range top {
		if k != "resourceSpans" && k != "resourceLogs" {
			return value
		}
	}
	out := maps.Clone(top)
	if rs, ok := out["resourceSpans"].([]any); ok {
		out["resourceSpans"] = traceMapSlice(rs, traceResourceSpanForScan)
	}
	if rl, ok := out["resourceLogs"].([]any); ok {
		out["resourceLogs"] = traceMapSlice(rl, traceResourceLogForScan)
	}
	return out
}

func traceMapSlice(items []any, fn func(map[string]any) map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		if m, ok := item.(map[string]any); ok {
			out[i] = fn(m)
		} else {
			out[i] = item
		}
	}
	return out
}

func traceResourceSpanForScan(rs map[string]any) map[string]any {
	out := maps.Clone(rs)
	if res, ok := out["resource"].(map[string]any); ok {
		out["resource"] = traceAttrsContainer(res)
	}
	if ss, ok := out["scopeSpans"].([]any); ok {
		out["scopeSpans"] = traceMapSlice(ss, traceScopeSpanForScan)
	}
	return out
}

func traceScopeSpanForScan(ss map[string]any) map[string]any {
	out := maps.Clone(ss)
	if scope, ok := out["scope"].(map[string]any); ok {
		out["scope"] = traceAttrsContainer(scope)
	}
	if spans, ok := out["spans"].([]any); ok {
		out["spans"] = traceMapSlice(spans, traceSpanForScan)
	}
	return out
}

func traceSpanForScan(span map[string]any) map[string]any {
	out := traceAttrsContainer(span)
	if events, ok := out["events"].([]any); ok {
		out["events"] = traceMapSlice(events, traceAttrsContainer)
	}
	if links, ok := out["links"].([]any); ok {
		out["links"] = traceMapSlice(links, traceAttrsContainer)
	}
	return out
}

func traceResourceLogForScan(rl map[string]any) map[string]any {
	out := maps.Clone(rl)
	if res, ok := out["resource"].(map[string]any); ok {
		out["resource"] = traceAttrsContainer(res)
	}
	if sl, ok := out["scopeLogs"].([]any); ok {
		out["scopeLogs"] = traceMapSlice(sl, traceScopeLogForScan)
	}
	return out
}

func traceScopeLogForScan(sl map[string]any) map[string]any {
	out := maps.Clone(sl)
	if scope, ok := out["scope"].(map[string]any); ok {
		out["scope"] = traceAttrsContainer(scope)
	}
	if records, ok := out["logRecords"].([]any); ok {
		out["logRecords"] = traceMapSlice(records, traceLogRecordForScan)
	}
	return out
}

func traceLogRecordForScan(rec map[string]any) map[string]any {
	out := traceAttrsContainer(rec)
	if body, ok := out["body"].(map[string]any); ok {
		out["body"] = traceAnyValueForScan(body, "", 0)
	}
	return out
}

func traceAttrsContainer(m map[string]any) map[string]any {
	out := maps.Clone(m)
	if attrs, ok := out["attributes"].([]any); ok {
		out["attributes"] = traceKeyValuesForScan(attrs, "", 0)
	}
	return out
}

func traceKeyValuesForScan(items []any, context string, depth int) []any {
	if depth > 64 {
		// Leave deeper content to the existing fail-closed nesting limit.
		return items
	}
	sensitiveCtx := sensitiveName(context)
	out := make([]any, len(items))
	for i, item := range items {
		x, ok := item.(map[string]any)
		if !ok || len(x) != 2 {
			if sensitiveCtx {
				out[i] = tagStringsUnderContext(item, context, depth+1)
			} else {
				out[i] = item
			}
			continue
		}
		key, hasKey := x["key"].(string)
		typed, hasValue := x["value"].(map[string]any)
		if !hasKey || !hasValue || !isOTLPAnyValue(typed) {
			if sensitiveCtx {
				out[i] = tagStringsUnderContext(item, context, depth+1)
			} else {
				out[i] = item
			}
			continue
		}
		name := traceNameSeparators.Replace(key)
		if sensitiveCtx {
			name = context // sensitive outer arrays/maps stay sensitive
		}
		// Scan the label itself for tokens, and typed strings under
		// the real attribute name, not the schema field "key".
		out[i] = []any{key, traceAnyValueForScan(typed, name, depth+1)}
	}
	return out
}

func tagStringsUnderContext(v any, context string, depth int) any {
	if depth > 64 {
		return v
	}
	switch x := v.(type) {
	case string:
		return map[string]any{context: x}
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = tagStringsUnderContext(elem, context, depth+1)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = tagStringsUnderContext(val, context, depth+1)
		}
		return out
	default:
		return v
	}
}

func isOTLPAnyValue(v map[string]any) bool {
	if len(v) == 0 {
		return true
	}
	if len(v) != 1 {
		return false
	}
	for kind := range v {
		switch kind {
		case "stringValue", "boolValue", "intValue", "doubleValue", "bytesValue", "arrayValue", "kvlistValue":
			return true
		}
	}
	return false
}

func traceAnyValueForScan(typed map[string]any, context string, depth int) any {
	if depth > 64 {
		return typed
	}
	sensitiveCtx := sensitiveName(context)
	if !isOTLPAnyValue(typed) {
		if sensitiveCtx {
			return tagStringsUnderContext(typed, context, depth+1)
		}
		return typed
	}
	if len(typed) == 0 {
		return typed
	}
	out := make(map[string]any, 1)
	for kind, child := range typed {
		switch kind {
		case "stringValue", "boolValue", "intValue", "doubleValue", "bytesValue":
			outKey := kind
			if context != "" {
				outKey = context
			}
			out[outKey] = child
		case "arrayValue":
			if arr, ok := child.(map[string]any); ok {
				arrOut := make(map[string]any, len(arr))
				for k, v := range arr {
					if k == "values" {
						if vals, ok := v.([]any); ok {
							proj := make([]any, len(vals))
							for i, elem := range vals {
								if m, ok := elem.(map[string]any); ok {
									proj[i] = traceAnyValueForScan(m, context, depth+1)
								} else if sensitiveCtx {
									proj[i] = tagStringsUnderContext(elem, context, depth+1)
								} else {
									proj[i] = elem
								}
							}
							arrOut[k] = proj
							continue
						}
					}
					if sensitiveCtx {
						arrOut[k] = tagStringsUnderContext(v, context, depth+1)
					} else {
						arrOut[k] = v
					}
				}
				out[kind] = arrOut
				continue
			}
			if sensitiveCtx {
				out[kind] = tagStringsUnderContext(child, context, depth+1)
			} else {
				out[kind] = child
			}
		case "kvlistValue":
			if kv, ok := child.(map[string]any); ok {
				kvOut := make(map[string]any, len(kv))
				for k, v := range kv {
					if k == "values" {
						if vals, ok := v.([]any); ok {
							kvOut[k] = traceKeyValuesForScan(vals, context, depth+1)
							continue
						}
					}
					if sensitiveCtx {
						kvOut[k] = tagStringsUnderContext(v, context, depth+1)
					} else {
						kvOut[k] = v
					}
				}
				out[kind] = kvOut
				continue
			}
			if sensitiveCtx {
				out[kind] = tagStringsUnderContext(child, context, depth+1)
			} else {
				out[kind] = child
			}
		}
	}
	return out
}

// Bound the total decoded content, including concatenated gzip members. Never
// treat a truncated scan as clean, even when the compressed input is small.
const maxDecodedScanBytes = 64 << 20

func decodeGzipForScan(data []byte) ([]byte, error) {
	// UploadBlob has no filename, and extensions are not a content boundary.
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return nil, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, &RefusedError{msg: "secret guard: invalid gzip content refused"}
	}
	defer reader.Close()
	decoded, err := io.ReadAll(io.LimitReader(reader, maxDecodedScanBytes+1))
	if len(decoded) > maxDecodedScanBytes {
		return nil, &RefusedError{msg: "secret guard: decoded gzip content exceeds scan limit"}
	}
	if err != nil {
		return nil, &RefusedError{msg: "secret guard: invalid gzip content refused"}
	}
	return decoded, nil
}

// RefusedError reports content the guard refused: sensitive files, detected
// credentials, or gzip content that cannot be fully scanned. Unlike a missing or
// invalid rule catalog, the same bytes under the same rules are refused every time.
type RefusedError struct{ msg string }

func (e *RefusedError) Error() string { return e.msg }

// These private product prefixes are additive to every upstream catalog;
// Gitleaks cannot discover SageOx-issued formats from its public rule set.
var sageoxToken = regexp.MustCompile(`\box[a-z]_[A-Za-z0-9_\-]{8,}`)
var sageoxAPIKey = regexp.MustCompile(`\bmk_[A-Za-z0-9]{20,}`)

// Share sensitive words between classification and matching, including bare names.
const sensitiveEnvWord = `(?:key|token|secret|password|passwd|credentials?)`

var envName = regexp.MustCompile(`(?i)(?:^|_)` + sensitiveEnvWord + `(?:_|$)`)

// Capture whole hyphenated fields for classification, and never let separator
// whitespace consume the next line's credential label.
var directEnv = regexp.MustCompile(`(?i)\b((?:[A-Z][A-Z0-9_-]*)?` + sensitiveEnvWord + `[A-Z0-9_-]*)[ \t]*[:=][ \t]*('[^']*'|"[^"]*"|[^\s,;]+)`)
var helmEnv = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*extraEnv\[[0-9]+\])\.(name|value)=('[^']*'|"[^"]*"|[^\s,]+)`)

const replacement = "[REDACTED_SECRET]"

// builtins run in this order, before the catalog: contextual environment values
// are captured before any standalone-token masking can erase a credential-shaped
// environment name. Each is screened like a catalog rule, by literals its own
// expression proves; unscreened, each would run its NFA across every byte of a
// multi-MB string (sageox/ox#1457).
var builtins = []struct {
	keywords []string
	redact   func(text string, found, values map[string]bool) string
}{
	{expressionKeywords(helmEnv), redactHelmEnv},
	{expressionKeywords(directEnv), redactDirectEnv},
	{expressionKeywords(sageoxToken), tokenRedactor(sageoxToken, "sageox-bearer-token")},
	{expressionKeywords(sageoxAPIKey), tokenRedactor(sageoxAPIKey, "sageox-api-key")},
	{expressionKeywords(databaseURL), redactDatabaseURL},
}

// expressionKeywords is nil, meaning unscreened, when no literal is provable.
func expressionKeywords(expression *regexp.Regexp) []string {
	parsed, err := syntax.Parse(expression.String(), syntax.Perl)
	if err != nil {
		return nil
	}
	return requiredKeywords(parsed)
}

var redactionMarker = regexp.MustCompile(`^\[REDACTED(?:_[A-Z0-9_-]+)?\]$`)

func masked(v string) bool { return v == "" || redactionMarker.MatchString(strings.Trim(v, "\"'")) }

// envPlaceholder matches values that name where a credential goes and hold
// none: a words-only <slot>, or a ${NAME} / $NAME reference (unbraced only in
// the single-case shape upstream's own allowlist uses, so "$Passw0rd" stays a
// literal). Natural-language values such as "your-api-key" are not syntax and
// stay sensitive: a letters-only password is what this detector exists for.
var envPlaceholder = regexp.MustCompile(`^(?:<[A-Za-z]+(?:[ _.-][A-Za-z]+)*>|\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$(?:[A-Z_]+|[a-z_]+))$`)

// unassigned reports a sensitive environment value that carries no credential.
func unassigned(v string) bool {
	return masked(v) || envPlaceholder.MatchString(strings.Trim(v, "\"'"))
}

// markedInText reports a redaction marker as the value of a NAME=value found
// in text. An unquoted value there runs to the next space, so a summary's
// "| `API_KEY=[REDACTED_SECRET]` |" or "(API_KEY=[REDACTED_SECRET])." hands
// over the marker with a backtick, bold asterisks, a closing parenthesis or a
// full stop glued to it. Those are trimmed from the ends of the value, and
// what is left must be a marker: a marker is what already replaced the
// credential, while a placeholder such as ${NAME} can carry any identifier, so
// in a raw env dump the punctuation after it can be part of the password. A
// placeholder, a decoded JSON field and a catalog match are checked whole, and
// a value made of nothing but that punctuation is a literal.
func markedInText(v string) bool {
	t := strings.TrimRight(strings.TrimLeft(v, "`*"), "`*).")
	return t != "" && masked(t)
}

// proseOpeners maps each mark prose wraps around a name it only mentions to
// the mark that opens it: parentheses, brackets, braces, a code span, emphasis.
var proseOpeners = map[byte]byte{')': '(', ']': '[', '}': '{', '`': '`', '*': '*'}

// proseLookback bounds how far before a name closesProse looks for openers,
// so one long line of assignments costs linear time, not quadratic.
const proseLookback = 256

// closesProse reports an unquoted value that is nothing but marks closing,
// innermost first, what the same line left open before the name, then at most
// a full stop: "(?room_token=)" and "`api_token=`." assign nothing, and their
// ")" and backtick belong to the sentence. A mark that closes nothing, or
// closes out of order ("([ token=)]"), stays part of the value, as
// markedInText's literals do ("POSTGRES_PASSWORD=)", a lone full stop), and
// any other character makes the whole value a credential.
func closesProse(text string, nameStart int, value string) bool {
	core := strings.TrimRight(value, ".")
	if core == "" {
		return false
	}
	for i := range len(core) {
		if _, ok := proseOpeners[core[i]]; !ok {
			return false
		}
	}
	before := text[max(0, nameStart-proseLookback):nameStart]
	before = before[strings.LastIndexByte(before, '\n')+1:]
	open, ok := unclosedProseMarks(before)
	if !ok {
		return false
	}
	for _, closer := range proseMarks(core) {
		n := len(open)
		if n == 0 || open[n-1] != proseOpenerOf(closer) {
			return false
		}
		open = open[:n-1]
	}
	return true
}

// proseMarks splits s into marks: one bracket, or a whole run of one code-span
// or emphasis character, so "**" opens and closes as one mark.
func proseMarks(s string) []string {
	var marks []string
	for i := 0; i < len(s); {
		j := i + 1
		if s[i] == '`' || s[i] == '*' {
			for j < len(s) && s[j] == s[i] {
				j++
			}
		}
		marks = append(marks, s[i:j])
		i = j
	}
	return marks
}

func proseOpenerOf(closer string) string {
	if len(closer) == 1 {
		return string(proseOpeners[closer[0]])
	}
	return closer // a run of backticks or asterisks closes the same run
}

// unclosedProseMarks returns the marks line leaves open, innermost last. A
// closing bracket that matches nothing open makes the line's marks unreadable
// as prose, so ok is false. Inside a code span every mark but the run that
// closes it is literal, as Markdown reads it: "`)`" closes nothing. Outside
// one, a backslash makes the next character literal: "\\`" opens no span.
func unclosedProseMarks(line string) (open []string, ok bool) {
	escaped := false
	for _, mark := range proseMarks(line) {
		n := len(open)
		if n > 0 && open[n-1][0] == '`' {
			if mark == open[n-1] {
				open = open[:n-1]
			}
			continue
		}
		if escaped {
			escaped = false
			if mark = mark[1:]; mark == "" {
				continue
			}
		} else if mark == "\\" {
			escaped = true
			continue
		}
		switch mark[0] {
		case '(', '[', '{':
			open = append(open, mark)
		case ')', ']', '}':
			if n == 0 || open[n-1] != proseOpenerOf(mark) {
				return nil, false
			}
			open = open[:n-1]
		case '`', '*':
			if n > 0 && open[n-1] == mark {
				open = open[:n-1]
			} else {
				open = append(open, mark)
			}
		}
	}
	return open, true
}

func sensitiveName(n string) bool {
	return envName.MatchString(n)
}

// OAuth's descriptor fields carry "token" in their names and sit beside its
// credentials in every token response, server metadata document and client
// registration (RFC 6749 section 5.1, RFC 8414 section 2, RFC 7591 section 2).
// Only the values those registries define pass under them: a registered token
// type or client authentication method, or an endpoint with no userinfo, query
// or fragment whose decoded path is plain. Any other value is still refused.
var oauthDescriptor = regexp.MustCompile(`(?i)(?:^|_)token_(type|endpoint|endpoint_auth_method)$`)

var oauthRegistered = map[string]map[string]bool{
	"type": {"bearer": true, "dpop": true, "mac": true, "n_a": true},
	"endpoint_auth_method": {
		"none": true, "client_secret_basic": true, "client_secret_post": true, "client_secret_jwt": true,
		"private_key_jwt": true, "tls_client_auth": true, "self_signed_tls_client_auth": true,
	},
}

var endpointPath = regexp.MustCompile(`^(?:/[A-Za-z0-9._~-]*)*$`)

// Microsoft Entra puts the public directory (tenant) ID in its token endpoint's
// path. Only that endpoint, on Microsoft's own sign-in hosts, passes with one.
var entraTenantPath = regexp.MustCompile(`^/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/oauth2(?:/v2\.0)?/token$`)

var entraHosts = map[string]bool{
	"login.microsoftonline.com": true, "login.microsoftonline.us": true,
	"login.partner.microsoftonline.cn": true, "login.chinacloudapi.cn": true,
}

func entraTenantEndpoint(u *url.URL) bool {
	return u.Scheme == "https" && entraHosts[strings.ToLower(u.Host)] && entraTenantPath.MatchString(strings.ToLower(u.Path))
}

// plainPath reports a path whose every segment reads as a word: a segment a
// generator could have written (16 or more characters mixing letters and
// digits, or past 32 characters) may be a credential no rule can screen.
func plainPath(path string) bool {
	if !endpointPath.MatchString(path) {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if len(segment) > 32 || len(segment) >= 16 && strings.ContainsAny(segment, "0123456789") && strings.IndexFunc(segment, unicode.IsLetter) >= 0 {
			return false
		}
	}
	return true
}

func oauthDescriptorValue(name, value string) bool {
	m := oauthDescriptor.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	v := strings.Trim(value, "\"'")
	kind := strings.ToLower(m[1])
	if kind != "endpoint" {
		return oauthRegistered[kind][strings.ToLower(v)]
	}
	// A recorder that masked the origin leaves its marker before the path.
	if i := strings.IndexByte(v, '/'); i > 0 && (masked(v[:i]) || envPlaceholder.MatchString(v[:i])) {
		return plainPath(v[i:])
	}
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && (plainPath(u.Path) || entraTenantEndpoint(u))
}
func (s *RuleSet) RedactText(text string) (string, []string) {
	if s == nil || len(s.rules) == 0 {
		return "[REDACTED_INVALID_SECRET_GUARD]", []string{"invalid-secret-guard"}
	}
	found := map[string]bool{}
	out := text
	key := s.cleanKey(text)
	if !cleanScans.has(key) {
		out = s.redact(text, found, 0, nil)
		if len(found) == 0 && out == text {
			cleanScans.add(key)
		}
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	return out, names
}
func (s *RuleSet) redact(text string, found map[string]bool, depth int, values map[string]bool) string {
	// JSON decoding is necessary before scanning strings: escaped quotes and
	// Unicode escapes are data, not credential boundaries. Nested JSON is common
	// in adapter tool results. Beyond this limit refuse the field, never skip it.
	if depth > 64 {
		rememberValue(values, text)
		found["nested-content-limit"] = true
		return replacement
	}
	var value any
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if d.Decode(&value) == nil {
		var extra any
		if d.Decode(&extra) == io.EOF {
			// A repeated key hides its earlier value from the decoded walk, and
			// parsers disagree on which one wins: refuse the field, never skip it.
			if duplicateKeys(text) {
				rememberValue(values, text)
				found["duplicate-json-key"] = true
				return replacement
			}
			before := len(found)
			changed := false
			value, changed = s.walk(value, found, depth+1, values)
			if changed || len(found) > before {
				b, err := json.Marshal(value)
				if err == nil {
					return string(b)
				}
				found["invalid-json"] = true
				return replacement
			}
			return text
		}
	}
	// JSONL must decode each line independently; otherwise a Unicode-escaped
	// value can evade scanning simply by appending a second session turn.
	if strings.Contains(text, "\n") {
		lines := strings.Split(text, "\n")
		changed := false
		for i, line := range lines {
			if jsonRecord(line) {
				out := s.redact(line, found, depth+1, values)
				changed = changed || out != line
				lines[i] = out
			}
		}

		if changed {
			text = strings.Join(lines, "\n")
		}
	}

	out := text
	// Markers already in the input came from an earlier scan; their words never
	// arm a detector. Once this scan inserts one, screens read the text as is.
	lower := unmarkedLower(out)
	for _, b := range builtins {
		if s.noBuiltins || !screened(lower, b.keywords) {
			continue
		}
		// A replacement inserts marker text, so later screens must see it.
		if next := b.redact(out, found, values); next != out {
			out, lower = next, canonicalLower(next)
		}
	}

	// Syntax-proven mandatory keywords screen regex work; upstream hints screen
	// only rules with no such proof. Airtable demonstrates why unverified hints
	// cannot suppress a rule that is anchored on its own literal.
	for _, r := range s.rules {
		if r.expression == nil || !screened(lower, r.keywords) || !screened(lower, r.gate) {
			continue
		}
		indexes := r.expression.FindAllStringSubmatchIndex(out, -1)
		for i := len(indexes) - 1; i >= 0; i-- {
			a, b := r.secretRange(out, indexes[i])
			if b <= a {
				continue
			}
			rememberValue(values, out[a:b])
			found[r.id] = true
			out = out[:a] + replacement + out[b:]
		}
	}
	return out
}

// secretRange applies the same catalog filters to plaintext and decoded JSON
// property matches. An empty range means the match is not a credential.
func (r rule) secretRange(text string, m []int) (int, int) {
	a, b := m[0], m[1]
	if r.group > 0 {
		a, b = m[2*r.group], m[2*r.group+1]
	} else {
		// Without an explicit secretGroup, use the first nonempty
		// capture, not necessarily group 1: alternate token forms
		// (e.g. Atlassian) can populate different groups. With no
		// participating capture, retain the whole match.
		for group := 2; group < len(m); group += 2 {
			if m[group] >= 0 && m[group+1] > m[group] {
				a, b = m[group], m[group+1]
				break
			}
		}
	}
	if a < 0 || b <= a || masked(text[a:b]) || r.entropy > 0 && shannonEntropy(text[a:b]) < r.entropy {
		return 0, 0
	}
	if r.excused(text, m[0], m[1], text[a:b]) {
		return 0, 0
	}
	return a, b
}

// arrayCredentialKey restricts the broad generic-api-key detector on array
// properties to credential/auth keys (plus the X-Access header), avoiding false
// positives on non-credential lists like apiGroups or NetworkInsightsAccessScopeIds.
var arrayCredentialKey = regexp.MustCompile(`(?i)(?:^x-access$|auth|key|token|secret|passw(?:or)?d|cred(?:ential)?s?)`)

// redactPropertyValue applies the enclosing property key to scalar string
// values, including elements of JSON arrays and JSON-encoded array strings.
// Embedded JSON objects keep their own property boundaries.
func (s *RuleSet) redactPropertyValue(key string, v any, found map[string]bool, depth int, values map[string]bool, inArray bool) (any, bool) {
	switch x := v.(type) {
	case string:
		trim := strings.TrimSpace(x)
		if strings.HasPrefix(trim, "[") && depth <= 64 {
			var arr []any
			d := json.NewDecoder(strings.NewReader(trim))
			d.UseNumber()
			if d.Decode(&arr) == nil {
				var extra any
				if d.Decode(&extra) == io.EOF {
					out, changed := s.redactPropertyValue(key, arr, found, depth+1, values, true)
					if !changed {
						return x, false
					}
					if b, err := json.Marshal(out); err == nil {
						return string(b), true
					}
					found["invalid-json"] = true
					return replacement, true
				}
			}
		}
		if s.sensitiveProperty(key, x, found, values, inArray) {
			return replacement, true
		}
		return x, false
	case []any:
		changed := false
		for i, elem := range x {
			out, c := s.redactPropertyValue(key, elem, found, depth+1, values, true)
			x[i] = out
			changed = changed || c
		}
		return x, changed
	}
	return v, false
}

// sensitiveProperty scans a decoded property and value together. This fragment
// is only detector input, never output: re-escaping it as JSON could hide a
// contextual match. The object walk replaces the value and marshals valid JSON.
func (s *RuleSet) sensitiveProperty(key, value string, found, values map[string]bool, inArray bool) bool {
	// Embedded objects and arrays were already walked with their own property
	// boundaries. Flattening them here lets unrelated fields supply context.
	if masked(value) || jsonContainer(value) {
		return false
	}
	prefix := `"` + key + `":"`
	text := prefix + value + `"`
	lower := unmarkedLower(text)
	for _, r := range s.rules {
		if r.expression == nil || !screened(lower, r.keywords) || !screened(lower, r.gate) {
			continue
		}
		if inArray && r.id == "generic-api-key" && !arrayCredentialKey.MatchString(key) {
			continue
		}
		for _, m := range r.expression.FindAllStringSubmatchIndex(text, -1) {
			a, b := r.secretRange(text, m)
			// A match in the key alone must not redact an unrelated value.
			if b <= len(prefix) || a >= len(prefix)+len(value) {
				continue
			}
			// JSONL records also keep their own boundaries, including the first
			// and last lines whose framing the synthetic property would change.
			start, end := max(0, a-len(prefix)), min(len(value), b-len(prefix))
			if jsonContainer(matchLines(value, start, end)) {
				continue
			}
			rememberValue(values, value)
			found[r.id] = true
			return true
		}
	}
	return false
}

// redactHelmEnv pairs by the complete indexed Helm path, never by adjacency or
// provider prefix; opaque service keys are just as sensitive as recognizable tokens.
func redactHelmEnv(text string, found, values map[string]bool) string {
	names := map[string]string{}
	for _, m := range helmEnv.FindAllStringSubmatch(text, -1) {
		if name := strings.Trim(m[3], "\"'"); strings.EqualFold(m[2], "name") && sensitiveName(name) {
			names[strings.ToLower(m[1])] = name
		}
	}
	return helmEnv.ReplaceAllStringFunc(text, func(m string) string {
		p := helmEnv.FindStringSubmatch(m)
		name, sensitive := names[strings.ToLower(p[1])]
		if strings.EqualFold(p[2], "value") && sensitive && !unassigned(p[3]) && !oauthDescriptorValue(name, p[3]) {
			rememberValue(values, strings.Trim(p[3], "\"'"))
			found["sensitive-env-value"] = true
			return p[1] + ".value=" + replacement
		}
		return m
	})
}

// jsDeclPrefix matches a JavaScript variable declaration immediately preceding
// an assignment on the same line (including inline inside <script> or a block).
var jsDeclPrefix = regexp.MustCompile(`(?:^|[;{}>])\s*(?:export\s+)?(?:const|let|var)\s+$`)

// benignJSKeyName is a strict allowlist of UI/storage state key names commonly
// declared in interactive HTML companions (e.g. const cache_key = "active-tab").
// Anything outside this allowlist — including arbitrary *_key names such as
// stripe_key or internal_key — remains fail-closed.
var benignJSKeyName = regexp.MustCompile(`(?i)^(?:cache|storage|local_storage|session_storage|sort|tab|active_tab|state|view|filter|theme|panel|pref)_key$`)

// benignJSKeyValue matches only short, lowercase word/kebab/snake identifiers
// (no digits, uppercase, or token punctuation), preventing credentials from
// passing even under an allowlisted UI key name.
var benignJSKeyValue = regexp.MustCompile(`^[a-z][a-z_-]{1,31}$`)

func isBenignJSDecl(text string, matchStart int, name, value string) bool {
	if !benignJSKeyName.MatchString(name) {
		return false
	}
	unquoted := strings.Trim(value, "\"'")
	if unquoted == value || !benignJSKeyValue.MatchString(unquoted) {
		return false
	}
	lineStart := strings.LastIndexByte(text[:matchStart], '\n') + 1
	return jsDeclPrefix.MatchString(text[lineStart:matchStart])
}

// quotedURLBefore matches, just before a name, the quote that opens a URL whose
// last query parameter that name is: `"/signup?recovery_token="`. The URL holds
// no space, quote or angle bracket, so the opener is this string's own.
var quotedURLBefore = regexp.MustCompile(`(?:^|[\s>])("|'|&quot;|&#34;|&#39;)[^\s"'<>]*[?&]$`)

// quotedURLEnd is what may follow the closing quote: the end of the line or a
// closing tag. Anything else ("?token="abc, "?token=" + "abc") can join a value
// to the URL, so it stays sensitive.
var quotedURLEnd = regexp.MustCompile(`^(?:[ \t\r]*(?:\n|$)|</)`)

// wrappedURLValue is the next text after that end, past whitespace, tags and
// quotes, when it is one long run alone on its line or in its element, or one an
// operator joins to the URL as a string. One that looksGenerated is a value.
var wrappedURLValue = regexp.MustCompile(`^(?:\s|<[^<>]*>)*(?:(?:\+|\.|\|\||\\)[\s(]*(?:["'\x60]|&quot;|&#34;|&#39;)([^\s"'<>&\x60]{8,})|(?:\s|<[^<>]*>|["'\x60]|&quot;|&#34;|&#39;)*([^\s"'<>&\x60]{8,})(?:["'\x60]|&quot;|&#34;|&#39;)?[ \t\r]*(?:\n|<|$))`)

// joinedURLString is the strings that operators join to the URL there, to the
// last closing quote. That is code, so they are a value whatever they hold.
var joinedURLString = regexp.MustCompile(`^(?:(?:\s|<[^<>]*>|\))*(?:\+|\.|\|\||\\)[\s(]*(?:` +
	`"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|` +
	`(?:&quot;|&#34;)(?:\\&(?:quot|#34);|[^&<\n]|&(?:amp|lt|gt|#39);)*(?:&quot;|&#34;)|` +
	`&#39;(?:\\&#39;|[^&<\n]|&(?:amp|lt|gt|quot|#34);)*&#39;))+`)

// harmlessAfterURL is the only text, past whitespace and tags, that shows the
// parameter is empty: nothing, a sentence (a list item may quote its first
// label, but not after "+", which joins strings), or one plain word, date or count alone. Code can join a value to the
// URL in more ways than can be listed, so anything else keeps the whole match.
var harmlessAfterURL = regexp.MustCompile(`^(?:\s|<[^<>]*>)*(?:$|` +
	`(?:(?:[-*+]|[0-9]+[.)]|[^\x00-\x7F]+)[ \t]+)?(?:` +
	`(?:[A-Za-z]+[,:]?|[0-9]+)[ \t]+(?:[A-Za-z][A-Za-z0-9_./-]+|a|I)(?:[\s,:;!?<]|$)|` +
	`(?:Given|When|Then|And|But)[ \t]+["'&])|` +
	`(?:[-*]|[0-9]+[.)])[ \t]+(?:["']|&quot;|&#34;|&#39;)[^\s"'<>&]+(?:["']|&quot;|&#34;|&#39;)[ \t]+(?:is|are|was|were|appears|opens|shows)\b|` +
	`(?:[A-Za-z0-9.,:/-]+|[^\x00-\x7F]+)[ \t\r]*(?:\n|<|$))`)

// assignmentAfterURL is another assignment there; when its name is sensitive it
// is masked on its own.
var assignmentAfterURL = regexp.MustCompile(`^(?:\s|<[^<>]*>)*([A-Za-z_][A-Za-z0-9_]*)=([^\s"'<>]*)`)

var mixedCaseInside = regexp.MustCompile(`[a-z][A-Z]`)

// looksGenerated reports a letter with a digit, or a capital inside a word: a
// token, not a word, a date or a count.
func looksGenerated(run string) bool {
	return mixedCaseInside.MatchString(run) ||
		strings.ContainsAny(run, "0123456789") && strings.ContainsAny(strings.ToLower(run), "abcdefghijklmnopqrstuvwxyz")
}

// wrappedURLLookahead bounds that search, so many such URLs cost linear time.
const wrappedURLLookahead = 4096

// quotedURLParam reads the quote at the start of rest when it only closes the
// URL string opened before the name. It returns that quote's length, or 0, and
// where a value joined or wrapped past the quote ends: 0 when the parameter is
// empty, -1 when that is not clear.
func quotedURLParam(before, rest string) (quote, end int) {
	line := before[max(0, len(before)-proseLookback):]
	if nl := strings.LastIndexByte(line, '\n'); nl >= 0 {
		line = line[nl+1:]
	} else if len(line) < len(before) {
		line = "_" + line // a cut is not a line start, so "^" must not match there
	}
	m := quotedURLBefore.FindStringSubmatch(line)
	if m == nil || !strings.HasPrefix(rest, m[1]) {
		return 0, 0
	}
	quote = len(m[1])
	after := rest[quote:]
	if !quotedURLEnd.MatchString(after) {
		return 0, 0
	}
	after = after[:min(len(after), wrappedURLLookahead)]
	if harmlessAfterURL.MatchString(after) {
		if v := wrappedURLValue.FindStringSubmatchIndex(after); v == nil || !looksGenerated(after[max(v[2], v[4]):max(v[3], v[5])]) {
			return quote, 0
		}
	}
	next := assignmentAfterURL.FindStringSubmatch(after)
	assigned := next != nil && sensitiveName(next[1])
	if assigned && next[2] != "" && unassigned(next[2]) {
		return quote, 0 // NAME=${NAME} holds no value to mask
	}
	if v := joinedURLString.FindStringIndex(after); v != nil {
		return quote, quote + v[1]
	}
	if v := wrappedURLValue.FindStringSubmatchIndex(after); v != nil {
		return quote, quote + max(v[3], v[5])
	}
	if assigned {
		return quote, 0
	}
	return quote, -1
}

// directEnvMatches finds the assignments in text, without the empty parameters
// that end a quoted URL. Their closing quote looks like the start of a quoted
// value that runs to the next quote, so the search resumes right after it, or
// after the value wrapped past it: an assignment inside that span is still found.
func directEnvMatches(text string) [][]int {
	var matches [][]int
	for at := 0; at < len(text); {
		m := directEnv.FindStringSubmatchIndex(text[at:])
		if m == nil {
			break
		}
		for i := range m {
			m[i] += at
		}
		if text[m[3]:m[4]] == "=" {
			quote, end := quotedURLParam(text[:m[2]], text[m[4]:])
			if quote > 0 && (end == 0 || !sensitiveName(text[m[2]:m[3]])) {
				at = m[4] + quote
				continue
			}
			if end > 0 {
				m[1], m[5] = m[4]+end, m[4]+end
			}
		}
		matches = append(matches, m)
		at = m[1]
	}
	return matches
}

// redactDirectEnv masks NAME=value pairs. Such a pair lives inside one JSON
// string, which the record pass has already scanned decoded. The raw record
// line only adds escapes glued to the value (\" or \n after [REDACTED_SECRET]),
// which would refuse at publication what capture accepted entry by entry.
func redactDirectEnv(text string, found, values map[string]bool) string {
	out := text
	envMatches := directEnvMatches(out)
	for i := len(envMatches) - 1; i >= 0; i-- {
		m := envMatches[i]
		name, sep, value := out[m[2]:m[3]], out[m[3]:m[4]], out[m[4]:m[5]]
		// Only assignment syntax makes these quote pairs empty; a structured
		// JSON value containing literal quote characters is not empty.
		if value == `""` || value == `''` {
			continue
		}
		checkName := name
		isFlag := m[2] > 0 && out[m[2]-1] == '-'
		if isFlag {
			// Preserve protection for flags such as --token and --api-token.
			checkName = strings.ReplaceAll(name, "-", "_")
		}
		if !isFlag && proseAfterName(name, sep, value, out[m[5]:]) {
			continue
		}
		if !sensitiveName(checkName) || skipDirectEnv(name, sep, value) || unassigned(value) || oauthDescriptorValue(name, value) || markedInText(value) || closesProse(out, m[2], value) || isBenignJSDecl(out, m[0], name, value) || jsonRecord(matchLines(out, m[0], m[1])) {
			continue
		}
		rememberValue(values, strings.Trim(value, "\"'"))
		found["sensitive-env-value"] = true
		out = out[:m[0]] + name + "=" + replacement + out[m[1]:]
	}
	return out
}

// proseName is a credential word as a sentence spells it. An all-caps or
// prefixed name (PASSWORD, db_password) is an assignment and never prose.
var proseName = regexp.MustCompile(`^(?:[Pp]assw(?:or)?d|[Cc]redentials?)$`)

// proseVerb is a verb that session titles put after the colon. The list is
// closed on purpose: a letters-only password has the shape of any other word,
// so a word outside it stays sensitive, whatever follows.
var proseVerb = regexp.MustCompile(`^(?i:add(?:ed)?|describe[ds]?|document(?:ed)?|explain(?:ed|s)?|fix(?:ed|es)?|handled?|investigated?|removed?|renamed?|replaced?|sen[dt]|trac(?:e|ed|ing)|updated?|validated?|verif(?:y|ied))$`)

// proseObject requires the sentence to go on: a verb alone on its line could
// still be the value.
var proseObject = regexp.MustCompile(`^[ \t]+[A-Za-z]`)

// proseAfterName reports a sentence such as "Reset password: explain the flow",
// which session titles and summaries use and which assigns nothing.
func proseAfterName(name, sep, value, rest string) bool {
	return (sep == ": " || sep == ":\t") &&
		proseName.MatchString(name) && proseVerb.MatchString(value) && proseObject.MatchString(rest)
}

func skipDirectEnv(name, sep, value string) bool {
	// Skip equality comparisons (==, ===) and Go short declarations (:=)
	// without skipping credential values that begin with '=' (e.g. PASSWORD==secret).
	if strings.HasSuffix(sep, "=") {
		if value == "=" || value == "==" {
			return true
		}
		if !isAllUpperASCII(name) && (strings.HasPrefix(value, "==") || strings.HasPrefix(value, "='") || strings.HasPrefix(value, "=\"")) {
			return true
		}
	}
	if strings.HasSuffix(sep, ":") && value == "=" {
		return true
	}
	// Bare key/token/secret appear in ordinary JS/YAML/prose (e.g. `{ key: "Escape" }`,
	// `{secret:1}`, `const KEY = "prefix:"`). Require tight `=` or ALL-CAPS with `:`.
	if isBareAmbiguousWord(name) {
		if strings.Contains(sep, "=") {
			return sep != "="
		}
		return !isAllUpperASCII(name)
	}
	return false
}

func isBareAmbiguousWord(name string) bool {
	switch strings.ToLower(name) {
	case "key", "token", "secret":
		return true
	}
	return false
}

func isAllUpperASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return false
		}
	}
	return true
}

// tokenRedactor masks every standalone match of a SageOx-issued format.
func tokenRedactor(expression *regexp.Regexp, finding string) func(string, map[string]bool, map[string]bool) string {
	return func(text string, found, values map[string]bool) string {
		return expression.ReplaceAllStringFunc(text, func(match string) string {
			rememberValue(values, match)
			found[finding] = true
			return replacement
		})
	}
}

// FreeKey returns key, or when object already holds it, the first free
// "key (n)": redaction may give two keys one name, and both values stay.
func FreeKey(object map[string]any, key string) string {
	name := key
	for n := 2; ; n++ {
		if _, taken := object[name]; !taken {
			return name
		}
		name = fmt.Sprintf("%s (%d)", key, n)
	}
}

func (s *RuleSet) walk(v any, found map[string]bool, depth int, values map[string]bool) (any, bool) {
	switch x := v.(type) {
	case string:
		out := s.redact(x, found, depth, values)
		return out, out != x
	case map[string]any:
		changed := false
		name, _ := x["name"].(string)
		if sensitiveName(name) {
			if val, ok := x["value"].(string); ok && !unassigned(val) && !oauthDescriptorValue(name, val) {
				rememberValue(values, val)
				x["value"] = replacement
				found["sensitive-env-value"] = true
				changed = true
			}
		}
		// Sorted, so two keys redacted to one name are numbered the same way
		// every time instead of one silently overwriting the other.
		for _, k := range slices.Sorted(maps.Keys(x)) {
			val := x[k]
			contextKey := k
			sensitiveKey := sensitiveName(k)
			safeKey := s.redact(k, found, depth+1, values)
			if safeKey != k {
				delete(x, k)
				k = FreeKey(x, safeKey)
				x[k] = val
				changed = true
			}
			if sensitiveKey {
				if str, ok := val.(string); ok && !unassigned(str) && !oauthDescriptorValue(contextKey, str) {
					rememberValue(values, str)
					x[k] = replacement
					found["sensitive-env-value"] = true
					changed = true
					continue
				}
			}
			out, c := s.walk(val, found, depth+1, values)
			out, pc := s.redactPropertyValue(contextKey, out, found, depth+1, values, false)
			x[k] = out
			changed = changed || c || pc
		}
		return x, changed
	case []any:
		changed := false
		for i, val := range x {
			out, c := s.walk(val, found, depth+1, values)
			x[i] = out
			changed = changed || c
		}
		return x, changed
	}
	return v, false
}

// excused applies a rule's own upstream filters to one finding: its keywords
// when the expression proved no literal, then its allowlists. The keyword
// fragment is the matched line, so a mention elsewhere in a long session
// cannot arm a bare-token rule. A JSON record line is left to its decoded
// strings and property/value pairs, already scanned under the same filters,
// so publication of a JSONL file agrees with capture redacting it entry by entry.
func (r rule) excused(text string, start, end int, secret string) bool {
	if len(r.gate) == 0 && len(r.allowlists) == 0 {
		return false
	}
	line := matchLines(text, start, end)
	if len(r.gate) > 0 && (jsonRecord(line) || !screened(canonicalLower(line), r.gate)) {
		return true
	}
	match := strings.Trim(text[start:end], "\n")
	for _, a := range r.allowlists {
		if a.allows(secret, match, line) {
			return true
		}
	}
	return false
}

// matchLines returns the complete line or lines a match occupies, the unit
// upstream reports as a finding's line.
func matchLines(text string, start, end int) string {
	for end > start && text[end-1] == '\n' {
		end--
	}
	from := strings.LastIndexByte(text[:start], '\n') + 1
	to := len(text)
	if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
		to = end + i
	}
	return text[from:to]
}

// duplicateKeys reports a JSON object, at any depth, that repeats a key.
// Keys compare decoded, so an escaped spelling is the same key.
func duplicateKeys(text string) bool {
	type frame struct {
		keys   map[string]bool // nil for arrays
		tokens int
	}
	var stack []*frame
	d := json.NewDecoder(strings.NewReader(text))
	// Numbers stay text: one no float holds (1e400) must not end the check early.
	d.UseNumber()
	for {
		token, err := d.Token()
		if err != nil {
			return false
		}
		delim, isDelim := token.(json.Delim)
		if isDelim && (delim == '}' || delim == ']') {
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) > 0 {
			top := stack[len(stack)-1]
			if top.keys != nil && top.tokens%2 == 0 {
				key, _ := token.(string)
				if top.keys[key] {
					return true
				}
				top.keys[key] = true
			}
			top.tokens++
		}
		if isDelim {
			f := &frame{}
			if delim == '{' {
				f.keys = map[string]bool{}
			}
			stack = append(stack, f)
		}
	}
}

// jsonContainer distinguishes structured values from JSON-encoded scalars,
// which still need their enclosing property's credential context.
func jsonContainer(text string) bool {
	trim := strings.TrimSpace(text)
	return (strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[")) && json.Valid([]byte(trim))
}

// jsonRecord reports a line the JSONL pass decodes and scans string by string.
func jsonRecord(line string) bool {
	trim := strings.TrimSpace(line)
	return (strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") || strings.HasPrefix(trim, "\"")) && json.Valid([]byte(trim))
}

// unmarkedLower is canonicalLower with redaction markers blanked. A marker's
// words ("secret", "key") would otherwise arm the secret/key detectors over
// every byte of already-redacted text on each rescan (sageox/ox#1457). Screens
// only skip work: a rule armed by any other literal still scans the markers.
func unmarkedLower(text string) string {
	if strings.Contains(text, "[REDACTED") {
		text = anyRedactionMarker.ReplaceAllString(text, " ")
	}
	return canonicalLower(text)
}

var anyRedactionMarker = regexp.MustCompile(`\[REDACTED(?:_[A-Z0-9_-]+)?\]`)

// canonicalLower folds case for literal screens. Go's case folding also accepts
// long s for ASCII s, so screens canonicalize it explicitly.
func canonicalLower(text string) string {
	return strings.ReplaceAll(strings.ToLower(text), "ſ", "s")
}

// screened reports whether text can match: no screen, or a screening literal appears.
func screened(lower string, keywords []string) bool {
	if len(keywords) == 0 {
		return true
	}
	for _, k := range keywords {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// requiredKeywords returns an OR-set containing a literal on every accepting
// regex path, or nil when none is provable. Optional branches never qualify.
// Only ASCII literals screen work; Go's case folding also accepts long s for
// ASCII s, which the input pre-screen canonicalizes explicitly.
func requiredKeywords(expression *syntax.Regexp) []string {
	switch expression.Op {
	case syntax.OpLiteral:
		text := strings.ToLower(string(expression.Rune))
		if len(text) < 2 || strings.TrimSpace(text) == "" {
			return nil
		}
		for _, r := range text {
			if r > 127 {
				return nil
			}
		}
		return []string{text}
	case syntax.OpConcat:
		var best []string
		score := 0
		for _, child := range expression.Sub {
			candidate := requiredKeywords(child)
			if len(candidate) == 0 {
				continue
			}
			minimum := len(candidate[0])
			for _, keyword := range candidate {
				if len(keyword) < minimum {
					minimum = len(keyword)
				}
			}
			if minimum > score || minimum == score && len(candidate) < len(best) {
				best = candidate
				score = minimum
			}
		}
		return best
	case syntax.OpAlternate:
		var all []string
		for _, child := range expression.Sub {
			candidate := requiredKeywords(child)
			if len(candidate) == 0 {
				return nil
			}
			all = append(all, candidate...)
		}
		return all
	case syntax.OpCapture, syntax.OpPlus:
		return requiredKeywords(expression.Sub[0])
	case syntax.OpRepeat:
		if expression.Min > 0 {
			return requiredKeywords(expression.Sub[0])
		}
	}
	return nil
}

func shannonEntropy(text string) float64 {
	if len(text) == 0 {
		return 0
	}
	counts := map[rune]int{}
	n := 0
	for _, c := range text {
		counts[c]++
		n++
	}
	entropy := 0.0
	for _, count := range counts {
		p := float64(count) / float64(n)
		entropy -= p * math.Log2(p)
	}
	return entropy
}

func rememberValue(values map[string]bool, value string) {
	if values != nil && value != "" {
		values[value] = true
	}
}

// TextReplacement can only remove an original span and emit a fixed marker.
// It cannot disable detection, supply arbitrary replacement text, or expose
// matched values. Unprovable coverage falls back to the full mandatory result.
type TextReplacement struct {
	Start, End int
	Marker     string
}

// RedactTextWithReplacements preserves existing trusted rendering when every
// detected original value is wholly removed. The original is always scanned
// first; partial matches and encoded values never receive an assumed proof.
func RedactTextWithReplacements(text string, edits []TextReplacement) (string, []string, bool) {
	found := map[string]bool{}
	values := map[string]bool{}
	mandatory := text
	key := bundled().cleanKey(text)
	if !cleanScans.has(key) {
		mandatory = bundled().redact(text, found, 0, values)
		if len(found) == 0 && mandatory == text {
			cleanScans.add(key)
		}
	}
	fallback := func() (string, []string, bool) {
		names := make([]string, 0, len(found))
		for name := range found {
			names = append(names, name)
		}
		sort.Strings(names)
		return mandatory, names, false
	}
	if len(edits) == 0 {
		return fallback()
	}
	edits = append([]TextReplacement(nil), edits...)
	sort.Slice(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })
	previous := 0
	for _, edit := range edits {
		if edit.Start < previous || edit.Start < 0 || edit.End <= edit.Start || edit.End > len(text) || !IsFixedRedactionMarker(edit.Marker) {
			return fallback()
		}
		previous = edit.End
	}
	for value := range values {
		occurrences := 0
		for offset := 0; offset < len(text); {
			i := strings.Index(text[offset:], value)
			if i < 0 {
				break
			}
			start := offset + i
			end := start + len(value)
			occurrences++
			covered := false
			for _, edit := range edits {
				if edit.Start <= start && edit.End >= end {
					covered = true
					break
				}
			}
			if !covered {
				return fallback()
			}
			offset = end
		}
		if occurrences == 0 {
			return fallback()
		}
	}
	out := text
	for i := len(edits) - 1; i >= 0; i-- {
		edit := edits[i]
		out = out[:edit.Start] + edit.Marker + out[edit.End:]
	}
	out, names := RedactText(out)
	return out, names, true
}

// IsFixedRedactionMarker reports the sole replacement grammar accepted by the
// guarded rendering API; arbitrary replacement text is never a removal proof.
func IsFixedRedactionMarker(marker string) bool {
	if redactionMarker.MatchString(marker) {
		return true
	}
	// These are existing fixed protocol renderings, not caller-defined prefixes.
	// No arbitrary string may be prepended to a marker and treated as a proof.
	switch marker {
	case "Authorization: Bearer [REDACTED_BEARER_TOKEN]", "Authorization: Basic [REDACTED_BASIC_AUTH]", "sox_share_session=[REDACTED_SOX_SHARE_SESSION]", "Ocp-Apim-Subscription-Key: [REDACTED_AZURE_SUBSCRIPTION_KEY]":
		return true
	}
	return false
}

// cleanScans remembers which texts a rule set has already scanned and found
// clean, so the next boundary that checks the same bytes with the same rules
// skips the rescan. A key is sha256(catalog hash, 0, text): the set holds no
// content or values, and changed bytes or another catalog miss. Text with a
// finding is never stored, so a refusal always rescans.
var cleanScans = &scanMemo{seen: map[[32]byte]struct{}{}}

// cleanScanLimit bounds the set below 1 MB; reaching it starts a new set.
const cleanScanLimit = 1 << 14

type scanMemo struct {
	mu   sync.Mutex
	seen map[[32]byte]struct{}
}

func (m *scanMemo) has(key [32]byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.seen[key]
	return ok
}

func (m *scanMemo) add(key [32]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.seen) >= cleanScanLimit {
		m.seen = map[[32]byte]struct{}{}
	}
	m.seen[key] = struct{}{}
}

func (s *RuleSet) cleanKey(text string) [32]byte {
	h := sha256.New()
	h.Write([]byte(s.hash))
	h.Write([]byte{0})
	h.Write([]byte(text))
	var k [32]byte
	copy(k[:], h.Sum(nil))
	return k
}

// Delta holds the rules s has that base lacks, and skips the built-ins. It
// replaces s only after base validated the same name and content.
//
// That is exact. Base found the content clean, so no rule or built-in rewrote
// it: every rule saw the original bytes. A rule equal to one in base, by
// fingerprint, then finds nothing in s either, and neither do the built-ins.
// So the first rule of s to find anything is a delta rule, and in the delta it
// still sees the original bytes, because every delta rule before it is a rule
// of s before it and found nothing. Validating with the delta refuses exactly
// what validating with s refuses.
func (s *RuleSet) Delta(base *RuleSet) *RuleSet {
	if s == nil || len(s.rules) == 0 || base == nil {
		return s // keep the missing-catalog refusal
	}
	have := map[string]bool{}
	for _, r := range base.rules {
		have[r.fingerprint] = true
	}
	d := &RuleSet{hash: s.hash + "-" + base.hash, noBuiltins: true}
	for _, r := range s.rules {
		if r.fingerprint == "" || !have[r.fingerprint] {
			d.rules = append(d.rules, r)
		}
	}
	return d
}

// Bundled is the rule set compiled into this binary.
func Bundled() *RuleSet { return bundled() }
