package lfs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/session/pipeline"
	"github.com/sageox/ox/internal/trace/materialize"
	"github.com/sageox/ox/internal/trace/model"
	"github.com/stretchr/testify/require"
)

func TestGzipCredentialsRefusedAcrossUploadPaths(t *testing.T) {
	useBundledSessionRules(t)
	catalog, err := os.ReadFile("../secretguard/gitleaks.toml")
	require.NoError(t, err)
	rules, err := secretguard.NewRules(append(catalog, "\n[[rules]]\nid='future-format'\nregex='future_[a-z]{8}'\n"...))
	require.NoError(t, err)
	original := currentSessionRules
	currentSessionRules = func(context.Context) (*secretguard.RuleSet, error) { return rules, nil }
	t.Cleanup(func() { currentSessionRules = original })
	compress := func(text string) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, err := w.Write([]byte(text))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return buf.Bytes()
	}
	clean := compress("ordinary trace notes\n")
	for _, secret := range []string{"AKIA" + "QWERTYUIOPASDFGH", "future_qzxwvjkp"} {
		plain := strings.Repeat("{\"content\":\"ordinary notes\"}\n", 16) + fmt.Sprintf("{\"content\":%q}\n", secret)
		require.Error(t, rules.ValidateContent("blob", []byte(plain)))
		content := compress(plain)
		_, found := rules.RedactText(string(content))
		require.Empty(t, found, "fixture must hide the credential from the wire-byte scan")
		for _, path := range []string{"blob", "object", "all", "session", "publish spans", "publish events", "daemon spans", "daemon events"} {
			t.Run(secret[:4]+"/"+path, func(t *testing.T) {
				requests := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					// Only the clean first sidecar may reach the batch API when
					// the credential is in the second (events) sidecar.
					var req struct {
						Objects []BatchObject `json:"objects"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					response := BatchResponse{Transfer: "basic"}
					for _, obj := range req.Objects {
						if obj.OID != NewFileRef(clean).BareOID() {
							t.Error("credential-bearing content reached the batch API")
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						response.Objects = append(response.Objects, BatchResponseObject{OID: obj.OID, Size: obj.Size})
					}
					_ = json.NewEncoder(w).Encode(response)
				}))
				defer server.Close()
				client := NewClient(server.URL, "test", "test")
				cache, ledger := t.TempDir(), t.TempDir()
				var uploadErr error
				wantRequests := 0
				switch path {
				case "blob":
					_, uploadErr = UploadBlob(client, content)
				case "object":
					uploadErr = UploadObject(&Action{Href: server.URL}, content)
				case "all":
					oid := NewFileRef(content).BareOID()
					results := UploadAll(&BatchResponse{Objects: []BatchResponseObject{{OID: oid}}}, map[string][]byte{oid: content}, 1)
					require.Len(t, results, 1)
					uploadErr = results[0].Error
				case "session":
					require.NoError(t, os.WriteFile(filepath.Join(cache, "raw.jsonl"), content, 0600))
					_, uploadErr = UploadSessionFiles(client, cache, nil)
				default:
					spans, events := content, clean
					if path == "publish events" || path == "daemon events" {
						spans, events = clean, content
						wantRequests = 2 // clean spans upload and persistence probe
					}
					require.NoError(t, os.WriteFile(filepath.Join(cache, pipeline.LedgerFileTraceSpans), spans, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(cache, pipeline.LedgerFileTraceEvents), events, 0600))
					upload := func(data []byte) (UploadedRef, error) { return UploadTraceBlob(client, data) }
					if path == "publish spans" || path == "publish events" {
						_, uploadErr = PublishTraceFiles(cache, ledger, upload)
					} else {
						_, uploadErr = UploadTraceFiles(cache, upload)
					}
					for name, want := range map[string][]byte{pipeline.LedgerFileTraceSpans: spans, pipeline.LedgerFileTraceEvents: events} {
						got, err := os.ReadFile(filepath.Join(cache, name))
						require.NoError(t, err)
						require.Equal(t, want, got, "refused content must stay in the private cache")
						require.NoFileExists(t, filepath.Join(ledger, name))
					}
				}
				var refused *secretguard.RefusedError
				require.ErrorAs(t, uploadErr, &refused)
				require.NotContains(t, uploadErr.Error(), secret)
				require.Equal(t, wantRequests, requests)
			})
		}
	}
}

func TestMaterializedTraceAttributesUploadUnchanged(t *testing.T) {
	useBundledSessionRules(t)
	for _, secretSidecar := range []string{"", "spans", "events"} {
		t.Run("secret="+secretSidecar, func(t *testing.T) {
			const native = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
			spool, cache, ledger := t.TempDir(), filepath.Join(t.TempDir(), ".sageox", "cache", "sessions", "recording"), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(spool, native), 0700))
			body := func(signal string) string {
				resource, scope, records := "resourceSpans", "scopeSpans", "spans"
				if signal == "events" {
					resource, scope, records = "resourceLogs", "scopeLogs", "logRecords"
				}
				attrs := `{"key":"session.id","value":{"stringValue":"` + native + `"}}`
				if signal == secretSidecar {
					attrs += `,{"key":"api.key","value":{"stringValue":"opaque-private-value"}}`
				}
				return fmt.Sprintf(`{%q:[{%q:[{%q:[{"attributes":[%s]}]}]}]}`+"\n", resource, scope, records, attrs)
			}
			spans, events := body("spans"), body("events")
			require.NoError(t, os.WriteFile(filepath.Join(spool, native, "traces.jsonl"), []byte(spans), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(spool, native, "logs.jsonl"), []byte(events), 0600))
			now := time.Now()
			_, err := materialize.Build(spool, cache, &model.Capture{Boundaries: []model.Boundary{
				{Action: "start", At: now, Offsets: map[string]model.Offsets{native: {}}},
				{Action: "stop", At: now, Offsets: map[string]model.Offsets{native: {Spans: int64(len(spans)), Events: int64(len(events))}}},
			}})
			require.NoError(t, err)
			originals := map[string][]byte{}
			allowed := map[string][]byte{}
			for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
				originals[name], err = os.ReadFile(filepath.Join(cache, name))
				require.NoError(t, err)
				if secretSidecar == "" || (secretSidecar == "events" && name == pipeline.LedgerFileTraceSpans) {
					allowed[ComputeOID(originals[name])] = originals[name]
				}
			}
			uploaded := map[string][]byte{}
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					oid := filepath.Base(r.URL.Path)
					data, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(allowed[oid], data) || allowed[oid] == nil {
						t.Error("unexpected or altered trace upload")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					uploaded[oid] = data
					w.WriteHeader(http.StatusOK)
					return
				}
				var req struct {
					Operation string        `json:"operation"`
					Objects   []BatchObject `json:"objects"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				resp := BatchResponse{Transfer: "basic"}
				for _, obj := range req.Objects {
					if allowed[obj.OID] == nil {
						t.Error("credential-bearing trace reached the batch API")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					result := BatchResponseObject{OID: obj.OID, Size: obj.Size}
					if req.Operation == "upload" {
						result.Actions = &Actions{Upload: &Action{Href: server.URL + "/upload/" + obj.OID}}
					}
					resp.Objects = append(resp.Objects, result)
				}
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer server.Close()
			client := NewClient(server.URL, "test", "test")
			refs, err := PublishTraceFiles(cache, ledger, func(data []byte) (UploadedRef, error) { return UploadTraceBlob(client, data) })
			if secretSidecar == "" {
				require.NoError(t, err)
				require.Len(t, refs, 2)
				require.Equal(t, allowed, uploaded)
			} else {
				var refused *secretguard.RefusedError
				require.ErrorAs(t, err, &refused)
				require.Nil(t, refs)
			}
			for name, original := range originals {
				got, err := os.ReadFile(filepath.Join(cache, name))
				require.NoError(t, err)
				require.Equal(t, original, got, "private materialized bytes must not change")
				if secretSidecar != "" {
					require.NoFileExists(t, filepath.Join(ledger, name))
					continue
				}
				pointer, err := os.ReadFile(filepath.Join(ledger, name))
				require.NoError(t, err)
				oid, size, err := ParsePointer(string(pointer))
				require.NoError(t, err)
				require.Equal(t, NewFileRef(original).OID, oid)
				require.EqualValues(t, len(original), size)
			}
		})
	}
}

// An upload failure must never leave compressed trace content in the git tree,
// even while the first blob succeeds and the second is being transferred.
func TestTracePublishNeverCopiesContentIntoLedger(t *testing.T) {
	useBundledSessionRules(t)
	for _, fail := range []int{0, 1, 2} {
		t.Run(string(rune('0'+fail)), func(t *testing.T) {
			cache, ledger := t.TempDir(), t.TempDir()
			names := []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents}
			for _, name := range names {
				require.NoError(t, os.WriteFile(filepath.Join(cache, name), []byte("compressed private capture "+name), 0600))
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				for _, name := range names {
					_, err := os.Stat(filepath.Join(ledger, name))
					if !os.IsNotExist(err) {
						t.Errorf("trace path exists before upload confirmation: %s", name)
					}
				}
				var req struct {
					Objects []BatchObject `json:"objects"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				response := BatchResponse{Transfer: "basic"}
				for _, obj := range req.Objects {
					result := BatchResponseObject{OID: obj.OID, Size: obj.Size}
					if calls == fail {
						result.Error = &ObjectError{Code: 403, Message: "upload refused"}
					}
					response.Objects = append(response.Objects, result)
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()
			client := NewClient(server.URL, "test", "test")
			refs, err := PublishTraceFiles(cache, ledger, func(data []byte) (UploadedRef, error) { return UploadBlob(client, data) })
			if fail != 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Len(t, refs, 2)
			}
			for _, name := range names {
				content, err := os.ReadFile(filepath.Join(cache, name))
				require.NoError(t, err)
				if fail != 0 {
					_, err = os.Stat(filepath.Join(ledger, name))
					require.True(t, os.IsNotExist(err))
					continue
				}
				pointer, err := os.ReadFile(filepath.Join(ledger, name))
				require.NoError(t, err)
				oid, size, err := ParsePointer(string(pointer))
				require.NoError(t, err)
				require.Equal(t, NewFileRef(content).OID, oid)
				require.EqualValues(t, len(content), size)
			}
		})
	}
}

// A second pointer-write failure must restore an existing attachment, or remove
// the first new pointer when this is the session's first trace publication.
func TestTracePublishRollsBackPointerPair(t *testing.T) {
	useBundledSessionRules(t)
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			cache, ledger := t.TempDir(), t.TempDir()
			names := []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents}
			old := make(map[string][]byte)
			for _, name := range names {
				require.NoError(t, os.WriteFile(filepath.Join(cache, name), []byte("new private capture "+name), 0600))
				if existing {
					ref := NewFileRef([]byte("previous capture " + name))
					old[name] = []byte(FormatPointer(ref.OID, ref.Size))
					require.NoError(t, os.WriteFile(filepath.Join(ledger, name), old[name], 0640))
				}
			}
			failure := errors.New("second pointer write failed")
			refs, err := publishTraceFiles(cache, ledger,
				func(data []byte) (UploadedRef, error) { return AssertUploaded(NewFileRef(data)), nil },
				func(path string, ref UploadedRef) error {
					if filepath.Base(path) == pipeline.LedgerFileTraceEvents {
						return failure
					}
					return WritePointerFile(path, ref)
				})
			require.ErrorIs(t, err, failure)
			require.Nil(t, refs, "partial refs must never reach metadata")
			for _, name := range names {
				path := filepath.Join(ledger, name)
				if existing {
					got, err := os.ReadFile(path)
					require.NoError(t, err)
					require.Equal(t, old[name], got)
					info, err := os.Stat(path)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0640), info.Mode().Perm())
				} else {
					require.NoFileExists(t, path)
				}
				got, err := os.ReadFile(filepath.Join(cache, name))
				require.NoError(t, err)
				require.Equal(t, "new private capture "+name, string(got))
			}
		})
	}
}

func TestTracePublishRefusesUnsafeOrMissingArtifacts(t *testing.T) {
	useBundledSessionRules(t)
	for _, shape := range []string{"missing cache", "directory cache", "existing content", "existing directory", "existing symlink"} {
		t.Run(shape, func(t *testing.T) {
			cache, ledger := t.TempDir(), t.TempDir()
			for _, name := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
				require.NoError(t, os.WriteFile(filepath.Join(cache, name), []byte("private trace"), 0600))
			}
			cacheEvent := filepath.Join(cache, pipeline.LedgerFileTraceEvents)
			ledgerEvent := filepath.Join(ledger, pipeline.LedgerFileTraceEvents)
			switch shape {
			case "missing cache", "directory cache":
				require.NoError(t, os.Remove(cacheEvent))
				if shape == "directory cache" {
					require.NoError(t, os.Mkdir(cacheEvent, 0700))
				}
			case "existing content":
				require.NoError(t, os.WriteFile(ledgerEvent, []byte("preserve existing content"), 0600))
			case "existing directory":
				require.NoError(t, os.Mkdir(ledgerEvent, 0700))
			case "existing symlink":
				if err := os.Symlink(cacheEvent, ledgerEvent); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			refs, err := PublishTraceFiles(cache, ledger, func(data []byte) (UploadedRef, error) { return AssertUploaded(NewFileRef(data)), nil })
			require.Error(t, err)
			require.Nil(t, refs)
			require.NoFileExists(t, filepath.Join(ledger, pipeline.LedgerFileTraceSpans), "preflight must prevent partial publication")
			if shape == "existing content" {
				got, err := os.ReadFile(ledgerEvent)
				require.NoError(t, err)
				require.Equal(t, "preserve existing content", string(got))
			}
			got, err := os.ReadFile(filepath.Join(cache, pipeline.LedgerFileTraceSpans))
			require.NoError(t, err)
			require.Equal(t, "private trace", string(got))
		})
	}
}

func TestReconcile_RestoresMaterializedTraceFromRecoveryCache(t *testing.T) {
	useBundledSessionRules(t)
	for _, secret := range []bool{false, true} {
		name := "clean"
		if secret {
			name = "credential-refused"
		}
		t.Run(name, func(t *testing.T) {
			const native = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
			ledger, _ := initLedgerWithRemote(t)
			sessionName := "trace-recover-" + name
			spool := t.TempDir()
			cacheDir := filepath.Join(ledger, ".sageox", "cache", "sessions", sessionName)
			sessionDir := filepath.Join(ledger, "sessions", sessionName)
			require.NoError(t, os.MkdirAll(filepath.Join(spool, native), 0o700))
			require.NoError(t, os.MkdirAll(sessionDir, 0o700))

			body := func(signal string) string {
				resource, scope, records := "resourceSpans", "scopeSpans", "spans"
				if signal == "events" {
					resource, scope, records = "resourceLogs", "scopeLogs", "logRecords"
				}
				attrs := `{"key":"session.id","value":{"stringValue":"` + native + `"}}`
				if secret && signal == "spans" {
					attrs += `,{"key":"api.key","value":{"stringValue":"opaque-private-value"}}`
				}
				return fmt.Sprintf(`{%q:[{%q:[{%q:[{"attributes":[%s]}]}]}]}`+"\n", resource, scope, records, attrs)
			}
			spans, events := body("spans"), body("events")
			require.NoError(t, os.WriteFile(filepath.Join(spool, native, "traces.jsonl"), []byte(spans), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(spool, native, "logs.jsonl"), []byte(events), 0o600))
			now := time.Now()
			_, err := materialize.Build(spool, cacheDir, &model.Capture{Boundaries: []model.Boundary{
				{Action: "start", At: now, Offsets: map[string]model.Offsets{native: {}}},
				{Action: "stop", At: now, Offsets: map[string]model.Offsets{native: {Spans: int64(len(spans)), Events: int64(len(events))}}},
			}})
			require.NoError(t, err)

			originals := map[string][]byte{}
			missing := map[string]bool{}
			metaFiles := map[string]FileRef{}
			for _, file := range []string{pipeline.LedgerFileTraceSpans, pipeline.LedgerFileTraceEvents} {
				raw, err := os.ReadFile(filepath.Join(cacheDir, file))
				require.NoError(t, err)
				ref := NewFileRef(raw)
				originals[ref.BareOID()] = raw
				missing[ref.BareOID()] = true
				metaFiles[file] = ref
				require.NoError(t, os.WriteFile(filepath.Join(sessionDir, file), []byte(FormatPointer(ref.OID, ref.Size)), 0o600))
			}
			meta := NewSessionMeta(sessionName, "tester", "agent", "claude", time.Now().UTC()).WithFiles(metaFiles).Build()
			require.NoError(t, WriteSessionMeta(sessionDir, meta))
			// -f: a developer's own ~/.config/git/ignore may list *.jsonl
			git(t, ledger, "add", "-f", "sessions/"+sessionName)
			git(t, ledger, "commit", "-m", "session with trace pointers")

			client, uploaded := recoveryLFSServer(t, missing, 0)
			result, err := reconcileUnpushedPointers(context.Background(), ledger, nil, func() (*Client, error) { return client, nil })
			if secret {
				var refused *secretguard.RefusedError
				require.ErrorAs(t, err, &refused)
				require.Empty(t, uploaded)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, result.RecoveredUploads)
			require.Equal(t, originals, uploaded)
		})
	}
}
