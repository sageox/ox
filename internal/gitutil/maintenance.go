package gitutil

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
)

// noAutoMaintenance keeps a git command from starting `git maintenance run
// --auto` when it finishes. fetch, pull, commit, merge, rebase and others
// start one, and since Git 2.54 it detaches with setsid(), drops its
// maintenance lock as it does, and so escapes the process-group kill that
// commandContext relies on. Several sync cycles then leave several repacks
// running in the same clone, each one competing with the others (#2057).
//
// maintenance.auto is the switch for that whole path, including 2.54's
// geometric repacking; gc.auto=0 would not stop it. Explicit `git
// maintenance run` and `git gc` still work.
//
// Managed clones also carry it in their own config, so git commands that
// reach them without this package's helpers start no maintenance either: a
// new clone through `git clone --config NoAutoMaintenance`, an existing one
// through DisableAutoMaintenance.
const NoAutoMaintenance = "maintenance.auto=false"

// DisableAutoMaintenance persists maintenance.auto=false into an existing
// managed clone's local config. A clone made before ox set it at clone time
// keeps whatever it had until this runs. It writes only when the local value
// is not already false.
//
// Only ox-managed clones (Ledgers, Team Contexts) belong here. A user's own
// repository keeps its maintenance settings, so both git calls drop GIT_DIR
// and its siblings: an inherited GIT_DIR wins over -C and would point them at
// whatever repository it names.
func DisableAutoMaintenance(ctx context.Context, repoPath string) error {
	env := slices.DeleteFunc(os.Environ(), isRepoLocationEntry)
	get := commandContext(ctx, "git", "-C", repoPath, "config", "--local", "--type=bool", "--get", "maintenance.auto")
	get.Env = env
	out, _ := get.Output()
	if strings.TrimSpace(string(out)) == "false" {
		return nil
	}
	set := commandContext(ctx, "git", "-C", repoPath, "config", "--local", "maintenance.auto", "false")
	set.Env = env
	if out, err := set.CombinedOutput(); err != nil {
		return fmt.Errorf("set maintenance.auto=false in %s: %w: %s", repoPath, err, strings.TrimSpace(string(out)))
	}
	return nil
}
