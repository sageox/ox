package attestpublication

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// expiresAfterFirstCheck passes the publication lock's own deadline check and
// is expired for every later one, so the deadline lands inside local packaging.
type expiresAfterFirstCheck struct {
	context.Context
	checks atomic.Int32
}

func (c *expiresAfterFirstCheck) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return context.DeadlineExceeded
}

// Failure prevented: --timeout expiring while a large export is packaged must
// stop the work, not let it run on and build the ZIP past the deadline.
func TestPublishExportDeadlineStopsPackagingBeforeAnyRequest(t *testing.T) {
	var requests atomic.Int32
	client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	out := t.TempDir()
	ctx := &expiresAfterFirstCheck{Context: context.Background()}
	_, err := Publisher{Control: client}.PublishExport(ctx, "repo_test", testExport(t), out)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the deadline to stop packaging, got %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("expired publish sent %d requests", n)
	}
	if _, statErr := os.Stat(filepath.Join(out, "attest-run.zip")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expired publish still built the archive: %v", statErr)
	}
}

// Failure prevented: a resume must not keep hashing a journaled archive after
// the deadline has passed.
func TestPackageFromJournalFileStopsAtDeadline(t *testing.T) {
	pkg := testPackage(t)
	journal, err := NewPendingJournal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(pkg.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := packageFromJournalFile(context.Background(), journal, file); err != nil {
		t.Fatalf("live context should verify the archive: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := packageFromJournalFile(ctx, journal, file); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation to stop archive verification, got %v", err)
	}
}
