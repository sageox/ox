package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

func handleDiagnose(p adapterprotocol.DiagnoseParams) (*adapterprotocol.DiagnoseResult, error) {
	var issues []adapterprotocol.DiagnoseIssue

	home, _ := os.UserHomeDir()
	factoryDir := filepath.Join(home, ".factory")
	if _, err := os.Stat(factoryDir); os.IsNotExist(err) {
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     "droid:not-installed",
			Severity: "warning",
			Title:    "Factory Droid not detected",
			Detail:   "~/.factory directory not found. Factory Droid may not be installed.",
		})
	} else if detail := checkSessionStore(); detail != "" {
		// the droid binary is on PATH but the session store this adapter reads
		// is missing — either the user has never run droid, or Factory moved
		// the store again (it moved at least once: projects/ -> sessions/).
		// Either way, silent zero-entry recording looks identical to an idle
		// session, so this must be loud.
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     "droid:store-missing",
			Severity: "error",
			Title:    "Factory Droid session store not found",
			Detail:   detail,
		})
	}

	if p.RepoRoot != "" {
		settingsPath, err := resolveSettingsPath(p.RepoRoot, "project")
		if err != nil {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     "droid:hooks-unsafe-path",
				Severity: "warning",
				Title:    "Factory Droid project hooks blocked by unsafe settings path",
				Detail:   fmt.Sprintf("%s: %v", settingsPath, err),
			})
		} else {
			hooksInstalled := false

			// check for ox hook marker in the structured hooks format
			if data, err := os.ReadFile(settingsPath); err == nil {
				if strings.Contains(string(data), oxHookMarker) {
					hooksInstalled = true
				}
			}

			if !hooksInstalled {
				issues = append(issues, adapterprotocol.DiagnoseIssue{
					Slug:     "droid:hooks-missing",
					Severity: "warning",
					Title:    "ox hooks not installed for Factory Droid",
					Detail:   "Factory Droid hooks are not configured for this project. Session recording is disabled.",
					Fix:      "ox integrate install --droid",
					// "ox" is the only allowlisted argv[0] for the doctor
					// auto-fix path (ox-adapter-droid itself is rejected by
					// adapterFixArgvAllowlist), so route through the in-process
					// `ox integrate install --droid` command rather than the
					// external adapter binary.
					FixArgv: []string{"ox", "integrate", "install", "--droid"},
					FixSafe: true,
				})
			}
		}
	}

	return &adapterprotocol.DiagnoseResult{
		OK:     len(issues) == 0,
		Issues: issues,
	}, nil
}

// checkSessionStore reports a detail message when ~/.factory exists (droid
// has been used before) but the session store this adapter reads from is
// missing while the droid binary is still on PATH. This is exactly the
// failure mode that shipped broken once already: the store moved from
// ~/.factory/projects/ to ~/.factory/sessions/ and every discovery path
// silently produced nothing. If Factory relocates it again, this makes the
// next relocation loud instead of a silent zero-entry recording that looks
// identical to an idle session.
func checkSessionStore() string {
	sessionsDir, err := droidSessionsDir()
	if err != nil {
		return ""
	}
	if _, err := os.Stat(sessionsDir); err == nil {
		return ""
	}
	if _, err := exec.LookPath("droid"); err != nil {
		return ""
	}
	return "droid is installed but ~/.factory/sessions/ does not exist. " +
		"Factory may have relocated the session store; session recording " +
		"will silently produce nothing until this adapter is updated."
}
