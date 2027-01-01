package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/signing"
)

const (
	childArgsEnv  = "SIGN_MANIFEST_TEST_ARGS"
	artifactName  = "redaction"
	signingKeyEnv = "SAGEOX_CLI_SIGNING_KEY"
)

// TestSignManifestChild is the entry point of the subprocess that runs main(),
// because every refusal path ends in os.Exit.
func TestSignManifestChild(t *testing.T) {
	args, ok := os.LookupEnv(childArgsEnv)
	if !ok {
		t.Skip("helper process entry point")
	}
	os.Args = append([]string{"sign-manifest"}, strings.Fields(args)...)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
	os.Exit(0)
}

func runTool(t *testing.T, dir, key string, args ...string) (string, int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSignManifestChild$")
	cmd.Dir = dir
	cmd.Env = []string{
		childArgsEnv + "=" + strings.Join(args, " "),
		signingKeyEnv + "=" + key,
		"GORACE=atexit_sleep_ms=0",
		"GOCOVERDIR=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	if err != nil {
		t.Fatalf("run tool: %v", err)
	}
	return string(out), 0
}

func newKey(t *testing.T) (ed25519.PublicKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return pub, base64.StdEncoding.EncodeToString(priv)
}

func readSignatures(t *testing.T, dir string) SignaturesFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, signaturesFile))
	if err != nil {
		t.Fatalf("read signatures: %v", err)
	}
	var f SignaturesFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("decode signatures: %v", err)
	}
	return f
}

func writeSignatures(t *testing.T, dir string, data []byte) {
	t.Helper()
	path := filepath.Join(dir, signaturesFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write signatures: %v", err)
	}
}

// Failure prevented: a release signed with a signature that does not match the
// published key or the artifact content, so every shipped binary reports tampering.
func TestSignThenVerifyRoundTrip(t *testing.T) {
	// in process: the success paths never exit, and t.Chdir rules out t.Parallel
	dir := t.TempDir()
	t.Chdir(dir)
	pub, key := newKey(t)
	t.Setenv(signingKeyEnv, key)
	signAndUpdate()

	f := readSignatures(t, dir)
	if want := base64.StdEncoding.EncodeToString(pub); f.PublicKey != want {
		t.Fatalf("public_key = %q, want the key derived from the signing key %q", f.PublicKey, want)
	}
	sig, err := base64.StdEncoding.DecodeString(f.Signatures[artifactName])
	if err != nil {
		t.Fatalf("signature is not base64: %v", err)
	}
	manifest, err := signing.GetManifestBytes(artifactName)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	digest := sha256.Sum256(manifest)
	if !ed25519.Verify(pub, digest[:], sig) {
		t.Fatal("written signature does not verify against the artifact manifest")
	}

	// returns only if every artifact verified; otherwise it exits the process
	verifySignatures()
	if signing.EmbeddedPublicKey != "" || signing.EmbeddedSignatures != "" {
		t.Fatal("verify left the file's key embedded in the signing package")
	}

	out, code := runTool(t, dir, "", "--verify")
	if code != 0 || !strings.Contains(out, artifactName+": valid") {
		t.Fatalf("verify of a freshly signed file: exit %d: %s", code, out)
	}
}

// Failure prevented: the release gate passing a tampered, foreign-key, unsigned
// or unreadable signatures file.
func TestVerifyRefusesBadSignatureFiles(t *testing.T) {
	t.Parallel()
	good := t.TempDir()
	_, key := newKey(t)
	if out, code := runTool(t, good, key); code != 0 {
		t.Fatalf("sign exited %d: %s", code, out)
	}
	signed := readSignatures(t, good)
	otherPub, otherPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	foreignDigest := sha256.Sum256([]byte("a different artifact"))
	signedByKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	b64 := base64.StdEncoding.EncodeToString

	tests := []struct {
		name   string
		mutate func(f *SignaturesFile)
		raw    []byte // overrides mutate
		want   string
	}{
		{
			name: "signature over different content",
			mutate: func(f *SignaturesFile) {
				f.Signatures[artifactName] = b64(ed25519.Sign(signedByKey, foreignDigest[:]))
			},
			want: artifactName + ": INVALID",
		},
		{
			name: "signature from another key",
			mutate: func(f *SignaturesFile) {
				f.Signatures[artifactName] = b64(ed25519.Sign(otherPriv, foreignDigest[:]))
			},
			want: artifactName + ": INVALID",
		},
		{
			name:   "public key swapped",
			mutate: func(f *SignaturesFile) { f.PublicKey = b64(otherPub) },
			want:   artifactName + ": INVALID",
		},
		{
			name:   "artifact signature removed",
			mutate: func(f *SignaturesFile) { f.Signatures = map[string]string{"other": "AAAA"} },
			want:   artifactName + ": MISSING",
		},
		{
			name:   "signature not base64",
			mutate: func(f *SignaturesFile) { f.Signatures[artifactName] = "!!not-base64!!" },
			want:   "failed to decode signature",
		},
		{
			name:   "signature truncated",
			mutate: func(f *SignaturesFile) { f.Signatures[artifactName] = b64([]byte("short")) },
			want:   "invalid signature size",
		},
		{
			name:   "public key truncated",
			mutate: func(f *SignaturesFile) { f.PublicKey = b64([]byte("short")) },
			want:   "invalid public key size",
		},
		{name: "not JSON", raw: []byte("{"), want: "invalid JSON"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			data := tt.raw
			if data == nil {
				f := signed
				f.Signatures = map[string]string{artifactName: signed.Signatures[artifactName]}
				tt.mutate(&f)
				var err error
				if data, err = json.Marshal(f); err != nil {
					t.Fatalf("marshal: %v", err)
				}
			}
			writeSignatures(t, dir, data)

			out, code := runTool(t, dir, "", "--verify")
			if code != 1 || !strings.Contains(out, tt.want) {
				t.Fatalf("exit %d, want 1 with %q: %s", code, tt.want, out)
			}
			if strings.Contains(out, "All signatures valid") {
				t.Fatalf("refused file was reported valid: %s", out)
			}
		})
	}

	t.Run("no signatures file", func(t *testing.T) {
		t.Parallel()
		out, code := runTool(t, t.TempDir(), "", "--verify")
		if code != 1 || !strings.Contains(out, "cannot read") {
			t.Fatalf("exit %d, want 1: %s", code, out)
		}
	})
}

// Failure prevented: a missing or malformed signing key overwriting the
// published signatures, or exiting 0 so the release continues unsigned.
func TestSignRefusesBadKeyAndKeepsPublishedFile(t *testing.T) {
	t.Parallel()
	published := []byte(`{"public_key":"published"}`)
	tests := []struct{ name, key, want string }{
		{"unset", "", "not set"},
		{"not base64", "%%%", "invalid private key"},
		{"seed only", base64.StdEncoding.EncodeToString(make([]byte, ed25519.SeedSize)), "invalid private key size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeSignatures(t, dir, published)

			out, code := runTool(t, dir, tt.key)
			if code != 1 || !strings.Contains(out, tt.want) {
				t.Fatalf("exit %d, want 1 with %q: %s", code, tt.want, out)
			}
			got, err := os.ReadFile(filepath.Join(dir, signaturesFile))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(got) != string(published) {
				t.Fatalf("published file was rewritten: %s", got)
			}
		})
	}
}
