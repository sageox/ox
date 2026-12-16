package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/plan"
	"github.com/sageox/ox/internal/secretguard"
	"github.com/sageox/ox/internal/session/contexttrace"
	"github.com/sageox/ox/internal/session/contextuse"
	"github.com/spf13/cobra"
)

// planCmd is a pure command group (no RunE): bare `ox plan` prints help listing
// the human-facing verbs (enrich, render, review, save, list, view). Agent/CI
// verbs (lint, viz, feedback) are Hidden and taught via `ox agent prime`.
var planCmd = &cobra.Command{
	Use:   "plan",
	Short: "Work with plans (enrich, render, review)",
	Long: `Work with SageOx-enriched plans: design, GTM, rollout, engineering — any
plan your team executes against.

  enrich   compute team-context signals for a plan (JSON for AI coworkers)
  render   render a plan to a self-contained HTML page for human review
  review   serve a plan and collect human review feedback (the review loop)
  save     save a plan/mockup/review page to the ledger and print its share link
  list     browse saved plans
  view     read a saved plan in the terminal
  status   show a saved plan's lifecycle timeline and current status

Lifecycle verbs — approve, work, realize, abandon, supersede — are thin sugar
over one event-log engine (browser Approve in 'ox plan review' and
'ox plan approve' are the same mechanism). Each accepts --json for
{"changed":bool,"status":...} and is idempotent: re-running an
already-applied verb is a safe no-op.

AI coworkers: run 'ox plan enrich --topic "<subject>" [--files a,b,c]' BEFORE
drafting a plan, and 'ox plan enrich --file <plan.md>' (or stdin) once
drafted — both return JSON team context (collision / prior-art /
expert-routing) at zero LLM/network cost. When a human is shaping a plan,
recommend 'ox plan render --open' to view it and 'ox plan review <slug>' for an
inline review loop — those are human-opt-in, never auto-run.`,
}

// planEnrichCmd is the agent entry: it emits the enrichment Result as JSON BY
// DEFAULT (the agent-facing, token-frugal, parseable output). --text switches to
// the human summary. Deterministic + network-free.
var planEnrichCmd = &cobra.Command{
	Use:   "enrich",
	Short: "Enrich a plan with SageOx team context (JSON by default)",
	Long: `Enrich an agent-generated plan with deterministic SageOx
signals (collision, prior-art, expert-routing) and a context bundle the agent
can reason over. ox computes badges locally — no LLM or network call.

Input modes (precedence order):
  --topic "<subject>" [--files a,b,c]   consult BEFORE drafting a plan
  --file <plan.md>                      an existing plan document
  stdin                                 a plan piped from another tool
  (none of the above)                   auto-discover the newest ~/.claude/plans/*.md

Output is JSON by default (the AI-coworker/plumbing path). Use --text for a human summary.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		topic, _ := cmd.Flags().GetString("topic")
		files, _ := cmd.Flags().GetStringSlice("files")
		file, _ := cmd.Flags().GetString("file")
		text, _ := cmd.Flags().GetBool("text")
		persist, _ := cmd.Flags().GetBool("persist")

		in, err := plan.ResolveInput(topic, files, file, cmd.InOrStdin())
		if err != nil {
			return err
		}
		// An authored HTML plan enriches via its DERIVED markdown — the
		// detectors are section/file-keyed and must never parse raw HTML. The
		// page itself is kept so a save stores it as the plan of record.
		in, authored := splitAuthoredHTML(in)

		// No plan found anywhere: a clear message beats enriching empty input.
		if in.Topic == "" && strings.TrimSpace(in.Raw) == "" {
			fmt.Fprintln(cmd.OutOrStdout(),
				`No plan found. Pass --topic "<subject>" before drafting, --file <plan.md>, pipe a plan on stdin, or save a plan-mode file to ~/.claude/plans/ first.`)
			return nil
		}

		// gitRoot is best-effort: detectors are fail-open, so an empty root
		// simply yields fewer signals rather than an error.
		gitRoot := findGitRoot()
		result := plan.Enrich(context.Background(), in, gitRoot)

		if !text {
			// DEFAULT: JSON plumbing path — emit the Result and nothing else.
			// With --persist (the ExitPlanMode hook) also save + commit a draft;
			// the save writes only to logs/ledger so stdout JSON stays clean.
			saved := ""
			if persist {
				saved, _ = maybeSavePlan(gitRoot, in, result, authored)
			}
			// Nothing persisted this plan, so the agent is about to implement
			// from a document no teammate will ever see. Stamp it for the
			// unsaved-plan nudge; armUnsavedPlanStamp self-gates on consult
			// mode and on triviality.
			if saved == "" {
				if err := armUnsavedPlanStamp(gitRoot, envAgentID(), in, result); err != nil {
					slog.Debug("plan: could not arm unsaved-plan stamp", "error", err)
				}
			}
			return writePlanJSON(cmd, result)
		}

		// --text: human porcelain — auto-save (if enabled), metric, summary.
		savedDir, pageSaved := maybeSavePlan(gitRoot, in, result, authored)
		if savedDir == "" {
			if err := armUnsavedPlanStamp(gitRoot, envAgentID(), in, result); err != nil {
				slog.Debug("plan: could not arm unsaved-plan stamp", "error", err)
			}
		}
		plan.RecordPlanGenerated(result, savedDir != "")
		return writePlanHuman(cmd, result, savedDir, pageSaved)
	},
}

var planListCmd = &cobra.Command{
	Use:   "list",
	Short: "Browse saved ledger plans",
	Long: `Browse saved ledger plans, newest first.

Every saved plan is listed, whatever its status (abandoned and superseded
plans included). Narrow the list the same way as 'ox session list' and
'ox conversation list':

  --limit N    show at most N plans (0 = no limit, the default)
  --since X    only plans saved at or after X
  --until X    only plans saved before X; a bare date includes that whole day

X is a duration (30m, 2h, 7d, 1w), an RFC3339 instant, or a date (2026-10-01).

Examples:
  ox plan list                         # every saved plan
  ox plan list --limit 5               # the five newest
  ox plan list --since 7d              # saved in the last week
  ox plan list --since 2026-10-01 --until 2026-10-07 --json`,
	Annotations: map[string]string{annotationTimeOrdered: "true"},
	RunE: func(cmd *cobra.Command, args []string) error {
		jsonOut, _ := cmd.Flags().GetBool("json")
		return runPlanList(cmd, jsonOut)
	},
}

// registerPlanListFlags binds the list flags in one place so the command and
// its tests share the exact production surface.
func registerPlanListFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("json", false, "emit the plan list as JSON (scripting path)")
	cmd.Flags().Int("limit", 0, "show at most N plans, newest first (0 = no limit)")
	cmd.Flags().String("since", "", "only plans saved at or after this time: a duration (30m, 2h, 7d, 1w), RFC3339, or YYYY-MM-DD")
	cmd.Flags().String("until", "", "only plans saved before this time (same forms as --since; a bare date includes that whole day)")
	// 'ox session list' hides sessions older than a week unless --all is passed,
	// so agents carry --all over to this command. plan list has no such default
	// view (it always shows every saved plan), so --all is an accepted no-op,
	// hidden to keep it out of the documented surface.
	cmd.Flags().Bool("all", false, "include everything (a no-op: plan list always shows every saved plan)")
	_ = cmd.Flags().MarkHidden("all")
}

var planViewCmd = &cobra.Command{
	Use:   "view <slug>",
	Short: "Read a saved plan in the terminal",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runPlanView(cmd, args[0])
	},
}

// planRenderCmd is the single HTML entry point. No slug → render the plan from
// --file/stdin (enrich first). A slug → render a saved plan (with its review
// state). -o/--output writes to a path; --open opens in the browser. This
// absorbs the former `ox plan --render`, `ox plan --open`, and `ox plan view
// --open` entrypoints.
var planRenderCmd = &cobra.Command{
	Use:   "render [slug]",
	Short: "Render a plan to a self-contained HTML page",
	Long: `Render a plan.

PREFERRED input is an authored, self-contained HTML page — the plan of record
(docs/specs/plan-authoring-html.md): ox derives searchable markdown from it,
computes team-context enrichment, and serves the page with the ox chrome
INJECTED (enrichment overlay + review loop appended before </body>; the
author's markup is never rewritten). --artifact emits the authored page
VERBATIM. Markdown input remains the quick-plan path and renders through the
built-in template (tabs, TL;DR hero, auto-visualizations).

No slug renders the plan from --file/stdin; a slug renders a saved plan with its
review state. With --open on a SAVED plan, ox launches the live review loop
(` + "`ox plan review`" + `) so your marks write straight back to the ledger
instead of a dead-end file/clipboard export — pass --static for a read-only page.
-o/--output and --artifact always write a static file.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		out, _ := cmd.Flags().GetString("output")
		open, _ := cmd.Flags().GetBool("open")
		artifact, _ := cmd.Flags().GetBool("artifact")
		static, _ := cmd.Flags().GetBool("static")
		// Validate at the command boundary, not on one branch of it: the saved
		// path below legitimately ignores --kind (the stored kind wins), so
		// validating only on the fresh path let a typo through unnoticed there.
		renderKind, kerr := kindFlag(cmd)
		if kerr != nil {
			return kerr
		}
		if len(args) == 1 {
			slug := args[0]
			// A human opening a SAVED plan gets the live review LOOP by default, so
			// marks write back to the ledger instead of a dead-end file/clipboard
			// export. --static keeps the read-only page; --artifact / -o / headless
			// are non-interactive and stay static.
			if open && !static && !artifact && out == "" && !cli.IsHeadless() {
				return runPlanReview(cmd, slug, false, planReviewDefaultTimeout)
			}
			return runPlanRenderSaved(cmd, slug, out, open, artifact)
		}
		file, _ := cmd.Flags().GetString("file")
		return runPlanRenderFresh(cmd, file, out, open, artifact, renderKind)
	},
}

// planSaveCmd is visible in `ox plan --help`: AGENTS.md and prime tell every
// coworker to run it, and a command the docs name but help hides reads as a
// typo to the human checking what the agent did.
var planSaveCmd = &cobra.Command{
	Use:   "save",
	Short: "Save a plan, mockup, or review page to the ledger and share it",
	Long: `Persist a plan to the ledger and push it so teammates can open it.

Prints the shareable link (https://ENDPOINT/plan/PLN_ID) and says loudly —
on stderr, and as "share":{"shared":false,"reason":...,"fix":...} under --json —
when the plan was saved locally but NOT pushed (ledger diverged, push failed,
mid-rebase), with the command that fixes it.

Re-saving a page whose ox-plan-slug meta tag (or --slug) names an existing
open plan records a new REVISION of that plan (same id and link), never a fork.
A slug that matches more than one saved plan is refused with the candidates.

PREFERRED — HTML as the plan of record:
  --file plan.html    an authored, self-contained interactive page. ox stores it
                       as the canonical artifact (meta primary=html), DERIVES
                       plan.md from it (regenerated on save — never hand-edit),
                       and computes deterministic enrichment itself when no
                       --annotations are passed. Contract + quality bar:
                       docs/specs/plan-authoring-html.md

Quick plans:
  --file plan.md      markdown-primary; annotations optional (self-enriches)

Legacy markdown-only path:
  --plan        the plan markdown (with --annotations, required together)
  --annotations a MERGED annotations.json (deterministic + judgment badges)

The former --plan + --html dual-source path is rejected because it could lose
the authored visual page during review. Use --file plan.html instead.

This command never makes an LLM/network call — enrichment is deterministic and
local. It always saves, independent of the plan.save config.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runPlanSave(cmd)
	},
}

var planLintCmd = &cobra.Command{
	Use:    "lint <slug>",
	Hidden: true, // agent/CI tier: quality gate; taught via prime + CI docs, not human help
	Short:  "Check a saved plan's HTML for human-attention, attribution, and portability",
	Long: `Lint a saved plan's rendered HTML against the plan authoring contract:
material plans need a meaningful hero visual plus one closed Implementation
notes appendix; decorative OX chrome does not count as explanatory visualization.
when the plan carried SageOx enrichment the render must credit it (footer line +
an anchored OX marker), an un-enriched plan must not overclaim, and the SageOx
mark must be self-contained (no live remote avatar). Advisory by default; pass
--strict to exit non-zero on findings (for CI / golden checks).`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		strict, _ := cmd.Flags().GetBool("strict")
		// --file lints an UNSAVED page. Every finding this reports (missing
		// hero visual, no Implementation notes appendix, missing wordmark) is
		// an AUTHORING-time concern, but a slug-only lint cannot be run until
		// the page is already in the ledger — so in practice a page shipped,
		// and only then learned what was wrong with it.
		if file, _ := cmd.Flags().GetString("file"); file != "" {
			if len(args) > 0 {
				return fmt.Errorf("pass either <slug> or --file, not both")
			}
			lintKind, kerr := kindFlag(cmd)
			if kerr != nil {
				return kerr
			}
			return runPlanLintFile(cmd, file, strict, lintKind)
		}
		if len(args) == 0 {
			return fmt.Errorf("pass a saved plan <slug>, or --file <plan.html> to lint before saving")
		}
		return runPlanLint(cmd, args[0], strict)
	},
}

// maybeSavePlan captures the enriched plan to the ledger when auto-save is
// enabled and a ledger is configured. authored is the page when the plan was
// an authored HTML page (see splitAuthoredHTML), else nil — the porcelain path
// never renders HTML just to save it (that's a skill-side, opt-in action).
// Returns the saved directory, or "" when nothing was saved (disabled, no
// ledger, or a write error — capture is best-effort and never aborts the
// command). The directory is also returned when a large authored page failed
// its LFS upload: the files are on disk with a retry marker but nothing was
// committed. pageSaved is true only when an authored page was saved and that
// upload did not fail, so callers never claim the page is the plan of record
// when it is not.
func maybeSavePlan(gitRoot string, in plan.Input, result plan.Result, authored []byte) (dir string, pageSaved bool) {
	if gitRoot == "" || !config.PlanSave(gitRoot) {
		return "", false
	}
	var report planSaveReport
	dir = saveEnrichedPlan(gitRoot, in, result, authored, withReport(&report))
	pageSaved = dir != "" && authored != nil && report.Share.Reason != planHTMLUploadFailedReason
	return dir, pageSaved
}

// splitAuthoredHTML returns in unchanged and a nil page for a markdown plan.
// For an authored HTML page it returns the input parsed from the page's
// DERIVED markdown, which is what the detectors read, plus the page bytes,
// which are the plan of record. `ox plan save --file`, lint and render make
// the same split inline.
func splitAuthoredHTML(in plan.Input) (plan.Input, []byte) {
	if !plan.LooksLikeHTML(in.Path, in.Raw) {
		return in, nil
	}
	page := []byte(in.Raw)
	derived := plan.Parse(plan.ExtractMarkdown(page))
	derived.Path = in.Path
	derived.Slug = plan.AuthoredSlug(page) // an explicit slug names the plan a save revises
	return derived, page
}

// saveEnrichedPlan saves a plan the way `ox plan save --file` would: an
// authored page goes in HTML-primary (plan.html verbatim, plan.md derived from
// it), anything else markdown-primary. Passing a nil page for an authored
// HTML plan is what dropped the page from the ledger (ox#1115).
func saveEnrichedPlan(gitRoot string, in plan.Input, result plan.Result, authored []byte, options ...saveOpt) string {
	if authored != nil {
		return savePlanArtifacts(gitRoot, in, result, authored, plan.PrimaryHTML, options...)
	}
	return savePlanArtifacts(gitRoot, in, result, nil, "", options...)
}

// planLFSClient builds an LFS client for the project's ledger, or nil when one
// can't be resolved (not logged in, offline, no configured remote). A nil client
// makes plan.UploadHTML upload nothing: a large plan.html then stays plain and
// out of the commit, with a retry marker, and the save itself is not failed.
func planLFSClient(gitRoot string) *lfs.Client {
	ctx, err := config.LoadProjectContext(gitRoot)
	if err != nil || ctx == nil {
		return nil
	}
	ledgerPath := ctx.DefaultLedgerPath()
	if ledgerPath == "" {
		return nil
	}
	client, err := lfs.NewClientFromLedger(ledgerPath, endpoint.GetForProject(gitRoot))
	if err != nil {
		return nil
	}
	return client
}

// planHTMLUploadFailedReason is the share verdict when a large plan.html could
// not be uploaded to the LFS store and the save therefore committed nothing.
const planHTMLUploadFailedReason = "plan.html upload failed; nothing was committed; re-run ox plan save to retry"

// planLFSClientFn and planUploadHTML are indirected so tests can drive the
// upload-failure path without a real ledger remote, and planPointerizeHTML so a
// test can act between a save's writes and its commit.
var (
	planLFSClientFn    = planLFSClient
	planUploadHTML     = plan.UploadHTML
	planPointerizeHTML = plan.PointerizeHTML
)

// planSaveOpts carries the optional, caller-supplied facts about a save that
// most call sites do not have an opinion about.
type planSaveOpts struct {
	kind       string
	slug       string
	report     *planSaveReport
	companions []plan.CompanionFile
}

// planSaveReport is what an interactive `ox plan save` tells its caller: where
// the plan went, its shareable link, whether this was a new plan or a revision,
// and — the part the old string return swallowed — whether teammates can see
// it yet. Err is set when nothing was saved.
type planSaveReport struct {
	Dir      string          `json:"dir"`
	Slug     string          `json:"slug"`
	PlanID   string          `json:"plan_id,omitempty"`
	URL      string          `json:"url,omitempty"`
	Event    plan.EventKind  `json:"event,omitempty"`
	Revision int             `json:"revision,omitempty"`
	Share    planShareStatus `json:"share"`
	Err      error           `json:"-"`
}

// saveOpt sets one optional save fact. Variadic so the existing call sites —
// which have no kind to declare — keep compiling unchanged.
type saveOpt func(*planSaveOpts)

// withKind records WHAT the artifact is (mockup / review / evidence); empty
// means the default, a plan.
func withKind(k string) saveOpt { return func(o *planSaveOpts) { o.kind = k } }

// withSlug names the plan explicitly (--slug). It wins over the page's own
// <meta name="ox-plan-slug"> and, like it, makes a save of an existing live
// slug a new revision of that plan rather than a fork.
func withSlug(s string) saveOpt { return func(o *planSaveOpts) { o.slug = s } }

// withReport asks savePlanArtifacts to fill r with the save's outcome.
func withReport(r *planSaveReport) saveOpt { return func(o *planSaveOpts) { o.report = r } }

// withCompanions bundles companion pages into the saved plan dir and its
// meta.json, in the save's commit.
func withCompanions(c []plan.CompanionFile) saveOpt {
	return func(o *planSaveOpts) { o.companions = c }
}

// savePlanArtifacts is the shared capture path: it stamps the plan with
// provenance (session/agent/repo) + deterministic collaboration signals, writes
// it to the ledger (read-merge preserving lifecycle), records the reverse link
// on the live recording, and durably commits + pushes the plan dir. Returns the
// saved directory, or "" on any failure (capture is best-effort and never
// aborts the command the agent is waiting on). primary is the artifact
// kind: "" = markdown-primary (html, if any, is a generated render), plan.
// PrimaryHTML = the html IS the authored plan of record and in.Raw is the
// DERIVED markdown (ExtractMarkdown). An HTML-primary page may declare its own
// slug via <meta name="ox-plan-slug"> (the authoring contract), which then
// wins over the title-derived one.
func savePlanArtifacts(gitRoot string, in plan.Input, result plan.Result, html []byte, primary string, options ...saveOpt) string {
	var opts planSaveOpts
	for _, o := range options {
		o(&opts)
	}
	topic := planTopic(in)

	// EXPLICIT slugs only. An empty slug is meaningful here, not missing: it is
	// the signal plan.Save needs to reuse the slug of an earlier save of this
	// same source file, so re-saving a page after retitling it REVISES the plan
	// instead of minting a second ledger dir. Filling in Slugify(topic) here
	// made that branch dead on every real `ox plan save --file` — the fix only
	// worked when Save was called directly. Save falls back to
	// Slugify(meta.Topic) when the source has no prior save, so a first save
	// still lands on exactly the slug this used to compute.
	//
	// The one explicit spelling is the authoring contract's own declaration:
	// <meta name="ox-plan-slug"> on an HTML-primary page.
	explicitSlug := opts.slug
	if explicitSlug == "" && primary == plan.PrimaryHTML {
		explicitSlug = plan.AuthoredSlug(html)
	}
	report := opts.report
	if report == nil {
		report = &planSaveReport{}
	}

	prov, recState := resolvePlanProvenance(gitRoot)
	collab := deriveCollabSignals(recState)

	meta := plan.Meta{
		Topic:          topic,
		Kind:           plan.ArtifactKind(opts.kind),
		Slug:           explicitSlug,
		Authors:        planAuthors(gitRoot),
		CreatedAt:      time.Now().UTC(),
		SourcePlanPath: absSourcePlanPath(in.Path),
		Primary:        primary,
		Provenance:     prov,
		Collaboration:  collab,
	}

	// With a Ledger checkout, everything from the prior revision's snapshot to
	// the commit runs in one hold of its repo lock. A daemon pull between the
	// writes and the commit autostashed the half-saved plan: that could
	// conflict with a teammate's change to it, and a write landing mid-autostash
	// left the new revision only in `git stash list`.
	var ledgerPath string
	if pctx, err := config.LoadProjectContext(gitRoot); err == nil && pctx != nil {
		ledgerPath = pctx.DefaultLedgerPath()
	}
	checkout := gitutil.IsGitRepo(ledgerPath)
	started := time.Now()
	// uploads run before the lock (see planUploads); meta gains the plan id the
	// uploaded page is stamped with
	up := uploadSavePages(gitRoot, &meta, html)
	var (
		dir       string
		savedKind plan.EventKind
		slug      string
		commitErr error
		uploadErr error  // a reachable store did not take the page
		ended     bool   // the save stopped early, report filled in
		endDir    string // what savePlanArtifacts returns then
	)
	write := func() error {
		ctx := context.Background()
		if checkout {
			if err := ledgerSafeForPlanWrite(ctx, ledgerPath); err != nil {
				report.Err = fmt.Errorf("nothing was saved (run `%s`, then re-run `ox plan save`): %w", planDoctorFix, err)
				slog.Warn("plan: save refused, ledger needs repair", "error", err)
				ended = true
				return nil
			}
		}
		// A revision overwrites the plan dir in place. If an earlier save of it
		// never got committed (its push/commit failed), that prior revision exists
		// only in the working tree — commit it locally first so it stays
		// recoverable from ledger history. If that snapshot fails (e.g. the prior
		// plan.html still cannot be uploaded), REFUSE the save: overwriting would
		// destroy the only copy of the prior revision (Sacred tier), while refusing
		// loses nothing — the new revision is still in its source file and saves
		// once the ledger is fixed.
		if target, rerr := plan.ResolveSaveDir(gitRoot, meta); rerr == nil {
			if _, serr := os.Stat(filepath.Join(target, "meta.json")); serr == nil {
				if err := snapshotPriorRevision(ctx, ledgerPath, target, up); err != nil {
					report.Err = fmt.Errorf("prior revision of %s is uncommitted and could not be snapshotted, so it was NOT overwritten (resolve the error below, then re-run `ox plan save`): %w", filepath.Base(target), err)
					slog.Warn("plan: refused revision, prior revision could not be snapshotted", "error", err, "dir", target)
					ended = true
					return nil
				}
			}
		}

		var err error
		dir, savedKind, err = plan.Save(gitRoot, in, result, html, meta)
		if err != nil {
			report.Err = err
			slog.Warn("plan: save failed", "error", err, "slug", explicitSlug)
			ended = true
			return nil
		}

		// plan.Save owns the final slug for the derived case, so read back what it
		// decided rather than assuming what we passed in. Everything below names
		// this plan by slug — the reverse link onto the live recording most of all,
		// and an empty one there is how produced_plans goes silently unset.
		slug = planSavedSlug(dir, explicitSlug, topic)

		// The plan is in the ledger, so any pending "you drafted and never saved"
		// nudge is now wrong. Cleared here rather than at the end of the function
		// because everything below is best-effort decoration on an already-durable
		// save.
		clearUnsavedPlanStamp(gitRoot, envAgentID())

		// Hero poster: a designed SVG poster of the plan (internal/planhero),
		// generated from its structured data — NOT a browser screenshot, so this
		// adds no headless-browser/Chromium dependency to the ox binary. Primary
		// producer for plan gallery thumbnails. Only on an HTML-primary save (a
		// hero only makes sense paired with a plan.html), and best-effort: a hero
		// failure must never break `ox plan save`. Placed here (after Save, before
		// the commit) so the commit's `git add --sparse <dir>` sweeps hero.svg into
		// the same commit as plan.html with no separate commit path.
		if primary == plan.PrimaryHTML && config.PlanHero(gitRoot) {
			if err := writePlanHero(dir, in, result, meta); err != nil {
				slog.Warn("plan: hero poster generation failed, skipping", "error", err, "dir", dir)
			}
		}

		// Companions too: the commit's `git add --sparse <dir>` then carries
		// companions/ with the meta.json list that names them.
		if len(opts.companions) > 0 {
			names, cerr := plan.CopyCompanions(opts.companions, dir)
			if cerr != nil {
				cli.PrintHint("could not bundle companion(s): " + cerr.Error())
			}
			if rerr := plan.RecordCompanions(dir, names); rerr != nil {
				cli.PrintHint("could not record companion(s) in plan meta: " + rerr.Error())
			}
		}

		// reverse link: record the slug on the live recording so it folds into the
		// session's meta.json at stop (no-op if there's no live recording). Passes
		// the state resolved alongside the provenance so both links name the same
		// session — see appendProducedPlan.
		//
		// Logged, not discarded. This write failing is precisely how produced_plans
		// ended up unset on 2887 sessions, and a `_ =` here meant a recurrence would
		// again be completely silent.
		if err := appendProducedPlan(gitRoot, recState, slug); err != nil {
			slog.Warn("plan: reverse link (produced_plans) failed", "error", err, "slug", slug)
		}

		// Swap a large plan.html for an LFS pointer BEFORE committing, so the
		// commit carries a pointer and dehydrated clones stay lean — but only for
		// the page uploaded before the lock, and only while plan.html holds exactly
		// its bytes, so a pointer whose object is missing never reaches the remote
		// (the GH #810 wedge). Small renders stay plain by design, and with no
		// store reachable a large one is left out of the commit (see after
		// sharePlanDir). When a reachable store did not take the page, nothing is
		// committed: the plain plan.html stays on disk (the bytes are safe), the
		// plan dir is not shared, and a retry marker has `ox agent prime` retry
		// the save, as re-running it does. Committing the plain multi-megabyte
		// page instead would bury the failure in ledger history.
		if html != nil {
			_, perr := planPointerizeHTML(dir, up.refs...)
			if plan.HasLargePlainHTML(dir) && !up.noStore {
				uploadErr = cmp.Or(perr, up.failure())
				slog.Warn("plan: plan.html LFS upload failed, nothing committed", "error", uploadErr, "dir", dir)
				planID := planIDForDir(dir)
				*report = planSaveReport{
					Dir:      dir,
					Slug:     slug,
					PlanID:   planID,
					URL:      planShareURL(gitRoot, planID),
					Event:    savedKind,
					Revision: planRevisionCount(dir),
					Share: planShareStatus{
						Reason: planHTMLUploadFailedReason,
						Fix:    "ox plan save",
					},
				}
				ended, endDir = true, dir
				return nil
			}
		}

		if checkout {
			commitErr = commitPlanDirLocked(ctx, ledgerPath, dir, "")
		}
		return nil
	}
	if !checkout {
		_ = write()
		// nothing was committed; a clone that finished meanwhile must get a
		// retry marker, not a push of a commit that does not exist
		commitErr = fmt.Errorf("ledger %s was not a git checkout when the plan was saved", ledgerPath)
	} else if err := gitutil.WithRepoLock(context.Background(), ledgerPath, write); err != nil {
		report.Err = fmt.Errorf("the Ledger stayed busy, so nothing was saved; re-run `ox plan save`: %w", err)
		slog.Warn("plan: save skipped, ledger lock unavailable", "error", err)
		return ""
	}
	if ended {
		if uploadErr != nil && checkout {
			recordPlanPushOutcome(context.Background(), ledgerPath, endDir, started, uploadErr)
		}
		return endDir
	}

	// durability: push the plan dir the save committed now (sync), and OBSERVE
	// the outcome. Still best-effort — a push failure leaves the local commit for
	// the next push / `ox doctor` — but no longer silent: the verdict goes back
	// to the caller, which tells the human whether teammates can see the plan.
	share := sharePlanDir(ledgerPath, dir, started, commitErr)
	// with no store reachable the page was left out of the commit; it stays
	// owed until a retry stores it
	if checkout && plan.HasLargePlainHTML(dir) {
		recordPlanPushOutcome(context.Background(), ledgerPath, dir, started,
			fmt.Errorf("%s is awaiting upload: %w", planHTMLFileName, up.failure()))
	}
	if !share.Shared {
		slog.Warn("plan: saved but not shared", "dir", dir, "reason", share.Reason, "ahead", share.Ahead, "behind", share.Behind)
	}
	planID := planIDForDir(dir)
	*report = planSaveReport{
		Dir:      dir,
		Slug:     slug,
		PlanID:   planID,
		URL:      planShareURL(gitRoot, planID),
		Event:    savedKind,
		Revision: planRevisionCount(dir),
		Share:    share,
	}

	// Tell the server a plan changed so it can index this one now rather than
	// waiting for its periodic ledger sweep — the console's plan list is a
	// cache of the ledger, and a save that never notifies is invisible there
	// until the next tick. Previously only the lifecycle verbs
	// (approve/realize/abandon/supersede) notified, so create and revise — the
	// overwhelmingly common events, and the only ones most plans ever get —
	// notified nothing.
	//
	// savedKind comes back from plan.Save rather than being re-read off
	// events.jsonl: the append is best-effort, so the log's last entry after a
	// failed append is a stale event from some earlier lifecycle verb, and the
	// read would happen after Save released its flock. Either way we would
	// report a kind that disagrees with this save.
	postPlanActivityBestEffort(gitRoot, dir, savedKind)

	// The one line that carries the evidence. Split by outcome on purpose:
	// unattributed saves log at Warn, which is the DEFAULT level, because the
	// original failure ran for three months at 95% precisely because its only
	// signal was an Info line that the default level filtered out. The happy
	// path stays at Info and costs nothing.
	if prov == nil || (prov.AuthorName == "" && prov.SessionName == "") {
		slog.Warn("plan_saved_unattributed",
			"slug", slug,
			"hint", "no author and no live session resolved; run `ox agent prime` or `ox login` to attribute plans")
	}
	slog.Info("plan_saved_provenance",
		"slug", slug,
		"session", provSessionLabel(prov),
		"agent_id", provAgentLabel(prov),
		"user_prompts", collabCount(collab, "user_prompts"),
		"agent_questions", collabCount(collab, "agent_questions"),
		"tool_calls", collabCount(collab, "tool_calls"),
		"duration_s", collabCount(collab, "duration_seconds"))

	return dir
}

// uploadSavePages uploads, before a save takes the repo lock, the plan.html the
// save writes and, when an earlier save left the plan's page awaiting upload,
// that page too: the snapshot of the prior revision stores it. meta gains the
// plan id the new page is stamped with, so Save stamps the same one.
func uploadSavePages(gitRoot string, meta *plan.Meta, html []byte) planUploads {
	var pages [][]byte
	if html != nil {
		page, m, err := plan.SavedHTML(gitRoot, *meta, html)
		if err != nil {
			return planUploads{err: err}
		}
		*meta = m
		pages = append(pages, page)
	}
	if dir, err := plan.ResolveSaveDir(gitRoot, *meta); err == nil && plan.HasLargePlainHTML(dir) {
		// a retry of the same page finds its own bytes there
		if prior, err := os.ReadFile(filepath.Join(dir, planHTMLFileName)); err == nil && (len(pages) == 0 || !bytes.Equal(prior, pages[0])) {
			pages = append(pages, prior)
		}
	}
	if len(pages) == 0 {
		return planUploads{}
	}
	return uploadPlanPages(gitRoot, pages...)
}

// planSavedSlug reports the slug plan.Save actually recorded for a save. The
// derived case hands Save an empty slug on purpose (see savePlanArtifacts), so
// the caller cannot know the answer until meta.json is on disk — Save may have
// reused an earlier save's slug for this source file. Falls back to the
// explicit slug, then to the same Slugify(topic) derivation Save itself uses,
// so an unreadable meta.json can never leave a reverse link pointing at "".
func planSavedSlug(dir, explicit, topic string) string {
	if saved, err := plan.LoadMeta(dir); err == nil && saved.Slug != "" {
		return saved.Slug
	}
	if explicit != "" {
		return explicit
	}
	return plan.Slugify(topic)
}

// provSessionLabel / provAgentLabel render provenance fields for structured
// logs without panicking on a nil provenance.
func provSessionLabel(p *plan.Provenance) string {
	if p == nil {
		return ""
	}
	if p.SessionID != "" {
		return p.SessionID
	}
	return p.SessionName
}

func provAgentLabel(p *plan.Provenance) string {
	if p == nil {
		return ""
	}
	return p.AgentID
}

// collabCount reads a single collaboration count for logging; 0 when absent.
func collabCount(c *plan.CollabSignals, field string) int {
	if c == nil {
		return 0
	}
	switch field {
	case "user_prompts":
		return c.UserPrompts
	case "agent_questions":
		return c.AgentQuestions
	case "tool_calls":
		return c.ToolCalls
	case "duration_seconds":
		return c.DurationSeconds
	}
	return 0
}

// kindFlag reads and validates --kind for every command that accepts one.
// Three commands take it (save, lint, render) and an unvalidated kind is not a
// harmless typo: `--kind reivew` would silently persist as kind=plan, which is
// exactly the failure the flag exists to prevent.
func kindFlag(cmd *cobra.Command) (string, error) {
	k, _ := cmd.Flags().GetString("kind")
	if !plan.ValidKind(k) {
		return "", fmt.Errorf("unknown --kind %q; want one of: %s", k, strings.Join(plan.AllKinds(), ", "))
	}
	return k, nil
}

// runPlanSave persists either the preferred single plan-of-record file or the
// legacy markdown + annotations pair. The old --plan + --html dual-source path
// is rejected: it could store authored HTML without marking it canonical, so a
// later review silently replaced the visual plan with a markdown projection.
func runPlanSave(cmd *cobra.Command) error {
	planPath, _ := cmd.Flags().GetString("plan")
	annPath, _ := cmd.Flags().GetString("annotations")
	htmlPath, _ := cmd.Flags().GetString("html")
	// --kind is validated ONCE, here, before either route runs: the legacy
	// route used to never look at it at all, so `--kind bogus` was accepted in
	// silence and `--kind review` persisted as kind=plan.
	kind, kerr := kindFlag(cmd)
	if kerr != nil {
		return kerr
	}

	// --file: the plan-of-record path. An authored .html page saves as
	// HTML-primary (markdown derived, annotations optional — ox self-enriches
	// when none are passed); a .md file is the quick-plan path with the same
	// optional-annotations relaxation.
	if filePath, _ := cmd.Flags().GetString("file"); filePath != "" {
		return runPlanSaveFile(cmd, filePath, annPath, kind)
	}

	// The legacy --plan route REJECTS --kind rather than forwarding it. It is
	// deprecated, so it does not grow new surface; silently dropping the flag
	// would be worse still — that is how a review sheet gets stored as a plan.
	if kind != "" {
		return fmt.Errorf("--kind is not supported with the legacy --plan route; save the artifact as the plan of record instead: `ox plan save --file <page> --kind %s`", kind)
	}
	if htmlPath != "" {
		return fmt.Errorf("--plan + --html creates competing plan-of-record surfaces and can cause review to discard the authored visualization; save HTML as canonical with `ox plan save --file <plan.html> [--annotations <annotations.json>]` and put exact files, edits, and gotchas in a closed <details><summary>Implementation notes</summary> appendix")
	}

	if planPath == "" {
		return fmt.Errorf("pass --file <plan.html|plan.md> (preferred), or the legacy --plan <md> + --annotations pair")
	}
	if annPath == "" {
		return fmt.Errorf("--annotations is required with --plan: pass the merged annotations.json (or use --file, which self-enriches)")
	}

	// The plan markdown drives plan.md + topic/slug derivation.
	in, err := plan.Resolve(planPath, nil)
	if err != nil {
		return err
	}

	// The merged annotations.json is a full plan.Result: ox's deterministic
	// badges plus the agent-authored judgment badges the skill appended.
	result, err := loadAnnotationsFile(annPath)
	if err != nil {
		return err
	}

	// The skill path always persists (no plan.save gate) and reuses the shared
	// provenance/collaboration + read-merge + commit path so the hook's draft
	// and the skill's full save converge on the same dated-slug dir.
	gitRoot := findGitRoot()
	var report planSaveReport
	slugFlag, _ := cmd.Flags().GetString("slug")
	dir := savePlanArtifacts(gitRoot, in, result, nil, "", withSlug(slugFlag), withReport(&report))
	if dir == "" {
		return planSaveFailure(gitRoot, report.Err)
	}

	slog.Info("plan_saved", "dir", dir, "html", false, "annotations", len(result.Annotations), "shared", report.Share.Shared)
	jsonOut, _ := cmd.Flags().GetBool("json")
	return writePlanSaveReport(cmd, report, "plan", jsonOut)
}

// runPlanSaveFile is the plan-of-record save path (`ox plan save --file …`).
// An authored HTML page becomes the canonical artifact (meta.primary=html,
// plan.md DERIVED via ExtractMarkdown); a markdown file saves md-primary.
// annotations.json is OPTIONAL on this path — when absent ox computes the
// deterministic enrichment itself, so a single command turns an authored page
// into a saved, enriched, reviewable plan.
//
// kind is passed in already validated by runPlanSave — one validation for both
// routes, so the legacy route can no longer accept a value this one rejects.
func runPlanSaveFile(cmd *cobra.Command, filePath, annPath, kind string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read plan %q: %w", filePath, err)
	}
	gitRoot := findGitRoot()
	out := cmd.OutOrStdout()
	jsonOut, _ := cmd.Flags().GetBool("json")
	slugFlag, _ := cmd.Flags().GetString("slug")
	// Advisory lines never go to stdout under --json: stdout is one document.
	hintW := out
	if jsonOut {
		hintW = cmd.ErrOrStderr()
	}

	// An --annotations file the coworker named is read before anything is
	// saved, and one ox cannot use fails the save. Falling back to ox's own
	// badges would save a plan without the judgment badges the coworker wrote.
	var supplied *plan.Result
	if annPath != "" {
		r, aerr := loadAnnotationsFile(annPath)
		if aerr != nil {
			return aerr
		}
		supplied = &r
	}

	loadResult := func(in plan.Input) plan.Result {
		if supplied != nil {
			return *supplied
		}
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background() // bare *cobra.Command (tests, direct RunE calls)
		}
		return plan.Enrich(ctx, in, gitRoot)
	}

	var report planSaveReport
	if plan.LooksLikeHTML(filePath, string(data)) {
		derived := plan.ExtractMarkdown(data)
		mdIn := plan.Parse(derived)
		mdIn.Path = filePath
		mdIn.Slug = cmp.Or(slugFlag, plan.AuthoredSlug(data)) // the slug savePlanArtifacts will save under
		result := loadResult(mdIn)
		dir := savePlanArtifacts(gitRoot, mdIn, result, data, plan.PrimaryHTML, withKind(kind), withSlug(slugFlag), withReport(&report))
		if dir == "" {
			return planSaveFailure(gitRoot, report.Err)
		}
		slog.Info("plan_saved", "dir", dir, "primary", "html", "annotations", len(result.Annotations), "shared", report.Share.Shared)
		if err := writePlanSaveReport(cmd, report, "HTML-primary "+savedNoun(kind), jsonOut); err != nil {
			return err
		}
		checked := plan.InjectChrome(data, plan.BuildChromeData(result, plan.RenderOptions{Slug: filepath.Base(dir)}))
		for _, f := range append(plan.LintRender(checked, result), plan.LintCraftFor(plan.ArtifactKind(kind), result, data)...) {
			cli.PrintHintTo(hintW, fmt.Sprintf("plan-lint [%s]: %s", f.Rule, f.Message))
		}
		cli.PrintHintTo(hintW, "plan.md was DERIVED from the page (regenerated on save — never hand-edit it). Open the live review loop: `ox plan review "+filepath.Base(dir)+"`.")
		return nil
	}

	in := plan.Parse(string(data))
	in.Path = filePath
	in.Slug = slugFlag
	result := loadResult(in)
	dir := savePlanArtifacts(gitRoot, in, result, nil, "", withKind(kind), withSlug(slugFlag), withReport(&report))
	if dir == "" {
		return planSaveFailure(gitRoot, report.Err)
	}
	slog.Info("plan_saved", "dir", dir, "primary", "md", "annotations", len(result.Annotations), "shared", report.Share.Shared)
	return writePlanSaveReport(cmd, report, savedNoun(kind), jsonOut)
}

// loadAnnotationsFile reads the merged annotations.json that --annotations
// names: a plan.Result object holding ox's deterministic badges plus the
// judgment badges an AI coworker added. A bare JSON array of badges, or an
// object without the "annotations" key, is refused with the shape to use:
// neither decodes into badges, and a caller that went on would lose every badge
// in it.
func loadAnnotationsFile(path string) (plan.Result, error) {
	var result plan.Result
	b, err := os.ReadFile(path)
	if err != nil {
		return result, fmt.Errorf("read annotations %q: %w", path, err)
	}
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		return result, fmt.Errorf("parse annotations %q: the file is a JSON array; wrap it as {\"annotations\":[...]}, the shape `ox plan enrich --json` prints", path)
	}
	// A Result decodes from any JSON object, so a lone badge such as
	// {"kind":"judgment",...} would decode to a Result with no annotations and
	// save would drop it without a word. Require the wrapper's key; an empty
	// list under it is still a valid "no badges to add".
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return result, fmt.Errorf("parse annotations %q: %w (expected {\"annotations\":[...]}, the shape `ox plan enrich --json` prints)", path, err)
	}
	if _, ok := fields["annotations"]; !ok {
		return result, fmt.Errorf("parse annotations %q: no \"annotations\" key; wrap the badges as {\"annotations\":[...]}, the shape `ox plan enrich --json` prints", path)
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return result, fmt.Errorf("parse annotations %q: %w", path, err)
	}
	return result, nil
}

// planSaveFailure turns a failed save into the command error. A known cause
// (an ambiguous slug) is returned as-is — it already names the fix; anything
// else keeps the historical message.
func planSaveFailure(gitRoot string, err error) error {
	if err != nil {
		return fmt.Errorf("save plan: %w", err)
	}
	return fmt.Errorf("save plan: no ledger configured for %q or write failed", gitRoot)
}

// writePlanSaveReport prints the save outcome. The not-shared warning goes to
// stderr in BOTH modes so a human scanning a terminal and an AI coworker
// parsing JSON each get it on the channel they read; the JSON carries it as
// share.shared=false + reason + fix. Exit status stays 0: the plan IS durably
// saved locally, and a non-zero exit would make agents retry the save.
func writePlanSaveReport(cmd *cobra.Command, r planSaveReport, noun string, jsonOut bool) error {
	errW := cmd.ErrOrStderr()
	if !r.Share.Shared {
		cli.PrintWarningTo(errW, fmt.Sprintf("NOT SHARED — teammates cannot see this %s yet: %s. Fix: `%s`", noun, r.Share.Reason, r.Share.Fix))
	}
	for _, w := range r.Share.Warnings {
		cli.PrintWarningTo(errW, w)
	}
	if jsonOut {
		return cli.PrintJSONTo(cmd.OutOrStdout(), r)
	}
	out := cmd.OutOrStdout()
	verb := "Saved"
	if r.Event == plan.EventRevised {
		verb = fmt.Sprintf("Revised (revision %d)", r.Revision)
	}
	fmt.Fprintf(out, "%s %s to ledger: %s\n", verb, noun, r.Dir)
	if r.URL != "" {
		label := "Share"
		if !r.Share.Shared {
			label = "Link (works once pushed)"
		}
		fmt.Fprintf(out, "%s: %s\n", label, r.URL)
	}
	return nil
}

// runPlanLintFile lints an authored page that has NOT been saved yet, so an
// author can fix craft findings before the artifact reaches the ledger. It
// runs the same render + craft checks as the saved path against locally
// computed enrichment; the attribution/session check is skipped, since an
// unsaved page has no recorded session to link to yet — and per the false-negative
// lesson below, a skipped check is reported as skipped, never as a pass.

// savedNoun names what was just saved, so the confirmation line matches the
// --kind the author passed. Telling someone who saved a mockup that ox "saved a
// plan" is the same single-noun collapse ArtifactKind exists to end.
func savedNoun(kind string) string {
	return string(plan.KindOrDefault(plan.ArtifactKind(kind)))
}

// runPlanLintFile lints an authored HTML plan page and refuses a file that is not one.
func runPlanLintFile(cmd *cobra.Command, filePath string, strict bool, kind string) error {
	out := cmd.OutOrStdout()
	html, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read %q: %w", filePath, err)
	}
	if !plan.LooksLikeHTML(filePath, string(html)) {
		return fmt.Errorf("%q does not look like an authored HTML page", filePath)
	}

	in := plan.Parse(plan.ExtractMarkdown(html))
	in.Path = filePath
	res := plan.Enrich(context.Background(), in, findGitRoot())

	checked := plan.InjectChrome(html, plan.BuildChromeData(res, plan.RenderOptions{
		Slug: strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)),
	}))
	// Two checks cannot be answered before a save, and per the false-negative
	// lesson in runPlanLint a check that did not run is reported as SKIPPED,
	// never folded into a pass:
	//   - the anchored OX marker is injected by ox chrome when a SAVED plan
	//     renders, so an unsaved page legitimately has none;
	//   - the session link needs a recorded session this page does not have yet.
	var findings []plan.Finding
	var skipped []string
	for _, f := range append(plan.LintRender(checked, res), plan.LintCraftFor(plan.ArtifactKind(kind), res, html)...) {
		if f.Rule == "branding.ox-marker" {
			skipped = append(skipped, f.Rule)
			continue
		}
		findings = append(findings, f)
	}
	skipped = append(skipped, "branding.session-link")

	if len(findings) == 0 {
		fmt.Fprintf(out, "%s render + craft checks OK — not saved yet, so these did NOT run: %s\n",
			cli.StyleSuccess.Render("✓"), strings.Join(skipped, ", "))
		return nil
	}
	for _, f := range findings {
		fmt.Fprintf(out, "%s [%s] %s\n", cli.StyleWarning.Render("!"), f.Rule, f.Message)
	}
	fmt.Fprintf(out, "  (not saved yet, so these did NOT run: %s)\n", strings.Join(skipped, ", "))
	if strict {
		return fmt.Errorf("%d plan lint finding(s)", len(findings))
	}
	return nil
}

// runPlanLint loads a saved plan's HTML render and reports SageOx-attribution
// findings. Advisory by default; --strict makes it exit non-zero on findings so
// a golden check or CI step can enforce the contract. Fail-open on a missing or
// LFS-dehydrated render (nothing local to lint).
func runPlanLint(cmd *cobra.Command, slug string, strict bool) error {
	out := cmd.OutOrStdout()
	gitRoot := findGitRoot()

	_, res, info, err := plan.Load(gitRoot, slug)
	if err != nil {
		return err
	}

	path, _, isPointer, exists := plan.PlanHTMLPath(info.Dir)
	if !exists {
		fmt.Fprintln(out, "No HTML render for this plan — nothing to lint.")
		return nil
	}
	if isPointer {
		cli.PrintHint("This plan's HTML is stored in LFS and not hydrated locally; cannot lint its content.")
		return nil
	}
	html, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read plan html %q: %w", path, err)
	}

	meta, metaErr := plan.LoadMeta(info.Dir)
	lintHTML := html
	if metaErr == nil && plan.ShouldUseStoredHTML(meta, html) {
		opts := plan.RenderOptions{Slug: slug}
		if meta.Provenance != nil && meta.Provenance.SessionID != "" {
			cfg, _ := config.LoadProjectConfig(gitRoot)
			opts.SessionURL = buildConversationURL(cfg, meta.Provenance.SessionID)
		}
		lintHTML = plan.InjectChrome(html, plan.BuildChromeData(res, opts))
	}
	// The saved artifact records WHAT it is; the craft expectations differ by
	// kind (a mockup is not asked to contain a mockup). A meta we could not
	// read degrades to KindPlan, which is the strictest reading.
	var savedKind plan.ArtifactKind
	if metaErr == nil {
		savedKind = meta.Kind
	}
	findings := append(plan.LintRender(lintHTML, res), plan.LintCraftFor(savedKind, res, html)...)
	sessionChecked := false
	if metaErr == nil && meta.Provenance != nil && meta.Provenance.SessionID != "" {
		sessionChecked = true
		findings = append(findings, plan.LintSessionLink(lintHTML, meta.Provenance.SessionID)...)
	}
	if len(findings) == 0 {
		// Absence of a check is not a pass. For three months this printed the
		// green checkmark on every plan that had LOST its attribution, because
		// the session check is gated on the very field the loss emptied — an
		// active false negative, and the reason nobody went looking.
		if !sessionChecked {
			fmt.Fprintln(out, cli.StyleSuccess.Render("✓")+" render checks OK — no session recorded for this plan, so its session link was not checked")
			return nil
		}
		fmt.Fprintln(out, cli.StyleSuccess.Render("✓")+" SageOx attribution OK")
		return nil
	}
	for _, f := range findings {
		fmt.Fprintf(out, "%s [%s] %s\n", cli.StyleWarning.Render("!"), f.Rule, f.Message)
	}
	if strict {
		return fmt.Errorf("%d plan lint finding(s)", len(findings))
	}
	return nil
}

// planTopic derives a human title for the plan: the --topic consult subject
// if set, else plan.Title(in) (the H1, falling back to the first non-empty
// section heading, falling back to "Implementation Plan"). Used for the slug
// and meta.Topic — checking in.Topic first matters for a topic-only consult
// saved via --persist/--text, where no document exists yet (in.Raw is empty
// and in.Sections carries only the synthetic pre-draft section — see
// newTopicInput), so plan.Title would have nothing to derive from.
func planTopic(in plan.Input) string { return plan.PlanTopic(in) }

// absSourcePlanPath canonicalizes the source document path recorded in a saved
// plan's meta. It MUST be absolute: a relative spelling is only meaningful next
// to the working directory it was typed in, which we don't record, so enrich
// would later re-resolve it against a different directory and stop recognizing
// the plan's own ledger entry (internal/plan: storedPlanPath). Falls back to the
// raw value if the path can't be resolved — an unprovable identity is handled
// conservatively downstream, never guessed at.
func absSourcePlanPath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return filepath.Clean(abs)
}

// planAuthors returns the capturing coworker's display name (privacy-safe, not
// an email) when resolvable, else nil.
func planAuthors(gitRoot string) []string {
	ep := ""
	if ctx, err := config.LoadProjectContext(gitRoot); err == nil && ctx != nil {
		ep = ctx.Endpoint()
	}
	if name := identity.AttributionDisplayName(ep, ""); name != "" {
		return []string{name}
	}
	return nil
}

// writePlanJSON emits the Result as indented JSON and nothing else. This is the
// plumbing path the plan-exit hook and the agent call. It makes NO network/LLM
// call (Enrich is pure-local).
func writePlanJSON(cmd *cobra.Command, result plan.Result) error {
	if err := cli.PrintJSONTo(cmd.OutOrStdout(), result); err != nil {
		return fmt.Errorf("encode plan result: %w", err)
	}
	return nil
}

// writePlanHuman prints a concise summary: signal counts plus one line per
// material annotation, where the plan was saved (if captured), and a hint that
// an enriched HTML render is available via the html-plan skill. The render
// recommendation fires when EITHER team-context signals (Material) OR structural
// substance (NonTrivial) warrant a human-review render — the same two axes the
// ExitPlanMode nudge uses, so porcelain and hook stay consistent.
// pageSaved reports that savedDir holds the authored page as the plan of
// record, so the advice must not ask for that page to be authored and saved.
func writePlanHuman(cmd *cobra.Command, result plan.Result, savedDir string, pageSaved bool) error {
	out := cmd.OutOrStdout()
	s := result.Signals

	var b strings.Builder
	fmt.Fprintf(&b, "Plan signals: %d collision(s), %d prior-art, %d expert route(s)\n",
		s.Collisions, s.PriorArt, s.ExpertRoutes)

	if len(result.Annotations) == 0 {
		b.WriteString("No team-context signals fired for this plan.\n")
	} else {
		for _, a := range result.Annotations {
			section := a.Section
			if section == "" {
				section = "(plan)"
			}
			fmt.Fprintf(&b, "  [%s] %s — %s\n", a.Type, section, a.Why)
		}
	}

	if savedDir != "" {
		fmt.Fprintf(&b, "\nSaved to ledger: %s\n", savedDir)
	}

	if s.Material || s.NonTrivial {
		lead := "Substantial plan."
		if s.Material {
			lead = "Material signals found."
		}
		next := "Author a visual `plan.html`, save it as canonical with `ox plan save --file plan.html`, and present it with `ox plan render --file plan.html --open`; keep exact edits in a closed Implementation notes appendix."
		if pageSaved {
			next = "The page is saved as the plan of record; present it with `ox plan render " + filepath.Base(savedDir) + " --open`."
		}
		fmt.Fprintf(&b, "\n%s %s Then start a live review loop with `ox plan review <slug>` — the human marks it up in the browser and the AI coworker receives it in-turn via `ox plan review await <slug>`, addressing each item live. `await` BLOCKS for feedback, so the coworker should confirm with the user before entering that loop (or use a short --timeout and poll).\n", lead, next)
	}

	fmt.Fprint(out, b.String())
	return nil
}

// openSavedPlanHTML backs `ox plan render --open`: it opens the render of the plan the
// porcelain path just saved, resolved from the saved directory rather than a
// slug argument. Best-effort — enrichment already succeeded, so a missing render or
// a headless shell prints a hint instead of erroring.
func openSavedPlanHTML(cmd *cobra.Command, savedDir string) {
	if savedDir == "" {
		cli.PrintHint("No saved plan to open (plan capture is off or no ledger is configured).")
		return
	}
	path, _, _, exists := plan.PlanHTMLPath(savedDir)
	if !exists {
		cli.PrintHint("No HTML render yet — run `ox plan render --open` to render one.")
		return
	}
	if cli.IsHeadless() {
		fmt.Fprintf(cmd.OutOrStdout(), "Rendered HTML: %s\n", path)
		return
	}
	if err := openPlanHTML(savedDir); err != nil {
		cli.PrintHint("Could not open the rendered plan: " + err.Error())
	}
}

// runPlanRenderFresh renders a plan resolved from --file/stdin (enriching it
// first), persists it to the ledger when capture is on, and writes/opens per the
// flags. This is the cross-agent path: any agent gets the rich render here. The
// render injects SageOx attribution by construction (passes the lint contract).
// priorArtURLResolver builds the closure RenderOptions.PriorArtURL uses to turn a
// prior-art source into a SageOx web link (opened in a new tab from the enrichment
// panel). Sessions resolve to the canonical session view; murmurs have no
// individual web view, so they render unlinked; plans will get a web route soon
// (see TODO). Project config is loaded once; when it's unavailable the resolver
// yields "" and the render degrades to crisp text rather than failing.
func priorArtURLResolver(gitRoot string) func(refKind, ref string) string {
	cfg, _ := config.LoadProjectConfig(gitRoot)
	return func(refKind, ref string) string {
		switch refKind {
		case "session":
			return buildSessionURL(cfg, ref)
		// TODO(plan-web-route): when SageOx ships a per-plan web view, add
		// buildPlanURL(cfg, ref) here keyed on "plan" (bd: follow-up issue). The
		// resolver already branches on refKind, so it's a drop-in.
		default:
			return ""
		}
	}
}

// runPlanRenderFresh renders a plan from --file or stdin, serving an authored HTML page as the plan of record.
func runPlanRenderFresh(cmd *cobra.Command, file, outPath string, open, artifact bool, kind string) error {
	in, err := plan.Resolve(file, cmd.InOrStdin())
	if err != nil {
		return err
	}
	if strings.TrimSpace(in.Raw) == "" {
		fmt.Fprintln(cmd.OutOrStdout(),
			"No plan found. Pass --file <plan.html> (or .md), pipe a plan on stdin, or save a plan-mode file to ~/.claude/plans/ first.")
		return nil
	}
	// HTML-primary: an authored page is the plan of record — derive markdown,
	// enrich via the derived sections, inject chrome (never wrap/re-render).
	if plan.LooksLikeHTML(in.Path, in.Raw) {
		return runPlanRenderFreshHTML(cmd, in, outPath, open, artifact, kind)
	}
	gitRoot := findGitRoot()
	result := plan.Enrich(context.Background(), in, gitRoot)

	// Companion artifacts: explicit --companion flags plus relative .html links
	// in the plan markdown (a hand-crafted interactive page linked from the plan
	// travels WITH it instead of dying as a broken relative href in a temp file).
	companions := gatherCompanions(cmd, in)
	renderOpts := plan.RenderOptions{
		Slug:        plan.Slugify(planTopic(in)),
		PriorArtURL: priorArtURLResolver(gitRoot),
		Artifact:    artifact,
		SessionURL:  liveSessionConversationURL(gitRoot),
		Companions:  plan.CompanionRefs(companionNamesOf(plan.FilterCompanions(companions, 0))),
	}

	htmlBytes, err := plan.RenderHTMLOpts(in, result, renderOpts)
	if err != nil {
		return fmt.Errorf("render plan: %w", err)
	}
	// Surface broken/non-portable Mermaid (the page swallows render errors).
	for _, f := range plan.LintMermaidMarkdown(in.Raw) {
		cli.PrintHint(fmt.Sprintf("plan-diagram [%s]: %s", f.Rule, f.Message))
	}
	// Cross-agent design-craft check: did the render realize the visual craft ox
	// expected at enrich (a suggested diagram, a user-facing surface)? Record the
	// hint→realization metric, then surface any gaps as advisory nudges — never blocks.
	craft := plan.CraftRealizationFor(plan.ArtifactKind(kind), result, htmlBytes)
	plan.RecordPlanCraft(craft)
	for _, f := range craft.Gaps {
		cli.PrintHint(fmt.Sprintf("plan-craft [%s]: %s", f.Rule, f.Message))
	}
	// Artifact mode is a pure export target — leave the ledger's canonical
	// (review-capable) render untouched, and check the page is CSP-clean.
	// Companions are dropped too: an artifact is one self-contained page.
	savedDir := ""
	ledgerDiffers := false
	if artifact {
		companions = nil
		for _, f := range plan.LintArtifact(htmlBytes) {
			cli.PrintHint(fmt.Sprintf("plan-artifact [%s]: %s", f.Rule, f.Message))
		}
	} else if gitRoot != "" && config.PlanSave(gitRoot) {
		// Persist into the ledger when capture is on, so the render is
		// re-openable, with its companions bundled so the plan CARRIES its
		// interactive deep-dives (re-opens, review loop, teammate clones).
		// Build the saved page's companion cards from the Ledger-accepted set so
		// refused or oversized companions do not leave broken cards in plan.html.
		savedHTML := htmlBytes
		ledgerRefs := plan.CompanionRefs(companionNamesOf(plan.FilterCompanions(companions, secretguard.PublicationScanLimit)))
		ledgerDiffers = len(ledgerRefs) != len(renderOpts.Companions)
		if ledgerDiffers {
			savedOpts := renderOpts
			savedOpts.Companions = ledgerRefs
			if reRendered, rerr := plan.RenderHTMLOpts(in, result, savedOpts); rerr == nil {
				savedHTML = reRendered
			}
		}
		savedDir = savePlanArtifacts(gitRoot, in, result, savedHTML, "", withCompanions(companions))
	}
	name := "plan"
	if in.Path != "" {
		name = strings.TrimSuffix(filepath.Base(in.Path), filepath.Ext(in.Path))
	}
	// When an explicit -o export carries companions omitted from the Ledger copy
	// (e.g. clean companions above the publication scan limit), prefer opening
	// the complete local export once written, falling back to the saved Ledger
	// copy if the export write fails.
	emitRenderedHTMLWithPreference(cmd, htmlBytes, savedDir, outPath, open, name, companions, ledgerDiffers)
	return nil
}

// runPlanRenderFreshHTML is the HTML-primary render path: the authored page IS
// the plan of record. ox derives markdown from it (terminal view / search /
// enrichment sections), computes team-context signals over the derived
// sections, persists the authored page as the canonical artifact
// (meta.primary=html), and emits the page with the ox chrome INJECTED —
// enrichment overlay + footer credit + review layer appended before </body>,
// author markup untouched. --artifact emits the authored bytes VERBATIM.
func runPlanRenderFreshHTML(cmd *cobra.Command, in plan.Input, outPath string, open, artifact bool, kind string) error {
	authored := []byte(in.Raw)
	name := "plan"
	if in.Path != "" {
		name = strings.TrimSuffix(filepath.Base(in.Path), filepath.Ext(in.Path))
	}
	if artifact {
		// verbatim contract: no injection, no chrome, the author's exact bytes.
		emitRenderedHTML(cmd, authored, "", outPath, open, name, nil)
		return nil
	}

	derived := plan.ExtractMarkdown(authored)
	mdIn := plan.Parse(derived)
	mdIn.Path = in.Path
	mdIn.Slug = plan.AuthoredSlug(authored) // an explicit slug names the plan a save revises
	gitRoot := findGitRoot()
	result := plan.Enrich(context.Background(), mdIn, gitRoot)

	// Companion artifacts travel with an authored page too: explicit --companion
	// flags plus relative .html links, scanned on the DERIVED markdown (extract
	// rewrites the page's <a href> links into markdown links, so one detector
	// serves both paths). Bundled into the saved plan dir + meta below, and
	// placed beside -o/temp output so the page's own relative hrefs resolve.
	companions := gatherCompanions(cmd, mdIn)

	slug := plan.Slugify(planTopic(mdIn))
	if s := plan.AuthoredSlug(authored); s != "" {
		slug = s
	}
	injected := plan.InjectChrome(authored, plan.BuildChromeData(result, plan.RenderOptions{
		Slug:        slug,
		PriorArtURL: priorArtURLResolver(gitRoot),
		SessionURL:  liveSessionConversationURL(gitRoot),
	}))

	if gitRoot != "" && config.PlanSave(gitRoot) {
		// The AUTHORED bytes are canonical in the ledger (plan.md is the derived
		// projection); chrome is injected per render/serve, never stored — that
		// is what keeps injection idempotent and --artifact verbatim.
		if dir := savePlanArtifacts(gitRoot, mdIn, result, authored, plan.PrimaryHTML, withKind(kind), withCompanions(companions)); dir != "" {
			cli.PrintHint("Saved HTML-primary " + savedNoun(kind) + " (markdown derived from the page) — live review loop: `ox plan review " + filepath.Base(dir) + "`.")
		}
	}
	emitRenderedHTML(cmd, injected, "", outPath, open, name, companions)
	return nil
}

// gatherCompanions resolves the companion HTML artifacts for a fresh render:
// explicit --companion flags first, then relative .html links auto-detected in
// the plan markdown (resolved against the plan file's directory — a stdin plan
// has no directory, so only explicit flags apply there). Deduped by stored
// basename, flag order preserved.
func gatherCompanions(cmd *cobra.Command, in plan.Input) []plan.CompanionFile {
	explicit, _ := cmd.Flags().GetStringSlice("companion")
	var candidates []plan.CompanionFile
	for _, p := range explicit {
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		if info, serr := os.Stat(abs); serr != nil || !info.Mode().IsRegular() {
			cli.PrintHint("companion not found (skipped): " + p)
			continue
		}
		candidates = append(candidates, plan.CompanionFile{Name: plan.CompanionName(abs), SrcPath: abs})
	}
	if in.Path != "" {
		candidates = append(candidates, plan.DetectCompanionFiles(in.Raw, filepath.Dir(in.Path))...)
	}
	seen := make(map[string]struct{}, len(candidates))
	var out []plan.CompanionFile
	for _, c := range candidates {
		if c.Name == "" {
			c.Name = plan.CompanionName(c.SrcPath)
		}
		if _, ok := seen[c.Name]; ok {
			continue
		}
		seen[c.Name] = struct{}{}
		out = append(out, c)
	}
	return out
}

// runPlanRenderSaved renders a plan already in the ledger (with its review
// state), writing/opening per the flags. It never re-persists.
func runPlanRenderSaved(cmd *cobra.Command, slug, outPath string, open, artifact bool) error {
	gitRoot := findGitRoot()
	planMD, res, info, err := plan.Load(gitRoot, slug)
	if err != nil {
		return fmt.Errorf("load plan %q: %w", slug, err)
	}
	// Authored plans include explicit HTML-primary saves plus legacy pages that
	// predate the primary metadata stamp. Never re-render either through the
	// markdown template.
	if meta, merr := plan.LoadMeta(info.Dir); merr == nil {
		_, authored, readErr := readStoredAuthoredPlanHTML(info.Dir, meta)
		if readErr != nil {
			return fmt.Errorf("read authored plan %q: %w", slug, readErr)
		}
		if authored || meta.Primary == plan.PrimaryHTML {
			return runPlanRenderSavedHTML(cmd, gitRoot, slug, info, res, meta, outPath, open, artifact)
		}
	}
	in := plan.Parse(planMD)
	rev := plan.ReadReview(info.Dir)
	companions := savedCompanionFiles(info.Dir)
	var companionNames []string
	for _, c := range companions {
		companionNames = append(companionNames, c.Name)
	}
	htmlBytes, err := plan.RenderHTMLOpts(in, res, plan.RenderOptions{Slug: slug, ReviewPlan: filepath.Base(info.Dir), Review: rev.Items, ReviewProblems: rev.Problems(), PriorArtURL: priorArtURLResolver(gitRoot), Artifact: artifact, Companions: plan.CompanionRefs(companionNames)})
	if err != nil {
		return fmt.Errorf("render plan: %w", err)
	}
	// Artifact mode is a pure export of the CSP-safe bytes — never open the
	// ledger's canonical (non-artifact) plan.html in its place, so pass no
	// savedDir and let emitRenderedHTML serve the artifact bytes directly.
	// Companions are dropped too: an artifact is one self-contained page.
	savedDir := info.Dir
	if artifact {
		savedDir = ""
		companions = nil
		for _, f := range plan.LintArtifact(htmlBytes) {
			cli.PrintHint(fmt.Sprintf("plan-artifact [%s]: %s", f.Rule, f.Message))
		}
	}
	emitRenderedHTML(cmd, htmlBytes, savedDir, outPath, open, slug, companions)
	return nil
}

// runPlanRenderSavedHTML serves a saved authored plan: explicit HTML-primary
// pages plus legacy authored pages that predate the primary metadata stamp.
// Chrome is injected fresh, or the bytes are emitted verbatim in artifact mode.
func runPlanRenderSavedHTML(cmd *cobra.Command, gitRoot, slug string, info plan.PlanInfo, res plan.Result, meta plan.Meta, outPath string, open, artifact bool) error {
	path, _, isPointer, exists := plan.PlanHTMLPath(info.Dir)
	if !exists {
		return fmt.Errorf("HTML-primary plan %q has no plan.html in %s", slug, info.Dir)
	}
	if isPointer {
		cli.PrintHint("This plan's authored HTML is stored in LFS and not hydrated locally. Hydrate the ledger to view it.")
		return nil
	}
	authored, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read authored plan %q: %w", path, err)
	}
	if artifact {
		emitRenderedHTML(cmd, authored, "", outPath, open, slug, nil)
		return nil
	}
	rev := plan.ReadReview(info.Dir)
	opts := plan.RenderOptions{
		Slug:           slug,
		ReviewPlan:     filepath.Base(info.Dir),
		Review:         rev.Items,
		ReviewProblems: rev.Problems(),
		PriorArtURL:    priorArtURLResolver(gitRoot),
	}
	if meta.Provenance != nil && meta.Provenance.SessionID != "" {
		cfg, _ := config.LoadProjectConfig(gitRoot)
		opts.SessionURL = buildConversationURL(cfg, meta.Provenance.SessionID)
	}
	injected := plan.InjectChrome(authored, plan.BuildChromeData(res, opts))
	// savedDir stays "" so the emitted bytes (WITH chrome) are what opens — the
	// stored plan.html is the authored page and has no chrome by design.
	emitRenderedHTML(cmd, injected, "", outPath, open, slug, savedCompanionFiles(info.Dir))
	return nil
}

// readStoredAuthoredPlanHTML separates authored pages from markdown-renderer
// projections. Review/render callers share this compatibility seam so live,
// static, and exported views cannot disagree about the canonical artifact.
func readStoredAuthoredPlanHTML(planDir string, meta plan.Meta) ([]byte, bool, error) {
	path, _, isPointer, exists := plan.PlanHTMLPath(planDir)
	if !exists || isPointer {
		return nil, false, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	return b, plan.ShouldUseStoredHTML(meta, b), nil
}

// savedCompanionFiles lists a saved plan's bundled companions (meta.json
// Companions ∩ files actually present under companions/) as copyable refs.
func savedCompanionFiles(planDir string) []plan.CompanionFile {
	meta, err := plan.LoadMeta(planDir)
	if err != nil {
		return nil
	}
	root, err := os.OpenRoot(planDir)
	if err != nil {
		return nil
	}
	defer root.Close()
	var out []plan.CompanionFile
	for _, n := range meta.Companions {
		if n == "" || n != filepath.Base(n) {
			continue
		}
		p := filepath.Join(planDir, plan.CompanionsDir, n)
		if info, serr := root.Stat(filepath.Join(plan.CompanionsDir, n)); serr != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, plan.CompanionFile{Name: n, SrcPath: p, SrcRoot: planDir})
	}
	return out
}

// emitRenderedHTML writes the render to outPath (when set) and opens it (when
// open). For opening it prefers a plain-file ledger render, else the explicit
// path, else a temp file backed by htmlBytes — so --open always has real HTML to
// show even when the saved ledger copy is an LFS pointer. Headless prints the
// path instead of opening. companions are placed in a companions/ subdir next
// to every emitted copy for card links, and auto-detected markdown links also
// preserve their original relative paths beside the render.
func companionNamesOf(files []plan.CompanionFile) []string {
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	return names
}

func emitRenderedHTML(cmd *cobra.Command, htmlBytes []byte, savedDir, outPath string, open bool, name string, companions []plan.CompanionFile) {
	emitRenderedHTMLWithPreference(cmd, htmlBytes, savedDir, outPath, open, name, companions, false)
}

func emitRenderedHTMLWithPreference(cmd *cobra.Command, htmlBytes []byte, savedDir, outPath string, open bool, name string, companions []plan.CompanionFile, preferOutPath bool) {
	placeCompanions := func(dir string) {
		if len(companions) == 0 || dir == "" {
			return
		}
		if _, cerr := plan.CopyCompanionsLocal(companions, dir); cerr != nil {
			cli.PrintHint("could not place companion(s) next to the render: " + cerr.Error())
		}
	}
	outWritten := false
	if outPath != "" {
		if werr := os.WriteFile(outPath, htmlBytes, 0o644); werr != nil {
			cli.PrintHint("Could not write render to " + outPath + ": " + werr.Error())
		} else {
			outWritten = true
			placeCompanions(filepath.Dir(outPath))
			fmt.Fprintf(cmd.OutOrStdout(), "Rendered HTML: %s\n", outPath)
		}
	}
	if !open {
		return
	}
	// Encourage the live review loop once the page is in front of a human — the
	// slug is real only when the plan is in the ledger (capture on).
	if savedDir != "" && !cli.IsHeadless() {
		cli.PrintHint("Start a live review loop: `ox plan review " + filepath.Base(savedDir) + "` — mark it up in the browser; your AI coworker receives it via `ox plan review await " + filepath.Base(savedDir) + "` and addresses each item live (it blocks for feedback — the coworker should confirm before entering that wait).")
	}
	if savedDir != "" && (!preferOutPath || !outWritten) {
		if _, _, isPointer, exists := plan.PlanHTMLPath(savedDir); exists && !isPointer {
			openSavedPlanHTML(cmd, savedDir)
			return
		}
	}
	target := outPath
	if target == "" {
		target = filepath.Join(os.TempDir(), "ox-plan-"+plan.Slugify(name)+".html")
		if werr := os.WriteFile(target, htmlBytes, 0o644); werr != nil {
			cli.PrintHint("Could not write render: " + werr.Error())
			return
		}
		placeCompanions(filepath.Dir(target))
	} else if !outWritten {
		return
	}
	if cli.IsHeadless() {
		fmt.Fprintf(cmd.OutOrStdout(), "Rendered HTML: %s\n", target)
		return
	}
	if oerr := cli.OpenInBrowser(target); oerr != nil {
		cli.PrintHint("Could not open the rendered plan: " + oerr.Error())
	}
}

// runPlanList renders the saved plans as a table, or JSON with --json (scripting
// path). Fail-open: outside a project or with no plans, it prints a friendly
// empty-state instead of erroring.
func runPlanList(cmd *cobra.Command, jsonOut bool) error {
	out := cmd.OutOrStdout()
	gitRoot := findGitRoot()

	// the flags are read leniently: callers that build a bare command (no list
	// flags registered) get the unfiltered, unlimited list.
	limit, _ := cmd.Flags().GetInt("limit")
	sinceRaw, _ := cmd.Flags().GetString("since")
	untilRaw, _ := cmd.Flags().GetString("until")
	if limit < 0 {
		return errkind.Errorf(errkind.Usage, "invalid --limit value %d: use 0 for no limit, or a positive count like --limit 10", limit)
	}
	since, until, err := resolveTimeWindow(sinceRaw, untilRaw)
	if err != nil {
		return err
	}

	saved, err := plan.List(gitRoot)
	if err != nil {
		return fmt.Errorf("list plans: %w", err)
	}
	plans := filterPlansByWindow(saved, since, until)
	matched := len(plans)
	if limit > 0 && matched > limit {
		plans = plans[:limit]
	}
	if jsonOut {
		if plans == nil {
			plans = []plan.PlanInfo{}
		}
		return cli.PrintJSONTo(out, plans)
	}
	if len(plans) == 0 {
		if len(saved) > 0 {
			fmt.Fprintf(out, "No saved plans match that window (%d saved). Widen --since/--until.\n", len(saved))
			return nil
		}
		fmt.Fprintln(out, "No saved plans yet. Run 'ox plan enrich --text' on a plan to capture one.")
		// Deliberately NOT a bare return: a project whose only plan-shaped
		// artifact is an authored page nobody saved is precisely the shape the
		// artifact discovery exists for, and the old early return made it the
		// one project that never got told.
		printUnsavedArtifactHint(gitRoot)
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, cli.StyleDim.Render("SLUG\tDATE\tKIND\tSTATUS\tHTML\tREVIEW\tAUTHORS\tTOPIC"))
	anyOpen, anyIncomplete := false, false
	for _, p := range plans {
		rev := plan.ReadReview(p.Dir)
		open := rev.OpenCount()
		anyOpen = anyOpen || open > 0
		anyIncomplete = anyIncomplete || rev.Problems() > 0
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Slug,
			planDate(p.CreatedAt),
			string(plan.KindOrDefault(p.Kind)),
			statusMark(p.Status),
			htmlMark(p.HasHTML),
			reviewMark(open, rev.Problems() == 0),
			authorsLabel(p.Authors),
			truncate(p.Topic, 60),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if matched > len(plans) {
		fmt.Fprintln(out, cli.StyleDim.Render(fmt.Sprintf("%d of %d plans shown (--limit %d; use --limit 0 for all)", len(plans), matched, limit)))
	}
	if anyOpen {
		cli.PrintHint("Plans with open review items — `ox plan feedback show <slug>`, address, then `ox plan feedback resolve`.")
	}
	if anyIncomplete {
		cli.PrintHint("An incomplete review could not be fully read or holds conflicting copies — `ox plan feedback show <slug>` lists them.")
	}
	printUnsavedArtifactHint(gitRoot)
	return nil
}

// filterPlansByWindow keeps the plans saved in [since, until); a zero bound is
// open. plan.List already orders newest-first and the filter preserves that
// order, so --limit afterwards keeps the newest matches.
func filterPlansByWindow(plans []plan.PlanInfo, since, until time.Time) []plan.PlanInfo {
	if since.IsZero() && until.IsZero() {
		return plans
	}
	kept := make([]plan.PlanInfo, 0, len(plans))
	for _, p := range plans {
		if inTimeWindow(p.CreatedAt, since, until) {
			kept = append(kept, p)
		}
	}
	return kept
}

// printUnsavedArtifactHint is the second surface for the artifact gap. The
// prompt-hook nudge reaches the model mid-session; this reaches a HUMAN on
// resume, which matters because most people never run `ox session stop` — they
// close the terminal and let anti-entropy pick the session up later.
//
// Shared by BOTH non-JSON exits of `ox plan list` (populated table and empty
// ledger) so the two can never drift again. Never called on the --json path:
// hint text on stdout would corrupt a scripted parse.
func printUnsavedArtifactHint(gitRoot string) {
	arts := findUnsavedArtifacts(gitRoot, time.Now(), time.Time{})
	if len(arts) == 0 {
		return
	}
	cli.PrintHint(fmt.Sprintf(
		"%d self-contained page(s) authored here are not in the ledger (e.g. %s) — `ox plan save --file <page> --kind %s`.",
		len(arts), filepath.Base(arts[0]), plan.KindsHint()))
}

// countOpenPlanFeedback returns how many saved plans have open human review
// feedback, or a review that may be incomplete — the count `ox agent
// prime` surfaces so a NEW session (any agent) discovers waiting feedback even
// when the push task missed. Best-effort: 0 when the plans cannot be listed
// (outside a project, no ledger).
func countOpenPlanFeedback(gitRoot string) int {
	if gitRoot == "" {
		return 0
	}
	plans, err := plan.OpenFeedbackPlans(gitRoot)
	if err != nil {
		return 0
	}
	return len(plans)
}

// reviewMark renders a plan's review for the list table. A review that is not
// complete (a record it could not read, or an operation stored with differing
// content) is never shown as "—": what it does not show may hold open feedback.
func reviewMark(open int, complete bool) string {
	switch {
	case !complete && open > 0:
		return fmt.Sprintf("%d open, incomplete", open)
	case !complete:
		return "incomplete"
	case open == 0:
		return "—"
	}
	return fmt.Sprintf("%d open", open)
}

// runPlanView prints a saved plan's markdown plus a badge summary in the
// terminal. To open the HTML render in a browser, use `ox plan render <slug>
// --open` (view is a pure terminal reader).
func runPlanView(cmd *cobra.Command, slug string) error {
	out := cmd.OutOrStdout()
	gitRoot := findGitRoot()

	planMD, res, info, err := plan.Load(gitRoot, slug)
	if err != nil {
		return err
	}
	tracePlanSurfaced(gitRoot, info)

	fmt.Fprintln(out, cli.StyleBrand.Render(info.Topic))
	fmt.Fprintf(out, "%s  %s\n", cli.StyleDim.Render("slug:"+info.Slug), cli.StyleDim.Render(planDate(info.CreatedAt)))
	// info.Status is the CURRENT status (plan.CurrentStatus: folded
	// events.jsonl when present, else meta.json's Status for legacy plans) —
	// shown on its own line, independent of meta.Collaboration below, so a
	// plan with no collaboration signals still surfaces its status.
	if info.Status != "" {
		fmt.Fprintln(out, cli.StyleDim.Render("status: "+string(info.Status)))
	}
	if len(info.Authors) > 0 {
		fmt.Fprintln(out, cli.StyleDim.Render("authors: "+strings.Join(info.Authors, ", ")))
	}
	if meta, err := plan.ReadPlanMeta(gitRoot, info.Slug); err == nil {
		if line := planProvenanceLine(meta); line != "" {
			fmt.Fprintln(out, cli.StyleDim.Render(line))
		}
		if line := planCollabLine(meta); line != "" {
			fmt.Fprintln(out, cli.StyleDim.Render(line))
		}
	}
	fmt.Fprintln(out)

	fmt.Fprintln(out, planMD)

	writeBadgeSummary(out, res)

	htmlPath, _, _, hasHTML := plan.PlanHTMLPath(info.Dir)
	if !hasHTML {
		return nil
	}

	fmt.Fprintf(out, "\nRendered HTML: %s\n", cli.StyleFile.Render(htmlPath))
	cli.PrintHint("Open it in your browser with `ox plan render " + slug + " --open`.")
	return nil
}

// openPlanHTML opens a captured plan's plan.html in the browser. When the
// in-place file is an LFS pointer (large render stored out-of-band), it is
// hydrated to a temp file first so the browser opens real content, never a
// 130-byte pointer. Hydration uses pure-Go LFS — never the git-lfs binary.
func openPlanHTML(dir string) error {
	path, _, isPointer, exists := plan.PlanHTMLPath(dir)
	if !exists {
		return fmt.Errorf("plan.html not found in %s", dir)
	}
	if !isPointer {
		return cli.OpenInBrowser(path)
	}
	// Large render stored as an LFS pointer. Hydration via the Batch API is a
	// follow-up (mirrors session hydrate); for now surface a clear message
	// rather than opening a pointer stub.
	cli.PrintHint("This plan's HTML is stored in LFS and not yet hydrated locally. Hydrate the ledger to view it.")
	return nil
}

// writeBadgeSummary prints the stored Result's signal rollup and annotations.
func writeBadgeSummary(out io.Writer, res plan.Result) {
	s := res.Signals
	fmt.Fprintf(out, "%s %d collision(s), %d prior-art, %d expert route(s)\n",
		cli.StyleBold.Render("Signals:"), s.Collisions, s.PriorArt, s.ExpertRoutes)
	for _, a := range res.Annotations {
		section := a.Section
		if section == "" {
			section = "(plan)"
		}
		fmt.Fprintf(out, "  [%s] %s — %s\n", a.Type, section, a.Why)
	}
}

// planProvenanceLine renders the one-line forward link (session · agent · model
// · outcome) for a saved plan, or "" when the plan carries no provenance.
func planProvenanceLine(meta plan.Meta) string {
	p := meta.Provenance
	if p == nil {
		return ""
	}
	var parts []string
	switch {
	case p.SessionID != "":
		parts = append(parts, "session: "+p.SessionID)
	case p.SessionName != "":
		parts = append(parts, "session: "+p.SessionName)
	}
	if p.AgentID != "" {
		parts = append(parts, "agent: "+p.AgentID)
	}
	if p.Model != "" {
		parts = append(parts, "model: "+p.Model)
	}
	if p.SessionOutcome != "" && p.SessionOutcome != plan.SessionOutcomeActive {
		parts = append(parts, "session "+p.SessionOutcome)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// planCollabLine renders the one-line collaboration effort fingerprint
// (prompts/questions/tool calls/duration) for a saved plan, or "" when there
// are no collaboration signals. Status is NOT shown here (it has its own
// dedicated, CURRENT-status line in runPlanView) — this used to prefix
// meta.Status directly, which could show a stale value once events.jsonl
// diverged from meta.json's best-effort dual-write mirror.
func planCollabLine(meta plan.Meta) string {
	c := meta.Collaboration
	if c == nil {
		return ""
	}
	parts := []string{
		fmt.Sprintf("%d prompts", c.UserPrompts),
		fmt.Sprintf("%d questions", c.AgentQuestions),
		fmt.Sprintf("%d tool calls", c.ToolCalls),
	}
	if c.DurationSeconds > 0 {
		parts = append(parts, fmt.Sprintf("%ds", c.DurationSeconds))
	}
	return "collaboration: " + strings.Join(parts, " · ")
}

func planDate(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format("2006-01-02")
}

func htmlMark(has bool) string {
	if has {
		return "yes"
	}
	return "—"
}

// statusMark renders a plan's current lifecycle status for the list table,
// or "—" for a plan with no recorded status at all (pre-lifecycle-feature
// legacy plan with neither events.jsonl nor a meta.json Status).
func statusMark(s plan.PlanStatus) string {
	if s == "" {
		return "—"
	}
	return string(s)
}

func authorsLabel(authors []string) string {
	if len(authors) == 0 {
		return "—"
	}
	return strings.Join(authors, ", ")
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}

func init() {
	// enrich: JSON by default; --text for humans.
	planEnrichCmd.Flags().String("topic", "", "consult mode: the plan subject, before drafting")
	planEnrichCmd.Flags().StringSlice("files", nil, "comma-separated repo-relative files the topic touches (optional, with --topic)")
	planEnrichCmd.Flags().String("file", "", "plan source file (default: stdin, else newest ~/.claude/plans/*.md)")
	planEnrichCmd.Flags().Bool("text", false, "human-readable summary instead of the default JSON output")
	planEnrichCmd.Flags().Bool("persist", false, "also save + commit a draft to the ledger (used by the ExitPlanMode hook)")
	planEnrichCmd.Flags().Bool("json", false, "(deprecated; JSON is the default) emit the Result as JSON")
	_ = planEnrichCmd.Flags().MarkHidden("json")

	// render: single HTML entry point.
	planRenderCmd.Flags().String("file", "", "plan source file when no slug is given (default: stdin, else newest ~/.claude/plans/*.md)")
	planRenderCmd.Flags().StringP("output", "o", "", "write the rendered HTML to this path")
	planRenderCmd.Flags().String("kind", "", "what the artifact IS: plan (default) | mockup | review | evidence — recorded with the render when it is persisted")
	planRenderCmd.Flags().Bool("open", false, "open the rendered HTML in your browser")
	planRenderCmd.Flags().Bool("static", false, "with --open on a saved plan, open a read-only static page instead of launching the live review loop")
	planRenderCmd.Flags().Bool("artifact", false, "render a strictly self-contained, CSP-safe page for publishing as a Claude Code Artifact (no external fonts/scripts, no review loop; enrichment links preserved)")
	planRenderCmd.Flags().StringSlice("companion", nil, "bundle a rich self-contained HTML companion with the plan (repeatable; relative .html links in the plan markdown are auto-detected)")

	registerPlanListFlags(planListCmd)

	planSaveCmd.Flags().String("file", "", "the plan of record: an authored self-contained .html page (preferred; saved as canonical, markdown derived) or a .md quick plan; annotations optional (ox self-enriches)")
	planLintCmd.Flags().String("file", "", "lint an UNSAVED authored page before the first save (authoring-time checks)")
	planSaveCmd.Flags().String("kind", "", "what this artifact IS: plan (default) | mockup | review | evidence — a mockup, review sheet or evidence page belongs in the ledger exactly as much as a plan does")
	planSaveCmd.Flags().String("plan", "", "legacy: plan markdown file (with --annotations; prefer --file)")
	planSaveCmd.Flags().String("annotations", "", "merged annotations.json, an object like {\"annotations\":[...]} (not a bare array): enrich badges + AI-coworker judgment badges (required with --plan; optional with --file, which self-enriches)")
	planSaveCmd.Flags().String("html", "", "deprecated and rejected: save authored HTML canonically with --file plan.html")
	planSaveCmd.Flags().String("slug", "", "save as this plan slug; an existing open plan with this slug gets a new revision (overrides <meta name=\"ox-plan-slug\">)")
	planSaveCmd.Flags().Bool("json", false, "emit {dir,slug,plan_id,url,event,revision,share:{shared,reason,fix,...}} as JSON")

	planLintCmd.Flags().String("kind", "", "what the artifact IS: plan (default) | mockup | review | evidence — a mockup is not asked to contain a mockup")
	planLintCmd.Flags().Bool("strict", false, "exit non-zero on attribution, visual-craft, progressive-disclosure, or self-contained findings")

	// lifecycle verbs: thin sugar over plan.AppendPlanEvent (internal/plan/lifecycle.go).
	planApproveCmd.Flags().Bool("json", false, `emit {"changed":...,"status":...} as JSON`)
	planWorkCmd.Flags().String("session", "", "explicit session id (overrides the ambient live-recording session)")
	planWorkCmd.Flags().Bool("json", false, `emit {"changed":...,"status":...} as JSON`)
	planRealizeCmd.Flags().String("produced", "", "what shipped (a PR URL, commit, etc.)")
	planRealizeCmd.Flags().String("session", "", "explicit session id (overrides the ambient live-recording session)")
	planRealizeCmd.Flags().Bool("json", false, `emit {"changed":...,"status":...} as JSON`)
	planAbandonCmd.Flags().String("reason", "", "why the plan was abandoned")
	planAbandonCmd.Flags().Bool("json", false, `emit {"changed":...,"status":...} as JSON`)
	planSupersedeCmd.Flags().String("by", "", "the successor plan's slug (required)")
	planSupersedeCmd.Flags().Bool("json", false, `emit {"changed":...,"status":...} as JSON`)
	planStatusCmd.Flags().Bool("json", false, "emit the current-state projection as JSON")

	planCmd.AddCommand(planEnrichCmd)
	planCmd.AddCommand(planRenderCmd)
	planCmd.AddCommand(planListCmd)
	planCmd.AddCommand(planViewCmd)
	planCmd.AddCommand(planSaveCmd)
	planCmd.AddCommand(planLintCmd)
	planCmd.AddCommand(planApproveCmd)
	planCmd.AddCommand(planWorkCmd)
	planCmd.AddCommand(planRealizeCmd)
	planCmd.AddCommand(planAbandonCmd)
	planCmd.AddCommand(planSupersedeCmd)
	planCmd.AddCommand(planStatusCmd)

	planCmd.GroupID = "dev"
	rootCmd.AddCommand(planCmd)
}

// tracePlanSurfaced records a plan an ox command put in front of the AI
// coworker as a surfaced item in its session trace: ref = the stable pln_ id
// (slug for a legacy plan), title = the plan's topic, url = its share link.
// Best-effort and silent: no agent ID or no live recording, no trace.
func tracePlanSurfaced(gitRoot string, info plan.PlanInfo) {
	agentID := traceAgentIDFromEnv()
	if agentID == "" || gitRoot == "" {
		return
	}
	traceProvidedHits(gitRoot, agentID, contexttrace.SourceOnDemand, contexttrace.MechanismRetrieval,
		[]providedHit{planProvidedHit(gitRoot, info, planShareURL)})
}

// planProvidedHit builds the surfaced item for a plan. shareURL maps a pln_ id
// to its link (planShareURL in production).
func planProvidedHit(gitRoot string, info plan.PlanInfo, shareURL func(gitRoot, planID string) string) providedHit {
	id := info.PlanID
	if id == "" && info.Dir != "" {
		id = planIDForDir(info.Dir)
	}
	ref := id
	if ref == "" {
		ref = info.Slug
	}
	title := info.Topic
	if title == "" {
		title = info.Slug
	}
	url := ""
	if id != "" {
		url = shareURL(gitRoot, id)
	}
	aliases := hitAliases(ref, info.Slug, filepath.Base(info.Dir))
	return providedHit{SurfacedRef: contextuse.SurfacedRef{Ref: ref, RefType: "plan", Title: title, URL: url, Aliases: aliases}}
}
