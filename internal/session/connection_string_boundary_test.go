package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/secretguard"
)

const connMarker = "[REDACTED_CONNECTION_STRING]"

// assertConnectionStringRedaction checks one input at every boundary session
// text crosses: cloud prompts, the saved recording, and the pre-push scan.
func assertConnectionStringRedaction(t *testing.T, input, want string) {
	t.Helper()
	r := NewRedactor()

	prompt, _ := r.RedactPrompt(input)
	assert.Equal(t, want, prompt, "RedactPrompt")

	path := filepath.Join(t.TempDir(), "raw.jsonl")
	w, err := NewRawWriter(path, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	require.NoError(t, w.WriteEntry(&SessionEntry{Type: EntryTypeTool, ToolOutput: input, Content: "unrelated"}))
	require.NoError(t, w.CloseAndSync())
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	var entry SessionEntry
	require.NoError(t, json.Unmarshal(saved, &entry))
	assert.Equal(t, want, entry.ToolOutput, "RawWriter")
	assert.Equal(t, "unrelated", entry.Content)

	// The pre-push scan reads serialized lines.
	line, err := json.Marshal(map[string]string{"type": "tool", "tool_output": input})
	require.NoError(t, err)
	if want == input {
		assert.NotContains(t, r.ScanForSecrets(string(line)), "connection_string")
	} else {
		assert.Contains(t, r.ScanForSecrets(string(line)), "connection_string")
	}
	assert.Empty(t, r.ScanForSecrets(string(saved)), "saved bytes must pass the pre-push scan")
	assert.NoError(t, secretguard.ValidateContent("raw.jsonl", saved))
}

// Failure prevented: a log line that quotes JSON is not valid JSON itself, so its
// "\/" is never decoded and the password reaches the recording.
func TestConnectionString_EscapedSchemeSlashes(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{"postgres", "postgresql", "POSTGRES", "mongodb", "mongodb+srv", "mysql", "redis", "amqp", "mssql"} {
		for _, slashes := range []string{`\/\/`, `\//`, `/\/`, `\\\/\\\/`} {
			t.Run(scheme+slashes, func(t *testing.T) {
				assertConnectionStringRedaction(t,
					`connect failed: {"url":"`+scheme+`:`+slashes+`app:zqpass@db.example.com\/prod","retry":1}`,
					`connect failed: {"url":"`+connMarker+`","retry":1}`)
			})
		}
	}
}

// Failure prevented: an "@" inside a password ends the match early, so the rest
// of the password is saved after the marker.
func TestConnectionString_AtSignThenSpaceInPassword(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"path":              `postgres://app:pa@ss zqpass@db.example.com/prod`,
		"port":              `postgres://app:pa@ss zqpass@db:5432`,
		"no port or path":   `postgres://app:pa@ss zqpass@db.example.com`,
		"several spaces":    `redis://app:pa@ss one two zqpass@db.example.com:6379/0`,
		"several at signs":  `mysql://app:pa@s s@x zq@pass@db.example.com/prod`,
		"IPv6 host":         `postgres://app:pa@ss one zqpass@[::1]:5432/prod`,
		"empty host":        `postgres://app:pa@ss one zqpass@/prod`,
		"dot before space":  `postgres://app:pa@s.s one zqpass@db.example.com/prod`,
		"slash before gap":  `postgres://app:pa@s/s one zqpass@db.example.com/prod`,
		"query":             `mongodb://app:pa@ss one zqpass@db.example.com?tls=true`,
		"escaped slashes":   `postgres:\/\/app:pa@ss one zqpass@db.example.com\/prod`,
		"colon in password": `postgres://app:pa@ss a:b zqpass@db.example.com/prod`,
	} {
		t.Run(name, func(t *testing.T) {
			assertConnectionStringRedaction(t, "url="+input+" failed", "url="+connMarker+" failed")
		})
	}
}

// Failure prevented: treating a space as part of the password swallows the rest
// of an ordinary log line after a URL.
func TestConnectionString_KeepsTextAfterURL(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string][2]string{
		"email later in the line":                {`postgres://app:zqpass@db/prod failed; owner person@test.sageox.ai`, connMarker + ` failed; owner person@test.sageox.ai`},
		"scp target":                             {`postgres://app:zqpass@db/prod copied to deploy@host:/backup`, connMarker + ` copied to deploy@host:/backup`},
		"git remote":                             {`postgres://app:zqpass@db/prod for repo git@github.com:org/repo`, connMarker + ` for repo git@github.com:org/repo`},
		"image digest":                           {`postgres://app:zqpass@db/prod from image app@sha256:12345abcdef`, connMarker + ` from image app@sha256:12345abcdef`},
		"scoped package":                         {`postgres://app:zqpass@db/prod then install @types/node`, connMarker + ` then install @types/node`},
		"next URL":                               {`postgres://app:zqpass@db/prod then redis://app:zqpass@cache:6379/0`, connMarker + ` then ` + connMarker},
		"next line":                              {"postgres://app:zqpass@db/prod up\nsee lib@v1/file", connMarker + " up\nsee lib@v1/file"},
		"escaped next line":                      {`log: postgres://app:zqpass@db/prod up\nsee lib@v1/file`, `log: ` + connMarker + ` up\nsee lib@v1/file`},
		"host beyond the window":                 {`postgres://app:zqpass@db/prod ` + strings.Repeat("ok ", 100) + `lib@v1/file`, connMarker + ` ` + strings.Repeat("ok ", 100) + `lib@v1/file`},
		"passwordless escaped URL":               {`report: {"url":"postgres:\/\/db.example.com\/app","owner":"person@test.sageox.ai"}`, `report: {"url":"postgres:\/\/db.example.com\/app","owner":"person@test.sageox.ai"}`},
		"passwordless escaped port":              {`up: postgres:\/\/localhost:5432\/app ready`, `up: postgres:\/\/localhost:5432\/app ready`},
		"passwordless escaped port, email later": {`up: postgres:\/\/localhost:5432\/app ready; owner person@test.sageox.ai`, `up: postgres:\/\/localhost:5432\/app ready; owner person@test.sageox.ai`},
		"passwordless escaped, then a URL":       {`up: postgres:\/\/localhost:5432\/app then postgres:\/\/app:zqpass@db\/prod`, `up: postgres:\/\/localhost:5432\/app then ` + connMarker},
		"escaped next line after a tail":         {`log: postgres://app:pa@ss zqpass@db/prod\nERROR: timeout`, `log: ` + connMarker + `\nERROR: timeout`},
		"escaped next line after an escaped URL": {`log: postgres:\/\/app:zqpass@db\/prod\nERROR: timeout`, `log: ` + connMarker + `\nERROR: timeout`},
		"field after a URL ending in =":          {`up {"url":"postgres://app:zqpass@db/prod?x=","retry":1}`, `up {"url":"` + connMarker + `","retry":1}`},
		"field after a URL ending in :":          {`up {'url':'postgres:\/\/app:zqpass@db\/prod:','retry':1}`, `up {'url':'` + connMarker + `','retry':1}`},
		"valid JSON keeps fields":                {`{"url":"postgres:\/\/localhost:5432\/app","owner":"person@test.sageox.ai"}`, `{"url":"postgres:\/\/localhost:5432\/app","owner":"person@test.sageox.ai"}`},
	} {
		t.Run(name, func(t *testing.T) { assertConnectionStringRedaction(t, tt[0], tt[1]) })
	}
}

// Failure prevented: a match that runs into a later quoted secret hides that
// secret from its own rule and leaves its second word behind.
func TestConnectionString_LaterQuotedSecretStaysRedacted(t *testing.T) {
	t.Parallel()
	for _, scheme := range []string{`postgres://`, `postgres:\/\/`} {
		for _, tail := range []string{
			` PASSWORD="first@host/x zqsecond"`,
			`;PASSWORD="first zqsecond"`,
			`;password:'first zqsecond'`,
			` word@host/x;PASSWORD="first zqsecond"`,
			` word@host/x;pwd= "firstone zqsecond"`,
			` word@host/x;PASSWORD = "first zqsecond"`,
			`?options=", pwd="firstone zqsecond"`,
			` word@host/xoxb-0123456789-zqsecond`,
		} {
			out, _ := NewRedactor().RedactPrompt(scheme + `app:zqpass@db/prod` + tail)
			assert.NotContains(t, out, "zqpass")
			assert.NotContains(t, out, "zqsecond", scheme+tail)
		}
	}
}

// Failure prevented: one long word after a URL is erased to its end, however
// long the line is, or erased further each time a saved line is redacted again.
func TestConnectionString_TailIsBounded(t *testing.T) {
	t.Parallel()
	r := NewRedactor()
	rest := strings.Repeat("é", 2048)
	out, _ := r.RedactPrompt(`postgres://app:pa@ss zqpass@db/` + rest)
	assert.NotContains(t, out, "zqpass")
	assert.Greater(t, len(out), len(rest)-spacedPasswordWindow)
	assert.True(t, utf8.ValidString(out))

	once, _ := r.RedactPrompt(`postgres://app:pa@ss zqpass@db/prod ` + strings.Repeat("see lib@v1/file ", 100))
	twice, found := r.RedactPrompt(once)
	assert.Equal(t, once, twice)
	assert.Empty(t, found)
}

// Failure prevented: reading on after each URL makes a line of many URLs hang.
// Not parallel: it times the scan, and siblings would share its processors.
func TestConnectionString_LongLineStaysFast(t *testing.T) {
	r := NewRedactor()
	var distinct strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&distinct, "postgres://app:pa@ss one zqpass%d@db.example.com/prod ", i)
	}
	for _, unit := range []string{
		distinct.String(),
		`postgres://app:pa@ss one zqpass@db.example.com/prod `,
		`postgres:\/\/app:zqpass@db.example.com\/prod `,
		`postgres:` + strings.Repeat(`\`, 40) + ` `,
		`postgres://localhost:5432/app `,
		`postgres:\/\/localhost:5432\/app `,
		`postgres:\/\/app:zqpass `,
	} {
		line := strings.Repeat(unit, 64*1024/len(unit)) + "x@y z"
		start := time.Now()
		out, _ := r.RedactString(line)
		assert.NotContains(t, out, "zqpass")
		// Generous for -race on a loaded CI runner; a quadratic scan takes far longer.
		assert.Less(t, time.Since(start), 5*time.Second)
	}
}
