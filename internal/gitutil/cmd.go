package gitutil

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// Bound how long a helper can keep a Git subprocess's output pipes open.
const gitWaitDelay = 2 * time.Second

// NewNetworkCmd builds an *exec.Cmd for a git operation that talks to a remote
// (clone, fetch, ls-remote, push). It is the single chokepoint that guarantees
// every network git invocation runs non-interactively.
//
// GIT_TERMINAL_PROMPT=0: ox resolves credentials via the ox-managed credential
// helper, never an interactive prompt. Without this, a credential gap makes git
// prompt for a username on a TTY that the daemon (and doctor fallbacks) don't
// have — the prompt EOFs into a confusing "could not read Username ...
// Input/output error" instead of a clear auth failure.
//
// Use this for every direct exec.Command("git", ...) network call so the env
// hardening can't be forgotten in one path while present in another — the exact
// drift that let the team-context clone prompt non-interactively while the
// ledger clone did not. RunGit applies the same env for calls that route
// through it; this covers the call sites that build their own *exec.Cmd
// (because they need to set Env, capture output differently, etc.).
//
// The caller still sets Dir and appends any credential/protocol/timeout flags.
//
// LC_ALL=C / LANG=C: matches RunGit's env — several callers substring-match
// git's output to classify failures (non-fast-forward, LFS, auth), which
// breaks silently on a host whose locale renders git's messages translated.
// See RunGit's comment in run.go for the full rationale.
//
// commit.gpgsign=false / tag.gpgsign=false: also matches RunGit (run.go).
// Most network commands never commit, so this reads like a no-op — but
// `git pull --rebase` does (internal/daemon/sync_managed.go), and a signing
// prompt on the daemon's TTY-less environment kills that commit. The rebase
// then sits halted with a CLEAN, conflict-free index: byte-identical to the
// upstream-equivalent-commit halt that ResolveRebaseAcceptTheirs skips.
// Skipping it would silently discard content that was resolved but never
// recorded. Applied here rather than at the one committing call site so a
// future network command that commits inherits the hardening by default.
//
// filter.lfs.*: ox never depends on the git-lfs binary and never commits
// filter=lfs .gitattributes (.claude/rules/lfs-no-git-lfs-binary.md) — but a
// team-context repo's own .gitattributes can mark server-side attachments
// filter=lfs (ADR-085), and if the *user* happens to have git-lfs installed
// globally, its smudge/clean filters still fire on ox's clones regardless of
// what ox itself writes. A committed nested LFS pointer (a pointer whose
// smudged content is itself another pointer) then makes the worktree unable
// to ever equal HEAD: checkout smudges one layer, `git status` sees it as
// modified, next pull's autostash re-triggers the same smudge, forever
// (ox-baz5.4). Overriding filter.lfs.{smudge,clean,process,required} makes
// every ox-managed clone dehydrated regardless of the host's global git-lfs
// config — the same override restoreRawLFSPointers already uses to repair
// one clone (cmd/ox/doctor_team.go), applied here so it never needs repairing.
func NewNetworkCmd(ctx context.Context, args ...string) *exec.Cmd {
	gitArgs := append([]string{
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false",
		"-c", "filter.lfs.smudge=cat", "-c", "filter.lfs.clean=cat",
		"-c", "filter.lfs.process=", "-c", "filter.lfs.required=false",
	}, args...)
	cmd := commandContext(ctx, "git", gitArgs...)
	// A pull --rebase rewrites local commits, so their committer needs the
	// same identity filter as RunGit.
	cmd.Env = append(oxIdentityEnv(ctx, networkCmdRepo(args), os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C")
	return cmd
}

type gitWaitDelayCtxKey struct{}

// WithGitWaitDelay returns a context that overrides the default WaitDelay
// applied to git commands started by this package. Intended for tests that
// exercise WaitDelay expiry without waiting the full production duration.
func WithGitWaitDelay(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, gitWaitDelayCtxKey{}, d)
}

// commandContext is exec.CommandContext with process-group kill on
// cancellation (see setProcessGroupKill). Every git exec in this package goes
// through it so a timeout can never orphan a child git process.
//
// It also turns off git's automatic maintenance for the command (see
// NoAutoMaintenance), so NewNetworkCmd, RunGit and every other helper here
// share one setting instead of each remembering it.
func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	if name == "git" {
		args = append([]string{"-c", NoAutoMaintenance}, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	setProcessGroupKill(cmd)
	waitDelay := gitWaitDelay
	if ctx != nil {
		if d, ok := ctx.Value(gitWaitDelayCtxKey{}).(time.Duration); ok && d > 0 {
			waitDelay = d
		}
	}
	cmd.WaitDelay = waitDelay
	return cmd
}
