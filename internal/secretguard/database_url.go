package secretguard

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// templatedUser is a variable reference whose own ":" does not separate the user
// from the password: ${PGUSER:-app}, or ${env:PGUSER} in PowerShell.
const templatedUser = `\$\{(?:env:\w+|\w+:-[^\s:/?#@"'` + "`" + `{}]*)\}`

// templatedUserOnly matches userinfo that names no password at all.
var templatedUserOnly = regexp.MustCompile(`(?i)^` + templatedUser + `$`)

// databaseURL captures the user, password and hosts of a database URL. It
// follows URL syntax strictly, because a match refuses a whole upload. The
// authority ends at "/", "?" or "#" and at its last "@", which keeps
// "redis://host:6379/0?owner=ops@…" from reading as a password. Quotes,
// whitespace and backslashes (an escaped line break in a log line) are not URL
// characters, so a match never runs into the next value. "+name" is a driver
// (postgresql+psycopg2) or a variant (mongodb+srv) of the scheme.
var databaseURL = regexp.MustCompile("(?i)(?:mongodb|postgres(?:ql)?|mysql|rediss?|amqps?|mssql)(?:\\+[a-z0-9_]+)?://" +
	"((?:" + templatedUser + "|[^\\s:/?#@\"'`])*):([^\\s/?#\"'`\\\\]+)@([^\\s/?#@\"'`]*)")

// databasePlaceholder matches passwords that documentation and templates write
// where the real one goes: a word for "password", a mask, or a template
// expression. Unlike envPlaceholder it accepts plain words, because
// "user:password@host" is how these URLs are explained. A ":" is left out of
// template expressions: ${NAME:-value} carries a real default, ${NAME:-} an
// empty one. PowerShell's ${env:NAME} is only ever a reference.
var databasePlaceholder = regexp.MustCompile(`(?i)^(?:` +
	`[\[<(]?(?:[a-z]+[ _.-]){0,3}(?:my|your|db)?(?:password|passwd|pass|pwd|secret)[\]>)]?` +
	`|\$[a-z]*(?:password|passwd|pass|pwd)` +
	`|change[_-]?(?:me|this)|example|placeholder|redacted|hidden|masked` +
	`|[x*.…•_-]+` +
	`|[$%#]?\{[^:]*(?::-)?\}|[$%]?\([^:]*\)s?|%[a-z]|%[a-z_]+%` +
	`|\$\{env:\w+\}` +
	`|.*\[\^.*` + // the source of a pattern that matches such URLs
	`)$`)

// localDatabaseHost matches one entry of a URL's host list. What follows the
// address may be a port or the punctuation of the sentence around the URL, but
// not more of a host name.
var localDatabaseHost = regexp.MustCompile(`(?i)^(?:localhost|127\.0\.0\.1|\[::1\])\.*(?:[^\w.-].*)?$`)

// nextScheme matches the last entry of a host list that is really the scheme of
// the next URL, as in "postgres://…@localhost,postgres://…".
var nextScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+]*:$`)

// hostList drops the next URL's scheme from hosts. rest is the text after them.
func hostList(hosts, rest string) string {
	comma := strings.LastIndexByte(hosts, ',')
	if comma >= 0 && strings.HasPrefix(rest, "//") && nextScheme.MatchString(hosts[comma+1:]) {
		return hosts[:comma]
	}
	return hosts
}

func localDatabase(hosts string) bool {
	for i, host := range strings.Split(hosts, ",") {
		if host == "" && i > 0 {
			continue // the comma belongs to the sentence
		}
		if !localDatabaseHost.MatchString(host) {
			return false
		}
	}
	return true
}

// placeholderPassword reports a password that is not worth refusing an upload
// for. Repeating the user name (guest:guest, postgres:postgres) is a published
// default, and up to three characters is the shorthand of an example (u:pw).
func placeholderPassword(user, password string) bool {
	password = html.UnescapeString(password) // a rendered plan writes &lt;password&gt;
	return unassigned(password) || strings.EqualFold(password, user) ||
		utf8.RuneCountInString(password) <= 3 || databasePlaceholder.MatchString(password)
}

// redactDatabaseURL masks only the password, so a saved plan still names its
// database. A JSON record line is left to its decoded strings, where an
// escaped placeholder (\u003cpassword\u003e) is readable.
func redactDatabaseURL(text string, found, values map[string]bool) string {
	var out strings.Builder
	previous, lineEnd, record := 0, -1, false
	for next := 0; ; {
		m := databaseURL.FindStringSubmatchIndex(text[next:])
		if m == nil {
			break
		}
		for i := range m {
			m[i] += next // every group takes part in a match, so none is -1
		}
		// Resume at the hosts, not after them: they can hold the next URL's
		// scheme. Hosts have no "@", so no text is read more than twice.
		next = m[6]
		password := text[m[4]:m[5]]
		if templatedUserOnly.MatchString(text[m[2]:m[5]]) ||
			localDatabase(hostList(text[m[6]:m[7]], text[m[7]:])) || placeholderPassword(text[m[2]:m[3]], password) {
			continue
		}
		// Parse each line once: one line can hold thousands of URLs.
		if m[0] >= lineEnd {
			line := matchLines(text, m[0], m[1])
			lineEnd = strings.LastIndexByte(text[:m[0]], '\n') + 1 + len(line)
			record = jsonRecord(line)
		}
		if record {
			continue
		}
		rememberValue(values, password)
		found["database-url-password"] = true
		out.WriteString(text[previous:m[4]])
		out.WriteString(replacement)
		previous = m[5]
	}
	if previous == 0 {
		return text
	}
	return out.String() + text[previous:]
}
