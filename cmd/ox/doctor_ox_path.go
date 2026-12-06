package main

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sageox/ox/internal/doctor/checks"
)

// CheckSlugOxInPath is the slug for the ox-in-PATH check.
const CheckSlugOxInPath = "ox-in-path"

const oxInPathCheckName = "ox in PATH"

// newOxInPathCheck builds the check the command runs. Tests replace it to run
// the real check against an ox binary they control.
var newOxInPathCheck = func() *checks.OxInPathCheck { return checks.NewOxInPathCheck(nil) }

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:     CheckSlugOxInPath,
		Name:     oxInPathCheckName,
		Category: "Ecosystem",
		FixLevel: FixLevelConfirm,
		// ~/.zshenv is outside the repo and shared by every zsh on the machine
		NamedFixOnly: true,
		Description: "Detects whether ox is reachable from the non-interactive shell AI " +
			"coworker hooks actually run in, and which `ox` a bare `ox` starts when " +
			"another one comes first on PATH. For zsh, `--fix-slug ox-in-path` adds a " +
			"marked PATH block to ~/.zshenv (opt out with SAGEOX_NO_MODIFY_PATH=1); " +
			"plain `--fix` never edits it. Other shells only get the exact line to add.",
		Run: func(fix bool) checkResult {
			return convertDoctorResult(newOxInPathCheck().Run(context.Background(), fix))
		},
	})
}

// runOxInPathCheck runs the ox-in-path check for the Ecosystem category. It
// goes through shouldFix so that --fix-slug ox-in-path applies the repair and
// plain --fix does not (NamedFixOnly).
func runOxInPathCheck(opts doctorOptions) checkResult {
	return GetDoctorCheck(CheckSlugOxInPath).Run(opts.shouldFix(CheckSlugOxInPath))
}

// machineLevelFixOnly reports whether every named --fix-slug repairs something
// on the machine rather than in a project. Those run without a git repository,
// a login or an initialized project, which the setup gate would otherwise
// demand: the PATH repair is what a user runs right after installing.
func machineLevelFixOnly(slugs []string) bool {
	if len(slugs) == 0 {
		return false
	}
	for _, slug := range slugs {
		if got := canonicalFixSlugs([]string{slug}); got[0] != CheckSlugOxInPath {
			return false
		}
	}
	return true
}

// machineLevelOptions builds the options for a machine-level run. It always
// uses the full view, with or without --verbose: the summary view hides a
// passing check's message, and after a repair that message is the only place
// that says what changed in ~/.zshenv, to restart, and how to undo it. A run
// of one check has nothing for the summary view to shorten.
func machineLevelOptions(slugs []string) doctorOptions {
	return doctorOptions{fix: true, fixSlugs: canonicalFixSlugs(slugs), verbose: true}
}

// runMachineLevelDoctor runs only the machine-level check, with its fix.
func runMachineLevelDoctor(cmd *cobra.Command, slugs []string) error {
	opts := machineLevelOptions(slugs)
	jsonOut := cfg != nil && cfg.JSON
	if !jsonOut {
		renderDoctorHeader(cmd.OutOrStdout(), true)
	}
	// the full run enriches its categories the same way; without it the JSON
	// check has no slug or fix_level, and available_fixes is empty
	categories := enrichWithFixMetadata([]checkCategory{{name: "Ecosystem", checks: []checkResult{runOxInPathCheck(opts)}}})
	hasFailed := displayDoctorResults(cmd, categories, opts)
	return doctorExitError(hasFailed, strings.Join(failedCheckCategories(categories), ","))
}
