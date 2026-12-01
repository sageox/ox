package main

import (
	"fmt"
	"strings"

	"github.com/sageox/ox/internal/skillmanager"
)

// checkClaudeSkills retains its historical function name, but checks every
// project-selected native inventory target (skills and ox-owned rules) from
// .sageox/skills.lock.json. Detection is consulted only for legacy migration.
func checkClaudeSkills(fix bool) checkResult {
	gitRoot := findGitRoot()
	if gitRoot == "" {
		return SkippedCheck("AI coworker assets", "not in git repo", "")
	}
	plan, err := planCommittedSkills(gitRoot)
	if err != nil {
		return WarningCheck("AI coworker assets", "cannot inspect managed assets", err.Error())
	}
	if plan.TargetCount == 0 && !plan.RetiredSelections {
		return SkippedCheck("AI coworker assets", "no project-selected native targets", "Run `ox init` and select an AI coworker")
	}
	if len(plan.Warnings) > 0 {
		return WarningCheck("AI coworker assets", strings.Join(plan.Warnings, "; "), "Use the same or a newer ox version before reconciling")
	}
	if unusable := plan.UnusableTeamSkills(); len(unusable) > 0 {
		return WarningCheck("AI coworker assets", describeUnusableTeamSkills(unusable),
			"Rename each skill in the Team Context, including its directory and the name: key in SKILL.md")
	}
	if len(plan.Creates)+len(plan.Updates)+len(plan.Removes) == 0 && len(plan.Conflicts) == 0 && !plan.RetiredSelections {
		// Converged is not the same as complete. A team skill withheld pending
		// approval leaves the repository looking exactly as it would if nobody had
		// authored it, so this is the one place a human finds out it exists.
		if withheld := plan.WithheldTeamSkills(); len(withheld) > 0 {
			return WarningCheck("AI coworker assets", describeWithheldTeamSkills(withheld),
				teamSkillApprovalHint(withheld))
		}
		return PassedCheck("AI coworker assets", fmt.Sprintf("%d managed files across %d native target(s)", plan.DesiredFileCount, plan.TargetCount)+
			claudeOrgDoctorSummary(gitRoot, plan))
	}

	problem := describeSkillPlan(plan)
	if !fix {
		if len(plan.Conflicts) > 0 && len(plan.Creates)+len(plan.Updates)+len(plan.Removes) == 0 && !plan.RetiredSelections {
			return WarningCheck("AI coworker assets", problem, conflictDetail(gitRoot, plan.Conflicts))
		}
		return FailedCheck("AI coworker assets", problem, "Run `ox doctor --fix` to reconcile unchanged managed files")
	}
	applied, err := reconcileCommittedSkills(gitRoot)
	if err != nil {
		return FailedCheck("AI coworker assets", problem, fmt.Sprintf("Fix failed: %v", err))
	}
	plan = applied
	if len(plan.Conflicts) > 0 {
		return WarningCheck("AI coworker assets", fmt.Sprintf("reconciled with %d preserved conflict(s)", len(plan.Conflicts)), conflictDetail(gitRoot, plan.Conflicts))
	}
	if unusable := plan.UnusableTeamSkills(); len(unusable) > 0 {
		return WarningCheck("AI coworker assets", describeUnusableTeamSkills(unusable),
			"Rename each skill in the Team Context, including its directory and the name: key in SKILL.md")
	}
	if withheld := plan.WithheldTeamSkills(); len(withheld) > 0 {
		return WarningCheck("AI coworker assets",
			fmt.Sprintf("reconciled %d file change(s); %s",
				len(plan.Creates)+len(plan.Updates)+len(plan.Removes), describeWithheldTeamSkills(withheld)),
			teamSkillApprovalHint(withheld))
	}
	return PassedCheck("AI coworker assets", fmt.Sprintf("reconciled %d file change(s) across %d native target(s)", len(plan.Creates)+len(plan.Updates)+len(plan.Removes), plan.TargetCount)+
		claudeOrgDoctorSummary(gitRoot, plan))
}

// claudeOrgDoctorSummary is the clause doctor appends while the team's Claude
// organization delivers skills, so a coworker learns why .claude/skills has
// fewer `-team` skills — or, when Claude Code here does not have the org
// plugin, why it still has all of them. "" whenever nothing about Claude
// Code's sources has changed.
func claudeOrgDoctorSummary(gitRoot string, plan *skillmanager.ReconcilePlan) string {
	if claudeSkillRoot(gitRoot) == "" {
		return ""
	}
	orgSync, err := skillmanager.ClaudeOrgSyncForRepo(gitRoot)
	if err != nil || !orgSync.Active() {
		return ""
	}
	deferred, line := claudeCodeSkillSource(true, orgSync, skillmanager.ClaudeOrgPluginHere(gitRoot, orgSync))
	if deferred == 0 {
		return " · claude org sync connected · " + line
	}
	copies := 0
	for _, d := range plan.TeamSkills {
		if d.InstalledAs != "" && !d.ClaudeOrgDelivered {
			copies++
		}
	}
	return " · claude org sync connected · " + skillsArriveAs(len(orgSync.Skills), orgSync.TeamSlug) +
		" · ox copies " + pluralSkills(copies)
}

// describeSkillConflicts renders each preserved conflict as "<path> —
// <reason>" so `ox doctor` tells the user exactly which files to resolve
// and why ox left them alone, instead of just a count.
func describeSkillConflicts(conflicts []skillmanager.Conflict) string {
	if len(conflicts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		parts = append(parts, fmt.Sprintf("%s — %s", c.Path, c.Reason))
	}
	return strings.Join(parts, "; ")
}

// describeSkillConflictsIn is describeSkillConflicts with one more fact for the
// conflicts where ox has no record of writing the file: whether git already
// tracks it.
//
// A tracked file with no lockfile entry on this machine is the normal state of
// a second machine, not a stranger's file: a teammate's ox (or this coworker's
// ox on another Mac) committed it. Saying so is what stops the coworker from
// reading a repair as a cleanup of someone else's work.
func describeSkillConflictsIn(gitRoot string, conflicts []skillmanager.Conflict) string {
	if len(conflicts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		reason := c.Reason
		if isUnrecordedConflict(c) {
			reason = "ox has no record of writing it on this machine"
			if tracked, err := gitTracksPath(gitRoot, c.Path); err == nil && tracked {
				reason = "committed to this repo, but " + reason
			}
		}
		parts = append(parts, fmt.Sprintf("%s — %s", c.Path, reason))
	}
	return strings.Join(parts, "; ")
}

// skillConflictHint is the one repair for the conflicts where ox has no record
// of writing the file, or "" when no conflict is of that kind. ox leaves such a
// file alone because it cannot tell a teammate's copy from a hand-written one;
// moving it away is the coworker's statement that ox may write its own. The
// advice says "move", never "delete": an untracked or edited file exists in no
// other copy, and git cannot bring it back.
func skillConflictHint(conflicts []skillmanager.Conflict) string {
	for _, c := range conflicts {
		if isUnrecordedConflict(c) {
			return "ox left these files as they are. To let ox manage one, move it out of the repo (keep your copy) and run `ox doctor --fix`"
		}
	}
	return ""
}

func isUnrecordedConflict(c skillmanager.Conflict) bool {
	return c.Reason == skillmanager.ReasonUnrecordedSkill || c.Reason == skillmanager.ReasonUnrecordedRule
}

// conflictDetail is what doctor prints under a conflict warning: each file and
// why ox left it, then the repair when there is one.
func conflictDetail(gitRoot string, conflicts []skillmanager.Conflict) string {
	detail := describeSkillConflictsIn(gitRoot, conflicts)
	if hint := skillConflictHint(conflicts); hint != "" {
		detail += ". " + hint
	}
	return detail
}

// describeWithheldTeamSkills names each team skill ox declined to materialize
// and what it would be approving, mirroring describeSkillConflicts.
//
// The reason is carried, not summarized to a count: "2 team skills need
// approval" tells a human nothing they can act on, whereas
// "deploy — needs approval: bundled-script (scripts/run.sh (under scripts/))"
// names the exact file they have to read before deciding.
func describeWithheldTeamSkills(withheld []skillmanager.TeamSkillDecision) string {
	parts := make([]string, 0, len(withheld))
	for _, d := range withheld {
		parts = append(parts, fmt.Sprintf("%s — %s", d.Name, d.Reason))
	}
	// Two different situations share NeedsApprove, and the count line must not
	// collapse them: a skill installed without its scripts is on disk and usable;
	// one whose manifest needs approval is not there at all.
	var held, partial int
	for _, d := range withheld {
		if d.InstalledAs == "" {
			held++
		} else {
			partial++
		}
	}
	var summary []string
	if held > 0 {
		summary = append(summary, fmt.Sprintf("%d withheld", held))
	}
	if partial > 0 {
		summary = append(summary, fmt.Sprintf("%d installed without scripts", partial))
	}
	return fmt.Sprintf("team skills %s: %s", strings.Join(summary, ", "), strings.Join(parts, "; "))
}

// teamSkillApprovalHint names the command that opens the gate.
//
// It used to name the approval FILE instead, because no approval command
// existed and promising one would have been worse than silence. `ox skills
// approve` now exists, so the hint names the action rather than asking a human
// to hand-compute a sha256 into committed JSON.
func teamSkillApprovalHint(withheld []skillmanager.TeamSkillDecision) string {
	if len(withheld) == 0 {
		return "Review the skill in the Team Context, then run `ox skills approve` to see what is waiting and approve it"
	}
	skill := withheld[0]
	if skill.InstalledAs != "" {
		return fmt.Sprintf("Review %s in the Team Context, then run `ox skills approve --allow-scripts %s`", skill.Name, skill.Name)
	}
	return fmt.Sprintf("Review %s in the Team Context, then run `ox skills approve %s`", skill.Name, skill.Name)
}

func describeUnusableTeamSkills(unusable []skillmanager.TeamSkillDecision) string {
	parts := make([]string, 0, len(unusable))
	for _, skill := range unusable {
		parts = append(parts, fmt.Sprintf("%s — %s", skill.Name, skill.Reason))
	}
	return "unusable team skills: " + strings.Join(parts, "; ")
}

func describeSkillPlan(plan *skillmanager.ReconcilePlan) string {
	parts := make([]string, 0, 5)
	if plan.RetiredSelections {
		parts = append(parts, "retired skill selections")
	}
	if len(plan.Creates) > 0 {
		parts = append(parts, fmt.Sprintf("%d missing", len(plan.Creates)))
	}
	if len(plan.Updates) > 0 {
		parts = append(parts, fmt.Sprintf("%d outdated", len(plan.Updates)))
	}
	if len(plan.Removes) > 0 {
		parts = append(parts, fmt.Sprintf("%d retired", len(plan.Removes)))
	}
	if len(plan.Conflicts) > 0 {
		parts = append(parts, fmt.Sprintf("%d preserved conflict(s)", len(plan.Conflicts)))
	}
	return strings.Join(parts, "; ")
}

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugClaudeSkills,
		Name:        "AI coworker assets",
		Category:    "Integration",
		FixLevel:    FixLevelAuto,
		Description: "Reconciles project-selected native skill and rule targets",
		Run:         checkClaudeSkills,
	})
	RegisterDoctorCheckAlias(CheckSlugAdapterRules, CheckSlugClaudeSkills)
}
