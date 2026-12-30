package secretguard

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// templatedUser is a variable reference whose own ":" does not separate the user
// from the password: ${PGUSER:-app}, or ${env:PGUSER} in PowerShell.
const templatedUser = `\$\{(?:env:\w+|\w+:-[^\s:/?#@"'` + "`" + `{}]*)\}`

// templatedUserOnly matches userinfo that names no password at all.
var templatedUserOnly = regexp.MustCompile(`(?i)^` + templatedUser + `$`)

const databaseScheme = `(?i)(?:mongodb|postgres(?:ql)?|mysql|rediss?|amqps?|mssql)(?:\+[a-z0-9_]+)?://`

// databaseURL captures the user, password and hosts of a database URL. It
// follows URL syntax strictly, because a match refuses a whole upload. The
// authority ends at "/", "?" or "#" and at its last "@", which keeps
// "redis://host:6379/0?owner=ops@…" from reading as a password. Quotes,
// whitespace and backslashes (an escaped line break in a log line) are not URL
// characters, so a match never runs into the next value. "+name" is a driver
// (postgresql+psycopg2) or a variant (mongodb+srv) of the scheme.
var databaseURL = regexp.MustCompile(databaseScheme +
	"((?:" + templatedUser + "|[^\\s:/?#@\"'`])*):([^\\s/?#\"'`\\\\]+)@([^\\s/?#@\"'`]*)")

// databasePlaceholder matches passwords that documentation and templates write
// where the real one goes: a word for "password", a mask, or a template
// expression. Unlike envPlaceholder it accepts plain words, because
// "user:password@host" is how these URLs are explained. A ":" is left out of
// template expressions: ${NAME:-value} carries a real default, ${NAME:-} an
// empty one. PowerShell's ${env:NAME} and $env:NAME are only ever references.
var databasePlaceholder = regexp.MustCompile(`(?i)^(?:` +
	`[\[<(]?(?:[a-z]+[ _.-]){0,3}(?:my|your|db)?(?:password|passwd|pass|pwd|secret)[\]>)]?` +
	`|\$[a-z]*(?:password|passwd|pass|pwd)` +
	`|change[_-]?(?:me|this)|example|placeholder|redacted|hidden|masked` +
	`|[x*.…•_-]+` +
	`|[$%#]?\{[^:]*(?::-)?\}|[$%]?\([^:]*\)s?|%[a-z]|%[a-z_]+%` +
	`|\$(?:\{env:\w+\}|env:\w+)` +
	`|.*\[\^.*` + // the source of a pattern that matches such URLs
	`)$`)

// localDatabaseHost matches one entry of a URL's host list. What follows the
// address may be a port or the punctuation of the sentence around the URL, but
// not more of a host name. A hostaddr option writes ::1 without brackets, where
// a ":" would continue the address (::1:2:3).
var localDatabaseHost = regexp.MustCompile(`(?i)^(?:(?:localhost|127\.0\.0\.1|\[::1\])\.*(?:[^\w.-].*)?|::1\.*(?:[^\w.:-].*)?)$`)

// nextScheme matches the last entry of a host list that is really the scheme of
// the next URL, as in "postgres://…@localhost,postgres://…".
var nextScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+_]*:$`)

// hostList drops the next URL's scheme from hosts. rest is the text after them.
func hostList(hosts, rest string) string {
	comma := strings.LastIndexByte(hosts, ',')
	if comma >= 0 && strings.HasPrefix(rest, "//") && nextScheme.MatchString(hosts[comma+1:]) {
		return hosts[:comma]
	}
	return hosts
}

var percentEncoded = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// percentDecode leaves a stray "%" alone, where url.PathUnescape would give up
// on the whole text: "localhost:%s" is a common template.
func percentDecode(text string) string {
	return percentEncoded.ReplaceAllStringFunc(text, func(code string) string {
		b, _ := strconv.ParseUint(code[1:], 16, 8) // the pattern admits only hex
		return string([]byte{byte(b)})
	})
}

// localDatabase decodes before it splits, as PostgreSQL does: an encoded comma
// still separates two hosts.
func localDatabase(hosts string) bool {
	for i, host := range strings.Split(percentDecode(hosts), ",") {
		if host == "" && i > 0 {
			continue // the comma belongs to the sentence
		}
		if !localDatabaseHost.MatchString(host) {
			return false
		}
	}
	return true
}

var (
	// databaseURLEnd is where a URL's options stop: at a character no URL holds,
	// or before the next URL of a list. A scheme right after "=" is an option's value.
	databaseURLEnd = regexp.MustCompile("[\\s#\"'`\\\\]|[^=\\w+]" + databaseScheme)
	// databaseOption also takes the "&amp;" of a rendered plan.
	databaseOption = regexp.MustCompile(`[?&](?:amp;)?([^=&?]+)=([^&?]*)`)
)

// databaseOptions remembers the last remote options of the text up to end, so a
// long run of URLs without a break between them is read once, not once per URL.
type databaseOptions struct{ end, lastRemoteHost, lastCloudSQL int }

// local reports whether the options of the URL whose authority ends at from keep
// the connection on this machine. In PostgreSQL, "host" and "hostaddr" win over
// the authority. Which one wins when they disagree depends on the client, so one
// remote value is enough to say no. The Cloud SQL proxy's socket leads to a
// remote database, and each client names that option differently, so its path
// counts in any option.
func (o *databaseOptions) local(text string, from int, postgres bool) bool {
	if from >= o.end {
		options := text[from:]
		if end := databaseURLEnd.FindStringIndex(options); end != nil {
			options = options[:end[0]]
		}
		o.end, o.lastRemoteHost, o.lastCloudSQL = from+len(options), -1, -1
		for _, m := range databaseOption.FindAllStringSubmatchIndex(options, -1) {
			name, value := percentDecode(options[m[2]:m[3]]), percentDecode(options[m[4]:m[5]])
			if (name == "host" || name == "hostaddr") && !localOption(value) {
				o.lastRemoteHost = from + m[0]
			}
			if strings.Contains(value, "/cloudsql") {
				o.lastCloudSQL = from + m[0]
			}
		}
	}
	return o.lastCloudSQL < from && (!postgres || o.lastRemoteHost < from)
}

func localOption(hosts string) bool {
	for _, host := range strings.Split(hosts, ",") {
		// An empty entry is the default, and a path is a socket: both are on
		// this machine.
		if host != "" && !strings.HasPrefix(host, "/") && !localDatabase(host) {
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
	var options databaseOptions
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
		if templatedUserOnly.MatchString(text[m[2]:m[5]]) || placeholderPassword(text[m[2]:m[3]], password) {
			continue
		}
		hosts, rest := text[m[6]:m[7]], text[m[7]:]
		if localDatabase(hostList(hosts, rest)) {
			postgres := strings.HasPrefix(strings.ToLower(text[m[0]:m[2]]), "postgres")
			// "…@localhost,postgres://…": what follows belongs to the next URL.
			listed := strings.HasSuffix(hosts, ":") && strings.HasPrefix(rest, "//")
			if listed || options.local(text, m[7], postgres) {
				continue
			}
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
