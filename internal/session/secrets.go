package session

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/sageox/ox/internal/secretguard"
)

// SecretPattern defines a pattern for detecting secrets
type SecretPattern struct {
	Name    string           // identifier for the pattern
	Pattern *regexp.Regexp   // compiled regex
	Redact  string           // replacement text, e.g., "[REDACTED_AWS_KEY]"
	Source  RedactRuleSource // origin: builtin, team, repo, or user (zero = builtin)
	// SkipIf lists substrings that, if present in a match, suppress redaction.
	// Used to whitelist already-masked or known-safe shapes (e.g. ":x-oauth-basic@"
	// for GitHub-style URLs, ":****@" for already-masked URLs) without writing
	// negative lookaheads (RE2 doesn't support them).
	SkipIf []string
	// Keywords lists lowercase substrings that anchor the pattern. If
	// non-empty, the regex is only evaluated when at least one keyword
	// appears (case-insensitive) in the input. Empty means always run.
	//
	// The win is enormous: gitleaks-derived patterns each carry a
	// distinctive anchor (e.g. "akia", "adafruit", "ops_"), so a quick
	// strings.Contains on a once-lowercased input shaves orders of
	// magnitude off the cost when no credentials are present. The
	// chokepoint runs ~200 patterns per WriteEntry; without the screen,
	// a 1 MB tool output takes tens of seconds. With the screen, the
	// no-match path is dominated by the lowercase pass.
	Keywords []string
}

// MatchesKeyword reports whether lowerInput contains at least one of p's
// keywords. lowerInput MUST already be lowercased — the caller is
// expected to lowercase the field once and reuse it across all
// patterns. Returns true if Keywords is empty (pattern is unconditional).
func (p *SecretPattern) MatchesKeyword(lowerInput string) bool {
	if len(p.Keywords) == 0 {
		return true
	}
	for _, kw := range p.Keywords {
		if strings.Contains(lowerInput, kw) {
			return true
		}
	}
	return false
}

// DefaultPatterns returns built-in secret patterns covering common credential types.
// Patterns are ordered roughly by specificity (more specific patterns first).
func DefaultPatterns() []SecretPattern {
	return []SecretPattern{
		// AWS Access Keys (AKIA... format, exactly 20 chars) — long-lived IAM access keys.
		{
			Name:     "aws_access_key",
			Pattern:  regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
			Redact:   "[REDACTED_AWS_KEY]",
			Keywords: []string{"akia"},
		},

		// AWS STS session access key id (ASIA... format, exactly 20 chars) — short-lived
		// temporary credentials minted by `aws sso login`, `aws sts assume-role`, etc.
		// Separate slug from aws_access_key so triage can tell IAM-static from STS-temporary
		// at a glance — the response posture differs (rotate vs. ride out TTL).
		// Forensic scan 2026-05-10 found 194 occurrences in committed raw.jsonl files that
		// slipped past the AKIA-only regex; this closes that gap.
		{
			Name:     "aws_sts_session_key",
			Pattern:  regexp.MustCompile(`ASIA[0-9A-Z]{16}`),
			Redact:   "[REDACTED_AWS_STS_KEY]",
			Keywords: []string{"asia"},
		},

		// AWS Secret Keys (40 char base64, usually after key= or similar)
		{
			Name:     "aws_secret_key",
			Pattern:  regexp.MustCompile(`(?i)(aws_secret_access_key|aws_secret_key|secret_access_key)\s*[=:]\s*['"]?([A-Za-z0-9/+=]{40})['"]?`),
			Redact:   "[REDACTED_AWS_SECRET]",
			Keywords: []string{"aws_secret_key", "secret_access_key"},
		},

		// GitHub tokens. Split per-prefix so the report identifies WHICH
		// kind of GitHub credential leaked (Personal Access Token,
		// OAuth user-to-server, installation/server, refresh) — that
		// distinction matters for rotation: refresh tokens, server
		// tokens, and PATs are revoked through different paths.
		//
		// Lengths follow GitHub's published shapes (docs.github.com/en/
		// rest/authentication/keeping-your-api-credentials-secure):
		//   ghp_<36>  classic PAT
		//   gho_<36>  OAuth access token
		//   ghu_<36>  user-to-server token
		//   ghs_<36>  server-to-server / installation token
		//   ghr_<76>  refresh token
		//   github_pat_<22>_<59>  fine-grained PAT (82 chars after prefix)
		//
		// Keywords lock the pre-screen to the exact prefix so the regex
		// is only evaluated on lines that already contain the literal
		// 4-char (or 11-char) anchor. Without this, before ox-zukx the
		// audit path bypassed the pre-screen entirely and these patterns
		// were re-evaluated on every line — fixable but unnecessarily
		// expensive.
		// Redact strings stay backward-compatible ([REDACTED_GITHUB_TOKEN]
		// / [REDACTED_GITHUB_PAT]) so callers asserting on output don't
		// have to be rewritten in lockstep with this split. The win from
		// per-prefix detectors is in the *detector name* in scan reports,
		// not in the redaction placeholder.
		// Lengths are EXACT per GitHub's published shapes — a token that
		// runs longer is not a real PAT and shouldn't pretend to be one.
		// The keyword pre-screen anchors on the prefix; the exact-length
		// quantifier prevents an alphanumeric run starting with `ghp_`
		// from matching arbitrarily far. Greedy-then-truncated lookalikes
		// (e.g. a base64 blob that happens to start with `ghp_`) won't
		// pretend to be a real PAT.
		{
			Name:     "github_personal_access_token",
			Pattern:  regexp.MustCompile(`ghp_[A-Za-z0-9]{36}`),
			Redact:   "[REDACTED_GITHUB_TOKEN]",
			Keywords: []string{"ghp_"},
		},
		{
			Name:     "github_oauth_token",
			Pattern:  regexp.MustCompile(`gho_[A-Za-z0-9]{36}`),
			Redact:   "[REDACTED_GITHUB_TOKEN]",
			Keywords: []string{"gho_"},
		},
		{
			Name:     "github_user_to_server_token",
			Pattern:  regexp.MustCompile(`ghu_[A-Za-z0-9]{36}`),
			Redact:   "[REDACTED_GITHUB_TOKEN]",
			Keywords: []string{"ghu_"},
		},
		{
			Name:     "github_server_token",
			Pattern:  regexp.MustCompile(`ghs_[A-Za-z0-9]{36}`),
			Redact:   "[REDACTED_GITHUB_TOKEN]",
			Keywords: []string{"ghs_"},
		},
		{
			Name:     "github_refresh_token",
			Pattern:  regexp.MustCompile(`ghr_[A-Za-z0-9]{76}`),
			Redact:   "[REDACTED_GITHUB_TOKEN]",
			Keywords: []string{"ghr_"},
		},
		// Fine-grained PAT structure: 11-char "github_pat_" + 22-char ID
		// + "_" + 59-char secret. No underscores inside the 22 or 59
		// portions — using a tighter character class than the broad
		// [A-Za-z0-9_] catches that constraint too.
		{
			Name:     "github_fine_grained_pat",
			Pattern:  regexp.MustCompile(`github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}`),
			Redact:   "[REDACTED_GITHUB_PAT]",
			Keywords: []string{"github_pat_"},
		},

		// GitLab personal access tokens (glpat- prefix)
		{
			Name:     "gitlab_token",
			Pattern:  regexp.MustCompile(`glpat-[A-Za-z0-9\-_]{20,}`),
			Redact:   "[REDACTED_GITLAB_TOKEN]",
			Keywords: []string{"glpat-"},
		},

		// GitLab OAuth access tokens (gloas- prefix)
		{
			Name:     "gitlab_oauth_token",
			Pattern:  regexp.MustCompile(`gloas-[A-Za-z0-9\-_]{15,}`),
			Redact:   "[REDACTED_GITLAB_OAUTH]",
			Keywords: []string{"gloas-"},
		},

		// GitLab deploy tokens (gldt- prefix)
		{
			Name:     "gitlab_deploy_token",
			Pattern:  regexp.MustCompile(`gldt-[A-Za-z0-9\-_]{15,}`),
			Redact:   "[REDACTED_GITLAB_DEPLOY_TOKEN]",
			Keywords: []string{"gldt-"},
		},

		// GitLab runner tokens (glrt- prefix)
		{
			Name:     "gitlab_runner_token",
			Pattern:  regexp.MustCompile(`glrt-[A-Za-z0-9\-_]{15,}`),
			Redact:   "[REDACTED_GITLAB_RUNNER_TOKEN]",
			Keywords: []string{"glrt-"},
		},

		// GitLab feed tokens (glft- prefix)
		{
			Name:     "gitlab_feed_token",
			Pattern:  regexp.MustCompile(`glft-[A-Za-z0-9\-_]{15,}`),
			Redact:   "[REDACTED_GITLAB_FEED_TOKEN]",
			Keywords: []string{"glft-"},
		},

		// SageOx share-session cookies
		{
			Name:     "sox_share_session",
			Pattern:  regexp.MustCompile(`sox_share_session=[A-Za-z0-9_\-]{15,}`),
			Redact:   "sox_share_session=[REDACTED_SOX_SHARE_SESSION]",
			Keywords: []string{"sox_share_session="},
		},

		// SageOx API keys (mk_ prefix)
		{
			Name:     "sageox_api_key",
			Pattern:  regexp.MustCompile(`\bmk_[A-Za-z0-9]{20,}`),
			Redact:   "[REDACTED_SAGEOX_API_KEY]",
			Keywords: []string{"mk_"},
		},

		// SageOx bearer tokens — the whole ox<letter>_ family generically
		// (oxp_ personal, oxt_ team, and any family minted later) rather than
		// hand-listing each one. A team token authenticates AS THE TEAM, so it
		// has a larger blast radius than a personal PAT, and this is the worst
		// place to leak one: an unredacted token in raw.jsonl is uploaded and
		// synced to every teammate with ledger read access.
		//
		// This MUST stay in lockstep with logger.patRe — same \b anchor, same
		// {8,} minimum. They are two independent redaction pipelines (this one
		// guards captured session content, that one guards log output), and a
		// family registered in only one of them is a hole shaped exactly like
		// the one this pattern was added to close.
		//
		// The \b matters for more than tidiness: without it, ox[a-z]_ matches
		// inside proxy_, so "proxy_endpoint_override" in a captured shell
		// transcript would be silently rewritten.
		{
			Name:     "sageox_bearer_token",
			Pattern:  regexp.MustCompile(`\box[a-z]_[A-Za-z0-9_\-]{8,}`),
			Redact:   "[REDACTED_SAGEOX_TOKEN]",
			Keywords: []string{"ox"},
		},

		// AgentX keys (axk_ prefix, exactly 32 chars after prefix)
		{
			Name:     "agentx_key",
			Pattern:  regexp.MustCompile(`\baxk_[A-Za-z0-9_]{32}\b`),
			Redact:   "[REDACTED_AGENTX_KEY]",
			Keywords: []string{"axk_"},
		},

		// Slack tokens (xoxb-, xoxp-, xoxa-, xoxs-, xoxr-)
		{
			Name:     "slack_token",
			Pattern:  regexp.MustCompile(`xox[abpsr]-[A-Za-z0-9\-]{10,}`),
			Redact:   "[REDACTED_SLACK_TOKEN]",
			Keywords: []string{"xox"},
		},

		// Stripe API keys (sk_live_, sk_test_, pk_live_, pk_test_)
		{
			Name:     "stripe_key",
			Pattern:  regexp.MustCompile(`[sr]k_(live|test)_[A-Za-z0-9]{24,}`),
			Redact:   "[REDACTED_STRIPE_KEY]",
			Keywords: []string{"k_live_", "k_test_"},
		},

		// Twilio API keys and auth tokens
		{
			Name:     "twilio_key",
			Pattern:  regexp.MustCompile(`SK[a-f0-9]{32}`),
			Redact:   "[REDACTED_TWILIO_KEY]",
			Keywords: []string{"sk"},
		},

		// SendGrid API keys
		{
			Name:     "sendgrid_key",
			Pattern:  regexp.MustCompile(`SG\.[A-Za-z0-9_\-]{22}\.[A-Za-z0-9_\-]{43}`),
			Redact:   "[REDACTED_SENDGRID_KEY]",
			Keywords: []string{"sg."},
		},

		// Mailchimp API keys
		{
			Name:     "mailchimp_key",
			Pattern:  regexp.MustCompile(`[a-f0-9]{32}-us[0-9]{1,2}`),
			Redact:   "[REDACTED_MAILCHIMP_KEY]",
			Keywords: []string{"-us"},
		},

		// NPM tokens
		{
			Name:     "npm_token",
			Pattern:  regexp.MustCompile(`npm_[A-Za-z0-9]{36}`),
			Redact:   "[REDACTED_NPM_TOKEN]",
			Keywords: []string{"npm_"},
		},

		// PyPI tokens
		{
			Name:     "pypi_token",
			Pattern:  regexp.MustCompile(`pypi-[A-Za-z0-9_\-]{50,}`),
			Redact:   "[REDACTED_PYPI_TOKEN]",
			Keywords: []string{"pypi-"},
		},

		// Heroku API keys (UUIDs - careful with false positives).
		// Keywords guard is mandatory: without it the bare UUID regex fires
		// on every UUIDv7 in the ledger (session_id, agent_id, etc.). On a
		// real sageox ledger this produced 2141 false positives across 641
		// sessions before the guard was added; running redact-history on
		// that result would have rewritten every session_id in meta.json
		// and corrupted session resolution. See ox-zukx.
		{
			Name:     "heroku_key",
			Pattern:  regexp.MustCompile(`[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}`),
			Redact:   "[REDACTED_HEROKU_KEY]",
			Keywords: []string{"heroku"},
		},

		// Private keys (RSA, DSA, EC, OPENSSH)
		{
			Name:     "private_key_header",
			Pattern:  regexp.MustCompile(`-----BEGIN\s+(RSA|DSA|EC|OPENSSH|PGP)?\s*PRIVATE KEY-----`),
			Redact:   "[REDACTED_PRIVATE_KEY]",
			Keywords: []string{"private key-----"},
		},

		// Generic private key (fallback)
		{
			Name:     "private_key_generic",
			Pattern:  regexp.MustCompile(`-----BEGIN PRIVATE KEY-----`),
			Redact:   "[REDACTED_PRIVATE_KEY]",
			Keywords: []string{"-----begin private key-----"},
		},

		// Base64-encoded secrets in environment variables
		{
			Name:     "export_aws_secret",
			Pattern:  regexp.MustCompile(`(?i)export\s+(AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN)\s*=\s*['"]?[A-Za-z0-9/+=]{20,}['"]?`),
			Redact:   "[REDACTED_EXPORT]",
			Keywords: []string{"aws_secret_access_key", "aws_session_token"},
		},

		// Generic export of sensitive env vars
		{
			Name:     "export_secret",
			Pattern:  regexp.MustCompile(`(?i)export\s+(GITHUB_TOKEN|GITLAB_TOKEN|API_KEY|SECRET_KEY|AUTH_TOKEN|ACCESS_TOKEN|PRIVATE_KEY|PASSWORD|PASSWD|DB_PASSWORD|DATABASE_PASSWORD|MYSQL_PASSWORD|POSTGRES_PASSWORD|REDIS_PASSWORD|MONGO_PASSWORD)\s*=\s*['"]?[^'"\s]+['"]?`),
			Redact:   "[REDACTED_EXPORT]",
			Keywords: []string{"export"},
		},

		// Connection strings with embedded credentials (DB protocols)
		{
			Name:     "connection_string",
			Pattern:  regexp.MustCompile(`(?i)(mongodb\+srv|mongodb|postgres|postgresql|mysql|redis|amqp|mssql):\/\/(?:[^:/?#\s"\\',]|'+[^:/?#\s"\\',]|,+[^:/?#\s"\\',]|\\[^\s"nrt/?#,])*[',]*:(?:(?:[^@\r\n\\]|\\[^\r\n])+\\?|\\)@[^\s'"]+`),
			Redact:   "[REDACTED_CONNECTION_STRING]",
			Keywords: []string{"mongodb", "postgres", "mysql", "redis", "amqp", "mssql"},
		},

		// HTTP(S) URLs with embedded userinfo (PAT in clone URL, etc.)
		// SkipIf whitelists already-masked or GitHub-style sentinel passwords.
		{
			Name:     "url_with_password",
			Pattern:  regexp.MustCompile(`https?://[^\s/:@]+:[^\s/:@]{6,}@[^\s'"]+`),
			Redact:   "[REDACTED_URL_WITH_CREDENTIALS]",
			Keywords: []string{"://"},
			SkipIf: []string{
				":x-oauth-basic@",
				":x-access-token@",
				":****@",
				":[REDACTED",
			},
		},

		// Bearer tokens in HTTP headers â clean shape: "Authorization: Bearer <token>"
		{
			Name:     "authorization_bearer",
			Pattern:  regexp.MustCompile(`(?i)Authorization:\s*Bearer\s+[A-Za-z0-9._=/+\-]{20,}`),
			Redact:   "Authorization: Bearer [REDACTED_BEARER_TOKEN]",
			Keywords: []string{"authorization:"},
		},

		// Basic auth headers â clean shape: "Authorization: Basic <b64>"
		{
			Name:     "authorization_basic",
			Pattern:  regexp.MustCompile(`(?i)Authorization:\s*Basic\s+[A-Za-z0-9+/=]{20,}`),
			Redact:   "Authorization: Basic [REDACTED_BASIC_AUTH]",
			Keywords: []string{"authorization:"},
		},

		// Legacy bearer pattern retained for backward compatibility (covers
		// looser shapes like "bearer=<token>" without the Authorization prefix).
		{
			Name:     "bearer_token",
			Pattern:  regexp.MustCompile(`(?i)(authorization|bearer)\s*[:=]\s*['"]?bearer\s+[A-Za-z0-9_\-\.]{20,}['"]?`),
			Redact:   "[REDACTED_BEARER_TOKEN]",
			Keywords: []string{"bearer"},
		},

		// Legacy basic auth pattern retained for backward compatibility.
		{
			Name:     "basic_auth",
			Pattern:  regexp.MustCompile(`(?i)authorization\s*[:=]\s*['"]?basic\s+[A-Za-z0-9+/=]{10,}['"]?`),
			Redact:   "[REDACTED_BASIC_AUTH]",
			Keywords: []string{"authorization"},
		},

		// Generic API key patterns (must be after more specific patterns)
		{
			Name:     "generic_api_key",
			Pattern:  regexp.MustCompile(`(?i)(api[_-]?key|apikey)\s*[=:]\s*['"]?([A-Za-z0-9_\-]{20,})['"]?`),
			Redact:   "[REDACTED_API_KEY]",
			Keywords: []string{"api"},
		},

		// Generic token patterns
		{
			Name:     "generic_token",
			Pattern:  regexp.MustCompile(`(?i)(access[_-]?token|auth[_-]?token|secret[_-]?token)\s*[=:]\s*['"]?([A-Za-z0-9_\-]{20,})['"]?`),
			Redact:   "[REDACTED_TOKEN]",
			Keywords: []string{"token"},
		},

		// Generic password patterns (careful: may have false positives)
		{
			Name:     "generic_password",
			Pattern:  regexp.MustCompile(`(?i)(password|passwd|pwd)\s*[=:]\s*['"]([^'"]{8,})['"]`),
			Redact:   "[REDACTED_PASSWORD]",
			Keywords: []string{"password", "passwd", "pwd"},
		},

		// Generic secret patterns
		{
			Name:     "generic_secret",
			Pattern:  regexp.MustCompile(`(?i)(secret|secret_key|client_secret)\s*[=:]\s*['"]?([A-Za-z0-9_\-/+=]{16,})['"]?`),
			Redact:   "[REDACTED_SECRET]",
			Keywords: []string{"secret"},
		},

		// JWT tokens (header.payload.signature format)
		{
			Name:     "jwt_token",
			Pattern:  regexp.MustCompile(`eyJ[A-Za-z0-9_-]*\.eyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*`),
			Redact:   "[REDACTED_JWT]",
			Keywords: []string{"eyj"},
		},

		// .env-style sensitive assignments â fallback for cases the more
		// specific patterns above didn't catch. Position deliberately AFTER
		// generic_api_key / generic_token / generic_password so the more
		// specific [REDACTED_*] slugs win when they apply.
		{
			Name:     "env_assignment",
			Pattern:  regexp.MustCompile(`(?i)\b(GITHUB_TOKEN|GITLAB_TOKEN|DATABASE_PASSWORD|DB_PASSWORD|MYSQL_PASSWORD|POSTGRES_PASSWORD|REDIS_PASSWORD|MONGO_PASSWORD)\s*=\s*['"]?[A-Za-z0-9_\-\.=/+]{12,}['"]?`),
			Redact:   "[REDACTED_ENV_ASSIGNMENT]",
			Keywords: []string{"_token", "_password"},
		},
	}
}

// Redactor handles secret detection and redaction. Holds the live
// SecretPattern slice plus its cached catalog identity (version+hash);
// see catalog.go for the trust model that ox-8bfh requires.
type Redactor struct {
	patterns       []SecretPattern
	catalogVersion string
	catalogHash    string
	mu             sync.RWMutex
}

// NewRedactor creates a new Redactor with default patterns
func NewRedactor() *Redactor {
	r := &Redactor{patterns: append(DefaultPatterns(), DefaultExtraDetectors()...)}
	r.catalogVersion, r.catalogHash = computeCatalogIdentity(r.patterns)
	return r
}

// NewRedactorWithPatterns creates a Redactor with custom patterns
func NewRedactorWithPatterns(patterns []SecretPattern) *Redactor {
	r := &Redactor{patterns: append(append([]SecretPattern(nil), patterns...), DefaultExtraDetectors()...)}
	r.catalogVersion, r.catalogHash = computeCatalogIdentity(r.patterns)
	return r
}

// AddPattern adds an additional pattern to the redactor. The catalog
// identity (version + hash) is recomputed under the write lock so
// subsequent CatalogVersion / CatalogHash calls reflect the change.
// Required by ox-8bfh: a session redacted with a tampered ruleset
// must carry a different fingerprint than one redacted with the
// pristine default catalog.
func (r *Redactor) AddPattern(pattern SecretPattern) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patterns = append(r.patterns, pattern)
	r.catalogVersion, r.catalogHash = computeCatalogIdentity(r.patterns)
}

// RedactionResult contains details about a redaction
type RedactionResult struct {
	PatternName string // which pattern matched
	Original    string // the original matched text (for logging, be careful with this)
	Position    int    // position in the string where match was found
}

// matchSkipped returns true if a match should be skipped because it contains
// any of the pattern's SkipIf substrings.
func matchSkipped(match string, skipIf []string) bool {
	for _, skip := range skipIf {
		if skip != "" && strings.Contains(match, skip) {
			return true
		}
	}
	return false
}

// RedactPrompt scans and redacts secrets from a free-form user prompt
// string before it is transmitted off-machine. Returns the redacted text
// and the count of distinct patterns that matched (suitable for
// telemetry — never log the raw matched content).
//
// This is the canonical entry point for cloud-bound prompt redaction (see
// ox-8wmo). It is intentionally a thin wrapper over RedactString so the
// same built-in catalog + any user-loaded extra rules apply uniformly to
// session entries AND cloud-query inputs. If a future prompt-specific
// rule is needed (e.g. stripping pasted .env blocks even harder than the
// generic patterns do), add it to DefaultPatterns or load it via
// AddPattern — do NOT fork the redactor with a parallel ruleset.
func (r *Redactor) RedactPrompt(prompt string) (redacted string, patternCount int) {
	out, found := r.RedactString(prompt)
	return out, len(found)
}

// RedactString scans and redacts secrets from a string.
// Returns the redacted output and a list of pattern names that matched.
//
// Applies the SecretPattern.Keywords pre-screen — patterns with a
// non-empty Keywords list are only evaluated when at least one keyword
// appears in the (lowercased) input. Without this, a bare-UUID regex
// gated only by Keywords (e.g. heroku_key) would over-redact every UUID
// in the input — a corruption far worse than the leak it's trying to
// catch. See ox-zukx for the audit-path version of the same bug.
func (r *Redactor) RedactString(input string) (output string, found []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	guarded, foundMap, _ := r.guardWithLegacy(input, nil)
	output = guarded
	var additive map[string]bool
	output, additive = r.redactPatterns(output)
	for name := range additive {
		foundMap[name] = true
	}
	var mandatory []string

	// Replacement text is configuration too; it cannot reintroduce credentials.
	output, mandatory = secretguard.RedactText(output)
	for _, name := range mandatory {
		foundMap[name] = true
	}

	// convert map to slice
	for name := range foundMap {
		found = append(found, name)
	}

	return output, found
}

// redactPatterns requires the caller's read lock and applies additive rules.
func (r *Redactor) redactPatterns(input string) (string, map[string]bool) {

	output := input
	lowerInput := strings.ToLower(input)
	foundMap := make(map[string]bool)

	for _, p := range r.patterns {
		if p.Pattern == nil {
			continue
		}
		if !p.MatchesKeyword(lowerInput) {
			continue
		}

		matched := false
		spans := patternMatchSpans(p, output)
		if len(spans) == 0 {
			continue
		}
		var builder strings.Builder
		last := 0
		for _, span := range spans {
			match := output[span[0]:span[1]]
			if matchSkipped(match, p.SkipIf) {
				continue
			}
			builder.WriteString(output[last:span[0]])
			builder.WriteString(p.Redact)
			last = span[1]
			matched = true
		}
		if matched {
			builder.WriteString(output[last:])
			output = builder.String()
			foundMap[p.Name] = true
		}
	}

	return output, foundMap
}

// RedactStringWithDetails provides detailed redaction results.
// Applies the same SecretPattern.Keywords pre-screen as RedactString
// to keep detection semantics consistent across the public API.
func (r *Redactor) RedactStringWithDetails(input string) (output string, results []RedactionResult) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	output, _, results = r.guardWithLegacy(input, nil)

	lowerInput := strings.ToLower(output)

	for _, p := range r.patterns {
		if p.Pattern == nil {
			continue
		}
		if !p.MatchesKeyword(lowerInput) {
			continue
		}

		// find all matches with positions; record only those not skipped
		matches := patternMatchSpans(p, output)
		for _, match := range matches {
			matched := output[match[0]:match[1]]
			if matchSkipped(matched, p.SkipIf) {
				continue
			}
			results = append(results, RedactionResult{
				PatternName: p.Name,
				Original:    matched,
				Position:    match[0],
			})
		}

		output = replacePatternMatches(output, matches, p.Redact, p.SkipIf)
	}

	var mandatory []string
	output, mandatory = secretguard.RedactText(output)
	for _, name := range mandatory {
		results = append(results, RedactionResult{PatternName: name})
	}
	return output, results
}

// RedactEntry redacts secrets from an Entry's Content, ToolInput and ToolOutput.
// Returns true if any secrets were found and redacted.
func (r *Redactor) RedactEntry(entry *Entry) (redacted bool) {
	if entry == nil {
		return false
	}
	for _, field := range []*string{&entry.Content, &entry.ToolInput, &entry.ToolOutput} {
		if *field == "" {
			continue
		}
		if output, found := r.RedactString(*field); len(found) > 0 {
			*field = output
			redacted = true
		}
	}
	return redacted
}

// RedactEntries redacts all entries in a slice.
// Returns the count of entries that contained secrets (in any field).
func (r *Redactor) RedactEntries(entries []Entry) (count int) {
	for i := range entries {
		if r.RedactEntry(&entries[i]) {
			count++
		}
	}
	return count
}

// RedactHistoryEntries redacts secrets from HistoryEntry slices.
// Returns the count of entries that contained secrets (in any field).
func (r *Redactor) RedactHistoryEntries(entries []HistoryEntry) (count int) {
	for i := range entries {
		hadSecrets := false

		// redact Content
		output, found := r.RedactString(entries[i].Content)
		if len(found) > 0 {
			entries[i].Content = output
			hadSecrets = true
		}

		// redact ToolInput if present
		if entries[i].ToolInput != "" {
			inputOut, inputFound := r.RedactString(entries[i].ToolInput)
			if len(inputFound) > 0 {
				entries[i].ToolInput = inputOut
				hadSecrets = true
			}
		}

		// redact ToolOutput if present
		if entries[i].ToolOutput != "" {
			outputOut, outputFound := r.RedactString(entries[i].ToolOutput)
			if len(outputFound) > 0 {
				entries[i].ToolOutput = outputOut
				hadSecrets = true
			}
		}

		if hadSecrets {
			count++
		}
	}

	return count
}

// RedactCapturedHistory applies secret redaction to all entries in captured history.
// Returns the count of entries that contained secrets.
func (r *Redactor) RedactCapturedHistory(history *CapturedHistory) (count int) {
	if history == nil {
		return 0
	}
	return r.RedactHistoryEntries(history.Entries)
}

// ContainsSecrets checks if a string contains any secrets without modifying it.
// Applies the SecretPattern.Keywords pre-screen so a bare-UUID pattern
// gated only by Keywords doesn't fire on every UUID-shaped input.
func (r *Redactor) ContainsSecrets(input string) bool {
	if _, found := secretguard.RedactText(input); len(found) > 0 {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	lowerInput := strings.ToLower(input)

	for _, p := range r.patterns {
		if p.Pattern == nil {
			continue
		}
		if !p.MatchesKeyword(lowerInput) {
			continue
		}
		if len(p.SkipIf) == 0 {
			if p.Pattern.MatchString(input) {
				return true
			}
			continue
		}
		// honor SkipIf: a match that contains a skip substring doesn't count
		for _, m := range p.Pattern.FindAllString(input, -1) {
			if !matchSkipped(m, p.SkipIf) {
				return true
			}
		}
	}

	return false
}

// ScanForSecrets returns pattern names of all secrets found without redacting.
//
// Applies the SecretPattern.Keywords pre-screen — patterns with a non-empty
// Keywords list are only evaluated when at least one keyword appears in the
// (lowercased) input. The write-time chokepoint relies on this filter to
// keep regex cost bounded; until ox-zukx the audit/redact-history path
// bypassed it, which let bare-UUID and other anchorless patterns fire on
// every line. See SecretPattern docs at the top of this file for rationale.
func (r *Redactor) ScanForSecrets(input string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	lowerInput := strings.ToLower(input)

	_, found := secretguard.RedactText(input)
	for _, p := range r.patterns {
		if p.Pattern == nil {
			continue
		}
		if !p.MatchesKeyword(lowerInput) {
			continue
		}
		if len(p.SkipIf) == 0 {
			if p.Pattern.MatchString(input) {
				found = append(found, p.Name)
			}
			continue
		}
		for _, m := range p.Pattern.FindAllString(input, -1) {
			if !matchSkipped(m, p.SkipIf) {
				found = append(found, p.Name)
				break
			}
		}
	}

	return found
}

// RedactWithAllowlist redacts secrets but preserves strings in the allowlist.
// Useful for known-safe patterns that might trigger false positives.
func (r *Redactor) RedactWithAllowlist(input string, allowlist []string) (output string, found []string) {
	// create placeholder map for allowlist items
	placeholders := make(map[string]string)
	output, found = r.RedactString(input)
	initialFound := append([]string(nil), found...)

	// replace allowlist items with unique placeholders
	for i, allowed := range allowlist {
		placeholder := generatePlaceholder(i)
		placeholders[placeholder] = allowed
		output = strings.ReplaceAll(output, allowed, placeholder)
	}

	// perform normal redaction
	output, found = r.RedactString(output)
	found = append(found, initialFound...)

	// restore allowlist items
	for placeholder, original := range placeholders {
		output = strings.ReplaceAll(output, placeholder, original)
	}

	// An allowlist may relax additive custom rules, never mandatory protection.
	var mandatory []string
	output, mandatory = secretguard.RedactText(output)
	found = append(found, mandatory...)
	return output, found
}

// generatePlaceholder creates a unique placeholder that won't be matched by secret patterns
func generatePlaceholder(index int) string {
	return "\x00ALLOWLIST_" + string(rune('A'+index)) + "\x00"
}

// RedactMap redacts secrets from string values in a map.
// Useful for redacting raw JSON entries before storage.
// Returns true if any secrets were found and redacted.
func (r *Redactor) RedactMap(data map[string]any) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	// One full mandatory scan per serialized object retains sibling context and
	// avoids running the upstream catalog again for every already-scanned leaf.
	changed := r.redactStructuredMapWithLegacy(data)
	additiveChanged := r.redactMapPatterns(data, scopeLine)
	finalChanged := redactStructuredMap(data)
	return changed || additiveChanged || finalChanged
}

// redactMapPatterns applies every rule to values, and to keys outside the
// line's shape. Keys go in sorted order (as the line is written), so two keys
// redacted to one name are numbered the same way every time.
func (r *Redactor) redactMapPatterns(value any, scope keyScope) bool {
	changed := false
	switch data := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(data)) {
			if text, ok := data[key].(string); ok {
				out, found := r.redactPatterns(text)
				if len(found) > 0 {
					data[key] = out
					changed = true
				}
			} else {
				changed = r.redactMapPatterns(data[key], scope.child(key)) || changed
			}
			if scope.keeps(key) {
				continue
			}
			if renamed, found := r.redactPatterns(key); len(found) > 0 {
				val := data[key]
				delete(data, key)
				data[secretguard.FreeKey(data, renamed)] = val
				changed = true
			}
		}
	case []any:
		for i, val := range data {
			if text, ok := val.(string); ok {
				out, found := r.redactPatterns(text)
				if len(found) > 0 {
					data[i] = out
					changed = true
				}
			} else {
				changed = r.redactMapPatterns(val, scope.inList()) || changed
			}
		}
	}
	return changed
}

// RedactSlice redacts secrets from string values in a slice.
// Returns true if any secrets were found and redacted.
func (r *Redactor) RedactSlice(data []any) bool {
	redacted := false
	for i, value := range data {
		switch v := value.(type) {
		case string:
			output, found := r.RedactString(v)
			if len(found) > 0 {
				data[i] = output
				redacted = true
			}
		case map[string]any:
			if r.RedactMap(v) {
				redacted = true
			}
		case []any:
			if r.RedactSlice(v) {
				redacted = true
			}
		}
	}
	return redacted
}

// RedactHistorySecrets applies secret redaction to all entries in captured history
// using the default redactor. This is a convenience function for one-off usage.
// Returns the count of entries that contained secrets.
func RedactHistorySecrets(history *CapturedHistory) int {
	if history == nil {
		return 0
	}
	redactor := NewRedactor()
	return redactor.RedactCapturedHistory(history)
}

// redactStructuredMap preserves sibling name/value context before leaf rules.
func redactStructuredMap(data map[string]any) bool {
	encoded, err := json.Marshal(data)
	if err != nil {
		return false
	}
	out, found := secretguard.RedactText(string(encoded))
	if len(found) == 0 {
		return false
	}
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(out))
	decoder.UseNumber()
	if decoder.Decode(&normalized) != nil {
		return false
	}
	for key := range data {
		delete(data, key)
	}
	for key, value := range normalized {
		data[key] = value
	}
	return true
}

// guardWithLegacy preserves fixed markers only after the mandatory guard
// proves their removal spans cover every detected original value. Pattern
// names and sources cannot confer trust or suppress that original scan.
//
// keys are spans of input (the line's own field names) no fixed-marker
// pattern may touch: a rule for "content" must not rename the content field.
// Every other key is what was said and is redacted like a value, and the
// mandatory scan covers every key, so a credential used as a key is redacted
// all the same.
func (r *Redactor) guardWithLegacy(input string, keys [][2]int) (string, map[string]bool, []RedactionResult) {
	var edits []secretguard.TextReplacement
	var legacy []RedactionResult
	lower := strings.ToLower(input)
	for _, pattern := range r.patterns {
		if pattern.Pattern == nil || !pattern.MatchesKeyword(lower) || !secretguard.IsFixedRedactionMarker(pattern.Redact) {
			continue
		}
		for _, span := range patternMatchSpans(pattern, input) {
			match := input[span[0]:span[1]]
			if span[0] == span[1] || matchSkipped(match, pattern.SkipIf) || overlapsAny(span, keys) {
				continue
			}
			overlap := false
			for _, edit := range edits {
				if span[0] < edit.End && span[1] > edit.Start {
					overlap = true
					break
				}
			}
			if overlap {
				continue
			}
			edits = append(edits, secretguard.TextReplacement{Start: span[0], End: span[1], Marker: pattern.Redact})
			legacy = append(legacy, RedactionResult{PatternName: pattern.Name, Original: input[span[0]:span[1]], Position: span[0]})
		}
	}
	output, mandatory, used := secretguard.RedactTextWithReplacements(input, edits)
	found := map[string]bool{}
	var details []RedactionResult
	if used {
		details = legacy
		for _, result := range legacy {
			found[result.PatternName] = true
		}
	}
	for _, name := range mandatory {
		found[name] = true
		details = append(details, RedactionResult{PatternName: name})
	}
	return output, found, details
}

// containsJSONFieldBoundary detects the textual shape of a JSON field delimiter.
// Callers must verify structural context before treating it as a boundary,
// because passwords can contain JSON-like text.
func containsJSONFieldBoundary(match string) bool {
	return jsonFieldBoundaryPattern.MatchString(match)
}

var jsonFieldBoundaryPattern = regexp.MustCompile(`,\s*(?:\\{1,8}[ntr]\\{0,8})*\s*\\{0,8}"(?:\\.|[^"\\])*?\\{0,8}"\s*:`)

const maxConnectionBoundaryValidationWork = 4 << 20

func exceedsConnectionBoundaryValidationBudget(inputLength, unresolvedBoundaries int) bool {
	return unresolvedBoundaries > 0 && inputLength > maxConnectionBoundaryValidationWork/unresolvedBoundaries
}

// patternMatchSpans scans connection strings separately after real JSON field
// boundaries. Without the rescan, an uncredentialed URL can consume a later
// credentialed URL's @ as though it belonged to its own userinfo.
func patternMatchSpans(pattern SecretPattern, input string) [][]int {
	if pattern.Name != "connection_string" {
		return pattern.Pattern.FindAllStringIndex(input, -1)
	}

	fieldBoundaries := jsonFieldBoundaryCandidates(input)
	structuralBoundaries := structuralJSONFieldBoundaryIndex(input, fieldBoundaries, pattern.Pattern)
	if exceedsConnectionBoundaryValidationBudget(len(input), len(fieldBoundaries)-len(structuralBoundaries)) {
		if pattern.Pattern.MatchString(input) {
			// Drop the whole record rather than risk leaving a secret in an unparsed field.
			return [][]int{{0, len(input)}}
		}
		return nil
	}
	fieldBoundaryPositions := make([]int, len(fieldBoundaries))
	for i, boundary := range fieldBoundaries {
		fieldBoundaryPositions[i] = boundary[0]
	}
	structuralPositions := make([]int, 0, len(structuralBoundaries))
	for position := range structuralBoundaries {
		structuralPositions = append(structuralPositions, position)
	}
	slices.Sort(structuralPositions)
	return connectionStringSpansByField(pattern.Pattern, input, structuralPositions, fieldBoundaryPositions, structuralBoundaries, jsonLikeContainerSpans(input))
}

func connectionStringSpansByField(pattern *regexp.Regexp, input string, fieldBoundaries, candidates []int, structural map[int]struct{}, containers [][2]int) [][]int {
	var spans [][]int
	segmentStart := 0
	for _, boundary := range fieldBoundaries {
		spans = append(spans, connectionStringSpansInRange(pattern, input, segmentStart, boundary, candidates, structural, containers)...)
		segmentStart = boundary
	}
	spans = append(spans, connectionStringSpansInRange(pattern, input, segmentStart, len(input), candidates, structural, containers)...)
	return spans
}

func connectionStringSpansInRange(pattern *regexp.Regexp, input string, start, end int, candidates []int, structural map[int]struct{}, containers [][2]int) [][]int {
	var spans [][]int
	cursor := start
	for cursor < end {
		scanStart := cursor
		matches := pattern.FindAllStringIndex(input[scanStart:end], -1)
		if len(matches) == 0 {
			break
		}
		restart := false
		for _, match := range matches {
			matchStart, matchEnd := scanStart+match[0], scanStart+match[1]
			if matchStart == matchEnd {
				// FindAllStringIndex already enumerated the entire unchanged
				// range. Ignore zero-width matches without rescanning its suffix.
				continue
			}
			if boundary := firstJSONFieldBoundary(input, matchStart, matchEnd, candidates, structural, containers); boundary >= 0 {
				// A nested/escaped boundary was not available to the precomputed
				// index. Resume after it so a credential URL in the next field gets
				// its own match instead of being swallowed by this one.
				cursor = boundary + 1
				restart = true
				break
			}
			spans = append(spans, []int{matchStart, matchEnd})
			cursor = matchEnd
		}
		if !restart {
			break
		}
	}
	return spans
}

func firstJSONFieldBoundary(input string, start, end int, candidates []int, structural map[int]struct{}, containers [][2]int) int {
	index, _ := slices.BinarySearch(candidates, start)
	for index < len(candidates) && candidates[index] < end {
		position := candidates[index]
		if _, ok := structural[position]; ok {
			return position
		}
		// A JSON-looking object inside a connection string's password is data,
		// not a field boundary. It must not split the credential before its @.
		if isInsideConnectionJSON(containers, start, end, position) {
			index++
			continue
		}
		if isStructuralJSONFieldBoundary(input, position) {
			return position
		}
		index++
	}
	return -1
}

func isInsideConnectionJSON(containers [][2]int, start, end, position int) bool {
	index := sort.Search(len(containers), func(i int) bool { return containers[i][0] >= start })
	for index < len(containers) && containers[index][0] < position {
		container := containers[index]
		if position < container[1] && container[1] < end {
			return true
		}
		index++
	}
	return false
}

func jsonLikeContainerSpans(input string) [][2]int {
	type delimiter struct {
		open byte
		at   int
	}
	var stack []delimiter
	var containers [][2]int
	for i := 0; i < len(input); i++ {
		switch input[i] {
		case '{', '[':
			stack = append(stack, delimiter{open: input[i], at: i})
		case '}', ']':
			if len(stack) == 0 || (input[i] == '}' && stack[len(stack)-1].open != '{') || (input[i] == ']' && stack[len(stack)-1].open != '[') {
				continue
			}
			opening := stack[len(stack)-1].at
			stack = stack[:len(stack)-1]
			containers = append(containers, [2]int{opening, i})
		}
	}
	slices.SortFunc(containers, func(a, b [2]int) int { return a[0] - b[0] })
	return containers
}

func jsonFieldBoundaryCandidates(input string) [][]int {
	return jsonFieldBoundaryPattern.FindAllStringIndex(input, -1)
}

// structuralJSONFieldBoundaryIndex computes boundaries in one pass for valid
// JSON and for JSON objects embedded in log-prefixed text. The fallback below
// still handles nested/escaped JSON values, but the common multi-field path no
// longer revalidates and rescans the entire document for every URL match.
func structuralJSONFieldBoundaryIndex(input string, candidates [][]int, pattern *regexp.Regexp) map[int]struct{} {
	result := make(map[int]struct{})
	if len(candidates) == 0 {
		return result
	}
	candidateSet := make(map[int]struct{}, len(candidates))
	for _, candidate := range candidates {
		candidateSet[candidate[0]] = struct{}{}
	}

	if json.Valid([]byte(input)) {
		collectStructuralJSONFieldBoundaries(input, 0, candidateSet, result)
		return result
	}

	// A tool may prefix a serialized object with a label or prose. Parse each
	// object once, excluding braces that are part of a connection-string match
	// so JSON-like password contents cannot be mistaken for field structure.
	connectionMatches := pattern.FindAllStringIndex(input, -1)
	quoted, escaped := false, false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c != '{' || positionInSpans(connectionMatches, i) {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(input[i:]))
		var object json.RawMessage
		if err := decoder.Decode(&object); err != nil || len(object) == 0 || object[0] != '{' {
			continue
		}
		end := i + int(decoder.InputOffset())
		if end <= i || end > len(input) {
			continue
		}
		collectStructuralJSONFieldBoundaries(input[i:end], i, candidateSet, result)
		i = end - 1
	}
	return result
}

func positionInSpans(spans [][]int, position int) bool {
	index := sort.Search(len(spans), func(i int) bool { return spans[i][1] > position })
	return index < len(spans) && spans[index][0] <= position
}

func collectStructuralJSONFieldBoundaries(input string, base int, candidates, result map[int]struct{}) {
	var stack []byte
	inString, escaped := false, false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case ',':
			position := base + i
			if len(stack) > 0 && stack[len(stack)-1] == '{' {
				if _, ok := candidates[position]; ok {
					result[position] = struct{}{}
				}
			}
		}
	}
}

// isStructuralJSONFieldBoundary distinguishes an actual object field delimiter
// from JSON-like text embedded in a connection-string password. It supports a
// JSON document directly and one JSON-escaped representation of that document.
func isStructuralJSONFieldBoundary(input string, position int) bool {
	return isJSONFieldBoundaryInTextDepth(input, position, 0)
}

const maxNestedJSONBoundaryDepth = 4

func isJSONFieldBoundaryInTextDepth(input string, position, depth int) bool {
	if depth > maxNestedJSONBoundaryDepth || position < 0 || position >= len(input) || input[position] != ',' {
		return false
	}
	if json.Valid([]byte(input)) && isObjectFieldCommaAt(input, position) {
		return true
	}
	if isEmbeddedJSONFieldBoundary(input, position) {
		return true
	}
	normalized := normalizeEscapedWhitespaceOutsideStrings(input)
	if normalized != input && json.Valid([]byte(normalized)) {
		normalizedPrefix := normalizeEscapedWhitespaceOutsideStrings(input[:position])
		return isObjectFieldCommaAt(normalized, len(normalizedPrefix))
	}
	decoded, err := decodeJSONString(`"` + input + `"`)
	if err == nil && position >= 0 && position <= len(input) {
		decodedPrefix, prefixErr := decodeJSONString(`"` + input[:position] + `"`)
		if prefixErr == nil && isObjectFieldCommaAt(decoded, len(decodedPrefix)) {
			return true
		}
		if prefixErr == nil && isJSONFieldBoundaryInTextDepth(decoded, len(decodedPrefix), depth+1) {
			return true
		}
	}
	if json.Valid([]byte(input)) {
		return isNestedJSONFieldBoundaryDepth(input, position, depth+1)
	}
	return false
}

func isEmbeddedJSONFieldBoundary(input string, position int) bool {
	if position < 0 || position >= len(input) || input[position] != ',' {
		return false
	}
	quoted, escaped := false, false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
			continue
		}
		if c != '{' || i >= position {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(input[i:]))
		var object json.RawMessage
		if err := decoder.Decode(&object); err != nil || len(object) == 0 || object[0] != '{' {
			continue
		}
		end := i + int(decoder.InputOffset())
		if position < end {
			return isObjectFieldCommaAt(string(object), position-i)
		}
		i = end - 1
	}
	return false
}

func normalizeEscapedWhitespaceOutsideStrings(input string) string {
	var builder strings.Builder
	inString, escaped := false, false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if inString {
			builder.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			builder.WriteByte(c)
			continue
		}
		if c == '\\' && i+1 < len(input) {
			switch input[i+1] {
			case 'n':
				builder.WriteByte('\n')
			case 'r':
				builder.WriteByte('\r')
			case 't':
				builder.WriteByte('\t')
			default:
				builder.WriteByte(c)
				continue
			}
			i++
			continue
		}
		builder.WriteByte(c)
	}
	return builder.String()
}

func isNestedJSONFieldBoundaryDepth(input string, position, depth int) bool {
	if depth > maxNestedJSONBoundaryDepth {
		return false
	}
	stringStart := -1
	escaped := false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if stringStart < 0 {
			if c == '"' {
				stringStart = i
			}
			continue
		}
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c != '"' {
			continue
		}
		if position > stringStart && position < i {
			literal := input[stringStart : i+1]
			decoded, err := decodeJSONString(literal)
			if err != nil {
				return false
			}
			decodedPrefix, err := decodeJSONString(input[stringStart:position] + `"`)
			if err != nil {
				return false
			}
			return isJSONFieldBoundaryInTextDepth(decoded, len(decodedPrefix), depth)
		}
		stringStart = -1
	}
	return false
}

func decodeJSONString(literal string) (string, error) {
	var decoded string
	if err := json.Unmarshal([]byte(literal), &decoded); err != nil {
		return "", err
	}
	return decoded, nil
}

func isObjectFieldCommaAt(input string, position int) bool {
	if position < 0 || position >= len(input) || input[position] != ',' ||
		!jsonFieldBoundaryPattern.MatchString(input[position:]) {
		return false
	}

	var stack []byte
	inString, escaped := false, false
	for i := 0; i < position; i++ {
		c := input[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return !inString && len(stack) > 0 && stack[len(stack)-1] == '{'
}

func replacePatternMatches(input string, spans [][]int, replacement string, skipIf []string) string {
	var builder strings.Builder
	last := 0
	for _, span := range spans {
		match := input[span[0]:span[1]]
		if matchSkipped(match, skipIf) {
			continue
		}
		builder.WriteString(input[last:span[0]])
		builder.WriteString(replacement)
		last = span[1]
	}
	if last == 0 {
		return input
	}
	builder.WriteString(input[last:])
	return builder.String()
}

func (r *Redactor) redactStructuredMapWithLegacy(data map[string]any) bool {
	encoded, err := json.Marshal(data)
	if err != nil {
		return false
	}
	out, _, _ := r.guardWithLegacy(string(encoded), shapeKeySpans(string(encoded)))
	if out == string(encoded) {
		return false
	}
	var normalized map[string]any
	decode := func(text string) error {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		return decoder.Decode(&normalized)
	}
	if decode(out) != nil {
		// A legacy whole-match marker can include surrounding JSON punctuation,
		// and two keys redacted to one name are refused whole by the mandatory
		// guard. Keep valid framing by using the mandatory serializer; the
		// pattern pass then redacts those values and keys one by one.
		out, _ = secretguard.RedactText(string(encoded))
		if decode(out) != nil {
			return false
		}
	}
	for key := range data {
		delete(data, key)
	}
	for key, value := range normalized {
		data[key] = value
	}
	return true
}

func overlapsAny(span []int, spans [][2]int) bool {
	for _, k := range spans {
		if span[0] < k[1] && span[1] > k[0] {
			return true
		}
	}
	return false
}
