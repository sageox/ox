package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/signing"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a tampered redaction catalog verifies with exit 0, or a
// genuine release build reports tampering.
func TestPolicyCmd_RedactionVerifyVerdicts(t *testing.T) {
	hashHex := signing.Verify(session.ArtifactName).Hash
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	digest, err := hex.DecodeString(hashHex) // releases sign the manifest hash
	require.NoError(t, err)
	good := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, digest))
	wrong := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("another catalog")))
	key := base64.StdEncoding.EncodeToString(pub)

	prevKey, prevSigs := signing.EmbeddedPublicKey, signing.EmbeddedSignatures
	t.Cleanup(func() { signing.EmbeddedPublicKey, signing.EmbeddedSignatures = prevKey, prevSigs })

	tests := []struct {
		name, key, sigs, want, wantErr string
	}{
		{"dev build", "", "", "Not configured", ""},
		{"valid", key, "redaction:" + good, "VALID", ""},
		{"tampered", key, "redaction:" + wrong, "INVALID", "signature verification failed"},
		{"signature missing", key, "other:" + good, "ERROR", "no signature found"},
		{"bad key", "!!!", "redaction:" + good, "ERROR", "decode public key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			signing.EmbeddedPublicKey, signing.EmbeddedSignatures = tt.key, tt.sigs
			var runErr error
			out := ansi.Strip(captureStdoutForPlanCLI(t, func() {
				runErr = runRedactionVerify(&cobra.Command{}, nil)
			}))
			assert.Contains(t, out, tt.want)
			if tt.wantErr == "" {
				require.NoError(t, runErr)
				assert.Contains(t, out, hashHex)
				return
			}
			require.ErrorContains(t, runErr, tt.wantErr)
		})
	}
}

// Failure prevented: an agent is told the redaction policy is something other
// than what is enforced (repo rules or rule parse errors silently missing).
func TestPolicyCmd_AgentRedactPolicyReportsAllSources(t *testing.T) {
	project := t.TempDir()
	writeFixtureFile(t, filepath.Join(project, ".sageox", "config.json"), `{"config_version":"2","repo_id":"repo_redactpolicy"}`)
	writeFixtureFile(t, filepath.Join(project, ".sageox", "REDACT.md"),
		"```redact\nliteral \"project-nightjar\" -> [CODENAME]\nbogus rule\n```\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(project)

	run := func(text bool) string {
		cmd := &cobra.Command{}
		cmd.Flags().Bool("text", text, "")
		var err error
		out := captureStdoutForPlanCLI(t, func() { err = runAgentRedactPolicy(cmd, nil) })
		require.NoError(t, err)
		return out
	}

	var policy redactPolicyJSON
	require.NoError(t, json.Unmarshal([]byte(run(false)), &policy))
	bySource := map[string]redactSourceJSON{}
	total := 0
	for _, s := range policy.Sources {
		bySource[s.Name] = s
		total += len(s.Patterns)
	}
	assert.Equal(t, total, policy.TotalPatterns)
	assert.Len(t, bySource["builtin"].Patterns, session.GenerateManifest().PatternCount())
	assert.Equal(t, "not_configured", bySource["builtin"].SignatureStatus)
	require.Len(t, bySource["repo"].Patterns, 1)
	assert.Equal(t, "[CODENAME]", bySource["repo"].Patterns[0].Redact)
	assert.Equal(t, 2, bySource["repo"].Patterns[0].Line)
	require.Len(t, policy.ParseErrors, 1)
	assert.Contains(t, policy.ParseErrors[0], "REDACT.md")

	text := ansi.Strip(run(true))
	assert.Contains(t, text, `"project-nightjar" -> [CODENAME]`)
	assert.Contains(t, text, "Parse Errors:")
	assert.Contains(t, text, "not configured (dev build)")
}
