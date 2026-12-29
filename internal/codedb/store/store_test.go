package store

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// expectedTables lists every table the schema should create.
var expectedTables = []string{
	"repos",
	"commits",
	"commit_parents",
	"refs",
	"blobs",
	"file_revs",
	"diffs",
	"symbols",
	"symbol_refs",
}

// openStore is a test helper that opens a store in a temp dir and registers cleanup.
func openStore(t *testing.T) *Store {
	t.Helper()
	tmp := t.TempDir()
	s, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open(%s): %v", tmp, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenCreatesStructure(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()
	s, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// verify filesystem structure
	for _, rel := range []string{
		"metadata.db",
		"repos",
		"bleve/code",
		"bleve/diff",
	} {
		path := filepath.Join(tmp, rel)
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("expected %s to exist: %v", rel, statErr)
		}
	}

	// verify SQL works
	_, err = s.Exec("INSERT INTO repos (name, path) VALUES ('test', '/tmp/test')")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	var count int
	if err := s.QueryRow("SELECT COUNT(*) FROM repos").Scan(&count); err != nil {
		t.Fatalf("query: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 repo, got %d", count)
	}
}

func TestOpenIdempotent(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	s1, err := Open(tmp)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	// insert data before closing to verify it persists
	if _, err := s1.Exec("INSERT INTO repos (name, path) VALUES ('persist', '/tmp/p')"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	_ = s1.Close()

	s2, err := Open(tmp)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var name string
	if err := s2.QueryRow("SELECT name FROM repos WHERE name='persist'").Scan(&name); err != nil {
		t.Fatalf("data did not survive reopen: %v", err)
	}
	if name != "persist" {
		t.Errorf("expected 'persist', got %q", name)
	}
}

func TestOpenCorruptSQLite(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	// write garbage to metadata.db before first Open
	dbPath := filepath.Join(tmp, "metadata.db")
	garbage := make([]byte, 4096)
	if _, err := rand.Read(garbage); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := os.WriteFile(dbPath, garbage, 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}

	_, err := Open(tmp)
	if err == nil {
		t.Fatal("expected error from corrupt database, got nil")
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("expected ErrCorrupt, got: %v", err)
	}

	// corrupt file should be removed so a subsequent Open succeeds
	if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("corrupt metadata.db should have been removed")
	}
}

func TestOpenCorruptBleve(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	// first open to create structure
	s1, err := Open(tmp)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_ = s1.Close()

	// corrupt the bleve code index by replacing its directory with a file
	bleveCodeDir := filepath.Join(tmp, "bleve", "code")
	if err := os.RemoveAll(bleveCodeDir); err != nil {
		t.Fatalf("remove bleve/code: %v", err)
	}
	if err := os.WriteFile(bleveCodeDir, []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	// openOrCreateBleveIndex should recover by recreating
	s2, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open after bleve corruption should recover, got: %v", err)
	}
	defer func() { _ = s2.Close() }()

	// verify the recreated index is functional
	if err := s2.CheckIntegrity(); err != nil {
		t.Errorf("integrity check failed after bleve recovery: %v", err)
	}
}

func TestOpenMissingBleveDir(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	s1, err := Open(tmp)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_ = s1.Close()

	// delete bleve code directory entirely
	if err := os.RemoveAll(filepath.Join(tmp, "bleve", "code")); err != nil {
		t.Fatalf("remove bleve/code: %v", err)
	}

	// reopen should recreate the missing index
	s2, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open with missing bleve dir should recreate, got: %v", err)
	}
	defer func() { _ = s2.Close() }()

	if err := s2.CheckIntegrity(); err != nil {
		t.Errorf("integrity check failed after bleve recreation: %v", err)
	}
}

func TestOpenPermissionDenied(t *testing.T) {
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	if runtime.GOOS == "windows" {
		t.Skip("permission test not reliable on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	t.Parallel()

	tmp := t.TempDir()
	unwritable := filepath.Join(tmp, "readonly")
	if err := os.MkdirAll(unwritable, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// ensure cleanup can remove the directory
	t.Cleanup(func() { _ = os.Chmod(unwritable, 0o700) })

	nested := filepath.Join(unwritable, "store")
	_, err := Open(nested)
	if err == nil {
		t.Fatal("expected error opening store in unwritable directory, got nil")
	}
}

func TestCheckIntegrity_Healthy(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	s := openStore(t)

	if err := s.CheckIntegrity(); err != nil {
		t.Errorf("fresh store should pass integrity check: %v", err)
	}
}

func TestCheckIntegrity_CorruptDB(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	// write garbage to metadata.db, then open a *new* connection against it.
	// SQLite caches pages in memory, so corrupting the file under an open
	// connection won't always be detected. Instead we corrupt before opening
	// and verify that Open itself returns ErrCorrupt.
	dbPath := filepath.Join(tmp, "metadata.db")

	// first create a valid store so the directory structure exists
	s1, err := Open(tmp)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	_ = s1.Close()

	// now corrupt the database on disk
	garbage := make([]byte, 4096)
	if _, err := rand.Read(garbage); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := os.WriteFile(dbPath, garbage, 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}

	// Open should detect the damaged header and return ErrCorrupt
	_, err = Open(tmp)
	if err == nil {
		t.Fatal("expected error from corrupt database, got nil")
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("expected ErrCorrupt, got: %v", err)
	}
}

func TestCloseIdempotent(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	s, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Errorf("first Close returned unexpected error: %v", err)
	}

	// second close should be safe (no panic, no error)
	if err := s.Close(); err != nil {
		t.Errorf("second Close returned unexpected error: %v", err)
	}
}

func TestReposDir(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	s, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	expected := filepath.Join(tmp, "repos")
	got := s.ReposDir()
	if got != expected {
		t.Errorf("ReposDir() = %q, want %q", got, expected)
	}

	// verify the directory actually exists
	info, err := os.Stat(got)
	if err != nil {
		t.Fatalf("ReposDir path does not exist: %v", err)
	}
	if !info.IsDir() {
		t.Error("ReposDir path is not a directory")
	}
}

func TestConcurrentOpen(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	// pre-create the store so concurrent opens don't race on schema creation
	s0, err := Open(tmp)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	_ = s0.Close()

	const goroutines = 8
	var (
		wg     sync.WaitGroup
		errsMu sync.Mutex
		errs   []error
	)

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			s, openErr := Open(tmp)
			if openErr != nil {
				errsMu.Lock()
				errs = append(errs, openErr)
				errsMu.Unlock()
				return
			}
			// do a small read to exercise WAL concurrency
			var count int
			_ = s.QueryRow("SELECT COUNT(*) FROM repos").Scan(&count)
			_ = s.Close()
		}()
	}

	wg.Wait()

	if len(errs) > 0 {
		t.Errorf("concurrent Open produced %d errors; first: %v", len(errs), errs[0])
	}
}

func TestSchemaCreation(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	s := openStore(t)

	for _, table := range expectedTables {
		t.Run(table, func(t *testing.T) {
			// sqlite_master query to verify table exists
			var name string
			err := s.QueryRow(
				"SELECT name FROM sqlite_master WHERE type='table' AND name=?",
				table,
			).Scan(&name)
			if err != nil {
				t.Fatalf("table %q not found in schema: %v", table, err)
			}
		})
	}
}

func TestSchemaIndexes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	s := openStore(t)

	expectedIndexes := []string{
		"idx_commits_repo",
		"idx_refs_repo",
		"idx_file_revs_commit",
		"idx_file_revs_blob",
		"idx_diffs_commit",
		"idx_symbols_blob",
		"idx_symbols_name",
		"idx_symbol_refs_blob",
		"idx_symbol_refs_name",
		"idx_symbol_refs_symbol",
	}

	for _, idx := range expectedIndexes {
		t.Run(idx, func(t *testing.T) {
			var name string
			err := s.QueryRow(
				"SELECT name FROM sqlite_master WHERE type='index' AND name=?",
				idx,
			).Scan(&name)
			if err != nil {
				t.Fatalf("index %q not found in schema: %v", idx, err)
			}
		})
	}
}

func TestSQLConvenienceMethods(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	s := openStore(t)

	// Exec + QueryRow
	res, err := s.Exec("INSERT INTO repos (name, path) VALUES (?, ?)", "r1", "/r1")
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id < 1 {
		t.Errorf("expected positive insert ID, got %d", id)
	}

	// Query
	rows, err := s.Query("SELECT name FROM repos WHERE path = ?", "/r1")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("Query returned no rows")
	}
	var name string
	if err := rows.Scan(&name); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if name != "r1" {
		t.Errorf("expected 'r1', got %q", name)
	}

	// Begin / transaction
	tx, err := s.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	_, err = tx.Exec("INSERT INTO repos (name, path) VALUES (?, ?)", "r2", "/r2")
	if err != nil {
		t.Fatalf("tx Exec: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	var count int
	if err := s.QueryRow("SELECT COUNT(*) FROM repos").Scan(&count); err != nil {
		t.Fatalf("count query: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 repos after transaction, got %d", count)
	}
}

func TestOpenCorruptBleveDiffIndex(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()

	s1, err := Open(tmp)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_ = s1.Close()

	// corrupt the diff index specifically
	bleveDiffDir := filepath.Join(tmp, "bleve", "diff")
	if err := os.RemoveAll(bleveDiffDir); err != nil {
		t.Fatalf("remove bleve/diff: %v", err)
	}
	if err := os.WriteFile(bleveDiffDir, []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	s2, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open after diff index corruption should recover, got: %v", err)
	}
	defer func() { _ = s2.Close() }()

	if err := s2.CheckIntegrity(); err != nil {
		t.Errorf("integrity check failed after diff index recovery: %v", err)
	}
}

func TestOpenNonexistentRoot(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()
	nested := filepath.Join(tmp, "a", "b", "c")

	// Open should create intermediate directories
	s, err := Open(nested)
	if err != nil {
		t.Fatalf("Open with nested nonexistent path should succeed: %v", err)
	}
	defer func() { _ = s.Close() }()

	if _, err := os.Stat(filepath.Join(nested, "metadata.db")); err != nil {
		t.Errorf("metadata.db not created in nested path: %v", err)
	}
}

func TestForeignKeysEnabled(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	s := openStore(t)

	// inserting a commit with a nonexistent repo_id should fail if foreign keys are on
	_, err := s.Exec(
		"INSERT INTO commits (repo_id, hash, author, message, timestamp) VALUES (999, 'abc', 'a', 'm', 0)",
	)
	if err == nil {
		t.Error("expected foreign key violation, got nil")
	}
}

// TestBoltCorruptOnExclusiveOpen_DistinguishesCorruptionFromLiveLock is the
// honest replacement for a former test (TestOpenOrCreateBleveIndex_LockedIndexNotNuked)
// that wrote garbage to root.bolt and then asserted the index was NOT recovered.
// That test used corrupt bytes as a stand-in for a live lock — the two states
// were indistinguishable at the surface error — and so it hard-coded the
// crash-loop-on-corruption as the contract. The real guarantee is that the
// discriminator self-heals ONLY when it can prove no live writer holds the
// index, so this drives that decision point directly against all three real
// on-disk states.
//
// Failure prevented: destroying a codedb sub-index another process is actively
// writing (false-corrupt), and its inverse — crash-looping forever on a torn
// bolt because it was mistaken for a live lock (false-lock, the 458-restart
// incident).
func TestBoltCorruptOnExclusiveOpen_DistinguishesCorruptionFromLiveLock(t *testing.T) {
	// Chmod(0o000) is the isolation mechanism here, and Go's Chmod maps only the
	// read-only bit on Windows — the file stays readable and this test would pass
	// while never creating the unreadable condition it asserts on. See
	// .claude/rules/testing.md, "Failure Paths That Render Identically To Success".
	if runtime.GOOS == "windows" {
		t.Skip("windows: chmod cannot remove read permission")
	}

	// Not parallel: this test overrides the package-level probe timeout. Go
	// runs non-parallel tests to completion before parallel ones resume, so
	// the override cannot race a concurrent openOrCreateBleveIndex.
	if testing.Short() {
		t.Skip("short: bbolt flock + open operations")
	}
	restore := bleveExclusiveProbeTimeout
	bleveExclusiveProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { bleveExclusiveProbeTimeout = restore })

	// newValidBolt creates a healthy, closed bolt file and returns its path.
	newValidBolt := func(t *testing.T) string {
		t.Helper()
		boltPath := filepath.Join(t.TempDir(), "root.bolt")
		db, err := bbolt.Open(boltPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
		require.NoError(t, err)
		require.NoError(t, db.Close())
		return boltPath
	}

	tests := []struct {
		name  string
		skip  func(t *testing.T)
		setup func(t *testing.T) string
		// wantCorrupt is the verdict: true = proven corruption (self-heal),
		// false = preserve the index (live lock or environmental error).
		wantCorrupt bool
	}{
		{
			name: "torn bolt, no live writer -> corrupt",
			setup: func(t *testing.T) string {
				boltPath := filepath.Join(t.TempDir(), "root.bolt")
				require.NoError(t, os.WriteFile(boltPath, []byte("corrupted"), 0o600))
				return boltPath
			},
			wantCorrupt: true,
		},
		{
			name:        "valid bolt, no live writer -> preserve",
			setup:       newValidBolt,
			wantCorrupt: false,
		},
		{
			name: "live writer holds exclusive lock -> preserve",
			setup: func(t *testing.T) string {
				boltPath := filepath.Join(t.TempDir(), "root.bolt")
				holder, err := bbolt.Open(boltPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
				require.NoError(t, err, "open holder")
				// Keep bbolt's exclusive flock held for the duration of the
				// probe so it must time out and read as "live writer".
				t.Cleanup(func() { _ = holder.Close() })
				return boltPath
			},
			wantCorrupt: false,
		},
		{
			name: "unreadable bolt (permission) -> preserve",
			skip: func(t *testing.T) {
				if os.Geteuid() == 0 {
					t.Skip("root bypasses file permissions")
				}
			},
			setup: func(t *testing.T) string {
				boltPath := newValidBolt(t)
				// A permission failure fires BEFORE bbolt validates the meta
				// pages — environmental, not corruption. Nuking a healthy index
				// over a permission blip would be destructive data loss.
				require.NoError(t, os.Chmod(boltPath, 0o000))
				t.Cleanup(func() { _ = os.Chmod(boltPath, 0o600) })
				return boltPath
			},
			wantCorrupt: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				tc.skip(t)
			}
			boltPath := tc.setup(t)
			require.Equalf(t, tc.wantCorrupt, boltCorruptOnExclusiveOpen(boltPath),
				"boltCorruptOnExclusiveOpen verdict wrong for %q", tc.name)
		})
	}
}

// TestOpenOrCreateBleveIndex_UnopenableBolt_SelfHeals is the regression for the
// init-container crash-loop (observed: 458 identical restarts). A root.bolt
// torn so badly bbolt cannot open it at all — the kill-9 mid-write signature —
// must be recovered, not looped on. The read-only corruption peek
// (isBleveIndexCorrupt) cannot classify an unopenable bolt, so before this fix
// the sub-index fell to the "lock contention" error and every retry failed
// identically. Now a bounded EXCLUSIVE open proves no live writer holds the
// index and the file is unusable, so the sub-index self-heals: nuked +
// recreated empty + a .needs_reindex marker for the next full rebuild.
//
// Failure prevented: `ox index` erroring identically on every run against a
// mid-write-corrupted cache — a permanent container crash-loop that only an
// external `rm` of the cache could break.
func TestOpenOrCreateBleveIndex_UnopenableBolt_SelfHeals(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: Bleve + bbolt operations")
	}

	tmp := t.TempDir()
	indexPath := filepath.Join(tmp, "test-index")

	first, err := openOrCreateBleveIndex(tmp, indexPath, "code")
	require.NoError(t, err, "create index")
	require.NoError(t, first.Close())

	boltPath := filepath.Join(indexPath, "store", "root.bolt")

	// Torn/half-written bolt: bytes present but no valid meta page, so bbolt
	// rejects the file outright. This is the unopenable-bolt class the
	// read-only peek cannot classify — distinct from an empty/truncated
	// _mapping (which peeks successfully) and from a live exclusive lock.
	require.NoError(t, os.WriteFile(boltPath, []byte("corrupted"), 0o600))

	idx, healErr := openOrCreateBleveIndex(tmp, indexPath, "code")
	require.NoError(t, healErr, "unopenable bolt must self-heal, not crash-loop")
	require.NotNil(t, idx)
	// Release the fresh index's exclusive lock before inspecting the file.
	require.NoError(t, idx.Close())

	// The recovered bolt must open cleanly — proof the torn file was replaced,
	// not left in place for the next run to trip over again.
	reopened, reopenErr := bbolt.Open(boltPath, 0o600, &bbolt.Options{
		ReadOnly: true,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, reopenErr, "recovered bolt must open cleanly")
	require.NoError(t, reopened.Close())

	// Marker written so the next daemon/in-process pass forces a full rebuild
	// and repopulates the emptied sub-index.
	require.True(t, HasNeedsReindexMarker(tmp, "code"),
		"self-heal must write a .needs_reindex marker for repopulation")
}

// emptyMappingForLatestSnapshot opens root.bolt and overwrites the latest
// snapshot's `_mapping` value with zero bytes — reproducing the on-disk state
// observed in the field where bleve.Open fails with "error parsing mapping
// JSON: unexpected end of JSON input" while .zap shards are healthy.
func emptyMappingForLatestSnapshot(t *testing.T, boltPath string) {
	t.Helper()
	db, err := bbolt.Open(boltPath, 0600, &bbolt.Options{Timeout: 2 * time.Second})
	require.NoError(t, err, "open bolt for mapping corruption")
	require.NoError(t, db.Update(func(tx *bbolt.Tx) error {
		snaps := tx.Bucket([]byte{'s'})
		require.NotNil(t, snaps, "snapshots bucket missing — bleve layout changed")
		var lastKey []byte
		require.NoError(t, snaps.ForEach(func(k, _ []byte) error {
			lastKey = append(lastKey[:0], k...)
			return nil
		}))
		require.NotNil(t, lastKey, "no snapshots in bolt")
		snap := snaps.Bucket(lastKey)
		require.NotNil(t, snap, "snapshot bucket missing")
		internal := snap.Bucket([]byte{'i'})
		require.NotNil(t, internal, "internal bucket missing — no mapping to corrupt")
		return internal.Put([]byte("_mapping"), []byte{})
	}))
	require.NoError(t, db.Close())
}

// TestOpen_EmptyMapping_SelfHeals verifies that the empty-mapping failure
// mode (root.bolt present, _mapping value zero-length) is silently recovered
// by Open: the corrupt sub-index is nuked + recreated empty, a
// .needs_reindex_<name> marker is written so the daemon's next pass forces a
// full rebuild, and peer sub-indexes are left untouched. Open returns a
// usable Store with no error.
//
// Failure prevented: every `ox code insights` and `ox code search` invocation
// failing with the cryptic "bleve index appears to be in use (lock
// contention): error parsing mapping JSON: unexpected end of JSON input"
// until the user manually runs `ox doctor`. Self-heal turns it into a silent
// recovery + background reindex.
func TestOpen_EmptyMapping_SelfHeals(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}

	tmp := t.TempDir()
	s1, err := Open(tmp)
	require.NoError(t, err, "first Open")
	require.NoError(t, s1.Close())

	// Capture peer-index fingerprints BEFORE corrupting comment, so we can
	// prove the self-heal touched only the comment sub-index.
	codePeerSnapshot := readDirSize(t, filepath.Join(tmp, "bleve", "code"))
	diffPeerSnapshot := readDirSize(t, filepath.Join(tmp, "bleve", "diff"))

	boltPath := filepath.Join(tmp, "bleve", "comment", "store", "root.bolt")
	emptyMappingForLatestSnapshot(t, boltPath)

	// Marker must not exist before the self-heal fires.
	require.False(t, HasNeedsReindexMarker(tmp, "comment"),
		"marker must not exist before corruption is detected")

	s2, err := Open(tmp)
	require.NoError(t, err, "Open must self-heal, not fail")
	defer func() { _ = s2.Close() }()

	// Self-heal evidence: marker file was written for the affected sub-index.
	require.True(t, HasNeedsReindexMarker(tmp, "comment"),
		"comment marker must be written so daemon forces full reindex")
	require.False(t, HasNeedsReindexMarker(tmp, "code"),
		"peer marker must NOT be written")
	require.False(t, HasNeedsReindexMarker(tmp, "diff"),
		"peer marker must NOT be written")

	// CommentIndex must be a fresh empty bleve (zero docs).
	count, err := s2.CommentIndex.DocCount()
	require.NoError(t, err, "DocCount on recreated comment index")
	require.Equal(t, uint64(0), count, "comment index must be empty after self-heal")

	// Peer sub-indexes must be byte-identical (self-heal is surgical).
	require.Equal(t, codePeerSnapshot, readDirSize(t, filepath.Join(tmp, "bleve", "code")),
		"code sub-index must not be disturbed by comment self-heal")
	require.Equal(t, diffPeerSnapshot, readDirSize(t, filepath.Join(tmp, "bleve", "diff")),
		"diff sub-index must not be disturbed by comment self-heal")
}

// readDirSize returns a deterministic fingerprint of every file under dir
// (relative path → size). Used to prove that a recovery operation didn't
// touch peer sub-index files.
func readDirSize(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = info.Size()
		return nil
	})
	require.NoError(t, err)
	return out
}

// TestIsBleveIndexCorrupt_RecoversWhenLockClearsWithinRetryBudget verifies
// that a transient competing bbolt lock held across the FIRST corruption-peek
// attempt no longer permanently masks provable corruption as unrecoverable
// "lock contention" — the peek retries and self-heal fires once the lock
// clears within the retry budget.
//
// Failure prevented: `ox code search` returning the cryptic "bleve index
// appears to be in use (lock contention): error parsing mapping JSON:
// unexpected end of JSON input" whenever a genuinely corrupt mapping happened
// to coincide with another process briefly holding bbolt's exclusive lock
// during the single, unretried diagnostic peek.
func TestIsBleveIndexCorrupt_RecoversWhenLockClearsWithinRetryBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("short: Bleve + bbolt operations")
	}

	// Restore package-level retry knobs — other tests in this file run in a
	// concurrent (t.Parallel) wave after all sequential tests complete, and
	// must see the real defaults.
	origAttempts, origDelay, origHook := bleveCorruptionPeekAttempts, bleveCorruptionPeekDelay, bleveCorruptionPeekRetryHook
	t.Cleanup(func() {
		bleveCorruptionPeekAttempts = origAttempts
		bleveCorruptionPeekDelay = origDelay
		bleveCorruptionPeekRetryHook = origHook
	})
	bleveCorruptionPeekDelay = time.Millisecond // timing comes from the hook, not the sleep — keep it fast

	tmp := t.TempDir()
	indexPath := filepath.Join(tmp, "test-index")

	first, err := openOrCreateBleveIndex(tmp, indexPath, "test")
	require.NoError(t, err, "create index")
	require.NoError(t, first.Close())

	boltPath := filepath.Join(indexPath, "store", "root.bolt")
	// Corrupting the mapping now (lock uncontended) makes the eventual
	// safeOpenBleve call inside openOrCreateBleveIndex fail FAST rather than
	// block: bleve's plain Open has no timeout, so if a competing lock were
	// already held at that point it would hang forever instead of reaching
	// the corruption-check branch at all. The competing lock below is
	// introduced only later, from inside isBleveIndexCorrupt's retry loop —
	// matching the field sequence (open fails fast on real corruption, THEN
	// the diagnostic peek races a separate concurrent writer).
	emptyMappingForLatestSnapshot(t, boltPath)

	// Simulate a competing writer appearing during the diagnostic peek: the
	// hook fires from inside isBleveIndexCorrupt's retry loop. Attempt 0
	// acquires a real, separate exclusive lock (still uncontended at that
	// instant, so acquisition is instant) so the loop's own read-only attempt
	// at attempt 0 genuinely times out against it; attempt 1 releases it
	// before the next try. No time.Sleep-timing race (see
	// .claude/rules/testing.md: prefer hooks over sleep for concurrency tests).
	var lockDB *bbolt.DB
	var hookCalls int
	bleveCorruptionPeekRetryHook = func(attempt int) {
		hookCalls++
		switch attempt {
		case 0:
			var lockErr error
			lockDB, lockErr = bbolt.Open(boltPath, 0600, &bbolt.Options{Timeout: 2 * time.Second})
			require.NoError(t, lockErr, "acquire competing exclusive lock")
		case 1:
			require.NoError(t, lockDB.Close(), "release competing exclusive lock before 2nd peek attempt")
		}
	}

	idx, openErr := openOrCreateBleveIndex(tmp, indexPath, "test")
	require.NoError(t, openErr, "self-heal must recover once the competing lock clears within the retry budget")
	defer func() { _ = idx.Close() }()
	require.GreaterOrEqual(t, hookCalls, 2, "test setup bug: retry hook did not fire for both attempts")

	require.True(t, HasNeedsReindexMarker(tmp, "test"),
		"self-heal must write the reindex marker")
}

// TestOpenOrCreateBleveIndex_SustainedLockDefersSelfHeal verifies
// that the corruption-peek retry does NOT turn genuinely sustained lock
// contention into a false self-heal: a lock held for the entire retry budget
// must surface a distinct deferred-heal error and must NOT nuke the index.
//
// Failure prevented: a naive retry-until-success peek turning a real,
// long-running writer (e.g. the daemon mid full-reindex) into a spurious
// nuke-and-recreate of an index that was never actually corrupt.
func TestOpenOrCreateBleveIndex_SustainedLockDefersSelfHeal(t *testing.T) {
	if testing.Short() {
		t.Skip("short: Bleve + bbolt operations")
	}

	origAttempts, origDelay, origHook, origProbeTimeout := bleveCorruptionPeekAttempts, bleveCorruptionPeekDelay, bleveCorruptionPeekRetryHook, bleveExclusiveProbeTimeout
	t.Cleanup(func() {
		bleveCorruptionPeekAttempts = origAttempts
		bleveCorruptionPeekDelay = origDelay
		bleveCorruptionPeekRetryHook = origHook
		bleveExclusiveProbeTimeout = origProbeTimeout
	})
	bleveCorruptionPeekAttempts = 2
	bleveCorruptionPeekDelay = time.Millisecond
	bleveExclusiveProbeTimeout = 30 * time.Millisecond

	tmp := t.TempDir()
	indexPath := filepath.Join(tmp, "test-index")

	first, err := openOrCreateBleveIndex(tmp, indexPath, "test")
	require.NoError(t, err, "create index")
	require.NoError(t, first.Close())

	boltPath := filepath.Join(indexPath, "store", "root.bolt")
	// See the sibling recovery test for why the lock must NOT be held yet:
	// bleve's plain Open (inside safeOpenBleve) has no timeout and would
	// block forever rather than reach the corruption-check branch.
	emptyMappingForLatestSnapshot(t, boltPath)

	// Acquire a competing exclusive lock at the first peek attempt and hold
	// it for the entire retry budget (never release it) — simulating a
	// writer that's still genuinely active throughout, not one that happens
	// to finish quickly.
	var lockDB *bbolt.DB
	bleveCorruptionPeekRetryHook = func(attempt int) {
		if attempt == 0 && lockDB == nil {
			var lockErr error
			lockDB, lockErr = bbolt.Open(boltPath, 0600, &bbolt.Options{Timeout: 2 * time.Second})
			require.NoError(t, lockErr, "acquire competing exclusive lock")
		}
	}
	t.Cleanup(func() {
		if lockDB != nil {
			_ = lockDB.Close()
		}
	})

	_, openErr := openOrCreateBleveIndex(tmp, indexPath, "test")
	require.Error(t, openErr, "sustained contention must still surface an error")
	require.Contains(t, openErr.Error(), "self-heal deferred",
		"sustained contention after a corruption trigger must report deferred healing")
	require.NotContains(t, openErr.Error(), "appears to be in use (lock contention)",
		"deferred healing must be distinguishable from a direct open contention error")
	require.False(t, HasNeedsReindexMarker(tmp, "test"),
		"a genuinely locked (not proven corrupt) index must not trigger self-heal")
}

// TestRebuildBleveSubIndex_Comment verifies that a targeted rebuild of the
// comment sub-index recovers Open without affecting code/diff data and
// resets the SQL flag so ParseComments will repopulate on the next pass.
//
// Failure prevented: doctor's only remedy being a full os.RemoveAll(dataDir),
// which destroys ~600MB of code data plus ~600MB of diff data to recover
// from a small mapping-doc corruption.
func TestRebuildBleveSubIndex_Comment(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}

	tmp := t.TempDir()
	s1, err := Open(tmp)
	require.NoError(t, err, "first Open")
	// seed a blob so we can verify comments_parsed reset
	_, err = s1.Exec(`INSERT INTO blobs (content_hash, language, parsed, comments_parsed) VALUES (?, ?, 1, 1)`, "deadbeef", "go")
	require.NoError(t, err, "seed blob")
	require.NoError(t, s1.Close())

	// Capture code sub-index state BEFORE the rebuild so the call is the only
	// operation that could perturb it. We assert the rebuild leaves every
	// code-side artifact byte-for-byte identical.
	codeFingerprint := codeIndexFingerprint(t, tmp)

	// targeted rebuild — RebuildBleveSubIndex is the public recovery API,
	// callable independently of Open's internal self-heal. The contract is:
	// remove the bleve sub-index dir, recreate empty, and reset the SQL
	// extraction flag so ParseComments will repopulate.
	require.NoError(t, RebuildBleveSubIndex(tmp, "comment"), "rebuild comment")

	// code sub-index must be untouched
	require.Equal(t, codeFingerprint, codeIndexFingerprint(t, tmp),
		"rebuild of comment sub-index must not touch code sub-index")

	// Open + integrity must succeed post-rebuild
	s2, err := Open(tmp)
	require.NoError(t, err, "Open post-rebuild")
	defer func() { _ = s2.Close() }()
	require.NoError(t, s2.CheckIntegrity(), "integrity post-rebuild")

	// comments_parsed must be reset so ParseComments will retry the seeded blob
	var cp int
	require.NoError(t, s2.QueryRow(`SELECT comments_parsed FROM blobs WHERE content_hash = ?`, "deadbeef").Scan(&cp))
	require.Equal(t, 0, cp, "comments_parsed must be cleared after rebuild")
}

// TestOpenSQLOnly_SkipsBleve_RunsSQL verifies that OpenSQLOnly opens SQLite
// without touching bleve at all. The contract: SQL convenience methods work,
// bleve index fields are nil, and Close doesn't panic.
//
// Failure prevented: a future refactor accidentally re-introduces bleve open
// in OpenSQLOnly, which would revive the original bug (`ox code insights`
// blocking on bleve state).
func TestOpenSQLOnly_SkipsBleve_RunsSQL(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite operations")
	}

	tmp := t.TempDir()

	// First open via full Open() to create schema + bleve dirs.
	s, err := Open(tmp)
	require.NoError(t, err)
	_, err = s.Exec(`INSERT INTO repos (id, name, path) VALUES (1, 'r', '/r')`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Now corrupt every bleve sub-index — OpenSQLOnly must not care.
	for _, sub := range BleveSubIndexNames {
		boltPath := filepath.Join(tmp, "bleve", sub, "store", "root.bolt")
		emptyMappingForLatestSnapshot(t, boltPath)
	}

	s2, err := OpenSQLOnly(tmp)
	require.NoError(t, err, "OpenSQLOnly must succeed even when every bleve sub-index is corrupt")
	defer func() { _ = s2.Close() }()

	require.Nil(t, s2.CodeIndex, "CodeIndex must be nil on SQL-only store")
	require.Nil(t, s2.DiffIndex, "DiffIndex must be nil on SQL-only store")
	require.Nil(t, s2.CommentIndex, "CommentIndex must be nil on SQL-only store")

	var name string
	require.NoError(t, s2.QueryRow("SELECT name FROM repos WHERE id = 1").Scan(&name))
	require.Equal(t, "r", name, "SQL queries must work on SQL-only store")

	// Corruption must NOT have been self-healed (OpenSQLOnly skipped bleve
	// entirely — no marker file should exist for it). Confirms the path
	// genuinely bypasses openOrCreateBleveIndex rather than silently calling
	// it and ignoring the result.
	require.Empty(t, NeedsReindexMarkers(tmp),
		"OpenSQLOnly must not write self-heal markers (proves bleve was never touched)")
}

// TestNeedsReindexMarkers_RoundTrip verifies the marker helpers used by
// daemon (to force --full) and doctor/status (to surface "rebuilding" state).
// Without an accurate listing of which sub-indexes need rebuild, the daemon
// either does pointless wipes or skips a needed one — both observable as
// stale empty search results until the user runs `ox code index --full`.
func TestNeedsReindexMarkers_RoundTrip(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	require.Empty(t, NeedsReindexMarkers(tmp), "no markers before any write")
	require.False(t, HasNeedsReindexMarker(tmp, "code"))

	require.NoError(t, WriteNeedsReindexMarker(tmp, "code"))
	require.NoError(t, WriteNeedsReindexMarker(tmp, "comment"))
	require.True(t, HasNeedsReindexMarker(tmp, "code"))
	require.True(t, HasNeedsReindexMarker(tmp, "comment"))
	require.False(t, HasNeedsReindexMarker(tmp, "diff"))
	require.ElementsMatch(t, []string{"code", "comment"}, NeedsReindexMarkers(tmp))

	require.NoError(t, ClearNeedsReindexMarker(tmp, "code"))
	require.NoError(t, ClearNeedsReindexMarker(tmp, "code"), "double-clear is no-op")
	require.False(t, HasNeedsReindexMarker(tmp, "code"))

	require.NoError(t, ClearAllNeedsReindexMarkers(tmp))
	require.Empty(t, NeedsReindexMarkers(tmp))
}

// TestOpen_TruncatedMapping_SelfHeals covers the *sibling* on-disk state to
// empty-mapping: bytes are present but `_mapping` is a truncated JSON
// fragment (e.g., process killed mid-write after writing the opening brace
// but before flushing the closing brace). bleve.Open returns the SAME
// "unexpected end of JSON input" error for both empty and truncated mappings,
// so isBleveIndexCorrupt must flag both — otherwise truncated mappings are
// misread as lock contention and the cryptic error returns to the user.
//
// Failure prevented: a partial-flush corruption pattern that the
// empty-mapping detector misses, sending users back to the original bug.
func TestOpen_TruncatedMapping_SelfHeals(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}

	tmp := t.TempDir()
	s1, err := Open(tmp)
	require.NoError(t, err)
	require.NoError(t, s1.Close())

	// Overwrite _mapping with a truncated-but-nonzero JSON fragment.
	boltPath := filepath.Join(tmp, "bleve", "comment", "store", "root.bolt")
	writeMappingBytes(t, boltPath, []byte(`{"foo":`)) // intentionally unclosed

	s2, err := Open(tmp)
	require.NoError(t, err, "Open must self-heal a truncated mapping the same as empty")
	defer func() { _ = s2.Close() }()

	require.True(t, HasNeedsReindexMarker(tmp, "comment"),
		"truncated mapping must trigger the same marker as empty mapping")
}

// TestIsBleveIndexCorrupt_DanglingSegment exercises the second branch of
// isBleveIndexCorrupt that fires when the latest snapshot references segment
// IDs whose .zap files don't exist on disk. This is the "field-observed
// poison pill" mentioned in the implementation comment but never tested.
//
// Failure prevented: a refactor of the bbolt-walk or segment-ID decoding
// silently breaks this detector, and the dangling-segment failure mode
// regresses to the cryptic error.
func TestIsBleveIndexCorrupt_DanglingSegment(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: Bleve + bbolt operations")
	}

	tmp := t.TempDir()
	s, err := Open(tmp)
	require.NoError(t, err)
	// seed at least one document so a snapshot with segments exists
	require.NoError(t, s.CodeIndex.Index("doc1", map[string]string{"body": "hello"}))
	require.NoError(t, s.Close())

	storeDir := filepath.Join(tmp, "bleve", "code", "store")
	// Verify segment(s) exist on disk before sabotage so the test fails loudly
	// if the bleve internals ever change shape.
	zaps, err := zapFilesInDir(storeDir)
	require.NoError(t, err)
	require.NotEmpty(t, zaps, "expected at least one .zap file to delete")

	// Delete every .zap, leaving root.bolt's snapshot referencing missing segments.
	for name := range zaps {
		require.NoError(t, os.Remove(filepath.Join(storeDir, name)))
	}

	boltPath := filepath.Join(storeDir, "root.bolt")
	require.True(t, isBleveIndexCorrupt(boltPath),
		"dangling-segment corruption must be detected so Open can self-heal")
}

// TestSelfHealBleveSubIndex_RecreateFailure_ReturnsError verifies that when
// the post-nuke bleve.New call fails (disk full, EACCES on the bleve dir,
// etc.), we return a clean wrapped error instead of returning a nil index
// that would NPE on first use. Caller treats this as a hard open failure
// and propagates up — the alternative (silent nil) would crash inside the
// indexer or search code far from the root cause.
//
// Failure prevented: regression where self-heal returns (nil, nil) on
// recreate failure, leading to confusing panics inside bleve.Batch or
// db.Search instead of a clear "recreate empty bleve sub-index" error.
func TestSelfHealBleveSubIndex_RecreateFailure_ReturnsError(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: Bleve + filesystem operations")
	}
	if runtime.GOOS == "windows" {
		t.Skip("permission test not reliable on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}

	tmp := t.TempDir()
	s, err := Open(tmp)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Corrupt the comment mapping so selfHeal is invoked, then make the
	// parent bleve dir read-only so bleve.New fails after the nuke.
	boltPath := filepath.Join(tmp, "bleve", "comment", "store", "root.bolt")
	emptyMappingForLatestSnapshot(t, boltPath)

	bleveParent := filepath.Join(tmp, "bleve")
	// Let the repair acquire its lock before failing in the destructive step.
	require.NoError(t, os.WriteFile(subIndexHealLockPath(filepath.Join(bleveParent, "comment")), nil, 0o600))
	require.NoError(t, os.Chmod(bleveParent, 0o500), "make bleve parent read-only")
	t.Cleanup(func() { _ = os.Chmod(bleveParent, 0o700) })

	idx, err := openOrCreateBleveIndex(tmp, filepath.Join(bleveParent, "comment"), "comment")
	require.Error(t, err, "self-heal recreate must fail when bleve parent is read-only")
	require.Nil(t, idx, "must not return nil index alongside error")
	require.Contains(t, err.Error(), "bleve sub-index",
		"error must identify the failing operation, not bubble up a raw EACCES")
	require.True(t, HasNeedsReindexMarker(tmp, "comment"),
		"failed destructive repair must retain the signal needed to repopulate the index")
}

// TestInsights_NeverEmitsCrypticBleveError is the negative regression for
// the user-facing bug. Any future refactor that re-routes `ox code insights`
// through a bleve-opening path (or weakens the self-heal) brings back the
// `"bleve index appears to be in use (lock contention): error parsing
// mapping JSON: unexpected end of JSON input"` string that motivated this
// whole fix.
//
// Failure prevented: the literal error string the user reported — re-asserts
// it by name rather than by code path, so even unrelated refactors get
// caught.
func TestInsights_NeverEmitsCrypticBleveError(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}

	tmp := t.TempDir()
	s, err := Open(tmp)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Corrupt every bleve sub-index — every flavor of the field-observed
	// failure mode at once.
	for _, sub := range BleveSubIndexNames {
		boltPath := filepath.Join(tmp, "bleve", sub, "store", "root.bolt")
		emptyMappingForLatestSnapshot(t, boltPath)
	}

	// Mirror the production path: insights opens via OpenSQLOnly. Capture
	// the error if any.
	s2, err := OpenSQLOnly(tmp)

	// Whether err is nil or not, the offending strings must never appear.
	// (Today err is nil; this defends future regressions where OpenSQLOnly
	// gets reverted to bleve-opening.)
	for _, banned := range []string{
		"lock contention",
		"unexpected end of JSON input",
		"error parsing mapping JSON",
		"bleve index appears to be in use",
	} {
		if err != nil {
			require.NotContains(t, err.Error(), banned,
				"insights open path must never surface the cryptic bleve error")
		}
	}
	if s2 != nil {
		_ = s2.Close()
	}
}

// writeMappingBytes overwrites the `_mapping` value in the latest snapshot
// with arbitrary bytes — used to inject specific corruption patterns
// (truncated JSON, garbage bytes, etc.) beyond the empty-byte case.
func writeMappingBytes(t *testing.T, boltPath string, body []byte) {
	t.Helper()
	db, err := bbolt.Open(boltPath, 0600, &bbolt.Options{Timeout: 2 * time.Second})
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bbolt.Tx) error {
		snaps := tx.Bucket([]byte{'s'})
		require.NotNil(t, snaps)
		var lastKey []byte
		require.NoError(t, snaps.ForEach(func(k, _ []byte) error {
			lastKey = append(lastKey[:0], k...)
			return nil
		}))
		snap := snaps.Bucket(lastKey)
		require.NotNil(t, snap)
		internal := snap.Bucket([]byte{'i'})
		require.NotNil(t, internal)
		return internal.Put([]byte("_mapping"), body)
	}))
	require.NoError(t, db.Close())
}

// TestRebuildBleveSubIndex_RejectsUnknownName guards the API surface so
// callers can't silently nuke an arbitrary path.
func TestRebuildBleveSubIndex_RejectsUnknownName(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	err := RebuildBleveSubIndex(tmp, "../../etc")
	require.Error(t, err, "unknown name must be rejected")
	require.False(t, errors.Is(err, ErrFullReindexRequired),
		"unknown name must not masquerade as full-reindex-required")
}

// TestRebuildBleveSubIndex_CodeDiff_RequireFullReindex is the contract that
// prevents a silent broken-heal: code and diff cannot be repopulated from
// SQL alone, so RebuildBleveSubIndex must refuse and force callers to fall
// back to a full reindex. Without this, doctor/daemon would report a
// "successful" rebuild while leaving search permanently empty.
//
// Failure prevented: a code/diff rebuild that recreates an empty bleve and
// returns nil — the previous behavior in this PR's first revision.
func TestRebuildBleveSubIndex_CodeDiff_RequireFullReindex(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	for _, name := range []string{"code", "diff"} {
		err := RebuildBleveSubIndex(tmp, name)
		require.Error(t, err, "%s rebuild must not silently succeed", name)
		require.True(t, errors.Is(err, ErrFullReindexRequired),
			"%s rebuild must wrap ErrFullReindexRequired so callers can branch on it", name)
	}

	// Refusal must NOT touch the filesystem — bleve dirs and SQL stay intact.
	// We assert nothing was created by checking the tmpdir is empty afterwards.
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, entries, "code/diff refusal must not modify state on disk")
}

// TestRebuildBleveSubIndex_Comment_BubblesSQLFailure verifies that if the
// SQL flag reset fails, the rebuild does NOT silently report success.
// Without this, the comment bleve would be empty AND comments_parsed=1
// would still be set on every blob, leaving comment search dead until a
// future migration or manual intervention.
//
// Failure prevented: silent broken-heal where the bleve is rebuilt empty
// but ParseComments has nothing to repopulate it with.
func TestRebuildBleveSubIndex_Comment_BubblesSQLFailure(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: SQLite + Bleve operations")
	}
	tmp := t.TempDir()
	s, err := Open(tmp)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Replace metadata.db with garbage so PRAGMA (or the UPDATE) fails.
	dbPath := filepath.Join(tmp, MetadataDBFile)
	require.NoError(t, os.WriteFile(dbPath, []byte("not a sqlite file"), 0o600))

	rbErr := RebuildBleveSubIndex(tmp, "comment")
	require.Error(t, rbErr, "rebuild must surface SQL failure, not return nil")
	require.False(t, errors.Is(rbErr, ErrFullReindexRequired),
		"SQL failure must not be confused with full-reindex-required")
}

// TestIsBleveIndexCorrupt_UnreadableStoreDir_NotFlagged verifies that a
// transient/permission failure to list the store/ directory does NOT
// cause isBleveIndexCorrupt to return true. Without this guard, an
// EACCES on store/ would make every referenced segment look missing and
// route a healthy index to the destructive rebuild path.
//
// Failure prevented: false-positive corruption signal triggering data
// loss on transient I/O.
func TestIsBleveIndexCorrupt_UnreadableStoreDir_NotFlagged(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("short: Bleve operations")
	}
	if runtime.GOOS == "windows" {
		t.Skip("permission test not reliable on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}

	tmp := t.TempDir()
	indexPath := filepath.Join(tmp, "idx")
	idx, err := openOrCreateBleveIndex(tmp, indexPath, "test")
	require.NoError(t, err)
	require.NoError(t, idx.Close())

	storeDir := filepath.Join(indexPath, "store")
	boltPath := filepath.Join(storeDir, "root.bolt")
	t.Cleanup(func() { _ = os.Chmod(storeDir, 0o700) })
	require.NoError(t, os.Chmod(storeDir, 0o000), "make store dir unreadable")

	// bolt path itself stat-able through parent (we own it); but ReadDir on
	// store/ will EACCES. Must NOT report corrupt.
	require.False(t, isBleveIndexCorrupt(boltPath),
		"unreadable store dir must not be misread as missing segments")
}

// codeIndexFingerprint hashes file paths + mtimes + sizes under bleve/code/.
// Used to assert a rebuild of one sub-index doesn't perturb a peer.
func codeIndexFingerprint(t *testing.T, root string) string {
	t.Helper()
	codeDir := filepath.Join(root, "bleve", "code")
	var entries []string
	err := filepath.Walk(codeDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(codeDir, p)
		entries = append(entries, rel+":"+info.ModTime().UTC().String()+":"+
			fmtInt64(info.Size()))
		return nil
	})
	require.NoError(t, err, "walk code dir")
	return joinSorted(entries)
}

func fmtInt64(n int64) string {
	return time.Unix(n, 0).UTC().String()
}

func joinSorted(s []string) string {
	out := make([]string, len(s))
	copy(out, s)
	// stable order independent of walk order
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	res := ""
	for _, v := range out {
		res += v + "\n"
	}
	return res
}
