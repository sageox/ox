package main

import (
	"context"

	"github.com/sageox/ox/internal/doctor"
)

// This file registers all doctor checks with their metadata.
// Checks are organized by category and include slugs for programmatic reference.
//
// FixLevel categories:
// - check-only: No automated fix (user must take manual action)
// - auto: Fix applied automatically without --fix flag
// - suggested: Fix applied with --fix flag
// - confirm: Fix requires explicit user confirmation

func init() {
	// ============================================================
	// Authentication checks (FIRST - most critical)
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAuthStatus,
		Name:        "Logged in",
		Category:    "Authentication",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies user is authenticated with SageOx",
		Run:         func(fix bool) checkResult { return checkAuthentication() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAuthPermissions,
		Name:        "Auth file permissions",
		Category:    "Authentication",
		FixLevel:    FixLevelAuto,
		Description: "Ensures auth token file has secure permissions (0600)",
		Run:         checkAuthFilePermissions,
	})

	// ============================================================
	// Project Health checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSageoxDir,
		Name:        ".sageox directory",
		Category:    "Project Structure",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks if .sageox directory exists",
		Run:         func(fix bool) checkResult { return checkSageoxDirectory() },
	})

	// MUST run before CheckSlugConfigJSON: when 'ox init' was committed on a
	// feature branch and the user reset back to a branch where the init commit
	// was never merged, .sageox/config.json was removed by git but the
	// gitignored .sageox/config.local.toml (which encodes the repo_id in its
	// ledger path) survives. This check recovers the canonical repo_id from
	// that surviving state so the subsequent config.json bootstrap doesn't
	// mint a fresh, mismatched ID.
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugInitReverted,
		Name:        "Init artifacts",
		Category:    "Project Structure",
		FixLevel:    FixLevelAuto,
		Description: "Detects when 'ox init' was reverted from git but local state can recover repo_id",
		Run:         checkInitReverted,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugConfigJSON,
		Name:        "config.json",
		Category:    "Project Structure",
		FixLevel:    FixLevelAuto,
		Description: "Validates .sageox/config.json exists and is valid",
		Run:         checkConfigFile,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSageoxGitignore,
		Name:        ".sageox/.gitignore",
		Category:    "Project Structure",
		FixLevel:    FixLevelAuto,
		Description: "Ensures .sageox/.gitignore has required entries",
		Run:         checkSageoxGitignore,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugReadme,
		Name:        ".sageox/README.md",
		Category:    "Project Structure",
		FixLevel:    FixLevelSuggested,
		Description: "Checks if .sageox/README.md exists and is up to date",
		Run:         checkReadmeFile,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugRepoMarker,
		Name:        ".repo_* marker",
		Category:    "Project Structure",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks for repo initialization marker file",
		Run:         func(fix bool) checkResult { return checkRepoMarker() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugMarkerTeamURLs,
		Name:        "Marker team URLs",
		Category:    "Project Structure",
		FixLevel:    FixLevelSuggested,
		Description: "Removes team_urls (names of every team the user belongs to) from committed .repo_* markers",
		Run:         checkMarkerTeamURLs,
	})

	// ============================================================
	// Git Status checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSageoxFilesTracked,
		Name:        ".sageox/ files staged",
		Category:    "Git Status",
		FixLevel:    FixLevelSuggested,
		Description: "Checks that SageOx configuration files are tracked",
		Run:         checkSageoxFilesTracked,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitignore,
		Name:        ".gitignore",
		Category:    "Git Status",
		FixLevel:    FixLevelAuto,
		Description: "Ensures .gitignore has SageOx entries",
		Run:         checkGitignore,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugRootKBGitignore,
		Name:        rootKBGitignoreCheckName,
		Category:    "Git Status",
		FixLevel:    FixLevelSuggested,
		Description: "Removes the legacy .sageox/kb/ entry from the project's root .gitignore (GH #732)",
		Run:         checkRootKBGitignoreLine,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitattributes,
		Name:        ".gitattributes",
		Category:    "Git Status",
		FixLevel:    FixLevelAuto,
		Description: "Ensures .gitattributes has SageOx linguist entries",
		Run:         checkGitattributes,
	})

	// ============================================================
	// Git Repository Health checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitConfig,
		Name:        "Git config",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Warns when git has no user.name and user.email to commit with",
		Run:         checkGitConfig,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitRemotes,
		Name:        "Git remotes",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Validates configured git remotes",
		Run:         func(fix bool) checkResult { return checkGitRemotes() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitRepoState,
		Name:        "SageOx config",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks for uncommitted SageOx config changes in .sageox/",
		Run:         func(fix bool) checkResult { return checkGitRepoState() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugMergeConflicts,
		Name:        "Merge conflicts",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks for unresolved merge conflicts",
		Run:         func(fix bool) checkResult { return checkMergeConflicts() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSourceRepoBare,
		Name:        "Source repo work tree",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelAuto,
		Description: "Repairs a managed checkout whose core.bare was flipped to true (issue #819)",
		Run:         checkSourceRepoBareFlipped,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitConnectivity,
		Name:        "Git connectivity",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies network connectivity to git remotes",
		Run:         func(fix bool) checkResult { return checkGitConnectivity() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitAuth,
		Name:        "Git auth",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies git authentication is configured",
		Run:         func(fix bool) checkResult { return checkGitAuth() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitHooks,
		Name:        "Git hooks",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Reports active git hooks",
		Run:         func(fix bool) checkResult { return checkGitHooks() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugStashedChanges,
		Name:        "Git stash",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Reports stashed changes",
		Run:         func(fix bool) checkResult { return checkStashedChanges() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitFsck,
		Name:        "Git integrity",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Validates git object database integrity using git fsck",
		Run:         func(fix bool) checkResult { return checkGitFsck() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitLock,
		Name:        "Git locks",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelSuggested,
		Description: "Checks for stale git lock files from crashed processes",
		Run:         func(fix bool) checkResult { return checkGitLockFiles() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugRepoCompleteness,
		Name:        "Repo completeness",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Detects shallow and partial clones; ox subsystems that walk history (divergence, ancestry, codedb blob reads) need full history to be accurate",
		Run:         checkRepoCompleteness,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitAlternates,
		Name:        "Git alternates",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Detects .git/objects/info/alternates configuration. Native git handles alternates, but codedb's go-git-based indexer does not — see ox-5b5p.",
		Run:         checkGitAlternates,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitRepoPaths,
		Name:        "Git repo paths",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelSuggested,
		Description: "Validates configured git repo paths exist and are valid",
		Run:         checkGitRepoPaths,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerPathMismatch,
		Name:        "Ledger path config",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelConfirm,
		Description: "Detects when config.local.toml ledger path differs from computed default",
		Run:         checkLedgerPathMismatch,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugTeamSymlink,
		Name:        "Team symlinks",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelSuggested,
		Description: "Validates team context symlinks are valid",
		Run:         func(fix bool) checkResult { return checkTeamContextSymlinks() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugProjectSymlinks,
		Name:        "Project symlinks",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelAuto,
		Description: "Ensures .sageox/ledger and .sageox/teams/primary symlinks exist for short path display",
		Run:         checkProjectSymlinks,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLegacyStructure,
		Name:        "Legacy structure",
		Category:    "Git Repository Health",
		FixLevel:    FixLevelConfirm,
		Description: "Detects legacy directory structure that should be migrated",
		Run:         func(fix bool) checkResult { return checkLedgerStructureMigration() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGitignoreMissing,
		Name:        "Checkout .gitignore",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Checks .sageox/.gitignore in ledger/team context checkouts to prevent committing checkout.json",
		Run: func(fix bool) checkResult {
			// This runs both ledger and team context checks
			// The individual checks are run in checkLedgerGitHealth
			ledgerCheck := checkLedgerCheckoutGitignore(fix)
			if !ledgerCheck.passed && !ledgerCheck.skipped {
				return ledgerCheck
			}
			teamCheck := checkTeamContextCheckoutGitignore(fix)
			if !teamCheck.passed && !teamCheck.skipped {
				return teamCheck
			}
			// both passed or skipped
			if ledgerCheck.skipped && teamCheck.skipped {
				return SkippedCheck("Checkout .gitignore", "no checkouts found", "")
			}
			return PassedCheck("Checkout .gitignore", "checkout.json properly ignored")
		},
	})

	// ============================================================
	// Integration checks (hooks)
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugHookCommands,
		Name:        "Hook commands",
		Category:    "Integration",
		FixLevel:    FixLevelCheckOnly,
		Description: "Validates ox commands in hook configurations",
		Run:         func(fix bool) checkResult { return checkHookCommands() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSharedHookValues,
		Name:        "Shared hook values",
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Validates ox hook commands in .claude/settings.json match current expected values",
		Run: func(fix bool) checkResult {
			return checkSharedHookValues(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugClaudeStatusLine,
		Name:        "Claude status line",
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Ensures .claude/settings.json runs the ox status line, leaving a custom statusLine in place",
		Run: func(fix bool) checkResult {
			return checkClaudeStatusLine(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAgyHooks,
		Name:        antigravityHooksCheckName,
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Installs ox's Antigravity CLI hooks (.agents/hooks.json) in a SageOx project when Antigravity is installed",
		Run: func(fix bool) checkResult {
			return checkAntigravityHooks(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAgyStatusLine,
		Name:        antigravityStatusLineCheckName,
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Ensures the Antigravity CLI's user-wide settings.json runs the ox status line, leaving a custom statusLine in place",
		Run: func(fix bool) checkResult {
			return checkAntigravityStatusLine(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugConductorStatusLine,
		Name:        conductorRunScriptCheck,
		Category:    "Integration",
		FixLevel:    FixLevelSuggested,
		Description: "Adds an \"ox\" run script to .conductor/settings.local.toml so ox's status line shows in Conductor's Run pane",
		Run: func(fix bool) checkResult {
			return checkConductorRunScript(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugStaleLocalHooks,
		Name:        "Stale local hooks",
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Detects ox hooks in settings.local.json that should be in settings.json",
		Run: func(fix bool) checkResult {
			return checkStaleLocalHooks(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugClaudeHooksFmt,
		Name:        "Claude hooks format",
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Repairs legacy string-format hook values in .claude/settings.json that Claude Code rejects",
		Run:         checkClaudeHooksFormat,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionStartHookBug,
		Name:        "SessionStart hook reliability",
		Category:    "Integration",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks for Claude Code bug #10373 workaround (SessionStart hooks don't work for new sessions)",
		Run:         func(fix bool) checkResult { return checkSessionStartHookBug() },
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAdapterPrimeBlocks,
		Name:        "Adapter prime blocks",
		Category:    "Integration",
		FixLevel:    FixLevelSuggested,
		Description: "Detects adapter-specific prime blocks in AGENTS.md/CONVENTIONS.md that can mis-route Claude Code through the wrong adapter (#527); --fix removes them while preserving universal markers",
		Run:         checkAdapterPrimeBlocks,
	})

	// ============================================================
	// SageOx Configuration checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugEndpointConsistency,
		Name:        "Endpoint consistency",
		Category:    "SageOx Configuration",
		FixLevel:    FixLevelConfirm,
		Description: "Verifies project endpoint matches local team context and ledger paths",
		Run:         checkEndpointConsistency,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugEndpointNormalization,
		Name:        "Endpoint normalization",
		Category:    "SageOx Configuration",
		FixLevel:    FixLevelSuggested,
		Description: "Detects subdomain-prefixed endpoints (api., www., app., git.) in config, auth, and marker files",
		Run:         checkEndpointNormalization,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugDuplicateRepoMarkers,
		Name:        "Duplicate repo registrations",
		Category:    "SageOx Configuration",
		FixLevel:    FixLevelConfirm,
		Description: "Detects multiple repo registrations from the same endpoint",
		Run:         checkDuplicateRepoMarkers,
	})

	// ============================================================
	// Attribution checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugScoreThresholdRange,
		Name:        "Score threshold range",
		Category:    "SageOx Configuration",
		FixLevel:    FixLevelCheckOnly,
		Description: "Validates attribution.score_threshold is in [0.0, 1.0]",
		Run:         func(_ bool) checkResult { return checkScoreThresholdRange() },
	})

	// ============================================================
	// Config hygiene checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugTimezoneScrub,
		Name:        "Timezone cleanup",
		Category:    "SageOx Configuration",
		FixLevel:    FixLevelAuto,
		Description: "Removes dead timezone keys left behind by older ox versions from .sageox/config.json and team config.toml",
		Run:         checkTimezoneScrub,
	})

	// ============================================================
	// Team Context checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugTeamRegistration,
		Name:        "Team registration",
		Category:    "Team Context",
		FixLevel:    FixLevelConfirm,
		Description: "Verifies repo is registered with SageOx",
		Run: func(fix bool) checkResult {
			return checkTeamRegistration(fix)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLegacyTeamCtx,
		Name:        "Legacy team contexts",
		Category:    "Team Context",
		FixLevel:    FixLevelConfirm,
		Description: "Detects legacy team context directories",
		Run: func(fix bool) checkResult {
			gitRoot := findGitRoot()
			if gitRoot == "" {
				return SkippedCheck("Legacy team contexts", "not in git repo", "")
			}
			return checkLegacyTeamContexts(gitRoot)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugOrphanedTeamDirs,
		Name:        "Orphaned team dirs",
		Category:    "Team Context",
		FixLevel:    FixLevelConfirm,
		Description: "Detects team directories with no valid workspace references",
		Run: func(fix bool) checkResult {
			opts := doctorOptions{fix: fix}
			return checkOrphanedTeamDirs(opts)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugGCBlockedUntracked,
		Name:        "GC blocked by untracked files",
		Category:    "Team Context",
		FixLevel:    FixLevelSuggested,
		Description: "Detects team contexts where untracked or modified files block blue-green GC reclone",
		Run:         checkGCBlockedByUntracked,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugTeamSparseCheckout,
		Name:        "Team sparse checkout",
		Category:    "Team Context",
		FixLevel:    FixLevelAuto,
		Description: "Ensures team context sparse-checkout includes root-level file patterns (/* and !/*/)",
		Run:         checkTeamSparseCheckout,
	})

	// ============================================================
	// Daemon checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugDaemonRunning,
		Name:        "Daemon running",
		Category:    "Daemon",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks if the background daemon is running",
		Run: func(fix bool) checkResult {
			// daemon checks are handled specially in checkDaemonHealth()
			return SkippedCheck("Daemon running", "see daemon health checks", "")
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugDaemonSocket,
		Name:        "Daemon socket",
		Category:    "Daemon",
		FixLevel:    FixLevelCheckOnly,
		Description: "Checks if the daemon socket is accessible",
		Run: func(fix bool) checkResult {
			// daemon checks are handled specially in checkDaemonHealth()
			return SkippedCheck("Daemon socket", "see daemon health checks", "")
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugDaemonDedup,
		Name:        "Daemon deduplication",
		Category:    "Daemon",
		FixLevel:    FixLevelConfirm,
		Description: "Detects and stops duplicate daemon processes for the same repo",
		Run:         checkDaemonDeduplication,
	})

	// ============================================================
	// Ledger Infrastructure checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerSparseCheckout,
		Name:        "Ledger sparse checkout",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelAuto,
		Description: "Ensures ledger sparse-checkout cone includes .sageox",
		Run:         checkLedgerSparseCheckout,
	})

	// Credential hygiene (ox-zyg7, ox-yeae): read-only audit + fix for
	// historical credential exposure inside the local ledger. Findings
	// never include matched bytes and are never uploaded off-machine.
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerSecrets,
		Name:        "Ledger credential scan",
		Category:    "Credential Hygiene",
		FixLevel:    FixLevelCheckOnly,
		Description: "Scans local ledger files (*.jsonl, *.json, *.md, *.txt, *.vtt) for credential patterns; read-only and local-only.",
		Run:         checkLedgerSecrets,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerEmbeddedCreds,
		Name:        "Ledger embedded credentials",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelSuggested,
		Description: "Detects oauth2:TOKEN@ embedded in the ledger's origin URL; --fix strips the PAT and installs the ox credential helper.",
		Run:         checkLedgerEmbeddedCreds,
	})

	// ox-y3ok: surface sessions that the pre-push secret gate
	// auto-quarantined because it couldn't auto-redact them. Read-only;
	// recovery is user-driven (interactive `ox session redact` or
	// manual scrub + restore from .sageox/cache/quarantine/).
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugLedgerRedactionDebt,
		Name:        "Ledger redaction debt",
		Category:    "Credential Hygiene",
		FixLevel:    FixLevelCheckOnly,
		Description: "Surfaces sessions quarantined by the pre-push secret gate (preserved under .sageox/cache/quarantine/, dropped from pushes until redacted).",
		Run:         checkLedgerRedactionDebt,
	})

	// ox-9y4k: scan installed adapter hook content for known-suspicious
	// shapes that have no legitimate use in a commit/prompt hook.
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugHookContentIntegrity,
		Name:        "Hook content integrity",
		Category:    "Credential Hygiene",
		FixLevel:    FixLevelCheckOnly,
		Description: "Flags installed hook files containing patterns inconsistent with normal ox hook templates (curl|sh, eval $(…), base64 -d|sh).",
		Run:         checkHookContentIntegrity,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugCodeDBConsistency,
		Name:        "CodeDB consistency",
		Category:    "Code Search",
		FixLevel:    FixLevelCheckOnly,
		Description: "Detects codedb index missing after successful build",
		Run:         checkCodeDBConsistency,
	})

	// ============================================================
	// Session checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionAutoStage,
		Name:        "session files staged",
		Category:    "Sessions",
		FixLevel:    FixLevelAuto,
		Description: "Auto-stages session files (.jsonl, .html, summary.md) in ledger",
		Run: func(fix bool) checkResult {
			// This check runs automatically (FixLevelAuto) - always performs the fix
			gitRoot := findGitRoot()
			check := doctor.NewSessionAutoStageCheck(gitRoot)
			result := check.Run(context.Background(), fix)
			return convertDoctorResult(result)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionPush,
		Name:        "session push",
		Category:    "Sessions",
		FixLevel:    FixLevelSuggested,
		Description: "Pushes committed session data to remote when local is ahead",
		Run: func(fix bool) checkResult {
			gitRoot := findGitRoot()
			check := doctor.NewSessionPushCheck(gitRoot, fix)
			result := check.Run(context.Background(), fix)
			return convertDoctorResult(result)
		},
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSessionManifest,
		Name:        "session manifest integrity",
		Category:    "Sessions",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies every file recorded in each session's meta.json Files manifest exists on disk (LFS pointer for Storage=lfs, real blob for Storage=git)",
		Run: func(fix bool) checkResult {
			gitRoot := findGitRoot()
			check := doctor.NewSessionManifestCheck(gitRoot)
			result := check.Run(context.Background(), fix)
			return convertDoctorResult(result)
		},
	})

	// ============================================================
	// Agent Worker checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugAgentWorkerBinary,
		Name:        "agent worker binary",
		Category:    "Agent Worker",
		FixLevel:    FixLevelCheckOnly,
		Description: "Verifies configured agent CLI binary is available in PATH",
		Run:         func(_ bool) checkResult { return checkAgentWorkerBinary() },
	})

	// ============================================================
	// Knowledge Bubble checks
	// ============================================================

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBOrphans,
		Name:        "kb orphan dirs",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelAuto,
		Description: "Detects local kb directories from this project's kb scopes that the kb API no longer lists; auto-fix triages them via the daemon's kb GC pass",
		Run:         checkKBOrphans,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBFailedProvision,
		Name:        "kb provisioning",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelCheckOnly,
		Description: "Surfaces bubbles whose server-side provisioning failed (lifecycle_state=provision-failed); requires server-side recovery",
		Run:         checkKBFailedProvision,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBStaleSync,
		Name:        "kb sync freshness",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelAuto,
		Description: "Flags subscribed bubbles whose meta.json last_sync is older than 1h; auto-fix kicks an immediate daemon sync",
		Run:         checkKBStaleSync,
	})

	// repo-health parity with ledger/team-context git doctoring — see
	// doctor_kb_repo_health.go. Repairs kick the daemon (it owns kb git writes).
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBMissingClone,
		Name:        "kb missing clones",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelAuto,
		Description: "Flags bubbles the kb API lists that have no local clone; auto-fix kicks an immediate daemon sync to clone them",
		Run:         checkKBMissingClone,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBWedged,
		Name:        "kb wedged repos",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelAuto,
		Description: "Detects bubbles stuck in a merge/rebase (blocks the daemon's sync for every project); auto-fix kicks a daemon sync, then surfaces a manual abort if still wedged",
		Run:         checkKBWedged,
	})

	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugKBSparseCheckout,
		Name:        "kb sparse checkout",
		Category:    "Knowledge Bubbles",
		FixLevel:    FixLevelAuto,
		Description: "Verifies .sageox stays in each bubble's sparse-checkout cone; auto-fix kicks a daemon sync to reapply sparse from the manifest",
		Run:         checkKBSparseCheckout,
	})
}
