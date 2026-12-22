package main

import (
	"fmt"

	"github.com/sageox/ox/internal/config"
)

const antigravityHooksCheckName = "Antigravity hooks"

// checkAntigravityHooks verifies ox's hooks for the Antigravity CLI (agy) and
// installs them when they are missing. Unlike the other AI coworkers' hook
// checks, it does not wait for agy config in the repo: agy keeps none there
// until ox writes .agents/hooks.json, so a coworker who starts using agy in a
// repo that is already on SageOx would otherwise have to know to run
// `ox integrate install --antigravity`. It writes only the hooks: ox's status
// line in agy's user-wide settings belongs to the antigravity-status-line
// check, which runs after this one.
func checkAntigravityHooks(fix bool) checkResult {
	return checkAntigravityHooksFor(&agyHooksOnlyAgent{}, findGitRoot(), fix, func() error {
		_, err := resolveExternalAdapter("antigravity")
		return err
	})
}

// agyHooksOnlyAgent is AntigravityAgent whose Install writes only ox's agy
// hooks. AntigravityAgent.Install also writes ox's status line into agy's
// user-wide settings, which a repair scoped to `--fix-slug antigravity-hooks`
// must not do.
type agyHooksOnlyAgent struct{ AntigravityAgent }

func (*agyHooksOnlyAgent) Install(user bool) error {
	return installExternalAdapterHooks("antigravity", user)
}

// UserHooksErr reports why the adapter could not read agy's user-wide hooks
// file, or nil. HasHooks(true) alone reads an unreadable file as "no hooks".
func (*agyHooksOnlyAgent) UserHooksErr() error {
	_, err := externalAdapterHookStatusWithErr("antigravity", true)
	return err
}

// agyDoctorAgent is the Agent the hooks check drives, plus the user-scope
// lookup error that HasHooks hides.
type agyDoctorAgent interface {
	Agent
	UserHooksErr() error
}

// checkAntigravityHooksFor is the check with the agent, the repo and the
// adapter lookup injected. adapterErr reports why ox's Antigravity adapter
// cannot be loaded, or nil.
func checkAntigravityHooksFor(agent agyDoctorAgent, gitRoot string, fix bool, adapterErr func() error) checkResult {
	// DetectCLI first: DetectProject may ask the adapter subprocess.
	if !agent.DetectCLI() && !agent.DetectProject() {
		return SkippedCheck(antigravityHooksCheckName, "Antigravity not detected", "")
	}
	inSageoxProject := gitRoot != "" && config.IsInitialized(gitRoot)
	// Without the adapter ox can neither read nor install the hooks. Say so
	// where it costs something, in a SageOx project: "no hooks" and "could
	// not look" must not read the same.
	if err := adapterErr(); err != nil {
		if !inSageoxProject {
			return SkippedCheck(antigravityHooksCheckName, "not in a SageOx project", "")
		}
		return WarningCheck(antigravityHooksCheckName, "Antigravity adapter not found",
			"Antigravity is installed, but ox could not load its adapter for it (ox-adapter-antigravity), so its sessions are not recorded: "+
				err.Error()+"\n       Reinstall ox to restore the adapter")
	}
	if agent.HasHooks(false) {
		return PassedCheck(antigravityHooksCheckName, "installed (project)")
	}
	if agent.HasHooks(true) {
		return PassedCheck(antigravityHooksCheckName, "installed (user)")
	}
	if !inSageoxProject {
		// Project hooks belong to a repo on SageOx; `ox init` installs them.
		return SkippedCheck(antigravityHooksCheckName, "not in a SageOx project", "")
	}
	// An unreadable user hooks file may hold ox's hooks: installing project
	// hooks over it would report a clean install the coworker never sees.
	if err := agent.UserHooksErr(); err != nil {
		return WarningCheck(antigravityHooksCheckName, "cannot read user hooks",
			err.Error()+"\n       ox leaves this file untouched; fix or remove it, then run `ox doctor`")
	}
	if fix {
		if err := agent.Install(false); err != nil {
			return FailedCheck(antigravityHooksCheckName, "install failed", err.Error())
		}
		return PassedCheck(antigravityHooksCheckName, "installed (project)")
	}
	return FailedCheck(antigravityHooksCheckName, "not installed",
		fmt.Sprintf("Antigravity is installed, but this project has no ox hooks for it, so its sessions are not recorded\n       Run `ox doctor` or `%s` to fix it",
			integrateInstallHint("antigravity")))
}
