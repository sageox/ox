// detect.go — detection and diagnostics for codex adapter.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/sageox/ox/internal/session/codexpaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

func handleDetect() (*adapterprotocol.DetectResponse, error) {
	if _, err := exec.LookPath("codex"); err == nil {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "found codex in PATH"}, nil
	}

	sessionsDir, err := codexSessionsDir()
	if err != nil {
		return &adapterprotocol.DetectResponse{Detected: false, Reason: "cannot determine home directory"}, nil
	}

	if info, err := os.Stat(sessionsDir); err == nil && info.IsDir() {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "found Codex sessions directory"}, nil
	}

	// A desktop installation can have user hooks before the first session.
	if info, err := os.Stat(resolveHooksPath("", "user")); err == nil && info.Mode().IsRegular() {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "found Codex user hooks"}, nil
	}
	return &adapterprotocol.DetectResponse{Detected: false, Reason: "codex executable and Codex sessions directory not found"}, nil
}

func handleDiagnose(p adapterprotocol.DiagnoseParams) (*adapterprotocol.DiagnoseResult, error) {
	detected, err := handleDetect()
	if err != nil {
		return nil, err
	}
	if !detected.Detected {
		return &adapterprotocol.DiagnoseResult{Issues: []adapterprotocol.DiagnoseIssue{{
			Slug:     "codex:not-installed",
			Severity: "warning",
			Title:    "Codex CLI not detected",
			Detail:   detected.Reason,
		}}}, nil
	}

	var issues []adapterprotocol.DiagnoseIssue
	root := codexpaths.ProjectHookRoot(p.RepoRoot)
	home, _ := os.UserHomeDir()
	userDir, _ := codexpaths.Home(home)
	// Codex canonicalizes an explicit CODEX_HOME before building state keys.
	if os.Getenv("CODEX_HOME") != "" {
		if resolved, err := filepath.EvalSymlinks(userDir); err == nil {
			userDir = resolved
		}
	}
	prefs := readHookPreferences(userDir, p.RepoRoot, root)
	localLayer, layerErr := codexpaths.HasProjectLayer(p.RepoRoot)
	skipProjectInstall := false
	for _, scope := range []string{"user", "project"} {
		hooksPath := filepath.Join(userDir, codexHooksFileName)
		if scope == "project" {
			if layerErr != nil {
				issues = append(issues, adapterprotocol.DiagnoseIssue{
					Slug: "codex:project-unreadable", Severity: "warning",
					Title:  "Cannot inspect the project's .codex directory",
					Detail: layerErr.Error(),
				})
				continue
			}
			if !localLayer && (root == p.RepoRoot || skipProjectInstall) {
				continue
			}
			hooksPath = resolveHooksPath(root, scope)
		} else if userDir == "" {
			continue
		}
		// Command policy is independent of hook health. A legacy rule is
		// never consent to reinstall hooks (especially in the user scope).
		path, legacy, rulesErr := managedRules(p.RepoRoot, scope)
		if rulesErr != nil {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug: "codex:rules-unreadable-" + scope, Severity: "warning",
				Title:  "Cannot inspect SageOx command rules (" + scope + ")",
				Detail: rulesErr.Error(),
			})
		} else if legacy {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug: "codex:prime-prompt-" + scope, Severity: "warning",
				Title:  "An old SageOx rule requires approval for every ox agent prime (" + scope + ")",
				Detail: path + " overrides saved approvals. Review and remove this stock rule file, then restart Codex.",
			})
		}
		linked := scope == "project" && root != p.RepoRoot
		location := scope
		if linked {
			location = "main checkout"
		}
		var hooks map[string][]codexHookEntry
		err := checkHookPaths(root, scope, codexHooksFileName)
		if err == nil {
			hooks, _, err = readHooksFile(hooksPath)
		}
		// A linked config blocks reinstall, but says nothing about whether
		// user hooks exist. Decide that from hooks.json alone.
		if scope == "user" {
			skipProjectInstall = err != nil || hasAllHooks(hooks)
		}
		if err == nil && (scope == "project" || len(hooks) > 0) {
			err = checkHookPaths(root, scope, codexConfigFile)
		}
		if err != nil {
			slug := "codex:hooks-invalid"
			if scope == "user" {
				slug += "-user"
			}
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     slug,
				Severity: "warning",
				Title:    "Cannot safely refresh Codex hooks (" + location + ")",
				Detail:   fmt.Sprintf("Check %s and its configuration: %v", hooksPath, err),
			})
			continue
		}
		if scope == "project" && !localLayer {
			// Codex discovers the layer in the worktree before substituting
			// main's declarations. Never offer to write either checkout here.
			if !hasAllHooks(hooks) {
				continue
			}
			prefs.missingLayer = true
		}
		if issue := prefs.hookReadiness(hooksPath, location, hooks); issue != nil {
			issues = append(issues, *issue)
		}
		if scope == "project" && !skipProjectInstall && !hasAllHooks(hooks) {
			issue := adapterprotocol.DiagnoseIssue{
				Slug:     "codex:hooks-missing",
				Severity: "warning",
				Title:    "ox hooks not installed for Codex CLI",
				Detail:   "Codex CLI hooks are not configured for this project.",
			}
			if linked {
				issue.Detail = "Codex reads " + hooksPath + ". Run ox integrate install --codex in the main checkout, then review the hooks with /hooks."
			} else {
				issue.Fix = "ox integrate install --codex"
				issue.FixArgv = []string{"ox", "integrate", "install", "--codex"}
				issue.FixSafe = true
			}
			issues = append(issues, issue)
		}
		if !hookLabelsOutdated(hooks) {
			continue
		}
		slug := "codex:hook-labels-outdated"
		fix := "ox integrate install --codex"
		argv := []string{"ox", "integrate", "install", "--codex"}
		if scope == "user" {
			slug += "-user"
			fix += " --user"
			argv = append(argv, "--user")
		}
		detail := "Refresh the labels so Codex explains each SageOx hook. Updated definitions require review and trust in Codex again."
		if linked {
			detail = "Run ox integrate install --codex in the main checkout, then review the updated labels with /hooks."
			fix, argv = "", nil
		}
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     slug,
			Severity: "warning",
			Title:    "SageOx hook labels need updating (" + location + ")",
			Detail:   detail,
			Fix:      fix,
			FixArgv:  argv,
			FixSafe:  !linked,
		})
	}
	// The feature repair targets the local checkout even if Codex reads
	// hook declarations from the main checkout.
	if p.Scope != "user" && localLayer && checkHookPaths(p.RepoRoot, "project", codexHooksFileName, codexConfigFile) == nil {
		legacyFeatureFlag, err := hasLegacyFeatureFlag(p.RepoRoot, p.Scope)
		if err != nil {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     "codex:legacy-hooks-feature-unreadable",
				Severity: "warning",
				Title:    "Codex legacy hook feature could not be checked",
				Detail:   fmt.Sprintf("failed to read Codex config: %v", err),
			})
		} else if legacyFeatureFlag {
			if _, _, err := readHooksFile(resolveHooksPath(p.RepoRoot, "project")); err == nil {
				issues = append(issues, adapterprotocol.DiagnoseIssue{
					Slug:     "codex:legacy-hooks-feature",
					Severity: "warning",
					Title:    "Codex deprecated hook feature is configured",
					Detail:   "features.codex_hooks is deprecated; Codex hooks are stable and enabled by default.",
					Fix:      "ox integrate install --codex",
					FixArgv:  []string{"ox", "integrate", "install", "--codex"},
					FixSafe:  true,
				})
			}
		}
	}

	return &adapterprotocol.DiagnoseResult{OK: len(issues) == 0, Issues: issues}, nil
}
