// detect.go handles Antigravity detection and diagnostics.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

func handleDetect() (*adapterprotocol.DetectResponse, error) {
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("AGENT_ENV"))); env == "antigravity" || env == "agy" {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "AGENT_ENV=" + env}, nil
	}
	if os.Getenv("ANTIGRAVITY_AGENT") != "" {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "ANTIGRAVITY_AGENT is set"}, nil
	}
	if os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "" {
		return &adapterprotocol.DetectResponse{Detected: true, Reason: "ANTIGRAVITY_CONVERSATION_ID is set"}, nil
	}
	for _, bin := range []string{"agy", "antigravity"} {
		if _, err := exec.LookPath(bin); err == nil {
			return &adapterprotocol.DetectResponse{Detected: true, Reason: bin + " binary found in PATH"}, nil
		}
	}

	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("ANTIGRAVITY_APP_DATA_DIR") == "" {
		return &adapterprotocol.DetectResponse{Detected: false, Reason: "cannot determine home directory"}, nil
	}
	for _, dir := range antigravitypaths.AppDataDirs(home) {
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			return &adapterprotocol.DetectResponse{Detected: true, Reason: "found " + dir}, nil
		}
	}
	return &adapterprotocol.DetectResponse{Detected: false, Reason: "Antigravity not found (~/.gemini/antigravity-cli missing and agy not in PATH)"}, nil
}

func handleDiagnose(p adapterprotocol.DiagnoseParams) (*adapterprotocol.DiagnoseResult, error) {
	var issues []adapterprotocol.DiagnoseIssue

	detected, _ := handleDetect()
	if !detected.Detected {
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     "antigravity:not-installed",
			Severity: "warning",
			Title:    "Antigravity not detected",
			Detail:   detected.Reason,
		})
	}

	if p.RepoRoot != "" {
		issues = append(issues, diagnoseHooks(p.RepoRoot)...)
		if detected.Detected {
			issues = append(issues, diagnoseReader(p.RepoRoot)...)
		}
	}

	return &adapterprotocol.DiagnoseResult{OK: len(issues) == 0, Issues: issues}, nil
}

func diagnoseHooks(repoRoot string) []adapterprotocol.DiagnoseIssue {
	var issues []adapterprotocol.DiagnoseIssue

	projectCheck, projectErr := handleCheckHooks(adapterprotocol.HookParams{RepoRoot: repoRoot, Scope: "project"})
	if projectErr != nil {
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     "antigravity:hooks-invalid",
			Severity: "error",
			Title:    "Antigravity project hooks file could not be read",
			Detail:   projectErr.Error(),
		})
	} else if projectCheck.Installed {
		return nil
	}

	// User-level hooks in ~/.gemini/config/hooks.json also cover every project.
	userCheck, userErr := handleCheckHooks(adapterprotocol.HookParams{Scope: "user"})
	if userErr != nil {
		issues = append(issues, adapterprotocol.DiagnoseIssue{
			Slug:     "antigravity:hooks-invalid",
			Severity: "error",
			Title:    "Antigravity user hooks file could not be read",
			Detail:   userErr.Error(),
		})
	} else if userCheck.Installed {
		return issues
	}

	if len(issues) > 0 {
		return issues
	}
	return []adapterprotocol.DiagnoseIssue{{
		Slug:     "antigravity:hooks-missing",
		Severity: "warning",
		Title:    "ox hooks not installed for Antigravity",
		Detail:   "Antigravity hooks are not configured (.agents/hooks.json or ~/.gemini/config/hooks.json). Session recording will not start automatically.",
		Fix:      "ox integrate install --antigravity",
		FixArgv:  []string{"ox", "integrate", "install", "--antigravity"},
		FixSafe:  true,
	}}
}

func diagnoseReader(repoRoot string) []adapterprotocol.DiagnoseIssue {
	path, err := findAntigravitySession(repoRoot, "", "", "")
	if errors.Is(err, errNoTranscript) {
		return nil // no sessions recorded for this repo yet
	}
	if err != nil {
		return []adapterprotocol.DiagnoseIssue{{
			Slug:     "antigravity:session-discovery-failed",
			Severity: "warning",
			Title:    "Cannot discover recent Antigravity session",
			Detail:   err.Error(),
		}}
	}

	entries, _, err := readAntigravityFile(path)
	if err != nil {
		return []adapterprotocol.DiagnoseIssue{{
			Slug:     "antigravity:session-parse-failed",
			Severity: "error",
			Title:    "Antigravity transcript parser does not match the installed format",
			Detail:   fmt.Sprintf("Parsing %s failed: %v", path, err),
		}}
	}
	if len(entries) == 0 {
		return []adapterprotocol.DiagnoseIssue{{
			Slug:     "antigravity:session-empty",
			Severity: "error",
			Title:    "Antigravity transcript parser extracted no entries",
			Detail:   fmt.Sprintf("%s parsed cleanly but yielded zero entries.", path),
		}}
	}
	return nil
}
