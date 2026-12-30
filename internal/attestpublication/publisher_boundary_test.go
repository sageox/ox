package attestpublication

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/sageox/ox/internal/secretguard"
)

const boundaryRunID = "bdd_00000000-0000-7000-8000-000000000001"

func boundaryGrant(pkg Package) Grant {
	return Grant{
		Bucket: "bucket", Key: "staging/key", Region: "us-west-2",
		Credentials:     Credentials{AccessKeyID: "initial", SecretAccessKey: "secret", SessionToken: "token"},
		ExpiresAt:       time.Date(2099, 1, 1, 0, 15, 0, 0, time.UTC),
		IntentExpiresAt: time.Date(2099, 1, 1, 1, 0, 0, 0, time.UTC),
		Binding:         Binding{ManifestSHA256: pkg.ManifestSHA256, ArchiveSHA256: pkg.ArchiveSHA256, ArchiveSizeBytes: pkg.ArchiveSizeBytes},
	}
}

func boundaryRun(pkg Package, status string, grant *Grant) map[string]any {
	data := map[string]any{
		"run_id": boundaryRunID, "status": status, "source_run_id": pkg.Run.SourceRunID,
		"corpus_key": pkg.Run.Corpus.Key, "created_at": "2026-01-01T00:00:00Z", "diagnostics": []any{},
	}
	if grant != nil {
		data["upload"] = grant
	}
	return data
}

func boundaryReply(t *testing.T, w http.ResponseWriter, data any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"data": data}); err != nil {
		t.Error(err)
	}
}

func boundaryError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"try again"}}`))
}

func boundaryClient(t *testing.T, handler http.HandlerFunc) *ControlClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &ControlClient{BaseURL: server.URL, HTTP: server.Client()}
}

// Failure prevented: losing a create response must not allocate a second run on resume.
func TestPublisherBoundaryPendingJournalReplaysOneCreate(t *testing.T) {
	for _, upload := range []bool{true, false} {
		t.Run(fmt.Sprintf("upload=%t", upload), func(t *testing.T) {
			pkg := testPackage(t)
			journal, err := NewPendingJournal(pkg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "journal.json")
			if err := SaveJournal(path, journal); err != nil {
				t.Fatal(err)
			}
			grant := boundaryGrant(pkg)
			var creates, completions atomic.Int32
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/runs"):
					creates.Add(1)
					if r.Header.Get("Idempotency-Key") != journal.IdempotencyKey {
						t.Error("replayed create changed the persisted idempotency key")
					}
					if upload {
						boundaryReply(t, w, boundaryRun(pkg, "uploading", &grant))
					} else {
						boundaryReply(t, w, boundaryRun(pkg, "published", nil))
					}
				case strings.HasSuffix(r.URL.Path, "/completions"):
					completions.Add(1)
					boundaryReply(t, w, boundaryRun(pkg, "published", nil))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					boundaryError(w, http.StatusNotFound)
				}
			})
			transfer := &fakeMultipart{}
			result, err := (Publisher{Control: client, Transfer: transfer}).Publish(context.Background(), "repo_test", path, pkg)
			if err != nil || result.Run.Status != "published" || creates.Load() != 1 {
				t.Fatalf("replay result=%+v creates=%d err=%v", result.Run, creates.Load(), err)
			}
			if transfer.completed != upload || completions.Load() != map[bool]int32{true: 1, false: 0}[upload] {
				t.Fatalf("replay repeated or skipped transfer: completed=%t control completions=%d", transfer.completed, completions.Load())
			}
			saved, err := LoadJournal(path)
			if err != nil || !saved.Completed || saved.RunID != boundaryRunID || saved.IdempotencyKey != journal.IdempotencyKey {
				t.Fatalf("replay lost durable binding: %+v, %v", saved, err)
			}
		})
	}
}

// Failure prevented: corrupt local state must fail before issuing a new hosted publication.
func TestPublisherBoundaryRejectsUnusableJournal(t *testing.T) {
	for _, name := range []string{"malformed", "changed-package", "missing-idempotency-key", "missing-control"} {
		t.Run(name, func(t *testing.T) {
			pkg := testPackage(t)
			journal, err := NewPendingJournal(pkg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "journal.json")
			want := ""
			switch name {
			case "changed-package":
				journal.SourceRunID = "another-source"
				want = "frozen package changed"
			case "missing-idempotency-key":
				journal.IdempotencyKey = ""
				want = "no create idempotency key"
			case "missing-control":
				want = "control client is required"
			case "malformed":
				want = "read attest upload journal"
			}
			if err := SaveJournal(path, journal); err != nil {
				t.Fatal(err)
			}
			if name == "malformed" {
				if err := os.WriteFile(path, []byte("interrupted write"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("invalid local state reached the API")
				boundaryError(w, http.StatusBadRequest)
			})
			if name == "missing-control" {
				client = nil
			}
			_, err = (Publisher{Control: client, Transfer: &fakeMultipart{}}).Publish(context.Background(), "repo_test", path, pkg)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
}

// Failure prevented: required identifier fields must not make clean runs unpublishable.
func TestPublisherBoundaryPublishesCleanArchive(t *testing.T) {
	for _, mode := range []string{"fresh", "resume", "package"} {
		t.Run(mode, func(t *testing.T) {
			export, output := testExport(t), t.TempDir()
			pkg, err := BuildPackage(export, filepath.Join(output, "attest-run.zip"))
			if err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(output, "attest-upload.json")
			if mode == "resume" {
				journal, err := NewPendingJournal(pkg)
				if err != nil {
					t.Fatal(err)
				}
				if err := SaveJournal(journalPath, journal); err != nil {
					t.Fatal(err)
				}
				export = filepath.Join(t.TempDir(), "missing-export")
			}
			grant := boundaryGrant(pkg)
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/runs"):
					boundaryReply(t, w, boundaryRun(pkg, "uploading", &grant))
				case strings.HasSuffix(r.URL.Path, "/completions"):
					boundaryReply(t, w, boundaryRun(pkg, "published", nil))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					boundaryError(w, http.StatusNotFound)
				}
			})
			transfer := &boundaryMultipart{}
			publisher := Publisher{Control: client, Transfer: transfer}
			var result PublishResult
			if mode == "package" {
				result, err = publisher.Publish(context.Background(), "repo_test", journalPath, pkg)
			} else {
				result, err = publisher.PublishExport(context.Background(), "repo_test", export, output)
			}
			if err != nil || result.Run.Status != "published" || !transfer.completed || len(transfer.parts) == 0 {
				t.Fatalf("clean fixture did not publish: run=%+v err=%v", result.Run, err)
			}
			if result.Package.ArchiveSHA256 != pkg.ArchiveSHA256 || result.Package.Run.Corpus.Key != "payments" {
				t.Fatal("secret scan changed the published archive or its identity")
			}
		})
	}
}

// Failure prevented: neither new publications nor journaled resumes may send
// credentials, even when the producer export has since been cleaned.
func TestPublisherBoundaryRejectsArchiveSecrets(t *testing.T) {
	secret := "oxb_" + strings.Repeat("Ab3zQ9", 6)
	for _, mode := range []string{"fresh", "resume", "package"} {
		for _, evidence := range []struct {
			name, content string
			mutate        func(map[string]any)
		}{
			{name: "evidence.bin", content: "\x00" + secret + "\x00"},
			{name: "credentials.p12", content: "opaque binary"},
			{name: "context.json", content: `{"key":"opaque-credential"}`},
			{name: "corpus-key", mutate: func(run map[string]any) {
				run["corpus"].(map[string]any)["key"] = secret
				for _, capability := range run["corpus"].(map[string]any)["capabilities"].([]any) {
					for _, feature := range capability.(map[string]any)["features"].([]any) {
						feature.(map[string]any)["scenarios"] = []any{}
						feature.(map[string]any)["rules"] = []any{}
					}
				}
				run["outcomes"] = []any{}
			}},
			{name: "capability-key", mutate: func(run map[string]any) {
				run["corpus"].(map[string]any)["capabilities"].([]any)[0].(map[string]any)["key"] = secret
			}},
			{name: "extension-key", mutate: func(run map[string]any) {
				run["extensions"] = map[string]any{"key": "opaque-credential"}
			}},
			{name: "extension-scenario-key", mutate: func(run map[string]any) {
				run["extensions"] = map[string]any{"scenario_key": "opaque-credential"}
			}},
		} {
			t.Run(mode+"/"+evidence.name, func(t *testing.T) {
				export, output := testExport(t), t.TempDir()
				if evidence.mutate != nil {
					mutateBoundaryRun(t, export, evidence.mutate)
				} else if err := os.WriteFile(filepath.Join(export, "report", evidence.name), []byte(evidence.content), 0o600); err != nil {
					t.Fatal(err)
				}
				journalPath := filepath.Join(output, "attest-upload.json")
				var pkg Package
				var err error
				if mode != "fresh" {
					pkg, err = BuildPackage(export, filepath.Join(output, "attest-run.zip"))
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode == "resume" {
					journal, err := NewPendingJournal(pkg)
					if err != nil {
						t.Fatal(err)
					}
					if err := SaveJournal(journalPath, journal); err != nil {
						t.Fatal(err)
					}
					export = testExport(t) // Only the journaled ZIP still contains the secret.
				}
				client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
					t.Error("unsafe archive reached the API")
					boundaryError(w, http.StatusForbidden)
				})
				transfer := &fakeMultipart{}
				publisher := Publisher{Control: client, Transfer: transfer}
				if mode == "package" {
					_, err = publisher.Publish(context.Background(), "repo_test", journalPath, pkg)
				} else {
					_, err = publisher.PublishExport(context.Background(), "repo_test", export, output)
				}
				var refused *secretguard.RefusedError
				if !errors.As(err, &refused) {
					t.Fatalf("got %v, want secret guard refusal", err)
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "opaque-credential") || strings.Contains(err.Error(), evidence.name) {
					t.Fatal("refusal exposed archive content or entry name")
				}
				if transfer.completed || len(transfer.parts) != 0 {
					t.Fatal("unsafe archive reached multipart upload")
				}
			})
		}
	}
}

func TestRunSecretScanContent(t *testing.T) {
	for _, fixture := range []string{"run-all-outcomes.json", "run-bare-rule.json"} {
		t.Run(fixture, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("contract/testdata/conformance/valid", fixture))
			if err != nil {
				t.Fatal(err)
			}
			want := strings.NewReplacer(`"key"`, `"`+scanIdentifierName+`"`, `"scenario_key"`, `"`+scanIdentifierName+`"`).Replace(string(raw))
			for _, content := range []string{
				string(raw),
				strings.NewReplacer(`"key"`, `"\u006bey"`, `"scenario_key"`, `"scenario_\u006bey"`).Replace(string(raw)),
			} {
				scanned, err := runSecretScanContent([]byte(content))
				if err != nil || string(scanned) != want {
					t.Fatalf("scan copy changed more than identifier field names: %v", err)
				}
				if err := secretguard.ValidateContent(runFilename, scanned); err != nil {
					t.Fatalf("clean run refused: %v", err)
				}
			}
			secret := "oxb_" + strings.Repeat("Ab3zQ9", 6)
			// Keep the earlier duplicate's bytes even though JSON decoding uses the last value.
			duplicate := strings.Replace(string(raw), `"source_run_id":`, `"source_run_id":"`+secret+`","source_run_id":`, 1)
			scanned, err := runSecretScanContent([]byte(duplicate))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(scanned), secret) || secretguard.ValidateContent(runFilename, scanned) == nil {
				t.Fatal("scan copy lost a credential in a duplicate field")
			}
		})
	}
	invalid := `{"schema_version":"credential-bearing-invalid-version"}`
	if _, err := runSecretScanContent([]byte(invalid)); err == nil || strings.Contains(err.Error(), "credential-bearing-invalid-version") {
		t.Fatalf("invalid schema was accepted or exposed content: %v", err)
	}
}

// Failure prevented: every export with screenshots was refused as holding a
// credential, because screens.json names each scenario by a SHA-256 key that a
// generic rule reads as an API key from the field name alone. The rename must
// not become a way past the guard: only one JSON document whose keys are
// SHA-256 is renamed, and a credential anywhere else is still refused.
func TestScreensSecretScanContent(t *testing.T) {
	want := strings.ReplaceAll(testScreens, `"scenario_key"`, `"`+scanIdentifierName+`"`)
	for _, content := range []string{testScreens, strings.ReplaceAll(testScreens, `"scenario_key"`, `"scenario_\u006bey"`)} {
		scanned, err := screensSecretScanContent([]byte(content))
		if err != nil || string(scanned) != want {
			t.Fatalf("scan copy changed more than identifier field names: %v", err)
		}
		if err := secretguard.ValidateContent(screensFilename, scanned); err != nil {
			t.Fatalf("clean screens document refused: %v", err)
		}
	}
	key := "3b767e4d05cf6ff600ab2414ed9272d8655c4b97148e97ab446b228cbafb3bb4"
	secret := "oxb_" + strings.Repeat("Ab3zQ9", 6)
	// Each is refused either before the scan (not the shape the rename trusts)
	// or by it (a credential the rename never touched).
	for name, content := range map[string]string{
		"in a step's words":             strings.Replace(testScreens, "Sam opens checkout", "Sam pastes "+secret, 1),
		"in a field a key resembles":    strings.Replace(testScreens, `"device": "phone"`, `"api_key": "`+secret+`"`, 1),
		"as a scenario key's value":     strings.Replace(testScreens, key, secret, 1),
		"as a key of letters only":      strings.Replace(testScreens, key, "correcthorsebatterystaple", 1),
		"as a key in upper-case hex":    strings.Replace(testScreens, key, strings.ToUpper(key), 1),
		"as a key one digit short":      strings.Replace(testScreens, key, key[1:], 1),
		"as a key that is not a string": strings.Replace(testScreens, `"`+key+`"`, `{"token":"`+secret+`"}`, 1),
		"after the document":            testScreens + `{"api_key":"` + secret + `"}`,
		"as trailing bytes":             testScreens + "api_key=" + secret,
	} {
		t.Run(name, func(t *testing.T) {
			scanned, err := screensSecretScanContent([]byte(content))
			if err == nil && secretguard.ValidateContent(screensFilename, scanned) == nil {
				t.Fatal("screens document with a credential was accepted")
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Fatal("refusal exposed content")
			}
		})
	}
	// A file a single-document reader rejects is refused here, not uploaded,
	// even when nothing in it looks like a credential.
	for name, content := range map[string]string{
		"cut short":             `{"captures":[{"scenario_key":"` + secret,
		"a second document":     testScreens + "{}",
		"a stray closing token": testScreens + "]",
	} {
		if _, err := screensSecretScanContent([]byte(content)); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("malformed screens document (%s) was accepted or exposed content: %v", name, err)
		}
	}
}

// Failure prevented: the scan copy's rename either let a key choose to be
// renamed by spelling a schema path, or turned a clean document into one with
// two fields of the same name.
func TestScreensScanCopyRenamesOnlySchemaLocations(t *testing.T) {
	opaque := "k3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"
	for name, content := range map[string]string{
		"a root key spelling the path": strings.Replace(testScreens, `"schema"`, `"captures/*/scenario_key": "`+opaque+`", "schema"`, 1),
		"a member named like an item":  strings.Replace(testScreens, `"schema"`, `"captures": {"*": {"scenario_key": "`+opaque+`"}}, "schema"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			scanned, err := screensSecretScanContent([]byte(content))
			if err == nil && secretguard.ValidateContent(screensFilename, scanned) == nil {
				t.Fatal("a key outside the schema's locations lost its name check")
			}
		})
	}
	// A capture's own fields, whatever they are named, never collide with the
	// scan copy's neutral name; a duplicate the document itself holds is refused.
	for _, fields := range [][]string{{"identifier"}, {scanIdentifierName}, {scanIdentifierName, scanIdentifierName + "_2"}} {
		extra := ""
		for _, field := range fields {
			extra += `"` + field + `": "capture-1", `
		}
		sibling := strings.Replace(testScreens, `"id": "c000001",`, `"id": "c000001", `+extra, 1)
		scanned, err := screensSecretScanContent([]byte(sibling))
		if err != nil {
			t.Fatal(err)
		}
		if err := secretguard.ValidateContent(screensFilename, scanned); err != nil {
			t.Fatalf("a capture with its own %v fields was refused: %v", fields, err)
		}
	}
	huge := strings.Replace(testScreens, `"id": "c000001",`, `"id": "c000001", "measurement": 1e400,`, 1)
	if scanned, err := screensSecretScanContent([]byte(huge)); err != nil || secretguard.ValidateContent(screensFilename, scanned) != nil {
		t.Fatalf("a capture with a number no float holds was refused: %v", err)
	}
	duplicate := strings.Replace(testScreens, `"id": "c000001",`, `"id": "c000001", "extra": "a", "extra": "b",`, 1)
	if scanned, err := screensSecretScanContent([]byte(duplicate)); err == nil && secretguard.ValidateContent(screensFilename, scanned) == nil {
		t.Fatal("a duplicate member in the document itself was accepted")
	}
}

// Failure prevented: a report shows recorded output HTML-escaped and a log shows
// a command's JSON argument backslash-escaped, so a credential in either reached
// the guard in a form no rule reads, and was published.
func TestEscapedCredentialsInTextEvidenceAreRefused(t *testing.T) {
	token := "k3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"
	for name, entry := range map[string]struct{ path, text string }{
		"HTML-escaped in a report":           {"report/index.html", `<pre>{&quot;access_token&quot;:&quot;` + token + `&quot;}</pre>`},
		"escaped twice in a report":          {"report/index.html", `<pre>node -e write(&quot;{\&quot;access_token\&quot;:\&quot;` + token + `\&quot;}&quot;)</pre>`},
		"backslash-escaped in a command log": {"scenarios/s1/sam/subproc/001-sign-in.log", `command: node -e write("{\"access_token\":\"` + token + `\"}")`},
	} {
		t.Run(name, func(t *testing.T) {
			export := testExport(t)
			path := filepath.Join(export, filepath.FromSlash(entry.path))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(entry.text), 0o600); err != nil {
				t.Fatal(err)
			}
			client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("an archive with an escaped credential reached the API")
				boundaryError(w, http.StatusForbidden)
			})
			_, err := Publisher{Control: client, Transfer: &fakeMultipart{}}.PublishExport(context.Background(), "repo_test", export, t.TempDir())
			var refused *secretguard.RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("got %v, want secret guard refusal", err)
			}
		})
	}
}

// Failure prevented: archive secret scanning must fail closed on unreadable
// files, corrupt archives, canceled contexts, and schema-invalid run documents.
func TestValidateArchiveSecretsFailsClosed(t *testing.T) {
	t.Run("closed-file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "closed.zip")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if err := validateArchiveSecrets(context.Background(), f); err == nil {
			t.Fatal("expected error for closed archive handle")
		}
	})

	t.Run("corrupt-zip", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "corrupt.zip")
		if err := os.WriteFile(path, []byte("not a zip"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := validateArchiveSecrets(context.Background(), f); err == nil {
			t.Fatal("expected error for corrupt archive")
		}
	})

	t.Run("canceled-context", func(t *testing.T) {
		pkg := testPackage(t)
		f, err := os.Open(pkg.ArchivePath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := validateArchiveSecrets(ctx, f); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})

	t.Run("invalid-run-json-in-archive", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "invalid-run.zip")
		out, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(out)
		w, err := zw.Create(runFilename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(`{"schema_version":"bad"}`)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := validateArchiveSecrets(context.Background(), f); err == nil || !strings.Contains(err.Error(), "invalid Attest run document") {
			t.Fatalf("got %v, want invalid Attest run document error", err)
		}
	})

	t.Run("corrupt-entry-payload", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "corrupt-entry.zip")
		out, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(out)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "report/data.txt", Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(strings.Repeat("payload-", 64))); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// Corrupt the deflated stream right after the local file header + filename.
		raw[30+len("report/data.txt")] ^= 0xff
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := validateArchiveSecrets(context.Background(), f); err == nil || !strings.Contains(err.Error(), "read archive entry for secret scan") {
			t.Fatalf("got %v, want read archive entry error", err)
		}
	})
}

// Failure prevented: API outages during resume must preserve the journal for the next invocation.
func TestPublisherBoundaryResumeControlFailuresPreserveJournal(t *testing.T) {
	for _, state := range []string{"pending", "uploading", "completed"} {
		t.Run(state, func(t *testing.T) {
			pkg := testPackage(t)
			journal, err := NewPendingJournal(pkg)
			if err != nil {
				t.Fatal(err)
			}
			if state != "pending" {
				grant := boundaryGrant(pkg)
				journal, err = journal.Bind(Run{RunID: boundaryRunID, Upload: &grant})
				if err != nil {
					t.Fatal(err)
				}
			}
			journal.Completed = state == "completed"
			// A journal already bound to this destination. One without a
			// destination is rewritten once on resume to adopt it, which is
			// covered separately and is not the loss this test guards.
			journal.RepoID = "repo_test"
			path := filepath.Join(t.TempDir(), "journal.json")
			if err := SaveJournal(path, journal); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				boundaryError(w, http.StatusForbidden)
			})
			_, err = (Publisher{Control: client, Transfer: &fakeMultipart{}}).Publish(context.Background(), "repo_test", path, pkg)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || calls.Load() != 1 {
				t.Fatalf("resume swallowed or retried permission failure: calls=%d err=%v", calls.Load(), err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatalf("failed resume changed the durable journal: %v", err)
			}
		})
	}
}

type boundaryMultipart struct {
	fakeMultipart
	listErrors []error
	grants     []Grant
}

func (f *boundaryMultipart) List(ctx context.Context, grant Grant, uploadID string) ([]CompletedPart, error) {
	f.grants = append(f.grants, grant)
	if len(f.listErrors) > 0 {
		err := f.listErrors[0]
		f.listErrors = f.listErrors[1:]
		if err != nil {
			return nil, err
		}
	}
	return f.fakeMultipart.List(ctx, grant, uploadID)
}

// Failure prevented: expired credentials must renew the same upload without hiding a failed retry.
func TestPublisherBoundaryExpiredCredentialRecovery(t *testing.T) {
	retryFailure := errors.New("multipart retry failed")
	cases := []struct {
		name, code       string
		renewStatus      int
		changedDeadline  bool
		retryFailure     error
		completionStatus int
		wantError        string
	}{
		{name: "expired-token", code: "ExpiredToken"},
		{name: "expired-token-exception", code: "ExpiredTokenException"},
		{name: "request-expired", code: "RequestExpired"},
		{name: "renewal-denied", code: "ExpiredToken", renewStatus: http.StatusForbidden, wantError: "attest API 403"},
		{name: "renewal-changed-deadline", code: "ExpiredToken", changedDeadline: true, wantError: "immutable package binding or intent deadline"},
		{name: "retry-and-reconciliation-fail", code: "ExpiredToken", retryFailure: retryFailure, completionStatus: http.StatusConflict, wantError: retryFailure.Error()},
		{name: "retry-response-lost", code: "ExpiredToken", retryFailure: retryFailure},
		{name: "control-completion-fails", code: "ExpiredToken", completionStatus: http.StatusServiceUnavailable, wantError: "attest API 503"},
		{name: "not-an-expiry", code: "AccessDenied", completionStatus: http.StatusConflict, wantError: "AccessDenied"},
		{name: "ordinary-transfer-error", completionStatus: http.StatusConflict, wantError: "network disconnected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := testPackage(t)
			grant := boundaryGrant(pkg)
			first := errors.New("network disconnected")
			if tc.code != "" {
				first = fmt.Errorf("list staging upload: %w", &smithy.GenericAPIError{Code: tc.code, Message: "upload rejected"})
			}
			transfer := &boundaryMultipart{listErrors: []error{first, tc.retryFailure}}
			var renewals, completions atomic.Int32
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/runs"):
					boundaryReply(t, w, boundaryRun(pkg, "uploading", &grant))
				case strings.HasSuffix(r.URL.Path, "/upload-grants"):
					renewals.Add(1)
					if tc.renewStatus != 0 {
						boundaryError(w, tc.renewStatus)
						return
					}
					renewed := grant
					renewed.Credentials.AccessKeyID = "renewed"
					if tc.changedDeadline {
						renewed.IntentExpiresAt = renewed.IntentExpiresAt.Add(time.Minute)
					}
					boundaryReply(t, w, renewed)
				case strings.HasSuffix(r.URL.Path, "/completions"):
					completions.Add(1)
					if tc.completionStatus != 0 {
						boundaryError(w, tc.completionStatus)
						return
					}
					boundaryReply(t, w, boundaryRun(pkg, "published", nil))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					boundaryError(w, http.StatusNotFound)
				}
			})
			path := filepath.Join(t.TempDir(), "journal.json")
			result, err := (Publisher{Control: client, Transfer: transfer}).Publish(context.Background(), "repo_test", path, pkg)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got %v, want %q", err, tc.wantError)
				}
			} else if err != nil || result.Run.Status != "published" {
				t.Fatalf("recovery failed: result=%+v err=%v", result.Run, err)
			}
			wantRenewal := tc.code != "" && tc.code != "AccessDenied"
			if renewals.Load() != map[bool]int32{true: 1, false: 0}[wantRenewal] {
				t.Fatalf("renewals=%d for error %v", renewals.Load(), first)
			}
			if wantRenewal && tc.renewStatus == 0 && !tc.changedDeadline {
				if len(transfer.grants) != 2 || transfer.grants[1].Credentials.AccessKeyID != "renewed" || transfer.grants[1].Key != grant.Key {
					t.Fatalf("retry did not use renewed credentials for the original object: %+v", transfer.grants)
				}
			}
			if tc.renewStatus != 0 || tc.changedDeadline {
				if completions.Load() != 0 || len(transfer.grants) != 1 {
					t.Fatal("failed renewal continued into upload or control completion")
				}
			} else if completions.Load() != 1 {
				t.Fatalf("completion calls=%d, want 1", completions.Load())
			}
			journal, loadErr := LoadJournal(path)
			if loadErr != nil || journal.RunID != boundaryRunID || journal.Binding != grant.Binding {
				t.Fatalf("recovery lost its durable binding: %+v err=%v", journal, loadErr)
			}
			if tc.wantError == "" && !journal.Completed {
				t.Fatal("successful upload reconciliation was not durable")
			}
		})
	}
}

// Failure prevented: transient create failures need bounded retries with one stable key.
func TestPublisherBoundaryCreateRecoveryIsBounded(t *testing.T) {
	for _, failures := range []int{1, 3} {
		t.Run(fmt.Sprintf("failures=%d", failures), func(t *testing.T) {
			pkg := testPackage(t)
			var calls atomic.Int32
			var sleeps int
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Idempotency-Key") != "durable-create-key" {
					t.Error("create retry changed identity")
				}
				if calls.Load() <= int32(failures) {
					boundaryError(w, http.StatusServiceUnavailable)
					return
				}
				boundaryReply(t, w, boundaryRun(pkg, "published", nil))
			})
			publisher := Publisher{Control: client, Sleep: func(time.Duration) { sleeps++ }}
			run, err := publisher.createWithRecovery(context.Background(), "repo_test", "durable-create-key", createRequest(pkg))
			if failures == 1 {
				if err != nil || run.Status != "published" || calls.Load() != 2 || sleeps != 1 {
					t.Fatalf("transient failure did not recover: run=%+v calls=%d sleeps=%d err=%v", run, calls.Load(), sleeps, err)
				}
			} else {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable || calls.Load() != 3 {
					t.Fatalf("unbounded or hidden create failure: calls=%d err=%v", calls.Load(), err)
				}
			}
		})
	}
}

// Failure prevented: cancellation or status-read failure must end polling instead of hanging the CLI.
func TestPublisherBoundaryPollingStopsOnFailure(t *testing.T) {
	pkg := testPackage(t)
	client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
		boundaryError(w, http.StatusForbidden)
	})
	publisher := Publisher{Control: client, Sleep: func(time.Duration) {}}
	_, err := publisher.poll(context.Background(), "repo_test", Run{RunID: boundaryRunID, Status: "processing"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("status read failure was hidden: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	publisher.Sleep = nil
	if _, err := publisher.poll(ctx, "repo_test", Run{RunID: boundaryRunID, Status: "uploading"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("poll ignored cancellation: %v", err)
	}
	if _, err := publisher.createWithRecovery(ctx, "repo_test", "key", createRequest(pkg)); !errors.Is(err, context.Canceled) {
		t.Fatalf("create retry ignored cancellation: %v", err)
	}
}

// Failure prevented: a lost journal write must stop publication before its state becomes unrecoverable.
func TestPublisherBoundaryJournalWriteFailureStopsProgress(t *testing.T) {
	for _, mode := range []string{"new-upload", "new-terminal", "pending-upload", "pending-terminal", "reconciled-upload"} {
		t.Run(mode, func(t *testing.T) {
			pkg := testPackage(t)
			path := filepath.Join(t.TempDir(), "journal.json")
			if strings.HasPrefix(mode, "pending-") {
				journal, err := NewPendingJournal(pkg)
				if err != nil {
					t.Fatal(err)
				}
				if err := SaveJournal(path, journal); err != nil {
					t.Fatal(err)
				}
			}
			grant := boundaryGrant(pkg)
			transfer := &boundaryMultipart{}
			if mode == "reconciled-upload" {
				transfer.listErrors = []error{errors.New("multipart response lost")}
			}
			var calls atomic.Int32
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				completion := strings.HasSuffix(r.URL.Path, "/completions")
				if completion || mode != "reconciled-upload" {
					// A directory at the journal name fails atomic replacement on all platforms.
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Error(err)
					}
				}
				if completion || strings.HasSuffix(mode, "terminal") {
					boundaryReply(t, w, boundaryRun(pkg, "published", nil))
				} else {
					boundaryReply(t, w, boundaryRun(pkg, "uploading", &grant))
				}
			})
			_, err := (Publisher{Control: client, Transfer: transfer}).Publish(context.Background(), "repo_test", path, pkg)
			if err == nil {
				t.Fatal("publication succeeded despite its journal being unwritable")
			}
			wantCalls := int32(1)
			if mode == "reconciled-upload" {
				wantCalls = 2
			}
			if calls.Load() != wantCalls || transfer.completed {
				t.Fatalf("publication continued after persistence failure: calls=%d transfer completed=%t", calls.Load(), transfer.completed)
			}
		})
	}
}

// Failure prevented: missing archive bytes must never allocate a new hosted run.
func TestPublisherBoundaryRejectsMissingArchiveBeforeCreate(t *testing.T) {
	for _, parentIsFile := range []bool{false, true} {
		t.Run(fmt.Sprintf("parent-is-file=%t", parentIsFile), func(t *testing.T) {
			pkg := testPackage(t)
			if err := os.Remove(pkg.ArchivePath); err != nil {
				t.Fatal(err)
			}
			if parentIsFile {
				parent := filepath.Dir(pkg.ArchivePath)
				if err := os.Remove(parent); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(parent, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("missing archive reached the control plane")
				boundaryError(w, http.StatusBadRequest)
			})
			_, err := (Publisher{Control: client, Transfer: &fakeMultipart{}}).Publish(context.Background(), "repo_test", filepath.Join(t.TempDir(), "journal.json"), pkg)
			if err == nil {
				t.Fatal("missing archive was accepted")
			}
		})
	}
}

// Failure prevented: a resumed multipart upload must use renewed credentials before touching S3.
func TestPublisherBoundaryBoundJournalRenewsBeforeTransfer(t *testing.T) {
	pkg := testPackage(t)
	grant := boundaryGrant(pkg)
	journal, err := NewJournal(Run{RunID: boundaryRunID, Upload: &grant}, pkg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "journal.json")
	if err := SaveJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	var renewals atomic.Int32
	client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/upload-grants"):
			renewals.Add(1)
			grant.Credentials.AccessKeyID = "renewed"
			boundaryReply(t, w, grant)
		case strings.HasSuffix(r.URL.Path, "/completions"):
			boundaryReply(t, w, boundaryRun(pkg, "published", nil))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			boundaryError(w, http.StatusNotFound)
		}
	})
	transfer := &boundaryMultipart{}
	result, err := (Publisher{Control: client, Transfer: transfer}).Publish(context.Background(), "repo_test", path, pkg)
	if err != nil || result.Run.Status != "published" || renewals.Load() != 1 || len(transfer.grants) != 1 || transfer.grants[0].Credentials.AccessKeyID != "renewed" {
		t.Fatalf("bound resume failed: result=%+v renewals=%d grants=%+v err=%v", result.Run, renewals.Load(), transfer.grants, err)
	}
}

// Failure prevented: Ctrl-C during retry backoff must not wait for another control request.
func TestPublisherBoundaryCreateBackoffHonorsCancellation(t *testing.T) {
	pkg := testPackage(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		// Cancel after the response is processed, while the real one-second backoff waits.
		timer := time.AfterFunc(25*time.Millisecond, cancel)
		t.Cleanup(func() { timer.Stop() })
		boundaryError(w, http.StatusServiceUnavailable)
	})
	_, err := (Publisher{Control: client}).createWithRecovery(ctx, "repo_test", "durable-key", createRequest(pkg))
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("retry backoff ignored cancellation: calls=%d err=%v", calls.Load(), err)
	}
}

// Failure prevented: ox refused every real export while its own fixture, written
// by hand without screens.json, published. This one is written by Attest itself.
func TestPublishesTheExportAttestWrites(t *testing.T) {
	export, output := t.TempDir(), t.TempDir()
	if err := os.CopyFS(export, os.DirFS("testdata/attest-export")); err != nil {
		t.Fatal(err)
	}
	pkg, err := BuildPackage(export, filepath.Join(output, "attest-run.zip"))
	if err != nil {
		t.Fatalf("a real Attest export did not package: %v", err)
	}
	grant := boundaryGrant(pkg)
	client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/runs"):
			boundaryReply(t, w, boundaryRun(pkg, "uploading", &grant))
		case strings.HasSuffix(r.URL.Path, "/completions"):
			boundaryReply(t, w, boundaryRun(pkg, "published", nil))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			boundaryError(w, http.StatusNotFound)
		}
	})
	transfer := &boundaryMultipart{}
	result, err := Publisher{Control: client, Transfer: transfer}.PublishExport(context.Background(), "repo_test", export, t.TempDir())
	if err != nil || result.Run.Status != "published" || !transfer.completed || len(transfer.parts) == 0 {
		t.Fatalf("a real Attest export did not publish: run=%+v err=%v", result.Run, err)
	}
}

// TestScansAReportQuotingAnEmptyURLParameter verifies that Attest's own report
// passes the archive scan when a step quotes a URL ending in "recovery_token=",
// and is still refused when that parameter has a value.
// Failure prevented: one password-reset step blocks publishing a whole run.
func TestScansAReportQuotingAnEmptyURLParameter(t *testing.T) {
	const report = "report/scenarios/features-onboarding-i0-d-desktop.html"
	const golden = "Tina sees the wrong-code banner"
	for _, tc := range []struct {
		name, step string
		refused    bool
	}{
		{"empty", `the email should contain &quot;/signup?recovery_token=&quot;`, false},
		{"with a value", `the email should contain &quot;/signup?recovery_token=q7Vd2LxN9sKf4TzB&quot;`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export := t.TempDir()
			if err := os.CopyFS(export, os.DirFS("testdata/attest-export")); err != nil {
				t.Fatal(err)
			}
			page, err := os.ReadFile(filepath.Join(export, report))
			if err != nil || !strings.Contains(string(page), golden) {
				t.Fatalf("golden report lacks the step to replace: %v", err)
			}
			page = []byte(strings.ReplaceAll(string(page), golden, tc.step))
			if err := os.WriteFile(filepath.Join(export, report), page, 0o600); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(t.TempDir(), "attest-run.zip")
			if _, err := BuildPackage(export, archive); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(archive)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			err = validateArchiveSecrets(context.Background(), f)
			var refusal *secretguard.RefusedError
			if tc.refused && !errors.As(err, &refusal) {
				t.Errorf("got %v, want a secret guard refusal", err)
			}
			if !tc.refused && err != nil {
				t.Errorf("got %v, want no refusal", err)
			}
		})
	}
}
