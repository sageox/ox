package main

// FixLevel categorizes how a doctor check's fix should behave.
// This allows the doctor command to understand what kind of remediation
// is appropriate for each check, enabling smarter auto-fix behavior.
type FixLevel string

const (
	// FixLevelCheckOnly indicates the check reports issues but has no automated fix.
	// Example: authentication status (user must run `ox login`)
	FixLevelCheckOnly FixLevel = "check-only"

	// FixLevelAuto indicates the fix can be applied silently without --fix flag.
	// Reserved for non-destructive, low-risk fixes that are always safe.
	// Example: creating .gitignore entries, fixing file permissions
	FixLevelAuto FixLevel = "auto"

	// FixLevelSuggested indicates the fix applies with --fix flag and notifies user.
	// For fixes that are generally safe but the user should be aware of.
	// Example: updating config files, creating missing directories
	FixLevelSuggested FixLevel = "suggested"

	// FixLevelConfirm indicates the fix requires explicit user confirmation.
	// For fixes that may have side effects or are potentially destructive.
	// Example: migrating directory structures, changing remote URLs
	FixLevelConfirm FixLevel = "confirm"
)

// DoctorCheck extends the Check interface with additional metadata.
// This provides richer information about each check for tooling and display.
type DoctorCheck struct {
	Slug        string                     // unique identifier (e.g., "ledger-path")
	Name        string                     // display name
	Category    string                     // category grouping
	FixLevel    FixLevel                   // how fix should behave
	Description string                     // what the check does
	Run         func(fix bool) checkResult // the actual check function

	// NamedFixOnly makes plain --fix skip this check's fix; only --fix-slug
	// naming it applies the fix. For fixes that edit files outside the repo
	// (a shell startup file), which an unattended --fix must never touch.
	NamedFixOnly bool
}

// Implement the Check interface for DoctorCheck

func (d *DoctorCheck) GetName() string {
	return d.Name
}

func (d *DoctorCheck) GetCategory() string {
	return d.Category
}

func (d *DoctorCheck) RunCheck(fix bool) checkResult {
	return d.Run(fix)
}

// DoctorCheckRegistry holds all registered checks with metadata.
// This extends the basic CheckRegistry with slug-based lookup.
var DoctorCheckRegistry = make(map[string]*DoctorCheck)

// DoctorCheckAliases maps retired public slugs to the canonical check that
// replaced them. Aliases stay out of DoctorCheckRegistry itself so metadata
// enrichment and category execution see each check exactly once.
var DoctorCheckAliases = make(map[string]string)

// RegisterDoctorCheck adds a check with metadata to the registry.
// The slug must be unique; duplicate registrations will panic.
func RegisterDoctorCheck(check *DoctorCheck) {
	if _, exists := DoctorCheckRegistry[check.Slug]; exists {
		panic("duplicate doctor check slug: " + check.Slug)
	}
	DoctorCheckRegistry[check.Slug] = check
}

// RegisterDoctorCheckAlias preserves a public --fix-slug spelling without
// registering a second executable check. The canonical check must already be
// registered so a typo cannot create a dangling alias that validation accepts.
func RegisterDoctorCheckAlias(alias, canonical string) {
	if _, exists := DoctorCheckRegistry[alias]; exists {
		panic("doctor check alias collides with check slug: " + alias)
	}
	if _, exists := DoctorCheckAliases[alias]; exists {
		panic("duplicate doctor check alias: " + alias)
	}
	if _, exists := DoctorCheckRegistry[canonical]; !exists {
		panic("doctor check alias has unknown canonical slug: " + canonical)
	}
	DoctorCheckAliases[alias] = canonical
}

// GetDoctorCheck retrieves a check by slug.
// Returns nil if no check with that slug is registered.
func GetDoctorCheck(slug string) *DoctorCheck {
	if canonical, ok := DoctorCheckAliases[slug]; ok {
		slug = canonical
	}
	return DoctorCheckRegistry[slug]
}

// IsAutoFixable returns true if the check can be fixed automatically without --fix.
func (d *DoctorCheck) IsAutoFixable() bool {
	return d.FixLevel == FixLevelAuto
}

// Check slug constants for programmatic reference.
// These can be used by other parts of the codebase to reference specific checks.
const (
	// Project Health checks
	CheckSlugSageoxDir          = "sageox-dir"
	CheckSlugConfigJSON         = "config-json"
	CheckSlugInitReverted       = "init-reverted"
	CheckSlugClaudeHooksFmt     = "claude-hooks-format"
	CheckSlugGitignore          = "gitignore"
	CheckSlugRootKBGitignore    = "root-kb-gitignore"
	CheckSlugGitattributes      = "gitattributes"
	CheckSlugSageoxGitignore    = "sageox-gitignore"
	CheckSlugReadme             = "readme"
	CheckSlugSageoxFilesTracked = "sageox-files-tracked"
	CheckSlugRepoMarker         = "repo-marker"
	CheckSlugMarkerTeamURLs     = "marker-team-urls"

	// Git Repository Health checks
	CheckSlugLedgerPath         = "ledger-path"
	CheckSlugLedgerPathMismatch = "ledger-path-mismatch"
	CheckSlugTeamContextPath    = "team-context-path"
	CheckSlugTeamSymlink        = "team-symlink"
	CheckSlugProjectSymlinks    = "project-symlinks"
	CheckSlugLegacyStructure    = "legacy-structure"
	CheckSlugGitConfig          = "git-config"
	CheckSlugGitRemotes         = "git-remotes"
	CheckSlugGitRepoState       = "git-repo-state"
	CheckSlugMergeConflicts     = "merge-conflicts"
	CheckSlugGitConnectivity    = "git-connectivity"
	CheckSlugGitAuth            = "git-auth"
	CheckSlugGitHooks           = "git-hooks"
	CheckSlugStashedChanges     = "stashed-changes"
	CheckSlugGitRepoPaths       = "git-repo-paths"
	CheckSlugGitignoreMissing   = "gitignore-missing" // .sageox/.gitignore in ledger/team checkouts
	CheckSlugGitFsck            = "git-fsck"
	CheckSlugGitLock            = "git-lock"
	CheckSlugRepoCompleteness   = "repo-completeness"
	CheckSlugGitAlternates      = "git-alternates"

	// Authentication checks
	CheckSlugAuthStatus      = "auth-status"
	CheckSlugAuthPermissions = "auth-permissions"
	CheckSlugTokenExpiry     = "token-expiry"

	// Daemon checks
	CheckSlugDaemonRunning = "daemon-running"
	CheckSlugDaemonSocket  = "daemon-socket"
	CheckSlugDaemonVersion = "daemon-version"
	CheckSlugDaemonDedup   = "daemon-dedup"

	// Integration checks
	CheckSlugClaudeCodeHooks     = "claude-code-hooks"
	CheckSlugOpenCodeHooks       = "open-code-hooks"
	CheckSlugGeminiHooks         = "gemini-hooks"
	CheckSlugCodexHooks          = "codex-hooks"
	CheckSlugAmpHooks            = "amp-hooks"
	CheckSlugHookCommands        = "hook-commands"
	CheckSlugHookCompleteness    = "hook-completeness"
	CheckSlugSharedHookValues    = "shared-hook-values"
	CheckSlugStaleLocalHooks     = "stale-local-hooks"
	CheckSlugClaudeStatusLine    = "claude-status-line"
	CheckSlugConductorStatusLine = "conductor-status-line"
	CheckSlugSessionStartHookBug = "session-start-hook-bug"
	CheckSlugGitCommitHooks      = "git-commit-hooks"
	CheckSlugAdapterPrimeBlocks  = "adapter-prime-blocks"
	CheckSlugCloudQueryConfig    = "userpromptsubmit-cloud-query"

	// Team Context checks
	CheckSlugTeamRegistration   = "team-registration"
	CheckSlugLegacyTeamCtx      = "legacy-team-contexts"
	CheckSlugOrphanedTeamDirs   = "orphaned-team-dirs"
	CheckSlugGCBlockedUntracked = "gc-blocked-untracked"
	CheckSlugTeamSparseCheckout = "team-sparse-checkout"

	// SageOx Configuration checks
	CheckSlugEndpointConsistency   = "endpoint-consistency"
	CheckSlugEndpointNormalization = "endpoint-normalization"
	CheckSlugDuplicateRepoMarkers  = "duplicate-repo-markers"

	// Agent Health checks
	CheckSlugInstanceStale       = "instance-stale"
	CheckSlugDaemonInstanceStale = "daemon-instance-stale"
	CheckSlugAgentTasksStuck     = "agent-tasks-stuck"

	// Command checks
	CheckSlugClaudeCommands = "claude-commands"

	// Skill checks
	CheckSlugClaudeSkills = "claude-skills"
	// CheckSlugLegacyOxFiles owns the one-time transition that takes ox-managed
	// skills, rules, and commands out of a customer's git history.
	CheckSlugLegacyOxFiles    = "legacy-ox-files"
	CheckSlugOxIgnoreRules    = "ox-ignore-rules"
	CheckSlugOxFilesUntracked = "ox-files-untracked"

	// Deprecated alias: ox-owned rules now share the native inventory check.
	CheckSlugAdapterRules = "adapter-rules"

	// Session checks
	CheckSlugSessionCommit      = "session-commit"
	CheckSlugSessionPush        = "session-push"
	CheckSlugSessionIncomplete  = "session-incomplete"
	CheckSlugSessionAutoStage   = "session-auto-stage"
	CheckSlugSessionUploadRetry = "session-upload-retry"
	// CheckSlugSessionDraftOrphan finds draft placeholders whose recording is gone.
	CheckSlugSessionDraftOrphan = "session-draft-orphan"
	CheckSlugSessionUncommitted = "session-uncommitted"
	CheckSlugSessionOrphaned    = "session-orphaned"
	CheckSlugSessionManifest    = "session-manifest"
	CheckSlugSessionDehydrated  = "session-dehydrated"
	// CheckSlugSessionIDDivergence is co-located with its impl in
	// doctor_session_id_divergence.go to keep the check + its detect-only
	// rationale self-contained (mirrors CheckSlugSessionIDsBackfilled).

	// Authentication checks (credential health)
	CheckSlugGitHubAuth          = "github-auth"
	CheckSlugGitCredsFreshness   = "git-creds-freshness"
	CheckSlugCredentialIntegrity = "credential-integrity"
	CheckSlugGitPATLiveness      = "git-pat-liveness"

	// Agent Worker checks
	CheckSlugAgentWorkerBinary = "agent-worker-binary"

	// Code Search checks
	CheckSlugCodeIndex         = "code-index"
	CheckSlugCodeDBConsistency = "codedb-consistency"

	// Ledger Infrastructure checks
	CheckSlugLedgerSparseCheckout = "ledger-sparse-checkout"
	CheckSlugLedgerFleetHealth    = "ledger-fleet-health"

	// Credential hygiene checks (ox-zyg7, ox-yeae): audit local Ledgers for
	// credential exposure without uploading findings off-machine.
	CheckSlugLedgerSecrets       = "ledger-secrets"
	CheckSlugLedgerEmbeddedCreds = "ledger-embedded-creds"
	CheckSlugLedgerRedactionDebt = "ledger-redaction-debt"

	// Hook content integrity (ox-9y4k): scan installed adapter hook
	// content for suspicious shapes (curl|sh, eval $(…), base64 -d|sh).
	CheckSlugHookContentIntegrity = "hook-content-integrity"

	// Attribution checks
	CheckSlugScoreThresholdRange = "score-threshold-range"

	// Config hygiene checks
	CheckSlugTimezoneScrub = "timezone-scrub"

	// Knowledge Bubble checks
	CheckSlugKBOrphans         = "kb-orphans"
	CheckSlugKBFailedProvision = "kb-failed-provision"
	CheckSlugKBStaleSync       = "kb-stale-sync"

	// Knowledge-bubble repo-health checks — parity with ledger/team-context
	// git-repo doctoring. A bubble is a daemon-managed git checkout like a
	// ledger, so the same wedge/sparse/sync failure modes apply. Repairs kick
	// the daemon (which owns kb git writes) rather than mutating the tree from
	// the CLI. See doctor_kb_repo_health.go and docs/specs/kb-daemon-sync.md.
	CheckSlugKBMissingClone   = "kb-missing-clone"
	CheckSlugKBWedged         = "kb-wedged"
	CheckSlugKBSparseCheckout = "kb-sparse-checkout"

	// Global-sync leader-election checks (ox-6zme)
	CheckSlugKBGlobalSyncNoOwner = "kb-global-sync-no-owner"
)
