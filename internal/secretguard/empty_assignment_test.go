package secretguard

import (
	"slices"
	"strings"
	"testing"
)

// TestProseClosingAnEmptyAssignmentIsNotACredential verifies that a sensitive
// name whose value is only the punctuation closing what the same line opened
// before it (a parenthesis, bracket, brace, code span or emphasis, optionally
// followed by a full stop) is an empty assignment, while a closer that closes
// nothing, any other character, a quoted value or a decoded JSON field is
// still a credential.
// Failure prevented: a session summary describing "URL-based feature flags
// (?tv=1, ?fps=10, ?room_token=)" is refused as a credential, and the refusal
// blocks the automatic Ledger commit.
func TestProseClosingAnEmptyAssignmentIsNotACredential(t *testing.T) {
	secret := syntheticAlnum("empty-assignment/secret", 16)
	for _, tc := range []struct {
		name    string
		input   string
		refused bool
	}{
		// Prose that mentions an empty assignment.
		{"reported summary prose", "URL-based feature flags (?tv=1, ?fps=10, ?room_token=)", false},
		{"reported summary as a JSON string", `"URL-based feature flags (?tv=1, ?fps=10, ?room_token=)"`, false},
		{"prose inside a JSON field", `{"summary":"flags (?session_token=)"}`, false},
		{"closer then full stop", "The page reads it (?api_token=).", false},
		{"closer before a comma", "Flags (?room_token=), then ?fps=10.", false},
		{"code span", "Set `api_token=` before the restore.", false},
		{"code span inside parentheses", "Flags (`room_token=`) stay empty.", false},
		{"bold", "**API_TOKEN=**", false},
		{"brackets", "[?room_token=]", false},
		{"braces", "{token=}", false},
		{"two closers for two openers", "((token=))", false},
		{"nested closers innermost first", "( [token=])", false},
		{"literal bracket in an earlier code span", "Use `)` as the delimiter and leave `?room_token=` empty.", false},
		{"opener in an earlier code span", "Use `f(` and set `api_token=` later.", false},
		{"escaped backtick opens no code span", "The parser accepts \\` as a delimiter (leave ?api_token=) during setup.", false},

		// A mark that closes nothing is part of the value.
		{"closer with no opener", "token=)", true},
		{"closer whose opener is already closed", "(a) token=)", true},
		{"more closers than openers", "(token=))", true},
		{"closers out of order", "([ token=)]", true},
		{"bracket inside an open code span is literal", "`( token=)", true},
		{"escaped opener opens nothing", "\\( token=)", true},
		{"punctuation password after a closed aside", "[ok] (db) PASSWORD=)", true},
		{"stray closer earlier on the line", "1) step (token=)", true},
		{"code span already closed", "`a` then token=`", true},
		{"opener on an earlier line", "(\n?room_token=)", true},
		{"opener beyond the lookback", "(" + strings.Repeat("x ", 300) + "?room_token=)", true},
		{"lone full stop", "room_token=.", true},
		{"full stop before the closer", "(room_token=.)", true},

		// Any other character makes the whole value a credential.
		{"text after the closer", "(token=).x", true},
		{"symbol password", "PASSWORD=)(*&^%x", true},
		{"symbol password in parentheses", "(PASSWORD=)(*&^%x)", true},
		{"secret", "api_token=" + secret, true},
		{"secret with closer and full stop glued on", "(token=" + secret + ").", true},
		{"secret before the closer", "(?room_token=" + secret + ")", true},

		// Quoted values and decoded JSON fields are checked whole.
		{"double-quoted closer", `(token=")")`, true},
		{"single-quoted closer", `(token=')')`, true},
		{"decoded JSON field", `{"room_token":")"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.refused {
				assertPublishable(t, tc.name, tc.input)
				if err := ValidateContent("sessions/2026-12-19T10-00-devon-OxAbCd/summary.json", []byte(tc.input)); err != nil {
					t.Errorf("%s: summary refused: %v", tc.name, err)
				}
				return
			}
			out, found := RedactText(tc.input)
			if !slices.Contains(found, "sensitive-env-value") {
				t.Errorf("%s: value accepted as an empty assignment (%v)", tc.name, found)
			}
			if strings.Contains(out, secret) {
				t.Errorf("%s: secret survived redaction", tc.name)
			}
			if err := ValidateContent("sessions/2026-12-19T10-00-devon-OxAbCd/summary.json", []byte(tc.input)); err == nil {
				t.Errorf("%s: summary published", tc.name)
			}
		})
	}
}

// TestQuotedURLEndingInAnEmptyParameterIsNotACredential verifies that the quote
// closing a URL whose last parameter is empty is not read as that parameter's
// value, while a real value, one joined on after the quote, and an assignment
// later in the text are still credentials.
// Failure prevented: the acceptance step `the email should contain
// "/signup?recovery_token="` refuses the whole Attest archive that quotes it.
func TestQuotedURLEndingInAnEmptyParameterIsNotACredential(t *testing.T) {
	secret := syntheticAlnum("quoted-url/secret", 16)
	const step = `And the email should contain "/signup?recovery_token="`
	const escaped = `And the email should contain &quot;/signup?recovery_token=&quot;`
	for _, tc := range []struct {
		name    string
		input   string
		refused bool
	}{
		{"step text", step, false},
		{"step in a JSON field", `{"text":"And the email should contain \"/signup?recovery_token=\""}`, false},
		{"step before more lines with quotes", step + "\nWhen Violet opens \"Sign in\"\n", false},
		{"step in a report", `<span class="t">` + step + `</span><b class="ok">passed</b>`, false},
		{"escaped step in a report", "<span>" + escaped + "</span>", false},
		{"later parameter", `Open "https://sageox.ai/join?a=1&room_token="`, false},
		{"single quotes", `Open '/join?room_token='`, false},

		{"step before a date on its own line", step + "\n2026-12-30\n", false},
		{"step before a count in the next element", "<b>" + step + "</b><i>1234567890</i>", false},

		{"step before a word on its own line", step + "\nscreenshot\n", false},
		{"step before a bullet that quotes a label", step + "\n- \"Continue\" is shown\n", false},
		{"step before a plus bullet", step + "\n+ the page opens\n", false},
		{"wrapped value that starts with a plus", step + "\n+q7Vd2LxN9s\n", true},
		{"value concatenated on the next line and joined again", "url = \"/signup?recovery_token=\"\n  + \"" + secret + "\" + \"&a=1\";", true},
		{"short value concatenated on the next line", "url = \"/signup?recovery_token=\"\n  + \"abc123\";", true},
		{"lowercase value concatenated on the next line", "url = \"/signup?recovery_token=\"\n  + \"hunter\"\n", true},
		{"digits concatenated and joined again", "url = \"/signup?recovery_token=\"\n  + '482913' + \"&a=1\"", true},
		{"escaped short value concatenated in the next element", "<b>&quot;/signup?recovery_token=&quot;</b><i>+ &quot;abc123&quot;</i>", true},
		{"joined value with an apostrophe", "url = \"/signup?recovery_token=\"\n  + \"ab'cd\";", true},
		{"joined value with a space", "url = \"/signup?recovery_token=\"\n  + \"ab cd\"", true},
		{"joined value with an ampersand", "url = \"/signup?recovery_token=\"\n  + \"ab&cd\"", true},
		{"joined value with an escaped quote", "url = \"/signup?recovery_token=\"\n  + \"ab\\\"cd\"", true},
		{"joined value with angle brackets", "url = \"/signup?recovery_token=\"\n  + \"ab<cd>\"", true},
		{"joined value that looks like an assignment", "url = \"/signup?recovery_token=\"\n  + \"monkey=x\"", true},
		{"joined padded value", "url = \"/signup?recovery_token=\"\n  + \"q7Vd2LxN9sKf4TzB7vkeyQ==\"", true},
		{"wrapped padded value", "GET \"/signup?recovery_token=\"\nq7Vd2LxN9sKf4TzB7vkeyQ==\n", true},
		{"joined value after an empty string", "url = \"/signup?recovery_token=\"\n  + \"\" + \"q7Vd2LxN9s\"", true},
		{"joined value in parentheses", "url = \"/signup?recovery_token=\"\n  + (\"abc123\")", true},
		{"joined value before a comment", "url = \"/signup?recovery_token=\"\n  + \"abc123\" // reset", true},
		{"joined value that never closes", "url = \"/signup?recovery_token=\"\n  + \"abc123", true},
		{"joined value in backquotes", "url = \"/signup?recovery_token=\"\n  + `q7Vd2LxN9s`", true},
		{"escaped joined value with an apostrophe", "&#34;/signup?recovery_token=&#34;\n+ &#34;ab&#39;cd&#34;", true},
		{"step before a bullet that quotes two labels", step + "\n- \"Continue\" is shown, then \"Done\"\n", false},
		{"joined through a variable", "url = \"/signup?recovery_token=\"\n  " + ("+ x + \"abc123\""), true},
		{"joined with another operator", "url = \"/signup?recovery_token=\"\n  " + ("?? \"abc123\""), true},
		{"joined after a comment", "url = \"/signup?recovery_token=\"\n  " + ("// reset\n  + \"abc123\""), true},
		{"joined as a prefixed string", "url = \"/signup?recovery_token=\"\n  " + ("+ f\"abc123\""), true},
		{"adjacent string literal", "url = \"/signup?recovery_token=\"\n  " + ("\"abc123\""), true},
		{"joined string in a condition", "url = \"/signup?recovery_token=\"\n  " + ("+ \"abc123\" if x"), true},
		{"step before another step", step + "\n    And \"Continue\" is shown\n", false},
		{"step before the file that defines it", "<span>" + step + "</span><span title=\"source\">via business-actions/onboarding.md</span>", false},
		{"step before a pass mark", "<b>" + step + "</b><i>\u2713</i>", false},
		{"step before a duration with a unit", "<b>" + step + "</b><i>0 ms</i>", false},
		{"joined string in a comparison", "url = \"/signup?recovery_token=\"\n  + \"abc123\" is candidate", true},
		{"adjacent string in a comparison", "url = \"/signup?recovery_token=\"\n  \"abc123\" is candidate", true},
		{"step before a placeholder assignment", step + "\nAPI_TOKEN=${API_TOKEN}\n", false},
		{"step before a duration", "<b>" + step + "</b><i>1.2s</i>", false},
		{"quoted assignment on the next line", step + "\nDB_PASSWORD=\"" + secret + "\"", true},
		{"value concatenated on the next line", "url = \"/signup?recovery_token=\"\n  + \"" + secret + "\"", true},
		{"escaped value concatenated in the next element", "<b>&quot;/signup?recovery_token=&quot;</b><i>+ &quot;" + secret + "&quot;</i>", true},
		{"value concatenated with a dot on the next line", "$url = \"/signup?recovery_token=\"\n  . \"" + secret + "\"", true},
		{"assignment after a URL whose parameter is not sensitive", "GET \"/signup?keyboard=\"\n    DB_PASSWORD=abcdefg1", true},
		{"assignment alone on the next line", step + "\nDB_PASSWORD=abcdefg1", true},
		{"letters-only value wrapped to the next line", step + "\nqVdLxNsKfTzB\n", true},
		{"value with symbols wrapped to the next line", step + "\nab@cd!ef:g1\n", true},
		{"value in the URL", `contain "/signup?recovery_token=` + secret + `"`, true},
		{"value glued after the quote", `curl "/signup?recovery_token="` + secret, true},
		{"value concatenated after the quote", `url = "/signup?recovery_token=" + "` + secret + `"`, true},
		{"quoted value with no URL string open", `/signup?recovery_token="` + secret + `"`, true},
		{"unmatched quote with no URL string open", `/signup?recovery_token="`, true},
		{"different quote", `open '/signup?recovery_token="`, true},
		{"not a URL parameter", `set "API_TOKEN="`, true},
		{"opener beyond the lookback", `open "/` + strings.Repeat("x", 300) + `?room_token="`, true},
		{"value wrapped to the next line", `GET "/signup?recovery_token="` + "\n" + secret + "\n", true},
		{"short value wrapped to the next line", `GET "/signup?recovery_token="` + "\n" + "abcdefg1\n", true},
		{"quoted value wrapped to the next line", `GET "/signup?recovery_token="` + "\n  \"abcdefg1\"\n", true},
		{"value in the next element", `<b>GET "/signup?recovery_token="</b><i>abcdefg1</i>`, true},
		{"assignment after a wrapped value", `GET "/signup?recovery_token="` + "\nabcdefg1\nDB_PASSWORD=\"" + secret + "\"", true},
		{"assignment on the next line", step + "\nDB_PASSWORD=\"" + secret + "\"", true},
		{"assignment later in a report", "<b>" + step + `</b><i>DB_PASSWORD="` + secret + `"</i>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.refused {
				assertPublishable(t, tc.name, tc.input)
				return
			}
			out, found := RedactText(tc.input)
			if len(found) == 0 {
				t.Errorf("%s: credential accepted", tc.name)
			}
			// A joined value is refused, not masked.
			if tc.name != "value concatenated after the quote" && (strings.Contains(out, secret) || strings.Contains(out, "q7Vd2LxN9s")) {
				t.Errorf("%s: secret survived redaction", tc.name)
			}
		})
	}
}
