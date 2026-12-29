package lfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sageox/ox/internal/secretguard"
	"github.com/stretchr/testify/require"
)

func TestJSONPropertyCredentialsRefusedBeforeUpload(t *testing.T) {
	useBundledSessionRules(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	for _, tc := range []struct{ key, value string }{
		{"sentryAuthToken", strings.Repeat("0123456789abcdef", 4)},
		{"apiKey", "q7W9e2R4t6Y8u1I3o5P0a2S4d6F8g0H2"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			plain := fmt.Sprintf(`{%q:%q}`, tc.key, tc.value)
			escaped := fmt.Sprintf(`{"\u%04x%s":"\u%04x%s"}`, tc.key[0], tc.key[1:], tc.value[0], tc.value[1:])
			entry, err := json.Marshal(map[string]any{"type": "user", "content": escaped})
			require.NoError(t, err)
			jsonl := "{\"type\":\"user\",\"content\":\"ordinary notes\"}\n" + string(entry) + "\n"
			for _, input := range []string{plain, escaped, jsonl} {
				err := UploadObject(&Action{Href: server.URL}, []byte(input))
				var refused *secretguard.RefusedError
				require.ErrorAs(t, err, &refused)
				require.NotContains(t, err.Error(), tc.value)
				redacted, _ := secretguard.RedactText(input)
				_, err = prepareUploads(context.Background(), map[string][]byte{"raw.jsonl": []byte(redacted)})
				require.NoError(t, err)
			}
		})
	}
	require.Zero(t, requests.Load(), "refused JSON must never reach PUT")
}

func TestEveryUploadBoundaryRefusesSecretsBeforeNetwork(t *testing.T) {
	for _, name := range []string{"single-blob", "single-object", "batch-upload", "batch-existing", "recovery", "recovery-direct"} {
		t.Run(name, func(t *testing.T) {
			useBundledSessionRules(t)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			content := []byte("MAILLAB_API_KEY=syntheticOpaqueLFSBoundarySentinel39xyAZ")
			ref := NewFileRef(content)
			client := NewClient(server.URL, "oauth2", "test-token")
			action := &Action{Href: server.URL}
			var err error
			switch name {
			case "single-blob":
				_, err = UploadBlob(client, content)
			case "single-object":
				err = UploadObject(action, content)
			case "batch-upload", "batch-existing":
				obj := BatchResponseObject{OID: ref.BareOID(), Size: ref.Size}
				if name == "batch-upload" {
					obj.Actions = &Actions{Upload: action}
				}
				results := UploadAll(&BatchResponse{Objects: []BatchResponseObject{obj}}, map[string][]byte{ref.BareOID(): content}, 1)
				require.Len(t, results, 1)
				err = results[0].Error
			case "recovery":
				err = uploadRecoveryBlob(context.Background(), client, recoveryUpload{entry: pointerEntry{relPath: "sessions/example/raw.jsonl", ref: ref}, content: content})
			case "recovery-direct":
				err = putRecoveryObject(context.Background(), action, content)
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "Sentinel39")
			require.Zero(t, requests.Load(), "no batch request or PUT may occur for refused bytes")
		})
	}
}
func TestAtlassianUploadRefusedBeforeNetwork(t *testing.T) {
	useBundledSessionRules(t)
	token := "ATATT3" + strings.Repeat("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 3)
	content := []byte(`{"type":"tool_result","tool_output":"` + token + `"}` + "\n")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, err := prepareUpload(context.Background(), "raw.jsonl", content)
	require.ErrorContains(t, err, "publication refused")
	require.NotContains(t, err.Error(), token)
	err = UploadObject(&Action{Href: server.URL + "/objects/synthetic"}, content)
	require.ErrorContains(t, err, "publication refused")
	require.NotContains(t, err.Error(), token)
	require.Zero(t, requests.Load(), "credential-bearing bytes must never reach storage")
}

func TestEveryUploadBoundaryWaitsForFreshRules(t *testing.T) {
	original := currentSessionRules
	currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) {
		return nil, errors.New("current rules unavailable")
	}
	t.Cleanup(func() { currentSessionRules = original })
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	content := []byte("benign content")
	ref := NewFileRef(content)
	action := &Action{Href: server.URL}
	client := NewClient(server.URL, "oauth2", "test-token")
	_, err := UploadBlob(client, content)
	require.Error(t, err)
	require.Error(t, UploadObject(action, content))
	results := UploadAll(&BatchResponse{Objects: []BatchResponseObject{{OID: ref.BareOID(), Size: ref.Size}}}, map[string][]byte{ref.BareOID(): content}, 1)
	require.Len(t, results, 1)
	require.Error(t, results[0].Error)
	require.Error(t, uploadRecoveryBlob(context.Background(), client, recoveryUpload{entry: pointerEntry{relPath: "sessions/example/raw.jsonl", ref: ref}, content: content}))
	require.Error(t, putRecoveryObject(context.Background(), action, content))
	require.Zero(t, requests.Load())
}
func TestFreshRulesCoverDirectUploadAndAlreadyPresentBytes(t *testing.T) {
	rules, err := secretguard.NewRules([]byte("[[rules]]\nid='future-provider'\nregex='futurekey_[A-Z0-9]{12}'\n"))
	require.NoError(t, err)
	original := currentSessionRules
	var fetches atomic.Int32
	currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { fetches.Add(1); return rules, nil }
	t.Cleanup(func() { currentSessionRules = original })
	content := []byte("futurekey_ABCDEFGHIJ12")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	require.Error(t, UploadObject(&Action{Href: server.URL}, content))
	ref := NewFileRef(content)
	results := UploadAll(&BatchResponse{Objects: []BatchResponseObject{{OID: ref.BareOID(), Size: ref.Size}}}, map[string][]byte{ref.BareOID(): content}, 1)
	require.Len(t, results, 1)
	require.Error(t, results[0].Error)
	require.EqualValues(t, 2, fetches.Load())
	require.Zero(t, requests.Load())
}
func TestUploadProofOwnsExactBufferAndRefreshesOncePerBatch(t *testing.T) {
	useBundledSessionRules(t)
	original := currentSessionRules
	var fetches atomic.Int32
	currentSessionRules = func(ctx context.Context) (*secretguard.RuleSet, error) { fetches.Add(1); return original(ctx) }
	t.Cleanup(func() { currentSessionRules = original })
	input := []byte("benign buffer")
	proofs, err := prepareUploads(context.Background(), map[string][]byte{"first": input, "second": []byte("another benign buffer")})
	require.NoError(t, err)
	copy(input, strings.Repeat("X", len(input)))
	require.Equal(t, "benign buffer", string(proofs["first"].content))
	require.EqualValues(t, 1, fetches.Load())
}

func TestValidatePublicationContent(t *testing.T) {
	t.Run("benign content passes", func(t *testing.T) {
		useBundledSessionRules(t)
		require.NoError(t, ValidatePublicationContent(context.Background(), "standup.vtt", []byte("WEBVTT\n\nPerson A: hello\n")))
	})

	t.Run("bundled credential refused without disclosure", func(t *testing.T) {
		useBundledSessionRules(t)
		secret := "MAILLAB_API_KEY=syntheticOpaqueLFSBoundarySentinel39xyAZ"
		err := ValidatePublicationContent(context.Background(), "standup.vtt", []byte(secret))
		require.ErrorContains(t, err, "content contains credentials")
		require.NotContains(t, err.Error(), "Sentinel39")
	})

	t.Run("current catalog credential refused", func(t *testing.T) {
		rules, err := secretguard.NewRules([]byte("[[rules]]\nid='future-provider'\nregex='futurekey_[A-Z0-9]{12}'\n"))
		require.NoError(t, err)
		original := currentSessionRules
		currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return rules, nil }
		t.Cleanup(func() { currentSessionRules = original })

		err = ValidatePublicationContent(context.Background(), "standup.vtt", []byte("futurekey_ABCDEFGHIJ12"))
		require.ErrorContains(t, err, "content contains credentials")
		require.NotContains(t, err.Error(), "ABCDEFGHIJ12")
	})

	t.Run("unavailable current rules fail closed", func(t *testing.T) {
		original := currentSessionRules
		currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) {
			return nil, errors.New("current rules unavailable")
		}
		t.Cleanup(func() { currentSessionRules = original })

		err := ValidatePublicationContent(context.Background(), "standup.vtt", []byte("benign content"))
		require.ErrorContains(t, err, "current rules unavailable")
	})

	t.Run("LFS pointer refused", func(t *testing.T) {
		useBundledSessionRules(t)
		pointer := []byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 42\n")
		err := ValidatePublicationContent(context.Background(), "standup.vtt", pointer)
		require.ErrorIs(t, err, ErrPointerContent)
	})
}
