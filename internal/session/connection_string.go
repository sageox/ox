package session

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sageox/ox/internal/secretguard"
)

// This file covers the parts of a connection string that the connection_string
// pattern does not reach: escaped scheme slashes, and a password whose "@" is
// followed by a space. Both run after every other rule and only erase more
// text. Widening the pattern itself instead lets its match swallow the name or
// quote that another rule needs to recognize the next secret on the line.

const connectionStringMarker = "[REDACTED_CONNECTION_STRING]"

// escapedConnectionString is connectionStringDecodedPattern with at least one
// JSON-escaped scheme slash. Text that is not valid JSON as a whole (a log line
// quoting JSON) is never decoded, so its "\/" is still there. The match ends at
// an escaped line break to keep the next log line.
var escapedConnectionString = regexp.MustCompile(strings.NewReplacer(
	`:\/\/`, `:(?:\\+\/\\*\/|\/\\+\/)`,
	`@[^\s'"]+`, `@(?:[^\s'"\\]|\\+[^nrt\s'"\\])+`,
).Replace(connectionStringDecodedPattern.String()))

// escapedPasswordless is an escaped URL whose "host:port" has the shape of
// "user:password". Without this check, an email later in the line would supply
// the "@" and the text in between would be erased.
var escapedPasswordless = regexp.MustCompile(`[a-zA-Z]:(?:\\+/\\*/|/\\+/)[^:/?#\s@"'\\]*:\d{1,5}(?:(?:\\*/|\?)[^\s@"']*)?(?:\\*[\s"',;)}\]]|\\+[nrt])`)

func hasConnectionStringKeyword(input string) bool {
	return (&SecretPattern{Keywords: connectionStringKeywords}).MatchesKeyword(strings.ToLower(input))
}

func escapedConnectionStrings(input string) [][]int {
	if !strings.Contains(input, `\/`) && !strings.Contains(input, `/\`) || !hasConnectionStringKeyword(input) {
		return nil
	}
	return jsonStringMatches(input, 0, findEscapedConnectionStrings)
}

func findEscapedConnectionStrings(text string, _ int) [][]int {
	// Hide passwordless URLs up front, at the same length. Matching them first and
	// then dropping the match rescans the line once per URL.
	text = escapedPasswordless.ReplaceAllStringFunc(text, func(url string) string {
		return strings.Replace(url, ":", "_", 1)
	})
	return overlappingMatches(escapedConnectionString, text)
}

func redactEscapedConnectionStrings(input string) (string, []RedactionResult) {
	var out strings.Builder
	var results []RedactionResult
	previous := 0
	for _, span := range escapedConnectionStrings(input) {
		out.WriteString(input[previous:span[0]])
		out.WriteString(connectionStringMarker)
		results = append(results, RedactionResult{PatternName: "connection_string", Original: input[span[0]:span[1]], Position: span[0]})
		previous = span[1]
	}
	if results == nil {
		return input, nil
	}
	return out.String() + input[previous:], results
}

// connectionStringTails returns the rest of each password in input that has an
// "@" and then a space ("pa@ss word@host/db": the URL match ends after "pa@ss").
// Collect tails before redaction and erase them after it: finding them by the
// marker instead would erase more on every pass over a saved line.
func connectionStringTails(input string) []string {
	if !hasConnectionStringKeyword(input) {
		return nil
	}
	var tails []string
	for _, span := range jsonStringMatches(input, 0, func(text string, depth int) [][]int {
		pattern := connectionStringDecodedPattern
		if depth == 0 {
			pattern = connectionStringRawPattern
		}
		var spans [][]int
		for _, url := range append(overlappingMatches(pattern, text), findEscapedConnectionStrings(text, depth)...) {
			if end := endOfSpacedPassword(text, url[1]); end > url[1] {
				spans = append(spans, []int{url[1], end})
			}
		}
		return spans
	}) {
		tails = append(tails, input[span[0]:span[1]])
	}
	return tails
}

// redactConnectionStringRest erases escaped URLs and collected tails. It must run
// last, on text every other rule has finished with; if it erased anything, the
// mandatory guard checks the result again.
func redactConnectionStringRest(input string, tails []string) (string, []RedactionResult) {
	output, results := redactEscapedConnectionStrings(input)
	output = eraseConnectionStringTails(output, tails)
	if output == input {
		return input, nil
	}
	output, mandatory := secretguard.RedactText(output)
	for _, name := range mandatory {
		results = append(results, RedactionResult{PatternName: name})
	}
	return output, results
}

// eraseConnectionStringTails erases each tail that still follows a marker. A
// tail that another rule already changed no longer matches and stays as it is.
func eraseConnectionStringTails(output string, tails []string) string {
	if len(tails) == 0 {
		return output
	}
	// Longest first: one tail can start with another, and the first pair wins.
	slices.SortFunc(tails, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	pairs := make([]string, 0, 2*len(tails))
	for _, tail := range tails {
		pairs = append(pairs, connectionStringMarker+tail, connectionStringMarker)
	}
	// One pass: replacing tail by tail rescans a line of many URLs once per URL.
	return strings.NewReplacer(pairs...).Replace(output)
}

// mapStrings replaces every string value under value with fn's result.
func mapStrings(value any, fn func(string) string) {
	switch data := value.(type) {
	case map[string]any:
		for key, val := range data {
			if text, ok := val.(string); ok {
				data[key] = fn(text)
			} else {
				mapStrings(val, fn)
			}
		}
	case []any:
		for i, val := range data {
			if text, ok := val.(string); ok {
				data[i] = fn(text)
			} else {
				mapStrings(val, fn)
			}
		}
	}
}

// spacedPasswordWindow bounds how much of a log line endOfSpacedPassword reads,
// and so can erase, after a URL. Real passwords are far shorter; a larger window
// catches no more of them but erases more of an unrelated line.
const spacedPasswordWindow = 256

// spacedPasswordStop is where reading on must end: a line break (raw, or escaped
// inside undecoded JSON), a quote, or the next URL, which is matched by itself.
var spacedPasswordStop = regexp.MustCompile(`[\r\n'"]|\\+[nr"']|:\\*/\\*/`)

// spacedPasswordHost finds the "@host" that really ends the password. An email
// address later in the line has the same "word@host" shape, so the host must be
// followed by a port, path or query, or its "@" must be in the very next word.
var spacedPasswordHost = regexp.MustCompile(`^[ \t]+[^\s@]+@\S|\S@(?:\[[^\s\]]*\]|[^\s@/:?]*)(?::\d{1,5}\b|[/?])`)

// endOfSpacedPassword returns where the password and host really end when the
// URL ended at a space only because of an "@" in the password. Otherwise it
// returns end unchanged.
func endOfSpacedPassword(input string, end int) int {
	if end == len(input) || input[end] != ' ' && input[end] != '\t' {
		return end
	}
	limit := min(len(input), end+spacedPasswordWindow)
	for limit < len(input) && !utf8.RuneStart(input[limit]) {
		limit--
	}
	window := input[end:limit]
	if stop := spacedPasswordStop.FindStringIndex(window); stop != nil {
		window = window[:stop[0]]
	}
	hosts := spacedPasswordHost.FindAllStringIndex(window, -1)
	if len(hosts) == 0 {
		return end
	}
	host := hosts[len(hosts)-1][1]
	if rest := strings.IndexAny(window[host:], " \t\f\v"); rest >= 0 {
		return end + host + rest
	}
	return end + len(window)
}
