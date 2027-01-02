package daemon

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sageox/ox/internal/addons"
	"github.com/sageox/ox/internal/gitserver"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/perf"
	"github.com/sageox/ox/internal/secretguard"
)

// TeamPublishCommitPrefix is the subject `ox skills publish` gives the commit
// that records a published skill in a Team Context. It is how both push legs —
// the CLI's own push right after the commit, and this daemon's retry — recognize
// a commit ox may publish.
const TeamPublishCommitPrefix = "add team skill: "

// TeamObservationCommitPrefix and TeamObservationDir identify the commits and
// paths written by the Team Context observation recorder.
const (
	TeamObservationCommitPrefix = "observation: "
	TeamObservationDir          = gitutil.TeamObservationDir
)

type teamPublishScope int

const (
	foreignCommit teamPublishScope = iota
	skillCommit
	addonCommit
	observationCommit
	// gitignoreCommit is ox's own commit of the checkout's ignore file. It may go
	// out with a publish but is no reason to push.
	gitignoreCommit
)

func teamPublishScopeForSubject(subject string) teamPublishScope {
	switch {
	case strings.HasPrefix(subject, TeamPublishCommitPrefix):
		return skillCommit
	case strings.HasPrefix(subject, TeamObservationCommitPrefix):
		return observationCommit
	case strings.HasPrefix(subject, addons.CommitSubjectPrefix+"install "),
		strings.HasPrefix(subject, addons.CommitSubjectPrefix+"update "),
		strings.HasPrefix(subject, addons.CommitSubjectPrefix+"remove "):
		return addonCommit
	case subject == gitserver.CheckoutGitignoreCommitSubject:
		return gitignoreCommit
	default:
		return foreignCommit
	}
}

func (s teamPublishScope) allowsPath(path string) bool {
	switch s {
	case skillCommit:
		return strings.HasPrefix(path, "agents/skills/")
	case addonCommit:
		return addons.IsTeamWritePath(path)
	case observationCommit:
		return strings.HasPrefix(path, TeamObservationDir+"/") && strings.HasSuffix(path, ".jsonl")
	case gitignoreCommit:
		return path == gitserver.CheckoutGitignorePath
	default:
		return false
	}
}

// TeamPublishLogArgs lists the unpushed commits' subjects, one NUL-terminated
// record per commit. A newline-separated %s cannot tell a commit whose message
// is empty from a blank separator, and such a commit must block a push like any
// other commit that is not a publish.
var TeamPublishLogArgs = []string{"log", "--format=%s%x00", "@{upstream}..HEAD"}

// ShouldPushTeamPublishes decides whether ox may push a Team Context's unpushed
// commits, given `git log` output in TeamPublishLogArgs' format.
//
// `git push` moves the whole branch, so ox pushes only when EVERY unpushed
// commit is a publish commit. Anything else ahead of the remote is not ox's to
// publish: a coworker's own commit in their checkout, which they may be holding
// back on purpose. The same restriction daemon-git.md requires of every daemon
// push.
//
// The commit that adds or updates .sageox/.gitignore may go along: ox made
// it, and blocking on it stopped every publish from that checkout for good. On its
// own it does not start a push, and ValidateTeamPublishPush refuses it when it
// does more than add ox's rules (ox#1286).
//
// Returns (blockingSubject, false) when another commit is ahead, so the caller
// can name it; ("", false) when no publish is unpushed or the output carries no
// records at all.
func ShouldPushTeamPublishes(logOutput string) (blockingSubject string, ok bool) {
	records := strings.Split(logOutput, "\x00")
	// Whatever follows the last NUL is git's line terminator, not a commit.
	records = records[:len(records)-1]
	if len(records) == 0 {
		return "", false
	}
	sawPublish := false
	for _, record := range records {
		subject := strings.TrimSpace(record) // drops the newline git writes between records
		if scope := teamPublishScopeForSubject(subject); scope != foreignCommit {
			sawPublish = sawPublish || scope != gitignoreCommit
			continue
		}
		if subject == "" {
			return "(a commit with an empty message)", false
		}
		return subject, false
	}
	return "", sawPublish
}

// ErrForeignCommitAhead means a commit outside the team publish scope is ahead of
// the remote, so a publish push must not run.
var ErrForeignCommitAhead = errors.New("a commit outside the Team Context publish scope is ahead of the remote")

// ValidateTeamPublishPush is the PushOpts.ValidatePush for both publish push
// legs. It repeats ShouldPushTeamPublishes under the repository lock that
// PushWithRetry holds through the push, so a commit made after the caller's own
// check, or during a retry's rebase, can never ride a publish out.
func ValidateTeamPublishPush(ctx context.Context, repoPath string) (alreadyPublished bool, err error) {
	// Read Git's local plumbing output directly. RunGit sanitizes human-facing
	// output, which can remove or rewrite records that must be checked here.
	out, err := exec.CommandContext(ctx, "git", "-C", repoPath, "log", "-z",
		"--format=%H%x00%P%x00%s%x00%B", "@{upstream}..HEAD").Output()
	if err != nil {
		return false, fmt.Errorf("list unpushed commits: %w", err)
	}
	if len(out) == 0 {
		return true, nil // a concurrent sync already pushed it
	}
	records := strings.Split(string(out), "\x00")
	if len(records)%4 != 1 || records[len(records)-1] != "" {
		return false, fmt.Errorf("%w: could not read the unpushed history", ErrForeignCommitAhead)
	}
	sawPublish := false
	for i := 0; i < len(records)-1; i += 4 {
		hash, parents, subject := records[i], records[i+1], strings.TrimSpace(records[i+2])
		scope := teamPublishScopeForSubject(subject)
		// These writers never create merge commits. A merge can carry changes
		// hidden from a per-commit path listing, so it must stay local.
		if scope == foreignCommit || len(strings.Fields(parents)) != 1 {
			return false, fmt.Errorf("%w: commit %s", ErrForeignCommitAhead, hash)
		}
		if scope == observationCommit {
			if err := secretguard.ValidateContent("observation-commit.txt", []byte(records[i+3])); err != nil {
				return false, fmt.Errorf("observation commit message refused: %w", err)
			}
		}
		if scope == gitignoreCommit {
			if err := validateGitignoreCommit(ctx, repoPath, hash); err != nil {
				return false, err
			}
		}
		sawPublish = sawPublish || scope != gitignoreCommit
		// Validate each commit against its own scope. --no-renames exposes
		// both source and destination.
		paths, err := exec.CommandContext(ctx, "git", "-C", repoPath, "diff-tree", "--name-only", "-r", "-z", "--no-renames",
			"--ignore-submodules=none", hash, "--").Output()
		if err != nil {
			return false, fmt.Errorf("list paths of unpushed commit %s: %w", hash, err)
		}
		changed := strings.Split(string(paths), "\x00")
		if len(changed) < 3 || changed[0] != hash || changed[len(changed)-1] != "" {
			return false, fmt.Errorf("%w: no verifiable paths for commit %s", ErrForeignCommitAhead, hash)
		}
		for _, path := range changed[1 : len(changed)-1] {
			if !scope.allowsPath(path) {
				return false, fmt.Errorf("%w: commit %s changes a path outside its publish scope", ErrForeignCommitAhead, hash)
			}
		}
	}
	// A retry's rebase drops a publish the remote already has. What is left does
	// not go out on its own.
	return !sawPublish, nil
}

// validateGitignoreCommit refuses a gitignore commit unless the file holds only
// what ox writes, so a publish cannot carry out a change to rules the team wrote.
func validateGitignoreCommit(ctx context.Context, repoPath, hash string) error {
	read := func(rev string) (string, error) {
		// ls-tree first: git show fails the same way for a missing file and a broken repository.
		entry, err := exec.CommandContext(ctx, "git", "-C", repoPath, "ls-tree", rev, "--", gitserver.CheckoutGitignorePath).Output()
		if err != nil || len(entry) == 0 {
			return "", err
		}
		if !strings.HasPrefix(string(entry), "100") { // a symlink's content is only its target
			return "", fmt.Errorf("%w: %s is not a regular file", ErrForeignCommitAhead, gitserver.CheckoutGitignorePath)
		}
		content, err := exec.CommandContext(ctx, "git", "-C", repoPath, "show", rev+":"+gitserver.CheckoutGitignorePath).Output()
		return string(content), err
	}
	before, err := read(hash + "^")
	if err != nil {
		return fmt.Errorf("read the checkout gitignore before commit %s: %w", hash, err)
	}
	after, err := read(hash)
	if err != nil {
		return fmt.Errorf("read the checkout gitignore in commit %s: %w", hash, err)
	}
	if !gitserver.OnlyAddsCheckoutRules(before, after) {
		return fmt.Errorf("%w: commit %s changes the team's own rules in %s", ErrForeignCommitAhead, hash, gitserver.CheckoutGitignorePath)
	}
	return nil
}

// pushTeamPublishCommits is the daemon's retry for Team Context writes: it pushes a
// publish commit the CLI could not push itself (offline, an expired credential,
// a remote that moved underneath it). Without it the commit sat one ahead
// forever while publish told the human distribution was automatic (ox#1477).
//
// Runs after every team pull that left the clone usable — a completed pull, or
// the remote-unchanged skip, which is how a clone that is only AHEAD of its
// remote reads.
func (s *SyncScheduler) pushTeamPublishCommits(ctx context.Context, teamPath string) {
	ctx, span := perf.Start(ctx, "daemon:push_team_publishes")
	defer span.End()

	if until, wedged := gitutil.PushWedgedUntil(teamPath); wedged {
		s.logger.Debug("skipping team publish push: push wedged", "path", teamPath, "until", until)
		return
	}
	out, err := s.git.RunGit(ctx, teamPath, TeamPublishLogArgs...)
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}
	if blocker, ok := ShouldPushTeamPublishes(out); !ok {
		if blocker != "" {
			s.logger.Debug("skipping team publish push: another commit is unpushed",
				"path", teamPath, "blocking_subject", blocker)
		}
		return
	}

	ep := s.workspaceRegistry.GetEndpoint()
	if err := gitutil.PushWithRetry(ctx, teamPath, gitutil.PushOpts{
		// Matches this daemon's pull of the same clone (pullTeamContext): its
		// look-alike discussion dirs pair as false renames.
		ImmutablePaths:        true,
		Logger:                s.logger,
		SuspendWhenWedged:     true,
		ValidatePush:          ValidateTeamPublishPush,
		PreserveCommitHistory: true,
		PrePush: func(repoPath string) error {
			if ep != "" {
				return gitserver.RefreshRemoteCredentials(repoPath, ep)
			}
			return nil
		},
	}); err != nil {
		if errors.Is(err, gitutil.ErrPushWedged) {
			s.logger.Debug("team publish push skipped: push wedged", "path", teamPath, "error", err)
			return
		}
		s.logger.Warn("team publish push failed (will retry next sync)", "path", teamPath, "error", err)
		return
	}
	s.logger.Info("pushed team publish commits", "path", teamPath,
		"commits", len(strings.Split(strings.TrimSpace(out), "\n")))
}
