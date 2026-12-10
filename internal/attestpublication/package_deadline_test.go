package attestpublication

import (
	"bytes"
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

// largerThanCopyBuffer makes io.Copy read more than once, so a deadline that
// passes after the first read lands mid-copy.
var largerThanCopyBuffer = bytes.Repeat([]byte("x"), 256<<10)

// Failure prevented: a deadline that passes while the ZIP is being written must
// stop the copy and leave no temporary archive behind.
func TestWriteArchiveStopsMidCopyAtDeadline(t *testing.T) {
	export := testExport(t)
	if err := os.WriteFile(filepath.Join(export, "report", "large.bin"), largerThanCopyBuffer, 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := os.OpenRoot(export)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	dir := t.TempDir()
	output, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	ctx := &expiresAfterFirstCheck{Context: context.Background()}
	err = writeArchive(ctx, "archive.zip", output, source, []ManifestFile{{Path: "report/large.bin"}}, []byte("{}"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the deadline to stop the copy, got %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("stopped write left %d entries behind, first %q", len(entries), entries[0].Name())
	}
}

// Failure prevented: a deadline that passes while a journaled archive is being
// hashed must stop the hash, not finish reading a large file.
func TestHashArchiveFileStopsMidReadAtDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "attest-run.zip")
	if err := os.WriteFile(path, largerThanCopyBuffer, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	ctx := &expiresAfterFirstCheck{Context: context.Background()}
	if _, _, err := hashArchiveFile(ctx, file); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the deadline to stop hashing, got %v", err)
	}
}
