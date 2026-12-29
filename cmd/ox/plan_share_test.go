package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/plan"
)

// --- A. Verdict classification (pure) ---

// TestClassifyPlanShare maps every sharing failure to shared=false with a
// reason and a fix, and only a clean push to shared=true.
// Failure prevented: the 18-ahead/3538-behind incident — saved plans staged and
// unpushed while the save printed only "Saved plan to ledger".
func TestClassifyPlanShare(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name          string
		facts         planShareFacts
		wantShared    bool
		wantCommitted bool
		wantReason    string // substring
		wantWarning   bool
	}{
		{"clean push", planShareFacts{DaemonRunning: true, UpstreamKnown: true}, true, true, "", false},
		{"no ledger", planShareFacts{NoLedger: true, DaemonRunning: true}, false, false, "no ledger", false},
		{"commit failed", planShareFacts{CommitErr: boom, DaemonRunning: true}, false, false, "commit failed", false},
		{"push failed", planShareFacts{PushErr: boom, DaemonRunning: true}, false, true, "push failed", false},
		{"push failed on a diverged ledger", planShareFacts{PushErr: boom, Ahead: 18, Behind: 3538, UpstreamKnown: true, DaemonRunning: true}, false, true, "18 ahead / 3538 behind", false},
		{"pushed but files still dirty", planShareFacts{Dirty: true, DaemonRunning: true}, false, true, "uncommitted", false},
		{"push exit 0 but still ahead", planShareFacts{Ahead: 2, UpstreamKnown: true, DaemonRunning: true}, false, true, "not on origin", false},
		{"shared, daemon down", planShareFacts{UpstreamKnown: true}, true, true, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyPlanShare(tt.facts)
			if got.Shared != tt.wantShared || got.Committed != tt.wantCommitted {
				t.Fatalf("shared=%v committed=%v, want %v/%v (%+v)", got.Shared, got.Committed, tt.wantShared, tt.wantCommitted, got)
			}
			if !tt.wantShared {
				if !strings.Contains(got.Reason, tt.wantReason) {
					t.Errorf("reason %q missing %q", got.Reason, tt.wantReason)
				}
				if got.Fix == "" {
					t.Error("a not-shared verdict must name the fix command")
				}
			}
			if (len(got.Warnings) > 0) != tt.wantWarning {
				t.Errorf("warnings = %v, want present=%v", got.Warnings, tt.wantWarning)
			}
		})
	}
}

// --- B. End to end against a real (local) remote ---

// newSharedLedger turns the capture test repo's ledger path into a real clone
// of a bare remote. remoteOK=false points origin at a path that does not
// exist, so every push fails.
func newSharedLedger(t *testing.T, root string, remoteOK bool) (ledger, remote string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx, err := config.LoadProjectContext(root)
	if err != nil || ctx == nil || ctx.DefaultLedgerPath() == "" {
		t.Fatalf("no ledger path for test repo: %v", err)
	}
	ledger = ctx.DefaultLedgerPath()
	remote = filepath.Join(t.TempDir(), "remote.git")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	initBareRemote(t, remote, "-b", "main")
	if err := os.MkdirAll(filepath.Dir(ledger), 0o755); err != nil {
		t.Fatal(err)
	}
	run(filepath.Dir(ledger), "clone", "-q", remote, ledger)
	gitConfig(t, ledger, "user.name", "Person A")
	gitConfig(t, ledger, "user.email", "person@test.sageox.ai")
	gitConfig(t, ledger, "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(ledger, "README.md"), []byte("ledger\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(ledger, "add", "README.md")
	run(ledger, "commit", "-q", "-m", "init")
	run(ledger, "push", "-q", "-u", "origin", "main")
	if !remoteOK {
		run(ledger, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	}
	return ledger, remote
}

const shareTestPage = `<!doctype html><html><head><title>Share Test</title><meta name="ox-plan-slug" content="share-test"></head><body><h1>Share Test</h1><h2>Plan</h2><p>Do it.</p></body></html>`

// TestSavePlanArtifacts_ShareReport verifies the report a save returns against
// a real remote: pushed → shared with a /plan/<pln_id> link; push failure →
// not shared, but committed locally, with the fix.
// Failure prevented: a save that never reached teammates reporting success.
func TestSavePlanArtifacts_ShareReport(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	tests := []struct {
		name       string
		remoteOK   bool
		wantShared bool
	}{
		{"push succeeds", true, true},
		{"push fails", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newPlanCaptureTestRepo(t)
			ledger, remote := newSharedLedger(t, root, tt.remoteOK)

			var r planSaveReport
			in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
			dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r))
			if dir == "" {
				t.Fatalf("save failed: %v", r.Err)
			}
			if r.Share.Shared != tt.wantShared {
				t.Fatalf("shared = %v, want %v (%+v)", r.Share.Shared, tt.wantShared, r.Share)
			}
			if !r.Share.Committed {
				t.Error("the plan must be committed locally either way")
			}
			if !strings.HasPrefix(r.PlanID, "pln_") || !strings.HasSuffix(r.URL, "/plan/"+r.PlanID) {
				t.Errorf("url = %q, plan_id = %q; want .../plan/<pln_id>", r.URL, r.PlanID)
			}
			if r.Event != plan.EventCreated || r.Revision != 1 {
				t.Errorf("event=%s revision=%d, want created/1", r.Event, r.Revision)
			}
			rel, _ := filepath.Rel(ledger, dir)
			out, err := exec.Command("git", "-C", remote, "log", "--oneline", "main", "--", filepath.ToSlash(rel)).CombinedOutput()
			onRemote := err == nil && strings.TrimSpace(string(out)) != ""
			if onRemote != tt.wantShared {
				t.Errorf("plan on remote = %v, want %v (%s)", onRemote, tt.wantShared, out)
			}
			if !tt.wantShared && (r.Share.Fix == "" || !strings.Contains(r.Share.Reason, "push failed")) {
				t.Errorf("not-shared verdict must carry reason+fix: %+v", r.Share)
			}
		})
	}
}

// TestSavePlanArtifacts_AFailedCommitIsRetried: a save whose commit fails (a
// git process holds the Ledger index) has already written its files. Failure
// prevented: nothing retries it, so the plan never reaches the team and its
// files sit uncommitted until the plan is saved again.
func TestSavePlanArtifacts_AFailedCommitIsRetried(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, remote := newSharedLedger(t, root, true)
	prev := commitPlanSnapshot
	t.Cleanup(func() { commitPlanSnapshot = prev })
	commitPlanSnapshot = func(context.Context, string, string, ...string) (bool, error) {
		return false, errors.New("disk full")
	}

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r))
	if dir == "" || r.Share.Committed {
		t.Fatalf("want the save written but not committed, got dir=%q %+v", dir, r.Share)
	}
	commitPlanSnapshot = prev

	// the retry `ox agent prime` starts
	if ok, failed, err := flushPendingPlanPushes(context.Background(), ledger); err != nil || ok != 1 || failed != 0 {
		t.Fatalf("flush: ok=%d failed=%d err=%v", ok, failed, err)
	}
	rel, _ := filepath.Rel(ledger, dir)
	if out := runGitInDir(t, remote, "log", "--oneline", "main", "--", filepath.ToSlash(rel)); out == "" {
		t.Fatal("the retried save is not on the team's remote")
	}
}

// TestSavePlanArtifacts_CommitsItsCompanions: a render's companion pages are
// in the save's commit, beside the meta.json list that names them. Failure
// prevented: the companions sit uncommitted after the save, and a later
// Approve, which commits meta.json alone, publishes a list naming pages
// teammates do not have.
func TestSavePlanArtifacts_CommitsItsCompanions(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, remote := newSharedLedger(t, root, true)
	src := filepath.Join(t.TempDir(), "deep-dive.html")
	if err := os.WriteFile(src, []byte("<p>deep dive</p>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r),
		withCompanions([]plan.CompanionFile{{Name: "deep-dive.html", SrcPath: src}}))
	if dir == "" || !r.Share.Shared {
		t.Fatalf("want the save shared, got dir=%q %+v", dir, r.Share)
	}
	rel, _ := filepath.Rel(ledger, dir)
	tree := "main:" + filepath.ToSlash(rel)
	if got := runGitInDir(t, remote, "show", tree+"/companions/deep-dive.html"); got != "<p>deep dive</p>" {
		t.Fatalf("the remote's companion holds %q", got)
	}
	if meta := runGitInDir(t, remote, "show", tree+"/meta.json"); !strings.Contains(meta, `"deep-dive.html"`) {
		t.Fatalf("the remote's meta.json does not name the companion:\n%s", meta)
	}
}

func TestSavePlanArtifacts_RefusesOversizedCompanionBeforeCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, remote := newSharedLedger(t, root, true)
	src := filepath.Join(t.TempDir(), "large.html")
	oversized := []byte("<p>" + strings.Repeat(" ", (8<<20)-6) + "</p>")
	if err := os.WriteFile(src, oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	var report planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&report),
		withCompanions([]plan.CompanionFile{{Name: "large.html", SrcPath: src, RelPath: "docs/large.html"}}))
	if dir == "" || !report.Share.Shared {
		t.Fatalf("plan without refused companion must publish: dir=%q report=%+v", dir, report)
	}
	for _, rel := range []string{"companions/large.html", "docs/large.html"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); !os.IsNotExist(err) {
			t.Fatalf("oversized companion was copied to %s: %v", rel, err)
		}
	}
	if history := runGitInDir(t, ledger, "rev-list", "--objects", "HEAD"); strings.Contains(history, "large.html") {
		t.Fatal("refused companion entered committed history")
	}
	page := strings.ReplaceAll(shareTestPage, "share-test", "subsequent-plan")
	page = strings.ReplaceAll(page, "Share Test", "Subsequent Plan")
	in = plan.Parse(plan.ExtractMarkdown([]byte(page)))
	var next planSaveReport
	if dir := savePlanArtifacts(root, in, plan.Result{}, []byte(page), plan.PrimaryHTML, withReport(&next)); dir == "" || !next.Share.Shared {
		t.Fatalf("refused companion stranded a subsequent push: dir=%q report=%+v", dir, next)
	}
	if runGitInDir(t, ledger, "rev-parse", "HEAD") != runGitInDir(t, remote, "rev-parse", "main") {
		t.Fatal("subsequent save did not reach the remote")
	}
}

// TestSavePlanArtifacts_WaitsForASyncInProgress: a save while another ox
// process holds the Ledger (the daemon mid-pull, git's index.lock present)
// waits for it. Failure prevented: the save checks before taking the repo
// lock, fails on the sync's index.lock, and leaves its files uncommitted.
func TestSavePlanArtifacts_WaitsForASyncInProgress(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, _ := newSharedLedger(t, root, true)
	lock := filepath.Join(ledger, ".git", "index.lock")
	held, release, syncDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		syncDone <- gitutil.WithRepoLock(context.Background(), ledger, func() error {
			if err := os.WriteFile(lock, nil, 0o644); err != nil {
				return err
			}
			close(held)
			<-release
			return os.Remove(lock)
		})
	}()
	<-held

	saved := make(chan planSaveReport, 1)
	go func() {
		var r planSaveReport
		in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
		savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r))
		saved <- r
	}()
	select {
	case r := <-saved:
		close(release)
		t.Fatalf("the save returned while the sync held the Ledger: %+v", r.Share)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if err := <-syncDone; err != nil {
		t.Fatal(err)
	}
	if r := <-saved; !r.Share.Shared {
		t.Fatalf("the save must be shared once the sync ends, got %+v", r.Share)
	}
}

// TestSavePlanArtifacts_WritesNothingMidRebase: a save while the Ledger is
// mid-rebase writes and stages nothing, the .gitignore guard included, and
// says the Ledger needs repair. Failure prevented: the rebase's abort reverts
// the saved revision, or refuses over its new files and leaves the Ledger
// stuck; a `git add` during a conflicted rebase marks the conflict resolved.
func TestSavePlanArtifacts_WritesNothingMidRebase(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, _ := newSharedLedger(t, root, true)
	if err := os.MkdirAll(filepath.Join(ledger, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	if dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r)); dir != "" || !errors.Is(r.Err, errLedgerNotSafe) {
		t.Fatalf("want the save refused for repair, got dir=%q err=%v", dir, r.Err)
	}
	if st := runGitInDir(t, ledger, "status", "--porcelain"); st != "" {
		t.Fatalf("the save wrote or staged %q mid-rebase", st)
	}
}

// TestSavePlanArtifacts_HoldsTheLedgerFromWriteToCommit: a daemon pull must
// not land between a save's writes and its commit. Failure prevented: the
// pull autostashes the half-saved plan, which conflicts with a teammate's
// change to it or strands the new revision in `git stash list`.
func TestSavePlanArtifacts_HoldsTheLedgerFromWriteToCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, _ := newSharedLedger(t, root, true)
	prev := planPointerizeHTML
	t.Cleanup(func() { planPointerizeHTML = prev })
	var probeErr error
	planPointerizeHTML = func(dir string, uploaded ...lfs.UploadedRef) (bool, error) {
		// runs after the save's writes and before its commit: the daemon's pull
		// takes this same lock
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		probeErr = gitutil.WithRepoLock(ctx, ledger, func() error { return nil })
		return prev(dir, uploaded...)
	}

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	if dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r)); dir == "" || !r.Share.Shared {
		t.Fatalf("save: dir=%q %+v", dir, r.Share)
	}
	if !gitutil.IsRepoLockBusy(probeErr) {
		t.Fatalf("a pull could take the Ledger between the save's writes and its commit (probe: %v)", probeErr)
	}
}

// TestPlanDirDirty_LeavesTheIndexAlone: ox reads a plan dir's status after
// its commits, while another ox commit may be staging. Failure prevented: the
// status refreshes the index, taking index.lock to rewrite it, and that
// commit's `git add` fails on the lock.
func TestPlanDirDirty_LeavesTheIndexAlone(t *testing.T) {
	repo := t.TempDir()
	runGitInDir(t, repo, "init", "-q")
	file := filepath.Join(repo, "f.txt")
	if err := os.WriteFile(file, []byte("f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repo, "add", "f.txt")
	runGitInDir(t, repo, "commit", "-q", "-m", "f")
	// a stat change that only an index refresh records
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(repo, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	planDirDirty(repo, "f.txt")
	if after, err := os.ReadFile(index); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the status read rewrote the index (err %v)", err)
	}
}

// TestSavePlanArtifacts_LedgerNotYetClonedGetsNoGitDir: a save before the
// Ledger is cloned writes its files where the clone will go. Failure
// prevented: the save's retry marker creates <ledger>/.git, and the daemon
// moves the Ledger aside as a corrupt clone, the plan with it.
func TestSavePlanArtifacts_LedgerNotYetClonedGetsNoGitDir(t *testing.T) {
	root := newPlanCaptureTestRepo(t)
	pctx, err := config.LoadProjectContext(root)
	if err != nil || pctx == nil || pctx.DefaultLedgerPath() == "" {
		t.Fatalf("no ledger path for test repo: %v", err)
	}
	ledger := pctx.DefaultLedgerPath()

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	if dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r)); dir == "" || r.Share.Committed {
		t.Fatalf("want the save written but not committed, got dir=%q %+v", dir, r.Share)
	}
	if _, err := os.Stat(filepath.Join(ledger, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the save created %s (stat err %v)", filepath.Join(ledger, ".git"), err)
	}
}

// TestSavePlanArtifacts_CloneThatFinishesMidSaveGetsARetry: the daemon's first
// Ledger clone lands while a save is writing into the Ledger dir. Failure
// prevented: the save skipped its commit, pushed as if it had committed, and
// left no retry marker, so nothing ever committed the plan.
func TestSavePlanArtifacts_CloneThatFinishesMidSaveGetsARetry(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone")
	}
	root := newPlanCaptureTestRepo(t)
	pctx, err := config.LoadProjectContext(root)
	if err != nil || pctx == nil || pctx.DefaultLedgerPath() == "" {
		t.Fatalf("no ledger path for test repo: %v", err)
	}
	ledger := pctx.DefaultLedgerPath()
	remote := filepath.Join(t.TempDir(), "remote.git")
	initBareRemote(t, remote, "-b", "main")
	clone := filepath.Join(t.TempDir(), "clone")
	mustRunGit(t, filepath.Dir(clone), "clone", "-q", remote, clone)
	gitConfig(t, clone, "user.name", "Person A")
	gitConfig(t, clone, "user.email", "person@test.sageox.ai")
	gitConfig(t, clone, "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("ledger\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRunGit(t, clone, "add", "README.md")
	mustRunGit(t, clone, "commit", "-q", "-m", "init")
	mustRunGit(t, clone, "push", "-q", "-u", "origin", "main")

	prev := planUploadHTML
	t.Cleanup(func() { planUploadHTML = prev })
	planUploadHTML = func(c *lfs.Client, page []byte) (lfs.UploadedRef, bool, error) {
		// mid-save, after the checkout was checked: the clone lands
		if err := os.MkdirAll(ledger, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(clone, ".git"), filepath.Join(ledger, ".git")); err != nil {
			t.Fatal(err)
		}
		return prev(c, page)
	}

	var r planSaveReport
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	if dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r)); dir == "" || r.Share.Committed {
		t.Fatalf("want the save written but not committed, got dir=%q %+v", dir, r.Share)
	}
	if markers, err := listPlanPushPending(ledger); err != nil || len(markers) != 1 {
		t.Fatalf("the save must leave a retry marker, got %+v (err %v)", markers, err)
	}
}

// TestSavePlanArtifacts_RevisionKeepsUncommittedPriorInHistory verifies a
// revision never overwrites a prior revision that exists only in the working
// tree: it is committed first.
// Failure prevented: Sacred-tier loss — a save whose commit failed, followed by
// a re-save of the same slug, erased the only copy of the earlier page.
func TestSavePlanArtifacts_RevisionKeepsUncommittedPriorInHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, _ := newSharedLedger(t, root, true)

	// the prior revision: written by Save but never committed (as when a
	// commit failed), so it exists nowhere but the working tree.
	v1 := strings.Replace(shareTestPage, "Do it.", "FIRST-REVISION-BODY", 1)
	in1 := plan.Parse(plan.ExtractMarkdown([]byte(v1)))
	dir, _, err := plan.Save(root, in1, plan.Result{}, []byte(v1), plan.Meta{Topic: "Share Test", Slug: "share-test", Primary: plan.PrimaryHTML})
	if err != nil {
		t.Fatalf("seed prior revision: %v", err)
	}

	var r planSaveReport
	in2 := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	got := savePlanArtifacts(root, in2, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML, withReport(&r))
	if got != dir {
		t.Fatalf("revision landed in %s, want %s", got, dir)
	}
	if r.Event != plan.EventRevised || r.Revision != 2 {
		t.Errorf("event=%s revision=%d, want revised/2", r.Event, r.Revision)
	}
	rel, _ := filepath.Rel(ledger, filepath.Join(dir, "plan.md"))
	out, err := exec.Command("git", "-C", ledger, "log", "-p", "--", filepath.ToSlash(rel)).CombinedOutput()
	if err != nil {
		t.Fatalf("git log: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "FIRST-REVISION-BODY") {
		t.Error("the uncommitted prior revision is not recoverable from ledger history")
	}
}

// --- C. Command surface ---

// TestPlanSaveCmd_VisibleWithShareFlags verifies `ox plan save` shows in
// `ox plan --help` and carries --json/--slug.
// Failure prevented: AGENTS.md telling coworkers to run a command help hides.
func TestPlanSaveCmd_VisibleWithShareFlags(t *testing.T) {
	if planSaveCmd.Hidden {
		t.Error("ox plan save must be visible in `ox plan --help`")
	}
	for _, f := range []string{"json", "slug", "file", "kind"} {
		if planSaveCmd.Flags().Lookup(f) == nil {
			t.Errorf("ox plan save is missing --%s", f)
		}
	}
}

// TestWritePlanSaveReport_NotSharedIsLoudOnBothChannels verifies the JSON
// stays one parseable document and the warning still reaches stderr.
// Failure prevented: an AI coworker parsing --json never seeing shared=false,
// or the warning corrupting stdout.
func TestWritePlanSaveReport_NotSharedIsLoudOnBothChannels(t *testing.T) {
	r := planSaveReport{Dir: "/l/data/plans/x", Slug: "x", PlanID: "pln_1", URL: "https://sageox.ai/plan/pln_1",
		Event: plan.EventCreated, Revision: 1,
		Share: planShareStatus{Committed: true, Reason: "committed locally but push failed: boom", Fix: planDoctorFix}}
	for _, jsonOut := range []bool{true, false} {
		cmd := planSaveCmd
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		if err := writePlanSaveReport(cmd, r, "plan", jsonOut); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(errOut.String(), "NOT SHARED") || !strings.Contains(errOut.String(), planDoctorFix) {
			t.Errorf("json=%v: stderr missing loud warning: %q", jsonOut, errOut.String())
		}
		if jsonOut {
			var got planSaveReport
			dec := json.NewDecoder(&out)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("stdout is not one planSaveReport document: %v", err)
			}
			if dec.More() {
				t.Error("stdout carries more than one JSON document")
			}
			if got.Share.Shared || got.Share.Fix != planDoctorFix || got.URL != r.URL || got.PlanID != r.PlanID {
				t.Errorf("json = %+v", got)
			}
		} else if !strings.Contains(out.String(), "pln_1") {
			t.Errorf("human output missing link: %q", out.String())
		}
	}
	planSaveCmd.SetOut(nil)
	planSaveCmd.SetErr(nil)
}

// TestLifecycleVerb_CommitsAndPushes verifies `ox plan approve` (and every
// lifecycle verb, which share runPlanLifecycleVerbOnDir) commits + pushes the
// event like the browser /approve path, and reports the verdict in --json.
// Failure prevented: a CLI approval living only in one laptop's working tree.
func TestLifecycleVerb_CommitsAndPushes(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone + push")
	}
	root := newPlanCaptureTestRepo(t)
	ledger, remote := newSharedLedger(t, root, true)
	in := plan.Parse(plan.ExtractMarkdown([]byte(shareTestPage)))
	dir := savePlanArtifacts(root, in, plan.Result{}, []byte(shareTestPage), plan.PrimaryHTML)
	if dir == "" {
		t.Fatal("save failed")
	}

	cmd := planApproveCmd
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Flags().Set("json", "false"); cmd.SetOut(nil); cmd.SetErr(nil) })
	if err := runPlanLifecycleVerbOnDir(cmd, root, dir, "share-test", plan.EventApproved, lifecycleVerbFlags{}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	var res planLifecycleResult
	dec := json.NewDecoder(&out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !res.Changed || res.Share == nil || !res.Share.Shared {
		t.Fatalf("approve result = %+v share=%+v, want changed + shared", res, res.Share)
	}
	rel, _ := filepath.Rel(ledger, filepath.Join(dir, "events.jsonl"))
	show, err := exec.Command("git", "-C", remote, "show", "main:"+filepath.ToSlash(rel)).CombinedOutput()
	if err != nil || !strings.Contains(string(show), `"approved"`) {
		t.Errorf("approved event not on the remote: %v\n%s", err, show)
	}
}

// TestPlanShareHelpers_NeverGuess verifies the share helpers report "unknown"
// rather than inventing a link, id, or revision. Failure prevented: a printed
// share link pointing at a plan that does not exist.
func TestPlanShareHelpers_NeverGuess(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "no-such-plan")
	if got := planShareURL("", ""); got != "" {
		t.Errorf("planShareURL with no id = %q, want empty", got)
	}
	if got := planIDForDir(missing); got != "" {
		t.Errorf("planIDForDir(missing) = %q, want empty", got)
	}
	if got := planRevisionCount(missing); got != 0 {
		t.Errorf("planRevisionCount(missing) = %d, want 0", got)
	}
}

// TestSharePlanDir_NoLedgerIsNotShared verifies a repo with no ledger reports
// NOT SHARED with the fix. Failure prevented: a save in an unconfigured repo
// claiming teammates can see it.
func TestSharePlanDir_NoLedgerIsNotShared(t *testing.T) {
	prev := daemonRunningFn
	daemonRunningFn = func() bool { return true }
	t.Cleanup(func() { daemonRunningFn = prev })

	st := sharePlanDir("", filepath.Join(t.TempDir(), "plan"), time.Now(), nil)
	if st.Shared || st.Committed || st.Fix != planDoctorFix || !strings.Contains(st.Reason, "no ledger") {
		t.Errorf("verdict = %+v, want not shared / no ledger / doctor fix", st)
	}
}
