package secretguard

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestCompleteUpstreamCatalog(t *testing.T) {
	var c config
	if err := toml.Unmarshal(bundledCatalog, &c); err != nil {
		t.Fatal(err)
	}
	if bundled.RuleCount() != len(c.Rules) || len(c.Rules) == 0 {
		t.Fatal("upstream rule missing")
	}
	seen := map[string]bool{}
	for _, r := range bundled.rules {
		seen[r.id] = true
	}
	for _, id := range []string{"generic-api-key", "pkcs12-file", "aws-access-token", "gcp-api-key", "openai-api-key", "airtable-personnal-access-token"} {
		if !seen[id] {
			t.Fatalf("rule %s missing", id)
		}
	}
}
func TestRulesFailClosed(t *testing.T) {
	for _, cfg := range []string{"", "[[rules]]\nid='bad'", "[[rules]]\nid='bad'\nregex='['", "[[rules]]\nid='bad'\nregex='ok'\nfutureMode=true", "[[rules]]\nid='bad'\nregex='ok'\nsecretGroup=2", "[[rules]]\nid='same'\nregex='a'\n[[rules]]\nid='same'\nregex='b'"} {
		if _, err := NewRules([]byte(cfg)); err == nil {
			t.Fatal("invalid catalog accepted")
		}
	}
	var missing *RuleSet
	err := missing.ValidateContent("raw.jsonl", []byte("clean"))
	if err == nil {
		t.Fatal("missing guard accepted")
	}
	var refused *RefusedError
	if errors.As(err, &refused) {
		t.Fatal("a missing catalog is not a refusal: callers retry it")
	}
}
func TestContextualSecretsAndJSONEncoding(t *testing.T) {
	secret := "syntheticOpaqueSentinel-73xyAZ/+=-not-a-provider-prefix"
	plain := fmt.Sprintf("helm template chart --set extraEnv[2].value='%s' --set extraEnv[2].name=MAILLAB_API_KEY --set extraEnv[3].name=REGION --set extraEnv[3].value=us-example-1", secret)
	values := []string{plain, "MAILLAB_API_KEY=" + secret, fmt.Sprintf(`{"name":"MAILLAB_API_KEY","value":%q,"region":"us-example-1"}`, secret)}
	for i := 0; i < 4; i++ {
		encoded, _ := json.Marshal(map[string]any{"output": values[len(values)-1]})
		values = append(values, string(encoded))
	}
	unicode := strings.ReplaceAll(values[2], "synthetic", `\u0073ynthetic`)
	values = append(values, unicode)
	for i, input := range values {
		out, found := RedactText(input)
		if len(found) == 0 || strings.Contains(out, secret) || strings.Contains(out, `\u0073ynthetic`) {
			t.Errorf("case %d: secret not removed", i)
		}
		if ValidateContent("raw.jsonl", []byte(input)) == nil {
			t.Errorf("case %d: publication accepted", i)
		}
		if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
			t.Errorf("case %d: redacted output rejected: %v", i, err)
		}
	}
	out, _ := RedactText(plain)
	if !strings.Contains(out, "us-example-1") {
		t.Fatal("benign Helm field lost")
	}
}

func TestJSONPropertyContext(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"sentryAuthToken", strings.Repeat("0123456789abcdef", 4)},
		{"apiKey", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
		// Contextual detection must not depend on a sensitive-name heuristic
		// or the generic API-key rule's entropy threshold.
		{"sentry", strings.Repeat("01234567", 8)},
	} {
		t.Run(tc.key, func(t *testing.T) {
			plain := fmt.Sprintf(`{%q:%q,"region":"us-example-1"}`, tc.key, tc.value)
			escaped := fmt.Sprintf(`{"\u%04x%s":"\u%04x%s","region":"us-example-1"}`, tc.key[0], tc.key[1:], tc.value[0], tc.value[1:])
			nested := `{"results":[` + escaped + `]}`
			encoded, err := json.Marshal(map[string]string{"content": nested})
			if err != nil {
				t.Fatal(err)
			}
			jsonl, err := json.Marshal(map[string]string{"tool_output": escaped + "\n" + escaped + "\n"})
			if err != nil {
				t.Fatal(err)
			}
			quoted, err := json.Marshal(map[string]string{tc.key: `"` + tc.value + `"`, "region": "us-example-1"})
			if err != nil {
				t.Fatal(err)
			}
			mixed, err := json.Marshal(map[string]string{tc.key: tc.value + "\n" + `{"region":"us-example-1"}`, "region": "us-example-1"})
			if err != nil {
				t.Fatal(err)
			}
			for i, input := range []string{plain, escaped, nested, string(encoded), string(jsonl), string(quoted), string(mixed)} {
				out, found := RedactText(input)
				if len(found) == 0 || strings.Contains(out, tc.value[1:]) || !strings.Contains(out, replacement) {
					t.Errorf("case %d: contextual credential survived", i)
				}
				if !json.Valid([]byte(out)) || !strings.Contains(out, "us-example-1") {
					t.Errorf("case %d: JSON framing or benign sibling lost", i)
				}
				if ValidateContent("raw.jsonl", []byte(input)) == nil {
					t.Errorf("case %d: publication accepted", i)
				}
				if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
					t.Errorf("case %d: redacted output rejected: %v", i, err)
				}
			}
		})
	}
	benign := `{"apiKey":"documented-placeholder","sentryAuthToken":"<token>","note":"sentry discussion","buildHash":"` + strings.Repeat("0123456789abcdef", 4) + `"}`
	if out, found := RedactText(benign); out != benign || len(found) != 0 {
		t.Fatal("benign values changed or a sibling supplied credential context")
	}
}

func TestJSONPropertyContextInArrays(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"sourcegraphTokens", strings.Repeat("0123456789abcdef", 2) + "01234567"},
		{"sentryAuthTokens", strings.Repeat("0123456789abcdef", 4)},
		{"apiKeys", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
		{"X-Auth", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
		{"X-Access", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			direct, err := json.Marshal(map[string]any{tc.key: []string{tc.value, "us-example-1"}})
			if err != nil {
				t.Fatal(err)
			}
			encodedList, err := json.Marshal([]string{tc.value, "us-example-1"})
			if err != nil {
				t.Fatal(err)
			}
			jsonEncoded, err := json.Marshal(map[string]any{tc.key: string(encodedList)})
			if err != nil {
				t.Fatal(err)
			}
			nested, err := json.Marshal(map[string]any{tc.key: [][]string{{tc.value, "us-example-1"}}})
			if err != nil {
				t.Fatal(err)
			}
			for i, input := range []string{string(direct), string(jsonEncoded), string(nested)} {
				out, found := RedactText(input)
				if len(found) == 0 || strings.Contains(out, tc.value[1:]) || !strings.Contains(out, replacement) {
					t.Errorf("case %d: array contextual credential survived", i)
				}
				if !json.Valid([]byte(out)) || !strings.Contains(out, "us-example-1") {
					t.Errorf("case %d: JSON framing or benign sibling lost", i)
				}
				if ValidateContent("raw.jsonl", []byte(input)) == nil {
					t.Errorf("case %d: publication accepted", i)
				}
				if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
					t.Errorf("case %d: redacted output rejected: %v", i, err)
				}
			}
		})
	}
	benignCommits, _ := json.Marshal(map[string]any{"produced_commits": []string{commitSHA("arr")}})
	assertPublishable(t, "benign commit array", string(benignCommits))
	benignEncodedList, _ := json.Marshal([]string{commitSHA("arr-encoded")})
	benignEncodedCommits, _ := json.Marshal(map[string]any{"produced_commits": string(benignEncodedList)})
	assertPublishable(t, "benign encoded commit array", string(benignEncodedCommits))
	rbac := `{"apiGroups":["scheduling.k8s.io"],"resources":["priorityclasses"]}`
	assertPublishable(t, "kubernetes RBAC apiGroups", rbac)
	rbacWrapped, _ := json.Marshal(map[string]any{"type": "tool", "tool_output": rbac})
	assertPublishable(t, "kubernetes RBAC apiGroups in tool_output", string(rbacWrapped))
	assertPublishable(t, "kubernetes apiGroupNames", `{"apiGroupNames":["scheduling.k8s.io"]}`)
	assertPublishable(t, "EC2 NetworkInsightsAccessScopeIds", `{"NetworkInsightsAccessScopeIds":["nis-07e26bc3fa980d415"]}`)
}

func TestJSONPropertyContextKeepsEmbeddedJSONStructured(t *testing.T) {
	record, err := json.Marshal(map[string]string{"input": "check the sourcegraph rule", "output": "commit " + commitSHA("elsewhere")})
	if err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(json.RawMessage(record), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]string{
		"object":           string(record),
		"formatted object": string(pretty),
		"array":            "[" + string(record) + "]",
		"JSONL":            string(record) + "\n" + string(record) + "\n",
		"mixed lines":      string(record) + "\ncompleted\n" + string(record),
	} {
		t.Run(name, func(t *testing.T) {
			for depth := 0; depth < 3; depth++ {
				encoded, err := json.Marshal(map[string]string{"type": "tool", "tool_output": input})
				if err != nil {
					t.Fatal(err)
				}
				input = string(encoded)
				assertPublishable(t, fmt.Sprintf("depth %d", depth), input)
			}
		})
	}
}

func TestJSONPropertyContextInCatalogDelta(t *testing.T) {
	rules, err := NewRules([]byte(`[[rules]]
id = 'contextual-provider'
regex = 'providerLabel":"(opaque"segment\\tail|documented)"'
[[rules.allowlists]]
regexes = ['^documented$']
`))
	if err != nil {
		t.Fatal(err)
	}
	// Both the key and the quoted/backslashed value need escape normalization.
	input := `{"provider\u004cabel":"opaque\"segment\\tail","region":"us-example-1"}`
	if err := ValidateContent("raw.jsonl", []byte(input)); err != nil {
		t.Fatal("fixture must require the added contextual rule")
	}
	for _, s := range []*RuleSet{rules, rules.Delta(Bundled())} {
		out, found := s.RedactText(input)
		if !slices.Contains(found, "contextual-provider") || strings.Contains(out, "opaque") || !json.Valid([]byte(out)) {
			t.Fatal("decoded contextual rule bypassed")
		}
		if s.ValidateContent("raw.jsonl", []byte(input)) == nil || s.ValidateContent("raw.jsonl", []byte(out)) != nil {
			t.Fatal("contextual capture and publication disagree")
		}
		benign := `{"providerLabel":"documented"}`
		if out, found := s.RedactText(benign); out != benign || len(found) != 0 {
			t.Fatal("contextual scan ignored the rule allowlist")
		}
	}
}

func TestDirectEnvBareAndPrefixedNames(t *testing.T) {
	if directEnv.NumSubexp() != 2 {
		t.Fatal("assignment matcher must capture only name and value")
	}
	for _, name := range []string{
		"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "CREDENTIALS",
		"API_TOKEN", "DATABASE_PASSWORD", "SERVICE_CREDENTIAL", "PASSWORD_FILE",
		"password", "ToKeN", "SERVICE_SECRET_KEY",
	} {
		t.Run(name, func(t *testing.T) {
			if !sensitiveName(name) {
				t.Fatal("fixture must be a sensitive name")
			}
			for _, value := range []string{"bud", "fablefable"} {
				assignments := []string{
					name + "=" + value,
					name + "='" + value + "'", name + `="` + value + `"`,
				}
				if !isBareAmbiguousWord(name) {
					assignments = append(assignments, name+" \t=\t "+value)
				}
				if !isBareAmbiguousWord(name) || isAllUpperASCII(name) {
					assignments = append(assignments, name+": "+value, name+"\t :\t"+value)
				}
				for _, assignment := range assignments {
					text := "command output: " + assignment + "\nfinished"
					encoded, err := json.Marshal(map[string]any{"tool_output": text})
					if err != nil {
						t.Fatal(err)
					}
					for _, input := range []string{text, string(encoded)} {
						out, found := RedactText(input)
						if strings.Contains(out, value) || !slices.Contains(found, "sensitive-env-value") {
							t.Errorf("assignment not redacted: %q (%v)", input, found)
						}
						if ValidateContent("raw.jsonl", []byte(input)) == nil {
							t.Errorf("publication accepted assignment: %q", input)
						}
						if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
							t.Errorf("redacted assignment refused: %v", err)
						}
					}
				}
			}
		})
	}
}

func TestDirectEnvHeadingsDoNotConsumeAssignments(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		for _, heading := range []string{"KEY:", "TOKEN:", "SECRET:", "PASSWORD:", "CREDENTIAL=", "API_TOKEN:"} {
			text := heading + newline + "  PASSWORD: fablefable" + newline + "  TOKEN=bud"
			want := heading + newline + "  PASSWORD=[REDACTED_SECRET]" + newline + "  TOKEN=[REDACTED_SECRET]"
			encoded, err := json.Marshal(map[string]any{"tool_output": text})
			if err != nil {
				t.Fatal(err)
			}
			for _, input := range []string{text, string(encoded)} {
				out, found := RedactText(input)
				if input != text {
					var record map[string]string
					if err := json.Unmarshal([]byte(out), &record); err != nil {
						t.Fatal(err)
					}
					if record["tool_output"] != want {
						t.Errorf("heading consumed an assignment: %q", record["tool_output"])
					}
				} else if out != want {
					t.Errorf("heading consumed an assignment: %q", out)
				}
				if !slices.Contains(found, "sensitive-env-value") {
					t.Errorf("assignment not detected: %q", input)
				}
				if ValidateContent("raw.jsonl", []byte(input)) == nil {
					t.Errorf("publication accepted assignment: %q", input)
				}
				if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
					t.Errorf("redacted assignment refused: %v", err)
				}
			}
		}
	}
}

func TestDirectEnvWorkflowPermissionsAndFlags(t *testing.T) {
	for _, assignment := range []string{
		"TOKEN=bud", "--token=bud", "--password=bud", "--api-token=bud", "--access_token=bud",
	} {
		text := "permissions:\n  id-token: write\n  contents: read\n" + assignment
		encoded, err := json.Marshal(map[string]any{"tool_output": text})
		if err != nil {
			t.Fatal(err)
		}
		for _, input := range []string{text, string(encoded)} {
			out, found := RedactText(input)
			if !strings.Contains(out, "id-token: write") {
				t.Errorf("workflow permission changed: %q", out)
			}
			if strings.Contains(out, "bud") || !slices.Contains(found, "sensitive-env-value") {
				t.Errorf("assignment not redacted: %q (%v)", input, found)
			}
			if ValidateContent("raw.jsonl", []byte(input)) == nil {
				t.Errorf("publication accepted assignment: %q", input)
			}
			if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
				t.Errorf("redacted assignment refused: %v", err)
			}
		}
	}
}

func TestDirectEnvPlaceholdersAndUnrelatedText(t *testing.T) {
	for _, input := range []string{
		`PASSWORD=<password> TOKEN=${TOKEN} KEY=$KEY SECRET=[REDACTED_SECRET]`,
		`PASSWD=${PASSWD} CREDENTIAL=[REDACTED] CREDENTIALS=<credentials>`,
		`TOKEN="" PASSWORD='' API_TOKEN='' DATABASE_PASSWORD=""`,
		`{"tool_output":"TOKEN=\"\" PASSWORD=''"}`,
		"permissions:\n  id-token: write\n  contents: read",
		`monkey=bud tokenizer=bud secretive=bud PASSWORDS=bud`,
		`{"tool_output":"PASSWORD=<password> TOKEN=${TOKEN}"}`,
		`{"name":"PASSWORD","value":"${PASSWORD}"}`,
		`{"TOKEN":"<token>"}`,
		`if (e.key === "Escape") {}`,
		`if (e.key == "Escape") {}`,
		`if(e.key==='Escape'){}`,
		`if(e.key=="Escape"){closeDialog();}`,
		`{"tool_output":"if(e.key==\"Escape\"){closeDialog();}"}`,
		`e.key===null`,
		`{"tool_output":"e.key===null"}`,
		`key := newId()`,
		`const KEY = "ox-plan-fb:" + slug;`,
		`const MAP={secret:1};`,
		`port.send({ type: "key", key: "Escape" });`,
		`<body data-review-token="">`,
	} {
		if out, found := RedactText(input); out != input || len(found) != 0 {
			t.Errorf("benign input changed: %q (%v)", input, found)
		}
		if err := ValidateContent("raw.jsonl", []byte(input)); err != nil {
			t.Errorf("benign input refused: %v", err)
		}
	}
}

// Session titles and summaries put a colon after "password" or "credentials"
// with no credential behind it. Refusing that prose holds an ordinary session
// back from the Ledger; the second half pins what must stay refused.
func TestDirectEnvProseAfterPasswordColon(t *testing.T) {
	for _, input := range []string{
		"Reset password: explain the flow",
		"Fix forgot password: send the email again",
		"Rotating deploy credentials: traced the problem to its cause, made the fix",
		"Password: Explain how the reset works",
		"Reset password: handle expired links",
		"# Credentials: document how each one rotates\nPlain notes",
	} {
		encoded, err := json.MarshalIndent(map[string]any{"title": input}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{input, string(encoded)} {
			if out, found := RedactText(text); out != text || len(found) != 0 {
				t.Errorf("prose changed: %q -> %q (%v)", text, out, found)
			}
			if err := ValidateContent("meta.json", []byte(text)); err != nil {
				t.Errorf("prose refused: %q: %v", text, err)
			}
		}
	}
	for _, tc := range []struct{ name, input, secret string }{
		{"value ends the line", "password: fablefable\nthe next line", "fablefable"},
		{"words that can follow a password", "password: fablefable on staging", "fablefable"},
		{"a clause about the password", "password: fablefable that still works", "fablefable"},
		{"second credential", "password: fablefable and user: bob", "fablefable"},
		{"an article after the password", "password: fablefable the old one", "fablefable"},
		{"an annotated password", "password: swordfish the current production login", "swordfish"},
		{"a listed verb alone", "password: explain\nthe next line", "explain"},
		{"digits", "password: fable99 the old one", "fable99"},
		{"mixed case", "password: FableFable the old one", "FableFable"},
		{"quoted", `password: "fablefable" the old one`, "fablefable"},
		{"equals sign", "password=fablefable the old one", "fablefable"},
		{"no space after the colon", "password:fablefable the old one", "fablefable"},
		{"upper-case name", "PASSWORD: fablefable the old one", "fablefable"},
		{"prefixed name", "db_password: fablefable the old one", "fablefable"},
		{"flag", "--password: fablefable the old one", "fablefable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, found := RedactText(tc.input)
			if strings.Contains(out, tc.secret) || !slices.Contains(found, "sensitive-env-value") {
				t.Errorf("assignment not redacted: %q -> %q (%v)", tc.input, out, found)
			}
			if ValidateContent("raw.jsonl", []byte(tc.input)) == nil {
				t.Errorf("publication accepted assignment: %q", tc.input)
			}
		})
	}
}

func TestDirectEnvLeadingEqualsCredentialValues(t *testing.T) {
	const secret = "opaqueLeadingEq93xY"
	for _, input := range []string{
		"PASSWORD==" + secret,
		"PASSWORD = =" + secret,
		"PASSWORD: =" + secret,
		"TOKEN==" + secret,
		"API_KEY==" + secret,
		"password==" + secret,
	} {
		out, found := RedactText(input)
		if strings.Contains(out, secret) || !slices.Contains(found, "sensitive-env-value") {
			t.Errorf("leading-equals credential not redacted: %q -> %q (%v)", input, out, found)
		}
		if ValidateContent("raw.jsonl", []byte(input)) == nil {
			t.Errorf("publication accepted leading-equals credential: %q", input)
		}
		if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
			t.Errorf("redacted leading-equals credential refused: %v", err)
		}
	}
}

func TestUpstreamKeywordsCannotSuppressBareToken(t *testing.T) {
	token := "patABCDEFGHIJKLMN." + strings.Repeat("0123456789abcdef", 4)
	out, names := RedactText("standalone " + token)
	if strings.Contains(out, token) || len(names) == 0 {
		t.Fatal("keyword hint bypassed detector")
	}
}

func TestSecretGroupSelection(t *testing.T) {
	const alternatives = `left:(left[a-z]+)|right:(right[a-z]+)`
	for _, tc := range []struct {
		name, regex, input, want string
		group                    int
	}{
		{"implicit alternatives", alternatives, "left:leftvalue right:rightvalue", "left:" + replacement + " right:" + replacement, 0},
		{"explicit first", alternatives, "left:leftvalue right:rightvalue", "left:" + replacement + " right:rightvalue", 1},
		{"explicit second", alternatives, "left:leftvalue right:rightvalue", "left:leftvalue right:" + replacement, 2},
		{"explicit unmatched", alternatives, "right:rightvalue", "right:rightvalue", 1},
		{"empty capture", `(a*)(b+)`, "bbb", replacement, 0},
		{"no captures", `wholematch`, "wholematch", replacement, 0},
		{"no participating captures", `(absent)?present`, "present", replacement, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewRules([]byte(fmt.Sprintf("[[rules]]\nid='capture-test'\nregex='''%s'''\nsecretGroup=%d\n", tc.regex, tc.group)))
			if err != nil {
				t.Fatal(err)
			}
			out, found := s.RedactText(tc.input)
			if out != tc.want || (len(found) > 0) != (tc.want != tc.input) {
				t.Fatalf("unexpected capture selection: output %q, findings %v", out, found)
			}
		})
	}
}

func TestAtlassianTokens(t *testing.T) {
	standalone := "ATATT3" + syntheticToken("atlassian", 186)
	legacy := syntheticAlnum("atlassian-legacy", 20) + syntheticHex("atlassian-legacy", 4)
	for _, tc := range []struct {
		name, input, secret string
	}{
		{"standalone", standalone, standalone},
		{"prose", "before " + standalone + " after", standalone},
		{"quoted", "'" + standalone + "';", standalone},
		{"escaped newline", standalone + `\n`, standalone},
		{"atlassian assignment", "Atlassian = '" + legacy + "';", legacy},
		{"confluence assignment", "Confluence = '" + legacy + "';", legacy},
		{"jira assignment", "JIRA = '" + legacy + "';", legacy},
		{"JSONL content", fmt.Sprintf("{\"content\":%q}\n{\"content\":\"ordinary notes\"}\n", standalone), standalone},
		{"JSONL tool output", fmt.Sprintf("{\"tool_output\":%q}\n", standalone), standalone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, found := RedactText(tc.input)
			if strings.Contains(out, tc.secret) || !slices.Contains(found, "atlassian-api-token") {
				t.Fatalf("Atlassian credential not redacted: findings %v", found)
			}
			if tc.name != "JSONL content" && tc.name != "JSONL tool output" && out != strings.ReplaceAll(tc.input, tc.secret, replacement) {
				t.Fatal("redaction changed surrounding text")
			}
			err := ValidateContent("raw.jsonl", []byte(tc.input))
			var refused *RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("expected credential refusal, got %v", err)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Fatal("refusal exposed credential")
			}
			if err := ValidateContent("raw.jsonl", []byte(out)); err != nil {
				t.Fatalf("redacted content refused: %v", err)
			}
		})
	}
}

func TestRefreshedCatalogIsAdditiveAndImmutable(t *testing.T) {
	rule := []byte("[[rules]]\nid='new-provider'\nregex='newkey_[A-Z0-9]{12}'\n")
	s, err := NewRules(rule)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rule {
		rule[i] = 'x'
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, names := s.RedactText("newkey_ABCDEFGHIJ12")
			if strings.Contains(out, "newkey_") || len(names) != 1 {
				t.Error("new rule not enforced")
			}
		}()
	}
	wg.Wait()
	if s.CatalogHash() == CatalogHash() {
		t.Fatal("catalog identities equal")
	}
}
func TestPathOnlyRuleAndErrorPrivacy(t *testing.T) {
	var refused *RefusedError
	if err := ValidateContent("archive.p12", []byte("opaque binary")); !errors.As(err, &refused) {
		t.Fatal("path-only upstream rule bypassed or not reported as a refusal")
	}
	secret := "opaqueSentinel72w89qq"
	err := ValidateContent("sensitive-name-"+secret, []byte("MAILLAB_API_KEY="+secret))
	if !errors.As(err, &refused) || strings.Contains(err.Error(), secret) {
		t.Fatal("error exposed content, accepted a secret, or was not reported as a refusal")
	}
}

func gzipForScanTest(t *testing.T, content, comment string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Comment = comment
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestValidateGzipContent(t *testing.T) {
	current, err := NewRules(append(bytes.Clone(bundledCatalog), "\n[[rules]]\nid='future-format'\nregex='future_[a-z]{8}'\n"...))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, secret string
		rules        *RuleSet
	}{
		{"bundled", "AKIA" + "QWERTYUIOPASDFGH", bundled},
		{"current-only", "future_qzxwvjkp", current.Delta(bundled)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Repetition forces compression rather than a stored DEFLATE block
			// that would leave this short credential visible in the wire bytes.
			plain := strings.Repeat("{\"content\":\"ordinary notes\"}\n", 16) + fmt.Sprintf("{\"content\":%q}\n", tc.secret)
			if tc.rules.ValidateContent("blob", []byte(plain)) == nil {
				t.Fatal("fixture must contain a detected plaintext credential")
			}
			data := gzipForScanTest(t, plain, "")
			if _, found := tc.rules.RedactText(string(data)); len(found) != 0 {
				t.Fatal("fixture must hide the credential from the wire-byte scan")
			}
			for _, name := range []string{"trace-spans.jsonl.gz", "trace-events.jsonl.gz", "blob", "attachment.bin"} {
				var refused *RefusedError
				if err := tc.rules.ValidateContent(name, data); !errors.As(err, &refused) || strings.Contains(err.Error(), tc.secret) {
					t.Fatalf("%s: compressed credential accepted or exposed: %v", name, err)
				}
			}
		})
	}
	clean := gzipForScanTest(t, "ordinary notes\n", "")
	if err := ValidateContent("blob", clean); err != nil {
		t.Fatal(err)
	}
	if err := ValidateContent("not-really-gzip.gz", []byte("ordinary notes")); err != nil {
		t.Fatal(err)
	}
	secret := "AKIA" + "QWERTYUIOPASDFGH"
	for _, data := range [][]byte{
		// Retain the original-byte scan, including optional gzip headers.
		gzipForScanTest(t, "ordinary notes", secret),
		// Scan every member, not just the clean first one.
		append(bytes.Clone(clean), gzipForScanTest(t, strings.Repeat("ordinary notes\n", 16)+secret, "")...),
	} {
		var refused *RefusedError
		if err := ValidateContent("blob", data); !errors.As(err, &refused) {
			t.Fatalf("gzip credential accepted: %v", err)
		}
	}
}

func TestValidateGzipFailsClosed(t *testing.T) {
	clean := gzipForScanTest(t, "ordinary notes", "private header text")
	badChecksum := bytes.Clone(clean)
	badChecksum[len(badChecksum)-8] ^= 1
	for name, data := range map[string][]byte{
		"header":      {0x1f, 0x8b},
		"truncated":   clean[:len(clean)-1],
		"checksum":    badChecksum,
		"trailing":    append(bytes.Clone(clean), "junk"...),
		"late member": append(bytes.Clone(clean), clean[:len(clean)-1]...),
	} {
		t.Run(name, func(t *testing.T) {
			for _, validate := range []func(string, []byte) error{ValidateContent, ValidateTraceContent} {
				var refused *RefusedError
				if err := validate("blob", data); !errors.As(err, &refused) || strings.Contains(err.Error(), "private header text") {
					t.Fatalf("malformed gzip accepted or exposed: %v", err)
				}
			}
		})
	}
}

func TestValidateTraceAttributes(t *testing.T) {
	for _, tc := range []struct {
		name, attribute string
		refuse          bool
	}{
		{"session label", `{"key":"session.id","value":{"stringValue":"recording-id"}}`, false},
		{"array", `{"key":"http.methods","value":{"arrayValue":{"values":[{"stringValue":"GET"},{"stringValue":"POST"}]}}}`, false},
		{"map", `{"key":"metadata","value":{"kvlistValue":{"values":[{"key":"session.id","value":{"stringValue":"recording-id"}}]}}}`, false},
		{"credential label", `{"key":"AKIAQWERTYUIOPASDFGH","value":{"stringValue":"ordinary"}}`, true},
		{"credential value", `{"key":"session.id","value":{"stringValue":"AKIAQWERTYUIOPASDFGH"}}`, true},
		{"escaped credential", `{"key":"session.id","value":{"stringValue":"\u0041KIAQWERTYUIOPASDFGH"}}`, true},
		{"sensitive attribute", `{"key":"api.key","value":{"stringValue":"opaque-value"}}`, true},
		{"sensitive array", `{"key":"access_token","value":{"arrayValue":{"values":[{"stringValue":"opaque-value"}]}}}`, true},
		{"sensitive array with extra metadata", `{"key":"access_token","value":{"arrayValue":{"values":[{"stringValue":"opaque-value"}],"extra":"meta"}}}`, true},
		{"sensitive outer map", `{"key":"password","value":{"kvlistValue":{"values":[{"key":"ordinary","value":{"stringValue":"opaque-value"}}]}}}`, true},
		{"sensitive outer map with extra metadata", `{"key":"password","value":{"kvlistValue":{"values":[{"key":"ordinary","value":{"stringValue":"opaque-value"}}],"extra":"meta"}}}`, true},
		{"sensitive inner map", `{"key":"metadata","value":{"kvlistValue":{"values":[{"key":"api_key","value":{"stringValue":"opaque-value"}}]}}}`, true},
		{"nested generic JSON", `{"key":"metadata","value":{"stringValue":"{\"key\":\"opaque-value\"}"}}`, true},
		{"generic key field", `{"key":"opaque-value"}`, true},
		{"unknown typed value", `{"key":"opaque-value","value":{"unknown":"ordinary"}}`, true},
		{"duplicate attribute key", `{"key":"api_key","key":"session.id","value":{"stringValue":"opaque-value"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"attributes":[` + tc.attribute + `]}]}]}]}` + "\n"
			for _, data := range [][]byte{[]byte(plain), gzipForScanTest(t, plain+plain, "")} {
				err := ValidateTraceContent("blob", data)
				if tc.refuse {
					var refused *RefusedError
					if !errors.As(err, &refused) {
						t.Fatalf("credential or ambiguous content accepted: %v", err)
					}
				} else if err != nil {
					t.Fatalf("ordinary trace attribute refused: %v", err)
				}
				// Neither a filename nor an OTLP-shaped object selects trusted
				// trace context for generic content.
				if err := ValidateContent("trace-spans.jsonl.gz", data); err == nil {
					t.Fatal("generic JSON key handling changed")
				}
			}
		})
	}

	t.Run("non-OTLP and non-attribute objects stay refused", func(t *testing.T) {
		for _, tc := range []struct {
			name, payload string
		}{
			{"bare attributes envelope", `{"attributes":[{"key":"session.id","value":{"stringValue":"recording-id"}}]}` + "\n"},
			{"bare key-value object", `{"key":"session.id","value":{"stringValue":"recording-id"}}` + "\n"},
			{"extra top-level field", `{"resourceSpans":[],"extra":{"key":"session.id","value":{"stringValue":"recording-id"}}}` + "\n"},
			{"custom field inside resourceSpans", `{"resourceSpans":[{"custom":{"key":"session.id","value":{"stringValue":"recording-id"}}}]}` + "\n"},
			{"custom field inside span", `{"resourceSpans":[{"scopeSpans":[{"spans":[{"custom":{"key":"session.id","value":{"stringValue":"recording-id"}}}]}]}]}` + "\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, data := range [][]byte{[]byte(tc.payload), gzipForScanTest(t, tc.payload, "")} {
					var refused *RefusedError
					if err := ValidateTraceContent("blob", data); !errors.As(err, &refused) {
						t.Fatalf("non-OTLP structure accepted by ValidateTraceContent: %v", err)
					}
				}
			})
		}
	})

	t.Run("resourceLogs and nested OTLP containers", func(t *testing.T) {
		plain := `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"ox"}}]},"scopeLogs":[{"scope":{"attributes":[{"key":"scope.name","value":{"stringValue":"test"}}]},"logRecords":[{"attributes":[{"key":"session.id","value":{"stringValue":"recording-id"}}],"body":{"kvlistValue":{"values":[{"key":"event.name","value":{"stringValue":"turn"}}]}}}]}]}]}` + "\n"
		for _, data := range [][]byte{[]byte(plain), gzipForScanTest(t, plain, "")} {
			if err := ValidateTraceContent("trace-events.jsonl.gz", data); err != nil {
				t.Fatalf("valid resourceLogs refused: %v", err)
			}
		}
	})

	t.Run("sanitized prototype fixture", func(t *testing.T) {
		fixture, err := os.ReadFile("../trace/materialize/testdata/prototype-443.jsonl.gz")
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		if err := ValidateTraceContent("trace-spans.jsonl.gz", fixture); err != nil {
			t.Fatalf("sanitized prototype fixture refused: %v", err)
		}
	})
}

func TestDecodeGzipScanLimit(t *testing.T) {
	// Concatenated members must share a single decoded-size budget.
	member := gzipForScanTest(t, strings.Repeat(" ", maxDecodedScanBytes/2), "")
	data := append(bytes.Clone(member), member...)
	decoded, err := decodeGzipForScan(data)
	if err != nil || len(decoded) != maxDecodedScanBytes {
		t.Fatalf("content at the scan limit refused: %v", err)
	}
	data = append(data, gzipForScanTest(t, " ", "")...)
	var refused *RefusedError
	if decoded, err := decodeGzipForScan(data); !errors.As(err, &refused) || decoded != nil {
		t.Fatalf("oversized gzip accepted or partially returned: %v", err)
	}
}

func TestBenignJSONFramingAndNumbersPreserved(t *testing.T) {
	input := `{"seq":9007199254740993,"type":"tool","call_id":"call-1","name":"REGION","value":"us-example-1"}`
	out, found := RedactText(input)
	if out != input || len(found) != 0 {
		t.Fatal("benign wire payload changed")
	}
}

func TestJSONLDoesNotSkipEncodedSecretsOrKeys(t *testing.T) {
	token := "oxp_" + strings.Repeat("Ab3z", 8)
	encoded := strings.ReplaceAll(token, "oxp_", `\u006fxp_`)
	data := fmt.Sprintf("{\"type\":\"user\",\"content\":\"safe\"}\n{\"content\":\"%s\"}\n", encoded)
	if ValidateContent("raw.jsonl", []byte(data)) == nil {
		t.Fatal("JSONL Unicode escape bypass")
	}
	keyed := fmt.Sprintf(`{%q:"benign"}`, token)
	if ValidateContent("raw.jsonl", []byte(keyed)) == nil {
		t.Fatal("JSON key bypass")
	}
	out, _ := RedactText(data)
	if ValidateContent("raw.jsonl", []byte(out)) != nil || strings.Contains(out, "Ab3z") {
		t.Fatal("JSONL redaction failed")
	}
}
func TestEntropyPreservesBenignAssignmentsButNotSecretEnv(t *testing.T) {
	input := "key2=allowed_value"
	out, found := RedactText(input)
	if out != input || len(found) != 0 {
		t.Fatal("upstream entropy boundary lost")
	}
	out, found = RedactText("MAILLAB_API_KEY=" + strings.Repeat("a", 30))
	if len(found) == 0 || strings.Contains(out, strings.Repeat("a", 30)) {
		t.Fatal("entropy bypassed explicit sensitive context")
	}
}
func TestKeywordProofNeverTrustsOptionalOrAlternativeHint(t *testing.T) {
	cases := []string{`(?:vendor)?bare_[A-Z]{8}`, `vendor_[A-Z]{8}|bare_[A-Z]{8}`}
	for _, expression := range cases {
		s, err := NewRules([]byte("[[rules]]\nid='keyword-proof'\nregex='" + expression + "'\nkeywords=['vendor']\n"))
		if err != nil {
			t.Fatal(err)
		}
		out, found := s.RedactText("bare_ABCDEFGH")
		if out == "bare_ABCDEFGH" || len(found) == 0 {
			t.Fatal("unsafe keyword proof")
		}
	}
}

func BenchmarkRedactText(b *testing.B) {
	for _, size := range []int{8 << 10, 100 << 10} {
		for _, withSecret := range []bool{false, true} {
			input := strings.Repeat("ordinary tool output describing a completed operation.\n", size/54)
			if withSecret {
				input += "\nMAILLAB_API_KEY=syntheticOpaqueBenchmarkSentinel91xyAZ"
			}
			b.Run(fmt.Sprintf("bytes=%d/secret=%t", size, withSecret), func(b *testing.B) {
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					RedactText(input)
				}
			})
		}
	}
}

func TestKeywordProofPreservesRE2UnicodeCaseFolding(t *testing.T) {
	rules, err := NewRules([]byte("[[rules]]\nid='folded'\nregex='(?i)secret_[a-z]{8}'\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, found := rules.RedactText("ſecret_abcdefgh")
	if len(found) == 0 || strings.Contains(out, "abcdefgh") {
		t.Fatal("Unicode case folding bypassed required-literal screen")
	}
}

func TestMarkerSubstringCannotHideOpaqueCredential(t *testing.T) {
	secret := "[REDACTED_SECRET] plus newly-issued-opaque-sentinel"
	for _, input := range []string{"AWS_SECRET_ACCESS_KEY='" + secret + "'", fmt.Sprintf(`{"name":"AWS_SECRET_ACCESS_KEY","value":%q}`, secret)} {
		out, found := RedactText(input)
		if len(found) == 0 || strings.Contains(out, "newly-issued") {
			t.Fatal("marker substring bypassed contextual protection")
		}
	}
}
func TestMixedJSONLDoesNotSkipPlaintextSecrets(t *testing.T) {
	first := "opaque-first-sentinel93xY"
	second := "opaque-second-sentinel94xZ"
	input := fmt.Sprintf("{\"name\":\"API_KEY\",\"value\":%q}\nAWS_SECRET_ACCESS_KEY=%s\n", first, second)
	out, found := RedactText(input)
	if len(found) == 0 || strings.Contains(out, first) || strings.Contains(out, second) {
		t.Fatal("mixed framing skipped a credential")
	}
}

func TestGuardedRenderingCannotSuppressUncoveredOrEncodedSecret(t *testing.T) {
	const secret = "opaque-sentinel-guarded-rendering"
	input := "API_KEY=" + secret
	for _, edits := range [][]TextReplacement{
		{{Start: 0, End: 7, Marker: "[REDACTED_NAME]"}},
		{{Start: 8, End: 14, Marker: "[REDACTED_PREFIX]"}},
		{{Start: 8, End: len(input), Marker: "unsafe replacement"}},
	} {
		out, _, used := RedactTextWithReplacements(input, edits)
		if used || strings.Contains(out, secret) || strings.Contains(out, "unsafe replacement") {
			t.Fatal("unsafe rendering bypassed mandatory guard")
		}
	}
	out, _, used := RedactTextWithReplacements(input, []TextReplacement{{Start: 8, End: len(input), Marker: "[REDACTED_CUSTOM]"}})
	if !used || out != "API_KEY=[REDACTED_CUSTOM]" {
		t.Fatal("complete fixed-marker removal did not preserve rendering")
	}
	encoded := `{"API_KEY":"\u006fpaque-sentinel-guarded-rendering"}`
	out, _, used = RedactTextWithReplacements(encoded, []TextReplacement{{Start: 0, End: 5, Marker: "[REDACTED_PREFIX]"}})
	if used || strings.Contains(out, "sentinel") {
		t.Fatal("encoded value received an assumed coverage proof")
	}
}

// --- Built-in expression screens (sageox/ox#1457) ---

// TestBuiltinScreensStayProvable pins the literal each built-in expression
// proves. Failure prevented: a regex edit that loses its literal silently
// unscreens the built-in, and every large string pays its full NFA pass again.
func TestBuiltinScreensStayProvable(t *testing.T) {
	want := [][]string{
		{"extraenv["},
		{"key", "token", "secret", "passw", "credential"},
		{"ox"},
		{"mk_"},
		{"mongodb", "postgres", "mysql", "redis", "amqp", "mssql"},
	}
	if len(builtins) != len(want) {
		t.Fatalf("%d built-ins, want %d", len(builtins), len(want))
	}
	for i, b := range builtins {
		if !slices.Equal(b.keywords, want[i]) {
			t.Errorf("built-in %d screen = %q, want %q", i, b.keywords, want[i])
		}
	}
}

// TestBuiltinScreensKeepRE2CaseFolding covers spellings the (?i) expressions
// match but a byte-wise ASCII screen would miss. Failure prevented: a screen
// that skips text its own expression would redact.
func TestBuiltinScreensKeepRE2CaseFolding(t *testing.T) {
	for name, input := range map[string]string{
		"kelvin sign":     "API_\u212AEY=opaqueSentinel93xY",
		"long s":          "MAILLAB_\u017FECRET=opaqueSentinel93xY",
		"upper-case helm": "--set EXTRAENV[0].name=API_TOKEN --set EXTRAENV[0].value=opaqueSentinel93xY",
	} {
		out, found := RedactText(input)
		if strings.Contains(out, "opaqueSentinel93xY") || !slices.Contains(found, "sensitive-env-value") {
			t.Errorf("%s: value not redacted: %v", name, found)
		}
	}
}

// TestBuiltinsFireInsideLargeUnrelatedText puts each built-in's credential at
// the start, middle and end of text that proves none of their literals.
// Failure prevented: a screen that drops a real credential in a large session.
func TestBuiltinsFireInsideLargeUnrelatedText(t *testing.T) {
	filler := strings.Repeat("review this request ", 1000)
	for _, tc := range []struct{ credential, secret, finding string }{
		{"--set extraEnv[0].name=API_TOKEN --set extraEnv[0].value=opaqueSentinel95xQ", "opaqueSentinel95xQ", "sensitive-env-value"},
		{"MAILLAB_SECRET=opaqueSentinel96xR", "opaqueSentinel96xR", "sensitive-env-value"},
		{"oxp_Ab3zAb3zAb3zAb3z", "Ab3zAb3zAb3zAb3z", "sageox-bearer-token"},
		{"mk_" + strings.Repeat("Ab3z", 6), strings.Repeat("Ab3z", 6), "sageox-api-key"},
		{"postgres://app:opaqueSentinel97xS@db.internal/x", "opaqueSentinel97xS", "database-url-password"},
	} {
		for where, input := range map[string]string{"start": tc.credential + " " + filler, "middle": filler + tc.credential + " " + filler, "end": filler + tc.credential} {
			out, found := RedactText(input)
			if strings.Contains(out, tc.secret) || !slices.Contains(found, tc.finding) {
				t.Errorf("%s at %s: not redacted: %v", tc.finding, where, found)
			}
		}
	}
}

// TestBuiltinMarkerIsVisibleToLaterScreens arms a rule only with text a
// built-in's replacement inserted. Failure prevented: a screen computed before
// the replacement skips a rule that scans the replaced text.
func TestBuiltinMarkerIsVisibleToLaterScreens(t *testing.T) {
	s, err := NewRules([]byte("[[rules]]\nid='marker-adjacent'\nregex='(?i)secret\\]:[a-z]{8}'\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, found := s.RedactText("MAILLAB_API_KEY='opaque':abcdefgh")
	if strings.Contains(out, "abcdefgh") || !slices.Contains(found, "marker-adjacent") {
		t.Fatalf("rule armed by marker text skipped: %q %v", out, found)
	}
}

// BenchmarkRedactTextLargePrompt is the 7 MB prompt from the large-session
// import test, which proves no built-in or catalog literal.
func BenchmarkRedactTextLargePrompt(b *testing.B) {
	input := strings.Repeat("review this request ", 350000)
	b.SetBytes(int64(len(input)))
	for i := 0; i < b.N; i++ {
		RedactText(input)
	}
}

// A name redaction gave two keys is free for the first, then numbered past
// every name already held, so neither value is overwritten.
func TestFreeKey(t *testing.T) {
	object := map[string]any{"[REDACTED_SECRET]": 1, "[REDACTED_SECRET] (2)": 2}
	tests := []struct{ key, want string }{
		{"free", "free"},
		{"[REDACTED_SECRET]", "[REDACTED_SECRET] (3)"},
		{"[REDACTED_SECRET] (2)", "[REDACTED_SECRET] (2) (2)"},
	}
	for _, tt := range tests {
		if got := FreeKey(object, tt.key); got != tt.want {
			t.Fatalf("FreeKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
	// Two credentials used as keys of one object are both kept, the same way
	// every time.
	in := `{"ghp_1234567890abcdefghijklmnopqrstuvwxyz":"first","ghp_abcdefghijklmnopqrstuvwxyz1234567890":"second"}`
	for range 5 {
		out, _ := RedactText(in)
		if want := `{"[REDACTED_SECRET]":"first","[REDACTED_SECRET] (2)":"second"}`; out != want {
			t.Fatalf("RedactText = %s, want %s", out, want)
		}
	}
}

// Failure prevented, both ways: the guard refused every export of a suite that
// signs in through OAuth, because the protocol's descriptor fields carry
// "token" in their names; a fix that exempted those names let a credential
// written into one of them through. Benign documents are what such suites
// really record; each credential case is a way a secret hides beside them.
func TestOAuthDescriptorFields(t *testing.T) {
	generated := "Zq8" + strings.Repeat("x4Lm9", 6)
	benign := map[string]string{
		"token response, tokens masked by ox":         `{"access_token":"[REDACTED_SECRET]","expires_in":900,"refresh_token":"[REDACTED_SECRET]","scope":"rooms","token_type":"Bearer"}`,
		"token response, tokens masked by a recorder": `{"access_token":"<redacted-secret>","expires_in":900,"refresh_token":"<redacted-secret>","scope":"rooms","token_type":"Bearer"}`,
		"server metadata":                             `{"issuer":"https://auth.example.test","token_endpoint":"https://auth.example.test/oauth/token","token_endpoint_auth_methods_supported":["none","client_secret_basic"]}`,
		"server metadata, origin masked":              `{"authorization_endpoint":"<redacted-secret>/oauth/authorize","token_endpoint":"<redacted-secret>/oauth/token","code_challenge_methods_supported":["S256"]}`,
		"client registration":                         `{"client_id":"client-123","client_name":"Notes","grant_types":["authorization_code","refresh_token"],"token_endpoint_auth_method":"none"}`,
		"confidential client registration":            `{"client_id":"client-123","token_endpoint_auth_method":"private_key_jwt"}`,
		"token type in an environment dump":           "TOKEN_TYPE=Bearer",
		"DPoP token type":                             `{"token_type":"DPoP"}`,
		"endpoint with an encoded path":               `{"token_endpoint":"https://auth.example.test/oauth/%74oken"}`,
		"endpoint with a realm path":                  `{"token_endpoint":"https://auth.example.test/realms/my-realm/protocol/openid-connect/token"}`,
		"endpoint with a versioned path":              `{"token_endpoint":"https://auth.example.test/tenant/oauth2/v2.0/token"}`,
		"Entra tenant endpoint":                       `{"token_endpoint":"https://login.microsoftonline.com/7f3c2a10-9b4d-4e8f-a1c2-3d4e5f6a7b8c/oauth2/v2.0/token"}`,
		"token type in a name/value record":           `{"env":[{"name":"TOKEN_TYPE","value":"Bearer"}]}`,
		"auth method in Helm arguments":               "--set extraEnv[0].name=TOKEN_ENDPOINT_AUTH_METHOD --set extraEnv[0].value=none",
	}
	for name, doc := range benign {
		t.Run("benign/"+name, func(t *testing.T) {
			if _, rules := RedactText(doc); len(rules) != 0 {
				t.Errorf("protocol document refused as %v", rules)
			}
		})
	}
	credential := map[string]string{
		"generated access token beside its type":     `{"access_token":"` + generated + `","token_type":"Bearer"}`,
		"generated refresh token beside an endpoint": `{"refresh_token":"` + generated + `","token_endpoint":"https://auth.example.test/oauth/token"}`,
		"client secret beside its method":            `{"client_secret":"` + generated + `","token_endpoint_auth_method":"client_secret_post"}`,
		"password in an endpoint's userinfo":         `{"token_endpoint":"https://client:s3cr3tpass@auth.example.test/oauth/token"}`,
		"secret in an endpoint's query":              `{"token_endpoint":"https://auth.example.test/oauth/token?client_secret=` + generated + `"}`,
		"secret after a masked origin":               `{"token_endpoint":"<redacted-secret>/oauth/token?code=` + generated + `"}`,
		"password as a token type":                   `{"token_type":"correcthorsebatterystaple"}`,
		"secret as an auth method":                   `{"token_endpoint_auth_method":"` + generated + `"}`,
		"provider token as a token type":             `{"token_type":"ghp_` + strings.Repeat("A1b2C3d4E5", 4) + `"}`,
		"userinfo endpoint in an environment dump":   "TOKEN_ENDPOINT=https://client:s3cr3tpass@auth.example.test/oauth/token",
		"secret behind an encoded query mark":        `{"token_endpoint":"https://auth.example.test/oauth/token%3Fclient_secret%3D` + generated + `"}`,
		"secret as an endpoint path segment":         `{"token_endpoint":"https://auth.example.test/oauth/` + generated + `/token"}`,
		"key-shaped GUID in an endpoint path":        `{"token_endpoint":"https://auth.example.test/7f3c2a10-9b4d-4e8f-a1c2-3d4e5f6a7b8c/oauth2/token"}`,
		"tenant-shaped path on another host":         `{"token_endpoint":"https://login.microsoftonline.example/7f3c2a10-9b4d-4e8f-a1c2-3d4e5f6a7b8c/oauth2/v2.0/token"}`,
		"GUID beside Entra's path shape":             `{"token_endpoint":"https://login.microsoftonline.com/7f3c2a10-9b4d-4e8f-a1c2-3d4e5f6a7b8c/oauth2/v2.0/token/7f3c2a10-9b4d-4e8f-a1c2-3d4e5f6a7b8d"}`,
		"secret segment after a masked origin":       `{"token_endpoint":"<redacted-secret>/oauth/` + generated + `"}`,
		"secret as a token type in a record":         `{"env":[{"name":"TOKEN_TYPE","value":"` + generated + `"}]}`,
		"secret as an auth method in Helm":           "--set extraEnv[0].name=TOKEN_ENDPOINT_AUTH_METHOD --set extraEnv[0].value=" + generated,
	}
	for name, doc := range credential {
		t.Run("credential/"+name, func(t *testing.T) {
			if _, rules := RedactText(doc); len(rules) == 0 {
				t.Errorf("credential let through")
			}
		})
	}
}

// Failure prevented: a number no float holds ended the duplicate-member check,
// and the decoded document kept only the last of two members, so a credential
// in the first was never scanned.
func TestDuplicateMemberBesideAHugeNumberIsRefused(t *testing.T) {
	secret := "k3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"
	doc := `{"measurement":1e400,"access_token":"` + secret + `","access_token":"[REDACTED_SECRET]"}`
	if _, rules := RedactText(doc); len(rules) == 0 {
		t.Fatal("a credential hidden by a later duplicate member was let through")
	}
}
