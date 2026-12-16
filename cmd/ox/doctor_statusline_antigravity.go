package main

import (
	"fmt"

	agyhooks "github.com/sageox/ox/internal/hooks/antigravity"
)

const antigravityStatusLineCheckName = "Antigravity status line"

// checkAntigravityStatusLine verifies ox's status line in the Antigravity CLI
// (agy) matches the coworker's statusline setting. agy reads statusLine only
// from its user-wide settings.json, so the check does not depend on agy
// config in the repo; ox's hooks, in the project or user-wide, gate it.
func checkAntigravityStatusLine(fix bool) checkResult {
	gitRoot := findGitRoot()
	return checkAntigravityStatusLineAt(fix, func() bool { return antigravityHooksInstalledFor(gitRoot) })
}

// checkAntigravityStatusLineAt is the check with the hooks lookup injected:
// hooksInstalled asks the adapter subprocess, so it is called only when the
// answer changes the result.
//
//   - agy not installed, or ox's agy hooks not installed: skipped (the line
//     ships with the hooks), except that ox's line left behind while the
//     setting is off is always removed.
//   - A coworker's own statusLine is kept and reported.
//   - A settings file ox cannot read or parse is a warning and never rewritten.
func checkAntigravityStatusLineAt(fix bool, hooksInstalled func() bool) checkResult {
	state, path, agyInstalled, err := antigravityStatusLineState()
	if err != nil {
		return WarningCheck(antigravityStatusLineCheckName, "cannot read agy settings",
			err.Error()+"\n       ox leaves this file untouched; fix or remove it, then run `ox doctor`")
	}
	if !agyInstalled {
		return SkippedCheck(antigravityStatusLineCheckName, "Antigravity CLI not installed", "")
	}
	enabled := statuslineEnabled()
	oxLine := state == agyhooks.StatusLineCurrent || state == agyhooks.StatusLineStale

	if !enabled && oxLine {
		if fix {
			if _, err := removeAntigravityStatusLine(); err != nil {
				return FailedCheck(antigravityStatusLineCheckName, "repair failed", err.Error())
			}
			return PassedCheck(antigravityStatusLineCheckName, "removed ox status line (setting is off)")
		}
		return FailedCheck(antigravityStatusLineCheckName, "status line off but still installed",
			"`ox config set statusline off` is set, yet "+path+" still runs it\n       Run `ox doctor` to fix it")
	}
	if !hooksInstalled() {
		return SkippedCheck(antigravityStatusLineCheckName, "ox hooks not installed for agy", "")
	}

	switch {
	case state == agyhooks.StatusLineForeign:
		return PassedCheck(antigravityStatusLineCheckName,
			"custom statusLine kept; ox counts are not shown in agy")
	case !enabled:
		return PassedCheck(antigravityStatusLineCheckName, "status line off (ox config set statusline on to show it)")
	case state == agyhooks.StatusLineCurrent:
		return PassedCheck(antigravityStatusLineCheckName, "ox status line installed")
	}

	if fix {
		// hooks were confirmed above; skip asking the adapter again
		if _, err := syncAntigravityStatusLine("", agyHooksInstalled); err != nil {
			return FailedCheck(antigravityStatusLineCheckName, "repair failed", err.Error())
		}
		return PassedCheck(antigravityStatusLineCheckName, "installed ox status line")
	}
	return FailedCheck(antigravityStatusLineCheckName, fmt.Sprintf("status line %s", state),
		"ox's status line is not in "+path+", so your AI coworker's team context counts are not shown in agy"+
			"\n       Run `ox doctor` to fix it")
}
