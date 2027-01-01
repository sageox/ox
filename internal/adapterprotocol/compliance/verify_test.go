package compliance

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// conformingAdapter is a protocol-complete adapter with subagent support,
// written in shell so each check starts quickly.
const conformingAdapter = `
case "$1" in
info) echo '{"name":"fake","version":"1.0","type":"coding-agent","protocol_version":PROTO,"capabilities":["CAP"]}' ;;
detect) echo '{"detected":false,"reason":"no session files"}' ;;
find-session) echo '{"error":"repo root does not exist"}'; exit 1 ;;
--serve)
  while read -r line; do
    id=${line#*\"id\":}; id=${id%%[,\}]*}
    w=${line#*\"worker_id\":\"}; w=${w%%\"*}
    case "$line" in
    *'"method":"shutdown"'*) echo "{\"id\":$id,\"result\":{}}"; exit 0 ;;
    *'"method":"spawn_subagent"'*)
      echo "{\"id\":$id,\"result\":{\"worker_id\":\"$w\",\"status\":\"starting\"}}"
      if [ "$id" = 10 ]; then echo "{\"event\":\"DONE\",\"data\":{\"worker_id\":\"$w\"}}"; fi ;;
    *'"method":"subagent_status"'*) echo "{\"id\":$id,\"result\":{\"worker_id\":\"$w\",\"status\":\"running\"}}" ;;
    *'"method":"cancel_subagent"'*)
      echo "{\"id\":$id,\"result\":{\"status\":\"canceling\"}}"
      echo "{\"event\":\"FAILED\",\"data\":{\"worker_id\":\"$w\",\"exit_reason\":\"canceled\"}}" ;;
    *) echo "{\"id\":$id,\"error\":{\"code\":\"NOTFOUND\",\"message\":\"unknown method\"}}" ;;
    esac
  done ;;
esac
`

// adapterScript fills in the protocol constants after applying replacements,
// given as old/new pairs that each introduce one defect.
func adapterScript(t *testing.T, capability string, replacements ...string) string {
	t.Helper()
	body := conformingAdapter
	for i := 0; i < len(replacements); i += 2 {
		require.Contains(t, body, replacements[i])
		body = strings.Replace(body, replacements[i], replacements[i+1], 1)
	}
	for _, m := range [][2]string{
		{`"method":"spawn_subagent"`, `"method":"` + adapterprotocol.MethodSpawnSubagent + `"`},
		{`"method":"subagent_status"`, `"method":"` + adapterprotocol.MethodSubagentStatus + `"`},
		{`"method":"cancel_subagent"`, `"method":"` + adapterprotocol.MethodCancelSubagent + `"`},
		{"PROTO", strconv.Itoa(adapterprotocol.ProtocolVersion)},
		{"CAP", capability},
		{"DONE", adapterprotocol.EventSubagentCompleted},
		{"FAILED", adapterprotocol.EventSubagentFailed},
		{"NOTFOUND", adapterprotocol.ErrCodeMethodNotFound},
	} {
		body = strings.ReplaceAll(body, m[0], m[1])
	}
	return scriptAdapter(t, body)
}

func verifyAdapter(binary string) (string, error) {
	var output bytes.Buffer
	err := Verify(context.Background(), binary, &output)
	return output.String(), err
}

// Failure prevented: `ox adapter verify` rejects a correct third-party adapter,
// or skips the checks for a capability the adapter declares.
func TestVerifyAcceptsConformingAdapter(t *testing.T) {
	t.Parallel()
	subagentChecks := []string{"serve/spawn-subagent", "serve/subagent-status", "serve/cancel-subagent"}
	tests := []struct {
		name, capability string
		ran, notRan      []string
	}{
		{"with subagents", adapterprotocol.CapSubagentController, subagentChecks, []string{"serve/spawn-subagent-method-not-found"}},
		{"without subagents", "none", []string{"serve/spawn-subagent-method-not-found"}, subagentChecks},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var replacements []string
			if tt.capability == "none" {
				replacements = []string{`*'"method":"spawn_subagent"'*)`, `'unused')`}
			}
			output, err := verifyAdapter(adapterScript(t, tt.capability, replacements...))
			require.NoError(t, err, output)
			for _, name := range tt.ran {
				assert.Contains(t, output, "--- PASS: "+name+"\n")
			}
			for _, name := range tt.notRan {
				assert.NotContains(t, output, "=== RUN   "+name+"\n")
			}
		})
	}
}

// Failure prevented: a protocol violation passes its check and only shows up
// later as lost sessions or a hung subagent.
func TestChecksRejectProtocolViolations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, old, new, reason string
		check                  func(*Suite) func(TestContext)
	}{
		{"no version", `"version":"1.0",`, ``, "info.version must not be empty",
			func(s *Suite) func(TestContext) { return s.TestInfo }},
		{"stale protocol", `PROTO`, `0`, "protocol_version = 0",
			func(s *Suite) func(TestContext) { return s.TestInfoProtocolVersion }},
		{"detect gives no reason", `,"reason":"no session files"`, ``, "detect.reason",
			func(s *Suite) func(TestContext) { return s.TestDetect }},
		{"silent find-session success", `echo '{"error":"repo root does not exist"}'; exit 1`, `exit 0`, "exited 0 without error field",
			func(s *Suite) func(TestContext) { return s.TestFindSessionBadRepoRoot }},
		{"accepts unknown method", `\"error\":{\"code\":\"NOTFOUND\",\"message\":\"unknown method\"}`, `\"result\":{}`, "expected error for unknown method",
			func(s *Suite) func(TestContext) { return s.TestServeUnknownMethod }},
		{"spawn loses worker id", `\"worker_id\":\"$w\",\"status\":\"starting\"`, `\"worker_id\":\"other\",\"status\":\"starting\"`, `result.worker_id = "other"`,
			func(s *Suite) func(TestContext) { return s.TestSpawnSubagent }},
		{"invented worker status", `\"status\":\"running\"`, `\"status\":\"busy\"`, `"busy", not a valid worker status`,
			func(s *Suite) func(TestContext) { return s.TestSubagentStatus }},
		// the adapter exits after the wrong event so the check need not wait
		{"cancel reported as crash", `\"exit_reason\":\"canceled\"}}"`, `\"exit_reason\":\"crashed\"}}"; exit 0`, `exit_reason = "crashed"`,
			func(s *Suite) func(TestContext) { return s.TestCancelSubagent }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			binary := adapterScript(t, adapterprotocol.CapSubagentController, tt.old, tt.new)
			failed, output := runCheckForTest(t, tt.check(&Suite{Binary: binary}))
			assert.True(t, failed, output)
			assert.Contains(t, output, tt.reason)
		})
	}
}

// Failure prevented: one failing check is lost among the passing ones and
// `ox adapter verify` exits zero.
func TestVerifyFailsWhenOneCheckFails(t *testing.T) {
	t.Parallel()
	binary := adapterScript(t, adapterprotocol.CapSubagentController, `,"reason":"no session files"`, ``)
	output, err := verifyAdapter(binary)
	require.ErrorContains(t, err, "1 of 11 compliance tests failed", output)
	assert.Contains(t, output, "--- FAIL: detect\n")
	assert.Contains(t, output, "--- PASS: serve/cancel-subagent\n", "later checks still run")
}
