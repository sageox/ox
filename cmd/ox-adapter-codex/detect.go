// detect.go — detection and diagnostics for codex adapter.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
	userInstalled := false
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
			if !localLayer && (root == p.RepoRoot || userInstalled) {
				continue
			}
			hooksPath = resolveHooksPath(root, scope)
		} else if userDir == "" {
			continue
		}
		// Command rules belong to the local layer and remain active even if
		// the hook file is broken. Only suggest a refresh after validating it.
		path, legacy, rulesErr := managedRules(p.RepoRoot, scope)
		primeIndex := len(issues)
		if rulesErr != nil {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     "codex:rules-unreadable-" + scope,
				Severity: "warning",
				Title:    "Cannot inspect SageOx command rules (" + scope + ")",
				Detail:   rulesErr.Error(),
			})
		} else if legacy {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     "codex:prime-prompt-" + scope,
				Severity: "warning",
				Title:    "An old SageOx rule requires approval for every ox agent prime (" + scope + ")",
				Detail:   path + " overrides saved approvals and blocks the command when Codex cannot prompt.",
			})
		}
		if scope == "project" {
			if projectErr := checkProjectHookPaths(root, codexHooksFileName, codexConfigFile); projectErr != nil {
				issues = append(issues, adapterprotocol.DiagnoseIssue{
					Slug:     "codex:hooks-invalid",
					Severity: "warning",
					Title:    "Cannot safely refresh project hooks",
					Detail:   projectErr.Error(),
				})
				continue
			}
		}
		linked := scope == "project" && root != p.RepoRoot
		location := scope
		if linked {
			location = "main checkout"
		}
		hooks, _, err := readHooksFile(hooksPath)
		if err != nil {
			slug := "codex:hooks-invalid"
			if scope == "user" {
				slug += "-user"
			}
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     slug,
				Severity: "warning",
				Title:    "Codex hook file could not be read (" + location + ")",
				Detail:   fmt.Sprintf("Repair %s before refreshing SageOx hooks: %v", hooksPath, err),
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
		if scope == "user" {
			userInstalled = hasAllHooks(hooks)
		} else if !userInstalled && !hasAllHooks(hooks) {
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
		slug := "codex:hook-labels-outdated"
		fix := "ox integrate install --codex"
		argv := []string{"ox", "integrate", "install", "--codex"}
		if scope == "user" {
			slug += "-user"
			fix += " --user"
			argv = append(argv, "--user")
		}
		labelsOutdated := hookLabelsOutdated(hooks)
		if legacy {
			issue := &issues[primeIndex]
			issue.Detail += " Run " + fix + " and restart Codex."
			// Only refresh existing hooks. An outdated label already
			// triggers the same reinstall, and linked checkouts need review.
			if !linked && hasAllHooks(hooks) && !labelsOutdated {
				issue.FixArgv, issue.FixSafe = argv, true
			}
		}
		if !labelsOutdated {
			continue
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
	// Codex can load hooks from the main checkout, but the feature repair
	// reinstalls in the current worktree. Validate the files it will touch.
	canCheckFeature := p.Scope == "user" && userDir != ""
	if p.Scope != "user" && p.RepoRoot != "" && localLayer {
		canCheckFeature = checkProjectHookPaths(p.RepoRoot, codexHooksFileName, codexConfigFile) == nil
	}
	if canCheckFeature {
		legacyFeatureFlag, err := hasLegacyFeatureFlag(p.RepoRoot, p.Scope)
		if err != nil {
			issues = append(issues, adapterprotocol.DiagnoseIssue{
				Slug:     "codex:legacy-hooks-feature-unreadable",
				Severity: "warning",
				Title:    "Codex legacy hook feature could not be checked",
				Detail:   fmt.Sprintf("failed to read Codex config: %v", err),
			})
		} else if legacyFeatureFlag {
			if _, _, err := readHooksFile(resolveHooksPath(p.RepoRoot, p.Scope)); err == nil {
				argv := []string{"ox", "integrate", "install", "--codex"}
				if p.Scope == "user" {
					argv = append(argv, "--user")
				}
				issues = append(issues, adapterprotocol.DiagnoseIssue{
					Slug:     "codex:legacy-hooks-feature",
					Severity: "warning",
					Title:    "Codex deprecated hook feature is configured",
					Detail:   "features.codex_hooks is deprecated; Codex hooks are stable and enabled by default.",
					Fix:      strings.Join(argv, " "),
					FixArgv:  argv,
					FixSafe:  true,
				})
			}
		}
	}

	return &adapterprotocol.DiagnoseResult{OK: len(issues) == 0, Issues: issues}, nil
}
