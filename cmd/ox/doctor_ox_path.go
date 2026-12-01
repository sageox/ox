package main

import (
	"context"

	"github.com/sageox/ox/internal/doctor/checks"
)

// CheckSlugOxInPath is the slug for the ox-in-PATH check.
const CheckSlugOxInPath = "ox-in-path"

const oxInPathCheckName = "ox in PATH"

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
			return convertDoctorResult(checks.NewOxInPathCheck(nil).Run(context.Background(), fix))
		},
	})
}

// runOxInPathCheck runs the ox-in-path check for the Ecosystem category. It
// goes through shouldFix so that --fix-slug ox-in-path applies the repair and
// plain --fix does not (NamedFixOnly).
func runOxInPathCheck(opts doctorOptions) checkResult {
	return GetDoctorCheck(CheckSlugOxInPath).Run(opts.shouldFix(CheckSlugOxInPath))
}
