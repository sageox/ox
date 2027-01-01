package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/paths"
)

// CheckSlugSetAsideFiles lists local file versions sync kept out of the way
// because they conflicted with the team's (gitutil.SetAsideDir). Sync never
// stops for one, so this is the only place a person learns about them.
const CheckSlugSetAsideFiles = "set-aside-files"

func init() {
	RegisterDoctorCheck(&DoctorCheck{
		Slug:        CheckSlugSetAsideFiles,
		Name:        "Local versions set aside",
		Category:    "Ledger Git Health",
		FixLevel:    FixLevelCheckOnly,
		Description: "Lists local file versions sync kept aside because they conflicted with the team's",
		Run:         func(bool) checkResult { return checkSetAsideFiles(managedCloneDirs()) },
	})
}

// managedCloneDirs returns this project's Ledger and every Team Context and
// Knowledge Bubble clone on its endpoint.
func managedCloneDirs() []string {
	var dirs []string
	if ledgerPath := getLedgerPath(); ledgerPath != "" {
		dirs = append(dirs, ledgerPath)
	}
	ep := endpoint.GetForProject(findGitRoot())
	for _, root := range []string{paths.TeamsDataDir(ep), paths.KBDir(ep, "")} {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue // none cloned
		}
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	return dirs
}

func checkSetAsideFiles(clones []string) checkResult {
	const name = "Local versions set aside"
	r := func(c checkResult) checkResult { c.slug = CheckSlugSetAsideFiles; return c }
	total := 0
	var lines, unreadable []string
	for _, clone := range clones {
		folders, err := gitutil.ListSetAside(clone)
		if err != nil {
			unreadable = append(unreadable, err.Error())
			continue
		}
		if len(folders) == 0 {
			continue
		}
		total += len(folders)
		lines = append(lines, fmt.Sprintf("%s (%d, newest %s)", filepath.Dir(folders[0]), len(folders), filepath.Base(folders[len(folders)-1])))
	}
	if total == 0 {
		if len(unreadable) > 0 {
			return r(SkippedCheck(name, "could not read", strings.Join(unreadable, "; ")))
		}
		return r(PassedCheck(name, "none"))
	}
	return r(WarningCheck(name, fmt.Sprintf("%d to review", total),
		"Your change and the team's conflicted. The team's version is in place and yours is kept here:\n       "+
			strings.Join(lines, "\n       ")+
			"\n       Copy back anything you still want, then delete the folder."))
}
