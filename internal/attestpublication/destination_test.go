package attestpublication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	destinationRepoA = "repo_01936d5a-0000-7abc-8def-0123456789ab"
	destinationRepoB = "repo_01936d5a-0001-7abc-8def-0123456789ab"
	destinationRunID = "bdd_00000000-0000-7000-8000-000000000001"
)

// destinationServer answers create and status for any repo with a published
// run, and records the repo each request named.
func destinationServer(t *testing.T, pkg Package) (*httptest.Server, *[]string) {
	t.Helper()
	var repos []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/repos/"), "/")
		repos = append(repos, parts[0])
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"run_id": destinationRunID, "status": "published", "source_run_id": pkg.Run.SourceRunID,
			"corpus_key": pkg.Run.Corpus.Key, "created_at": "2026-01-01T00:00:00Z", "diagnostics": []any{},
		}})
	}))
	t.Cleanup(server.Close)
	return server, &repos
}

func journaledRepoID(t *testing.T, journalPath string) (string, bool) {
	t.Helper()
	raw, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	value, present := fields["repo_id"]
	if !present {
		return "", false
	}
	var repoID string
	if err := json.Unmarshal(value, &repoID); err != nil {
		t.Fatal(err)
	}
	return repoID, true
}

// --- Destination binding of the resume journal ---

// Failure prevented: a retry that names another repo silently continues a
// publication that belongs to the first one, or creates a second run from a
// journal that describes the first.
func TestPublishJournalsDestinationAndRefusesAnother(t *testing.T) {
	pkg := testPackage(t)
	server, repos := destinationServer(t, pkg)
	publisher := Publisher{Control: &ControlClient{BaseURL: server.URL, Token: "token", HTTP: server.Client()}, Transfer: &fakeMultipart{}, Sleep: func(time.Duration) {}}
	journalPath := filepath.Join(t.TempDir(), "journal.json")

	if _, err := publisher.Publish(context.Background(), destinationRepoA, journalPath, pkg); err != nil {
		t.Fatal(err)
	}
	if got, _ := journaledRepoID(t, journalPath); got != destinationRepoA {
		t.Fatalf("journaled repo_id = %q, want %q", got, destinationRepoA)
	}
	before, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	requestsBefore := len(*repos)

	_, err = publisher.Publish(context.Background(), destinationRepoB, journalPath, pkg)
	if !errors.Is(err, ErrDestinationMismatch) {
		t.Fatalf("resume against another repo: error = %v, want ErrDestinationMismatch", err)
	}
	for _, want := range []string{destinationRepoA, destinationRepoB} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
	if len(*repos) != requestsBefore {
		t.Errorf("refused resume still sent %d request(s) to %v", len(*repos)-requestsBefore, (*repos)[requestsBefore:])
	}
	after, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("refused resume rewrote the journal")
	}

	// The refusal must not poison the journal for its real destination.
	if _, err := publisher.Publish(context.Background(), destinationRepoA, journalPath, pkg); err != nil {
		t.Fatalf("resume against the original repo after a refusal: %v", err)
	}
	for _, repo := range *repos {
		if repo != destinationRepoA {
			t.Errorf("request reached repo %s, want only %s", repo, destinationRepoA)
		}
	}
}

// legacyPendingJournal writes a journal as releases before the destination was
// recorded wrote it: pending, create not yet acknowledged, no repo_id key.
func legacyPendingJournal(t *testing.T, pkg Package) string {
	t.Helper()
	journalPath := filepath.Join(t.TempDir(), "journal.json")
	legacy, err := json.Marshal(map[string]any{
		"version": 1, "run_id": "", "source_run_id": pkg.Run.SourceRunID, "archive_path": pkg.ArchivePath,
		"binding":   map[string]any{"manifest_sha256": pkg.ManifestSHA256, "archive_sha256": pkg.ArchiveSHA256, "archive_size_bytes": pkg.ArchiveSizeBytes},
		"upload_id": "", "parts": nil, "intent_expires_at": "0001-01-01T00:00:00Z", "completed": false,
		"idempotency_key": "0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, present := journaledRepoID(t, journalPath); present {
		t.Fatal("fixture is not a pre-destination journal")
	}
	return journalPath
}

// Failure prevented: an upgrade strands every publication interrupted under
// the previous release, whose journals carry no destination.
func TestJournalWithoutDestinationResumesAndAdoptsIt(t *testing.T) {
	pkg := testPackage(t)
	journalPath := legacyPendingJournal(t, pkg)
	server, repos := destinationServer(t, pkg)
	publisher := Publisher{Control: &ControlClient{BaseURL: server.URL, Token: "token", HTTP: server.Client()}, Transfer: &fakeMultipart{}, Sleep: func(time.Duration) {}}
	result, err := publisher.Publish(context.Background(), destinationRepoA, journalPath, pkg)
	if err != nil {
		t.Fatalf("journal without a destination did not resume: %v", err)
	}
	if result.Run.Status != "published" || len(*repos) == 0 {
		t.Fatalf("resume status = %q after %d request(s)", result.Run.Status, len(*repos))
	}
	if got, _ := journaledRepoID(t, journalPath); got != destinationRepoA {
		t.Fatalf("resumed journal repo_id = %q, want the destination it resumed against", got)
	}
	if _, err := publisher.Publish(context.Background(), destinationRepoB, journalPath, pkg); !errors.Is(err, ErrDestinationMismatch) {
		t.Fatalf("adopted destination was not enforced: %v", err)
	}
}

// Failure prevented: a journal without a destination is retried against repo
// A, the service accepts the create but the answer is lost, and the next retry
// sends the same publication to repo B because A was only ever held in memory.
func TestAdoptedDestinationIsDurableBeforeTheFirstRequest(t *testing.T) {
	pkg := testPackage(t)
	journalPath := legacyPendingJournal(t, pkg)
	var requests int
	var journaledAtRequest string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		// Read what a process killed at this instant would leave behind.
		journaledAtRequest, _ = journaledRepoID(t, journalPath)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	publisher := Publisher{Control: &ControlClient{BaseURL: server.URL, Token: "token", HTTP: server.Client()}, Transfer: &fakeMultipart{}, Sleep: func(time.Duration) {}}

	if _, err := publisher.Publish(context.Background(), destinationRepoA, journalPath, pkg); err == nil {
		t.Fatal("create answered 500 but publish reported success")
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want the one unanswered create", requests)
	}
	if journaledAtRequest != destinationRepoA {
		t.Fatalf("journal held repo_id %q when the create was sent, want %q", journaledAtRequest, destinationRepoA)
	}
	if _, err := publisher.Publish(context.Background(), destinationRepoB, journalPath, pkg); !errors.Is(err, ErrDestinationMismatch) {
		t.Fatalf("retry against another repo after a lost create: error = %v, want ErrDestinationMismatch", err)
	}
	if requests != 1 {
		t.Errorf("refused retry still sent %d request(s)", requests-1)
	}
}

// Failure prevented: a journal that already names a run is resumed once
// against the wrong repo, the service says no, and the journal is left pinned
// to that wrong repo, refusing the repo the run really lives in.
func TestRejectedResumeDoesNotPinJournalWithRunToWrongRepo(t *testing.T) {
	for _, state := range []string{"uploading", "completed"} {
		t.Run(state, func(t *testing.T) {
			pkg := testPackage(t)
			grant := boundaryGrant(pkg)
			journal, err := NewPendingJournal(pkg)
			if err != nil {
				t.Fatal(err)
			}
			journal, err = journal.Bind(Run{RunID: boundaryRunID, Upload: &grant})
			if err != nil {
				t.Fatal(err)
			}
			journal.Completed = state == "completed"
			journalPath := filepath.Join(t.TempDir(), "journal.json")
			if err := SaveJournal(journalPath, journal); err != nil {
				t.Fatal(err)
			}
			if _, present := journaledRepoID(t, journalPath); present {
				t.Fatal("fixture is not a pre-destination journal")
			}
			// The run lives in repo A only.
			client := boundaryClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case !strings.HasPrefix(r.URL.Path, "/api/v1/repos/"+destinationRepoA+"/"):
					boundaryError(w, http.StatusNotFound)
				case strings.HasSuffix(r.URL.Path, "/upload-grants"):
					boundaryReply(t, w, grant)
				default:
					boundaryReply(t, w, boundaryRun(pkg, "published", nil))
				}
			})
			publisher := Publisher{Control: client, Transfer: &fakeMultipart{}, Sleep: func(time.Duration) {}}

			_, err = publisher.Publish(context.Background(), destinationRepoB, journalPath, pkg)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
				t.Fatalf("resume against the wrong repo: error = %v, want the service's 404", err)
			}
			if got, present := journaledRepoID(t, journalPath); present {
				t.Fatalf("rejected resume pinned the journal to %s", got)
			}
			result, err := publisher.Publish(context.Background(), destinationRepoA, journalPath, pkg)
			if err != nil {
				t.Fatalf("resume against the run's own repo after a rejected one: %v", err)
			}
			if result.Run.Status != "published" {
				t.Fatalf("status = %q, want published", result.Run.Status)
			}
			if got, _ := journaledRepoID(t, journalPath); got != destinationRepoA {
				t.Fatalf("journal repo_id = %q after the service confirmed the run in %s", got, destinationRepoA)
			}
		})
	}
}
