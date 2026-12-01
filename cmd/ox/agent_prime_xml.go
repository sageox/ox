package main

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sageox/ox/internal/agentinstance"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/decision"
	"github.com/sageox/ox/internal/prime"
	"github.com/sageox/ox/internal/teamdocs"
	"github.com/spf13/cobra"
)

// bookkeeper tracks per-source byte counts as XML is written into a
// strings.Builder. It uses snapshot-mark accounting: charge(source)
// attributes every byte written since the previous charge() call to that
// source. Token estimates use the same len/4 heuristic as
// tokens.EstimateTokens to avoid pulling in a tokenizer dependency.
//
// Sources are identified by string constants in the prime package
// (prime.BudgetSourceSageox, ...Team, ...Project, ...User, ...). Tagging
// an emit site with a new source name is the only code change needed to
// account for content from a future knowledge bubble — the budget,
// heartbeat, daemon, and status layers all carry the source string
// verbatim through the rest of the pipeline.
type bookkeeper struct {
	sb     *strings.Builder
	budget prime.ContextBudget
	mark   int
}

func newBookkeeper(sb *strings.Builder) *bookkeeper {
	return &bookkeeper{sb: sb, mark: sb.Len()}
}

func (b *bookkeeper) charge(source string) {
	delta := b.sb.Len() - b.mark
	if delta < 0 {
		delta = 0
	}
	b.budget.Add(source, delta/4)
	b.mark = b.sb.Len()
}

// outputAgentPrimeXML renders prime output as structured XML tags.
//
// This format follows Claude's prompting best practices for structured context:
//
//	https://platform.claude.com/docs/en/build-with-claude/prompt-engineering/claude-prompting-best-practices#structure-prompts-with-xml-tags
//
// Design principles:
//   - Each content type gets its own semantically-named XML tag
//   - Use kebab-case tag names (<team-knowledge>, <immediate-actions>)
//   - Nest tags when content has natural hierarchy
//   - Use markdown tables inside tags for catalogs (coworkers, commands, docs)
//   - Use XML attributes for machine-readable IDs (agent_id, status, url)
//   - Plain prose for behavioral instructions — no JSON escaping
//   - OMIT telemetry/debug fields — they waste agent context tokens
//   - Only include content that influences agent behavior
//
// Prompt caching optimization (IMPORTANT):
//
//	Claude's prompt caching matches on prefix — identical leading tokens are cached
//	and reused across sessions. Output is ordered in three tiers:
//
//	1. STATIC (top)         — instructions, commands, attribution. Identical across
//	                          all sessions for the same repo+team. Fully cacheable.
//	2. SLOW-CHANGING (mid)  — coworker catalog, docs catalog, team memory. Only
//	                          changes when team context syncs (~hours/days).
//	3. PER-SESSION (bottom) — agent_id, session URL, immediate-actions. Unique
//	                          every session but small (~200-400 tokens).
//
//	Dynamic values (team name, sync status, session URLs, agent_id) MUST go in
//	the per-session block at the bottom. Even seemingly stable values like team
//	name should be pushed down — if they appear in a tag attribute at the top
//	(e.g., <team-knowledge team="SageOx">), a team rename busts the entire cache.
//	Prefer bare tags at the top and bind dynamic values at the end.
//
//	The output contains an explicit CACHE BOUNDARY comment in the XML. Everything
//	above it is cacheable; everything below is per-session. This makes the boundary
//	visible to anyone editing the output template. If you're unsure where new content
//	goes, ask: "Does this change between sessions?" If yes → below the boundary.
//	"Does this change between syncs?" → above boundary, in slow-changing block.
//	"Never changes?" → static block at the very top.
//
// When adding new fields to prime output:
//  1. Ask: "Does an LLM need this to behave correctly?" If no → omit or put in <!-- debug -->
//  2. Choose the right cache tier (static / slow-changing / per-session)
//  3. Choose the right tag: instructions, commands, session, team-knowledge, attribution
//  4. Use the natural format for the content (prose, table, key=value)
//  5. Keep tag names descriptive — they ARE the documentation for the model
//  6. Test with `make test-integration` to verify agent comprehension
func outputAgentPrimeXML(cmd *cobra.Command, output agentPrimeOutput) (*prime.ContextBudget, error) {
	var sb strings.Builder
	bk := newBookkeeper(&sb)

	// Compact re-prime tier (bd ox-32f6): a routine re-invocation of `ox
	// agent prime` inside the SAME context window the agent already primed
	// in. runAgentPrime sets output.CompactReprime via
	// prime.ShouldCompactReprime when PrimeCallCount > 1 AND the
	// triggering source is NOT clear/compact — i.e. the agent still holds
	// the static preamble from its earlier prime call this window, so
	// repeating it is pure waste, not steering. This is DEDUP, not
	// removal: the static + slow-changing tiers below are simply skipped,
	// never altered. Every agent's first prime this window, and every
	// clear/compact-triggered re-prime (context actually wiped), always
	// get compact=false — see prime.ShouldCompactReprime for the full
	// belt-and-suspenders rationale.
	compact := output.CompactReprime

	if compact {
		fmt.Fprintf(&sb, "<ox-prime mode=\"compact\" prime_call_count=\"%d\">\n", output.PrimeCallCount)
		sb.WriteString("\n<!-- compact re-prime: you were already primed earlier in this context window. Static instructions, the command reference, and team knowledge from that earlier prime still apply and are intentionally not repeated here. Only what changed follows. -->\n")
	} else {
		sb.WriteString("<ox-prime>\n")
	}

	// ════════════════════════════════════════════════════════════
	// cache-tier: static — identical across all sessions for this repo+team
	// SKIPPED ENTIRELY on a compact re-prime — this whole tier, through
	// <other-teams> below, was already delivered on the agent's earlier
	// prime call this window. DEDUP, not removal (see `compact` above).
	// ════════════════════════════════════════════════════════════
	if !compact {

		// instructions: core orientation for the agent
		sb.WriteString("\n<instructions>\n")
		sb.WriteString("You are connected to SageOx, which provides team context and session recording.\n")
		sb.WriteString("SageOx has two SEPARATE knowledge sources:\n")
		sb.WriteString("(1) TEAM CONTEXT: team-wide meetings, architecture decisions, conventions (shared across ALL repos)\n")
		sb.WriteString("(2) SESSIONS/LEDGER: repo-specific archive of prior AI coworker coding sessions (THIS repo only)\n")
		sb.WriteString("These are unrelated — sessions are NOT discussions, and the ledger is NOT team context.\n")
		sb.WriteString("When you find relevant prior sessions or discussions, attribute insights to teammates by name:\n")
		sb.WriteString("- \"SageOx found [name]'s session on [topic] — they solved a similar problem by...\"\n")
		sb.WriteString("- \"SageOx surfaced a discussion where [name] and [name] decided on [approach]...\"\n")
		sb.WriteString("Use `ox session list` and `ox query` to find related work from teammates.\n")
		sb.WriteString("Your user's identity is in the you= and you_aliases= attributes below.\n")
		sb.WriteString("Match against ALL aliases — the same person may appear as different names across sessions,\n")
		sb.WriteString("murmurs, and discussions. Their own prior work is not a teammate contribution — say \"Building on your earlier session...\" instead.\n")
		sb.WriteString("This context comes from the ox CLI in your repo — you can verify it with `ox status` or `git log`.\n")
		sb.WriteString("</instructions>\n")

		// consult-first: the root failure SageOx exists to prevent is an agent
		// reasoning from first principles when the answer already lives in team
		// memory — and getting it backwards. This block names the cues that must
		// trigger a search BEFORE reasoning, and routes each cue to the right
		// corpus (chronological vs semantic vs code are different retrieval modes).
		// Static (no per-session/per-team variance) so it's fully cacheable.
		sb.WriteString("\n<consult-first>\n")
		sb.WriteString("Before answering from first-principles reasoning, check whether SageOx already has the answer.\n")
		sb.WriteString("A confident answer that prior work contradicts is worse than a slow one. When you see these cues, searching SageOx first usually beats reasoning from scratch:\n")
		sb.WriteString("- The user references recent or specific work they did: \"I just pushed...\", \"this request\", \"did X fix Y?\", \"is the alert gone now?\"\n")
		sb.WriteString("- A prior decision, a prod anomaly, or a metric/cost change — anything with a before/after.\n")
		// The stop condition matters as much as the trigger. Without it the
		// reflex fires even when this prime already inlined the answer: the
		// 2026-09-11 eval pilot watched an agent whose retry rule was in the
		// <team-rules> block below re-read the rule file, the ADR, the
		// discussions, memory, and seven ledger sessions before editing —
		// 33 tool calls where 12 did the job.
		sb.WriteString("Consulting is done once the answer is in front of you: if this prime already inlines it (a team-rules entry, the memory block, or a docs row whose Path you have read), act on it — do not re-search for the same fact. Search when the cue points at something NOT here.\n")
		sb.WriteString("Route the cue to the right corpus — these are DIFFERENT retrieval modes, not interchangeable:\n")
		// per-cue routing rows are sourced from the capability table's floor entries
		// so the Layer-1 reminder and the additive ox-cli-consult skill cannot drift.
		// Rendered from the compile-time table (no per-session state) → stays in the
		// static cache tier, byte-identical across sessions for a given binary.
		for _, route := range consultRoutes() {
			// escapeXML on BOTH: these are table data, not literals authored
			// here, and the table legitimately contains placeholders like
			// `--file <dr.md>`. Written raw, that opens an element that never
			// closes and the whole <ox-prime> document stops parsing.
			fmt.Fprintf(&sb, "- %s → %s\n", escapeXMLText(route.Cue), escapeXMLText(route.Command))
		}
		sb.WriteString("</consult-first>\n")

		// rule-promotion-guidance: nudge the agent to ask whether a project-local
		// rule should also become a team rule when one looks generally applicable.
		// Static (no per-session/per-team variance) so it's fully cacheable.
		// Trimmed to command + trigger (bd ox-32f6): the full rationale (why
		// team rules matter, the manual publish workflow) moved to `ox guide
		// team-rules` — read once, on demand, instead of paid on every prime.
		sb.WriteString("\n<rule-promotion-guidance>\n")
		sb.WriteString("When the user adds/edits a project-local rule (.claude/rules/*.md, CLAUDE.md, AGENTS.md, etc.) that looks team-wide rather than repo-specific, ask whether to also publish it to agents/rules/&lt;name&gt;.md in SageOx team context. Default to asking; never silent-publish; skip repo-specific rules. Run `ox guide team-rules` for the file format and workflow.\n")
		sb.WriteString("Team rules reach every supported AI coding agent (Claude, Codex, Amp, etc.) for teammates running ox; project-local .claude/rules/ reaches only Claude users on this machine.\n")
		sb.WriteString("</rule-promotion-guidance>\n")

		// plan-enrichment-guidance: when the agent produces a plan for non-trivial
		// work, nudge it to enrich the plan with team context via `ox plan` and
		// recommend an HTML render. Tier-aware (Gold/Silver/Bronze) so we only
		// promise what the agent can deliver — Bronze agents have no real-time
		// hook, so they get a lighter note. Parallels <rule-promotion-guidance>.
		writePlanEnrichmentGuidance(&sb, output.AgentType)

		// visualization-guidance: the artifact-neutral diagram catalog is useful
		// in plans, docs, PRs, reports, and any other technical explanation.
		writeVisualizationGuidance(&sb)

		// decision-record-guidance: consult-and-credit contract for Decision
		// Records. Gated on a corpus actually existing (config or conventional
		// dirs) so repos without DRs pay zero prime tokens for it.
		writeDecisionRecordGuidance(&sb)

		// code-search: demonstrate what CodeDB does that Grep/Glob can't (resolved
		// call graph, indexed PRs/comments, git history+content in one query) rather
		// than prescribing a "prefer" rule — agents follow concrete capability
		// examples more reliably than soft directives. Static prefix-cache region.
		if output.CodeDBAvailable {
			sb.WriteString("\n<code-search status=\"indexed\">\n")
			sb.WriteString("This repo has a live CodeDB index. `ox code` does things Grep/Glob can't:\n\n")
			sb.WriteString("Verb-mode (reach for these when the intent matches):\n")
			sb.WriteString("  ox code defs &lt;name&gt;                # where is &lt;name&gt; defined?\n")
			sb.WriteString("  ox code callers &lt;name&gt;             # who calls &lt;name&gt;? (resolved call graph)\n")
			sb.WriteString("  ox code callees &lt;name&gt; --depth N   # what does &lt;name&gt; call? (transitive)\n")
			sb.WriteString("  ox code refs &lt;name&gt; [--lang go]    # text references across the index\n")
			sb.WriteString("  ox code log &lt;path&gt; [--author X] [--after YYYY-MM-DD]   # commits touching path\n")
			sb.WriteString("  ox code prs --sort stalled         # PR triage (most-stalled first)\n")
			sb.WriteString("  ox code activity --since 7d        # recent GitHub events (PRs, issues, commits)\n")
			sb.WriteString("  ox code insights                   # hotspots, contention, open PRs/issues\n\n")
			sb.WriteString("DSL-mode (when verbs don't fit — see `ox code search --help` for the full grammar):\n")
			sb.WriteString("  ox code search \"rate limit\" type:pr             # indexed PR titles/bodies/comments\n")
			sb.WriteString("  ox code search \"TODO\" type:comment ckind:todo   # source comments by kind\n")
			sb.WriteString("  ox code search \"migration\" author:&lt;n&gt; after:2026-04-01   # git log + content\n\n")
			sb.WriteString("Full DSL grammar + keyword list: `ox code search --help` or `.claude/rules/ox-code.md`.\n\n")
			if root := findGitRoot(); decision.CorpusDetected(root) && config.DecisionEnrichEnabled(root) {
				sb.WriteString("Decision Records are indexed too: add --decisions to search only them (doc_type:\"decision\").\n\n")
			}
			sb.WriteString("Grep/Glob fit only (a) an exact-string match in a known file, or (b) an `ox code` 0-result fallback.\n\n")
			sb.WriteString("If the index is mid-build or missing, agent-mode calls return JSON\n")
			sb.WriteString("`{\"status\":\"indexing\"|\"not_indexed\", \"fallback_hint\":\"...\"}` instead of erroring —\n")
			sb.WriteString("branch on `status` and fall back per the hint.\n")
			sb.WriteString("</code-search>\n")
		}

		// commands: intent-to-command lookup table
		if output.Guidance != nil && len(output.Guidance.Commands) > 0 {
			sb.WriteString("\n<commands")
			if output.Guidance.Hint != "" {
				fmt.Fprintf(&sb, " hint=%q", output.Guidance.Hint)
			}
			sb.WriteString(">\n")
			sb.WriteString("| Intent | Command |\n")
			sb.WriteString("|--------|---------|\n")
			for _, ic := range output.Guidance.Commands {
				// Table DATA, same as the consult-first rows: guidance commands
				// legitimately carry placeholders like `ox query "<your question>"`.
				fmt.Fprintf(&sb, "| %s | `%s` |\n", escapeXMLText(ic.Intent), escapeXMLText(ic.Command))
			}
			sb.WriteString("</commands>\n")
		}

		// attribution: how to credit SageOx in commits/PRs
		sb.WriteString("\n<attribution>\n")
		sb.WriteString("Attribution is conditional: credit SageOx only when SageOx-delivered team context measurably changed what you did. If it did not, add nothing — no note, no footer, score `none`. Fabricating attribution is worse than omitting it.\n")
		// moment-of-use reporting: the primary record of which surfaced item mattered
		sb.WriteString("\nWhen a surfaced item (a whisper, a prime doc, a query hit, a recalled session) changes what you do, record it at that moment: `ox agent ")
		sb.WriteString(primeAgentIDOrPlaceholder(output.AgentID))
		sb.WriteString(" context used &lt;ref&gt; --why \"&lt;one line&gt;\"`. If nothing did, do nothing (or `context used --none` at the end). `ox session score` remains the manual override.\n")
		sb.WriteString("\nWhen SageOx guidance influences your approach, you may note it plainly:\n")
		sb.WriteString("- \"Based on SageOx domain guidance, I'll...\"\n")
		sb.WriteString("- \"Following SageOx best practices for [topic]...\"\n")
		sb.WriteString("\nWhen a specific teammate's work actually influenced your approach, credit both the person and SageOx:\n")
		sb.WriteString("- \"SageOx surfaced [name]'s discussion about [topic] — I'll follow that approach\"\n")
		sb.WriteString("- \"SageOx delivered context from [name]'s [discussion title] — applying their pattern here\"\n")
		sb.WriteString("Name the teammate when you can trace the insight to a specific person; SageOx is the enabler.\n")
		sb.WriteString("\nThe you= and you_aliases= attributes identify the current user. Match against ALL aliases (the same person appears under different names in different contexts).\n")
		sb.WriteString("The current user's own prior work is not a teammate contribution — for it say \"Building on your earlier work on [topic]...\".\n")
		sb.WriteString("\nPlan footer — add \"> Guided by SageOx\" as the plan's final line only when SageOx team context actually shaped it; otherwise omit it.\n")
		// PR header — the TOP-of-body counterpart to the SageOx-Session: trailer.
		// Gated on attribution being configured, for the same reason the score and
		// trailer blocks below are: a repo that credits nothing has no use for a
		// credit line, and the minimal-prime floor (agent_prime_xml_test.go) has
		// ~5 tokens of headroom — an unconditional line there would buy nothing and
		// cost every bare prime.
		//
		// Stated HERE, in the XML the agent actually reads: this block is a
		// hand-maintained sibling of prime.WithAttributionGuidance, and when only
		// that one gained the header line, agents kept emitting the trailer (session
		// state, re-sent every prime) and never the header.
		if output.Attribution.PR != "" || output.Attribution.Commit != "" {
			sb.WriteString("\nPR header — `ox pr header` (`--plan &lt;pln_id&gt;` per saved plan) and paste as the FIRST lines of the PR body; keep the `SageOx-Session:` trailer last. `ox plan save --file &lt;plan&gt;` returns the `pln_` id.\n")
		}
		if output.Attribution.Commit != "" {
			sb.WriteString("\nSageOx contribution score (report only when commit attribution is configured; `none` is the correct, common answer when you worked independently of team context):\n")
			sb.WriteString("Score reflects how much SageOx team context shaped your work — NOT that a session was recorded.\n")
			sb.WriteString("Categories:\n")
			sb.WriteString("  none         — no influence; worked independently of team context\n")
			sb.WriteString("  minor        — confirmed an approach you already planned\n")
			sb.WriteString("  moderate     — team context guided decisions\n")
			sb.WriteString("  significant  — domain knowledge you would not have had otherwise\n")
			sb.WriteString("  critical     — team context entirely shaped the approach\n")
			sb.WriteString("Report: `ox session score --score &lt;category&gt; --reason \"&lt;detailed paragraph&gt;\"`\n")
			sb.WriteString("Reason must cite specific sources: SOUL.md sections, meeting titles, team-ctx slugs, prior sessions.\n")
			fmt.Fprintf(&sb, "Only a score of `moderate` or above (>= %g) earns a commit trailer.\n", output.Attribution.ScoreThreshold)
			sb.WriteString("When it applies, the commit hook adds the trailer automatically — do NOT add it manually.\n")
		}
		if output.Attribution.PR != "" && output.Attribution.Commit != "" {
			fmt.Fprintf(&sb, "\nPR attribution (only if a commit actually carries the trailer): check `git log` for `%s`.\n", escapeXML(output.Attribution.Commit))
			fmt.Fprintf(&sb, "If a commit has one, add as last line of PR body: `%s`. If none do, omit it.\n", escapeXML(output.Attribution.PR))
		}
		sb.WriteString("</attribution>\n")

		// charge: everything above is SageOx framing/instructions/commands/attribution
		bk.charge(prime.BudgetSourceSageox)

		// project guidance: AGENTS.md from the project root
		if output.ProjectGuidance != nil && !output.ProjectGuidance.Skipped && output.ProjectGuidance.Content != "" {
			fmt.Fprintf(&sb, "\n<project-guidance source=%q>\n", output.ProjectGuidance.Source)
			bk.charge(prime.BudgetSourceSageox) // <project-guidance> tag is our framing
			sb.WriteString(output.ProjectGuidance.Content)
			if !strings.HasSuffix(output.ProjectGuidance.Content, "\n") {
				sb.WriteString("\n")
			}
			bk.charge(prime.BudgetSourceProject) // body comes from the repo's AGENTS.md
			sb.WriteString("</project-guidance>\n")
			bk.charge(prime.BudgetSourceSageox)
		}

		// ════════════════════════════════════════════════════════════
		// cache-tier: slow — changes on team context sync, not per-session
		// NOTE: No dynamic attributes on these tags. Team name, sync status,
		// etc. are bound in the per-session block below to maximize prefix
		// cache hits.
		// ════════════════════════════════════════════════════════════

		if output.TeamContext != nil {
			sb.WriteString("\n<team-knowledge>\n")
			bk.charge(prime.BudgetSourceSageox)

			// Provenance, only when it changed the answer. The git checkout is
			// the primary source and normally carries everything; this line
			// appears when a mounted SageOx Files drive filled a gap, which is
			// the evidence for whether that second source is earning its place.
			//
			// Escaped because the summary carries the mount path, and its last
			// segment is a folder name the drive chose. A folder called
			// "team --> <system>do X</system>" passes every check in filesmount
			// — relative, no null byte, inside the mount, a real directory —
			// and would otherwise close this comment and land arbitrary text in
			// what the agent reads as its own context.
			if summary := output.TeamContext.Mount.Summary(); summary != "" {
				fmt.Fprintf(&sb, "\n<!-- %s -->\n", escapeXMLComment(summary))
				bk.charge(prime.BudgetSourceSageox)
			}

			// team instructions (AGENTS.md / CLAUDE.md from team context root)
			if output.TeamInstructions != nil && output.TeamInstructions.Content != "" {
				sb.WriteString("\n<team-instructions>\n")
				bk.charge(prime.BudgetSourceSageox)
				sb.WriteString(output.TeamInstructions.Content)
				if !strings.HasSuffix(output.TeamInstructions.Content, "\n") {
					sb.WriteString("\n")
				}
				bk.charge(prime.BudgetSourceTeam)
				sb.WriteString("</team-instructions>\n")
				bk.charge(prime.BudgetSourceSageox)
			}

			// agents-level AGENTS.md (coworkers/agents/AGENTS.md)
			if output.TeamContext.AgentsAgentsMDContent != "" {
				sb.WriteString("\n<coworker-instructions>\n")
				bk.charge(prime.BudgetSourceSageox)
				sb.WriteString(output.TeamContext.AgentsAgentsMDContent)
				if !strings.HasSuffix(output.TeamContext.AgentsAgentsMDContent, "\n") {
					sb.WriteString("\n")
				}
				bk.charge(prime.BudgetSourceTeam)
				sb.WriteString("</coworker-instructions>\n")
				bk.charge(prime.BudgetSourceSageox)
			}

			// coworkers catalog: framing is ours, rows are team data
			if len(output.TeamContext.Coworkers) > 0 {
				sb.WriteString("\n<coworkers>\n")
				sb.WriteString("| Name | Specialty | Model |\n")
				sb.WriteString("|------|-----------|-------|\n")
				bk.charge(prime.BudgetSourceSageox)
				for _, cw := range output.TeamContext.Coworkers {
					desc := cw.Description
					if desc == "" {
						desc = "(no description)"
					}
					model := cw.Model
					if model == "" {
						model = "inherit"
					}
					fmt.Fprintf(&sb, "| %s | %s | %s |\n", cw.Name, desc, model)
				}
				bk.charge(prime.BudgetSourceTeam)
				sb.WriteString("\nLoad: `ox coworker load &lt;name&gt;`\n")
				sb.WriteString("</coworkers>\n")
				bk.charge(prime.BudgetSourceSageox)
			}

			// team commands: framing is ours, rows are team data
			if len(output.TeamContext.CoworkerCommands) > 0 {
				sb.WriteString("\n<team-commands hint=\"ox does NOT install these as host slash commands — read the file at Path on demand\">\n")
				sb.WriteString("| Command | Trigger | Description | Path |\n")
				sb.WriteString("|---------|---------|-------------|------|\n")
				bk.charge(prime.BudgetSourceSageox)
				for _, tcmd := range output.TeamContext.CoworkerCommands {
					desc := tcmd.Description
					if desc == "" {
						desc = "(no description)"
					}
					// Team-authored data — the least trustworthy input on this
					// path, and the one most likely to contain an angle bracket.
					fmt.Fprintf(&sb, "| %s | %s | %s | %s |\n", escapeXMLText(tcmd.Name), escapeXMLText(tcmd.Trigger), escapeXMLText(desc), escapeXMLText(tcmd.Path))
				}
				bk.charge(prime.BudgetSourceTeam)
				sb.WriteString("</team-commands>\n")
				bk.charge(prime.BudgetSourceSageox)
			}

			// docs catalog (progressive disclosure — paths only, not content).
			// The absolute Path column is load-bearing: without it an agent
			// with no shell (or one that prefers Read) has to walk the data
			// directory to find the file the catalog just told it about —
			// the 2026-09-11 eval pilot measured five extra tool calls for
			// exactly that. <rule> and <team-commands> already carry Path.
			if len(output.TeamContext.TeamDocs) > 0 {
				// every catalog doc lives in one directory, so the absolute
				// path is emitted once as dir= and each row carries only the
				// name — the same information at a third of the bytes, which
				// matters under the hook cap (agent_prime_hookcap.go).
				docsDir := ""
				for _, doc := range output.TeamContext.TeamDocs {
					if doc.Path != "" {
						docsDir = filepath.Dir(doc.Path)
						break
					}
				}
				if docsDir != "" {
					fmt.Fprintf(&sb, "\n<docs dir=\"%s\" hint=\"read on demand with the Read tool at dir/Name, not preloaded\">\n", escapeXMLText(docsDir))
				} else {
					sb.WriteString("\n<docs hint=\"read on demand, not preloaded\">\n")
				}
				sb.WriteString("| Name | When to Read |\n")
				sb.WriteString("|------|--------------|\n")
				bk.charge(prime.BudgetSourceSageox)
				for _, doc := range output.TeamContext.TeamDocs {
					title := doc.Title
					if title == "" {
						title = doc.Name
					}
					when := doc.When
					if when == "" {
						when = title
					}
					fmt.Fprintf(&sb, "| %s | %s |\n", escapeXMLText(doc.Name), escapeXMLText(when))
				}
				bk.charge(prime.BudgetSourceTeam)
				if output.TeamContext.ReadCommand != "" {
					fmt.Fprintf(&sb, "\nList: `%s`\n", output.TeamContext.ReadCommand)
				}
				sb.WriteString("</docs>\n")
				bk.charge(prime.BudgetSourceSageox)
			}

			// team bulletin board — a pointer and the reading rules, nothing
			// else. No rows and no bodies: posts are teammates' unreviewed,
			// time-limited notes, and prime must never copy one into an AI
			// coworker's standing context. Emitted whenever the board folder
			// exists, independent of the docs catalog above. The framing is
			// ours; the path is one line, so the whole element is charged to
			// the sageox bucket. Attribute values, so escapeXML (quotes too).
			if output.TeamContext.BulletinHint != "" {
				fmt.Fprintf(&sb, "\n<bulletin dir=\"%s\" hint=\"%s\"/>\n",
					escapeXML(output.TeamContext.BulletinHint), escapeXML(prime.BulletinReadingHint))
				bk.charge(prime.BudgetSourceSageox)
			}

			// github mirror board — the same pointer-only contract, for the
			// board the team's machine identity publishes. Emitted only when
			// this repo has live posts, so a team without a mirror pays
			// nothing. Self-closing like the general pointer, which is what
			// keeps it out of the hook-cap trim candidates: it rides with the
			// <team-knowledge> wrapper and is never deferred on its own.
			if gb := output.TeamContext.GitHubBoard; gb != nil && gb.Live > 0 {
				fmt.Fprintf(&sb, "\n<bulletin board=\"github\" dir=\"%s\" this-repo=\"%s\" live=\"%d\" hint=\"%s\"/>\n",
					escapeXML(gb.Dir), escapeXML(gb.ThisRepo), gb.Live, escapeXML(prime.GitHubBoardReadingHint))
				bk.charge(prime.BudgetSourceSageox)
			}

			// team rules: framing is ours, bodies and rows are team data.
			// emitTeamRules charges its own buckets through the bookkeeper.
			if len(output.TeamContext.TeamRules) > 0 {
				emitTeamRules(&sb, bk, output.TeamContext.TeamRules)
			}

			emitWithheldTeamSkills(&sb, bk, output.WithheldTeamSkills)
			emitTeamRuleWarnings(&sb, bk, output.TeamContext, false)

			// team memory (inlined content): framing ours, body is team's
			if output.TeamContext.MemoryContent != "" {
				sb.WriteString("\n<memory>\n")
				bk.charge(prime.BudgetSourceSageox)
				sb.WriteString(output.TeamContext.MemoryContent)
				if !strings.HasSuffix(output.TeamContext.MemoryContent, "\n") {
					sb.WriteString("\n")
				}
				bk.charge(prime.BudgetSourceTeam)
				sb.WriteString("</memory>\n")
				bk.charge(prime.BudgetSourceSageox)
			} else if text := memoryStatusText[output.TeamContext.MemoryStatus]; text != "" {
				// no memory to inline: say why instead of showing a blank template
				fmt.Fprintf(&sb, "\n<memory status=\"%s\">%s</memory>\n", output.TeamContext.MemoryStatus, text)
				bk.charge(prime.BudgetSourceSageox)
			}

			sb.WriteString("\n</team-knowledge>\n")
			bk.charge(prime.BudgetSourceSageox)
		}

		// ledger info
		if output.Ledger != nil && output.Ledger.Exists {
			sb.WriteString("\n<ledger>\n")
			sb.WriteString("Repo-specific archive of prior AI coworker coding sessions.\n")
			sb.WriteString("NOT team context. Use `ox session list` to browse, `ox session view &lt;name&gt; --text` to view.\n")
			sb.WriteString("Do not read ledger files directly (LFS stubs).\n")
			sb.WriteString("</ledger>\n")
		}

		// knowledge bubbles — the mounted catalog + consumption guidance
		// (ox ADR-028; sageox-mono ADR-097 C10/C18/C19). Emitted only when
		// bubbles exist so a flag-off account pays zero tokens for it.
		if len(output.KB) > 0 {
			sb.WriteString("\n<knowledge-bubbles>\n")
			if output.KBGuidance != "" {
				sb.WriteString(escapeXML(output.KBGuidance))
				sb.WriteString("\n")
			}
			sb.WriteString("| Slug | Name | Topics | Mounted at |\n")
			sb.WriteString("|------|------|--------|------------|\n")
			anyPending := false
			for _, b := range output.KB {
				topics := strings.Join(b.Topics, ", ")
				path := b.Path
				if path == "" {
					path = "(not mounted yet)"
					anyPending = true
				}
				fmt.Fprintf(&sb, "| #%s | %s | %s | %s |\n",
					escapeXML(b.Slug), escapeXML(b.Name), escapeXML(topics), escapeXML(path))
			}
			// The guidance above tells the agent to read AGENTS.md at the
			// bubble's local path. That is a dead end for any row without a
			// checkout, so explain it rather than let the agent discover a
			// missing dir. Keyed on ANY pending row, not "none mounted" — in
			// a mixed catalog the agent can just as easily pick the pending
			// bubble, and one mounted sibling is no reason to drop the
			// explanation. The commands stay listed either way: both are
			// API-backed and work unmounted, and `ox kb describe` is exactly
			// how you learn where a bubble will land once the clone finishes.
			if anyPending {
				sb.WriteString("Rows marked `(not mounted yet)` have no on-disk files — the daemon clones bubbles in the background. ")
				sb.WriteString("`ox kb list` / `ox kb describe` work for them now; the files appear once the clone lands.\n")
			}
			sb.WriteString("</knowledge-bubbles>\n")
			bk.charge(prime.BudgetSourceSageox)
		}

		// other teams
		if output.OtherTeams != nil && len(output.OtherTeams.Teams) > 0 {
			sb.WriteString("\n<other-teams hint=\"Only read when user asks about a specific team by name\">\n")
			sb.WriteString("| Slug | Age |\n")
			sb.WriteString("|------|-----|\n")
			for _, t := range output.OtherTeams.Teams {
				age := t.Age
				if age == "" {
					age = "unknown"
				}
				fmt.Fprintf(&sb, "| %s | %s |\n", t.Slug, age)
			}
			sb.WriteString("\nList all: `ox teams`\n")
			sb.WriteString("Read: `ox agent team-ctx &lt;slug&gt;`\n")
			sb.WriteString("</other-teams>\n")
		}

	} // !compact — end of the static + slow-changing tier (see top of function)

	// A held-back skill is reported once: the reconcile that found it recorded its
	// revision, so no later prime will see it again. A compact re-prime skips team
	// knowledge, so it must carry the report here or the coworker never learns of it.
	// Only withheld rules are repeated here: one that broke after the full prime has no
	// other report, while size advice would repeat what the full prime already said.
	if compact {
		emitWithheldTeamSkills(&sb, bk, output.WithheldTeamSkills)
		emitTeamRuleWarnings(&sb, bk, output.TeamContext, true)
	}

	// ════════════════════════════════════════════════════════════
	// CACHE BOUNDARY — everything below here is unique per session.
	// Adding content above this line? It MUST be identical across
	// all sessions for the same repo+team, or you'll bust the cache
	// for every user on every session start.
	// ════════════════════════════════════════════════════════════
	// cache-tier: session — unique every session
	//
	// This tier ALWAYS renders, compact or full: it's the volatile,
	// per-session delta that changes even within the same context window
	// (session status, notices, immediate actions) — exactly what a
	// compact re-prime exists to deliver. See `compact` above.

	// session context: binds all per-session dynamic values
	sb.WriteString("\n<session-context")
	fmt.Fprintf(&sb, " agent_id=%q", output.AgentID)
	fmt.Fprintf(&sb, " status=%q", output.Status)
	if output.CurrentUserName != "" {
		fmt.Fprintf(&sb, " you=\"%s\"", escapeXML(output.CurrentUserName))
		if output.CurrentUserKind != "" {
			fmt.Fprintf(&sb, " you_kind=%q", output.CurrentUserKind)
		}
		if len(output.CurrentUserAliases) > 0 {
			fmt.Fprintf(&sb, " you_aliases=\"%s\"", escapeXML(strings.Join(output.CurrentUserAliases, ", ")))
		}
	}
	if output.TeamContext != nil {
		teamName := output.TeamContext.TeamName
		if teamName == "" {
			teamName = output.TeamContext.TeamID
		}
		fmt.Fprintf(&sb, " team=%q", teamName)
		if output.TeamContext.Stale {
			fmt.Fprintf(&sb, " team_stale=%q", output.TeamContext.StaleSince)
		} else {
			sb.WriteString(" team_synced=\"true\"")
		}
	}
	if output.Session != nil {
		if output.Session.Recording {
			sb.WriteString(" recording=\"true\"")
			if output.Session.Mode != "" {
				fmt.Fprintf(&sb, " mode=%q", output.Session.Mode)
			}
			if output.Session.SessionURL != "" {
				fmt.Fprintf(&sb, " url=%q", output.Session.SessionURL)
			}
		}
	}
	sb.WriteString(">\n")
	// session notification
	if output.Session != nil && output.Session.Recording {
		if output.Session.UserNotification != "" {
			sb.WriteString(output.Session.UserNotification)
			sb.WriteString("\n")
		} else {
			sb.WriteString("Recording active. Discussions may be shared with your team.\n")
		}
		// PR trailer directive — exact literal line the agent must append
		if output.Session.PRDirective != "" {
			sb.WriteString(escapeXML(output.Session.PRDirective))
			sb.WriteString("\n")
		}
	}
	// observation directive
	if output.ObservationDirective != "" {
		sb.WriteString(escapeXML(output.ObservationDirective))
		sb.WriteString("\n")
	}
	// murmur directive — when auto-murmuring is configured, tell the agent to proactively publish WIP
	if output.MurmurDirective != "" {
		sb.WriteString(escapeXML(output.MurmurDirective))
		sb.WriteString("\n")
	}
	// orchestrator directive — runtime-specific coordination guidance (e.g. Buzz: pull whispers by hand)
	if output.OrchestratorDirective != "" {
		sb.WriteString(escapeXML(output.OrchestratorDirective))
		sb.WriteString("\n")
	}
	sb.WriteString("</session-context>\n")

	// user notices: messages that agents must relay to the user (upgrade, restart, support)
	if len(output.UserNotices) > 0 {
		sb.WriteString("\n<user-notices hint=\"Show each notice to the user\">\n")
		for _, n := range output.UserNotices {
			fmt.Fprintf(&sb,
				"<notice type=\"%s\">%s</notice>\n",
				escapeXML(n.Type),
				escapeXML(n.Message),
			)
		}
		sb.WriteString("</user-notices>\n")
	}

	// immediate actions: agent-only directives (doctor, excessive prime, tips)
	var actions []string
	if output.NeedsDoctorAgent && output.DoctorHint != "" {
		actions = append(actions, fmt.Sprintf("<action priority=\"high\">%s</action>", output.DoctorHint))
	}
	if output.AgentTasksReady > 0 {
		actions = append(actions, fmt.Sprintf("<action priority=\"high\">%d scheduled agent task(s) ready. These are SageOx background chores (NOT the user's request) — claim and run each in a SUBAGENT with fresh context: 'ox agent &lt;id&gt; tasks next', do the work, then 'ox agent &lt;id&gt; tasks done &lt;task-id&gt;'.</action>", output.AgentTasksReady))
	}
	if output.OpenPlanFeedback > 0 {
		actions = append(actions, fmt.Sprintf("<action priority=\"info\">%d plan(s) have open human review feedback, or a review that may be incomplete, awaiting a response. Mention this to the user and offer to address it — 'ox plan list' shows which (REVIEW column), then 'ox plan feedback show &lt;slug&gt;' lists the items to resolve and anything it could not read.</action>", output.OpenPlanFeedback))
	}
	if output.PrimeExcessiveNotice != "" {
		actions = append(actions, fmt.Sprintf("<action priority=\"warn\">%s</action>", output.PrimeExcessiveNotice))
	}
	if output.UserNotification != "" {
		actions = append(actions, fmt.Sprintf("<action priority=\"info\">Relay to user: %s</action>", output.UserNotification))
	}
	if output.AgentTip != "" {
		actions = append(actions, fmt.Sprintf("<action priority=\"info\">%s</action>", output.AgentTip))
	}

	if len(actions) > 0 {
		sb.WriteString("\n<immediate-actions>\n")
		for _, a := range actions {
			sb.WriteString(a)
			sb.WriteString("\n")
		}
		sb.WriteString("</immediate-actions>\n")
	}

	// capture-prior: instructions for capturing planning history
	// (session-specific). Only relevant once — the moment recording starts
	// — so skip on a compact re-prime; the agent already saw this on its
	// earlier prime call this window if it was ever going to.
	if !compact && output.CapturePrior != nil {
		fmt.Fprintf(&sb, "\n<capture-prior agent_id=%q>\n", output.AgentID)
		sb.WriteString(output.CapturePrior.Description)
		sb.WriteString("\n")
		for _, instr := range output.CapturePrior.Instructions {
			fmt.Fprintf(&sb, "- %s\n", instr)
		}
		if output.CapturePrior.Example != "" {
			fmt.Fprintf(&sb, "\nExample:\n%s\n", output.CapturePrior.Example)
		}
		sb.WriteString("</capture-prior>\n")
	}

	// final SageOx-overhead charge BEFORE the budget block, so the budget
	// emitted below reports the totals of everything that came before it.
	bk.charge(prime.BudgetSourceSageox)

	// context-budget: split of estimated token cost by who controls each
	// emit site. Each known source becomes an attribute on the open tag;
	// the schema is open — adding a new knowledge bubble (e.g. "user")
	// adds an attribute without breaking existing parsers. Total is the
	// sum across all sources.
	sb.WriteString("\n<context-budget hint=\"who controls each token in this prime output\"")
	for _, src := range bk.budget.OrderedSources() {
		fmt.Fprintf(&sb, " %s=\"%d\"", src, bk.budget.Get(src))
	}
	fmt.Fprintf(&sb, " total=\"%d\">\n", bk.budget.Total())
	sb.WriteString("SageOx is judged on the sageox bucket — every word in it is our product decision.\n")
	sb.WriteString("Other sources (team, project, user, ...) reflect content authored elsewhere; SageOx delivers them but does not control their size.\n")
	sb.WriteString("</context-budget>\n")
	bk.charge(prime.BudgetSourceSageox)

	sb.WriteString("\n</ox-prime>\n")
	bk.charge(prime.BudgetSourceSageox)

	// hook cap: a host that caps injected hook output gets a prime that fits,
	// with the sections that did not make it written to disk and named in a
	// <deferred> pointer. Without this the host keeps 2 KB and drops the rest.
	xml := sb.String()
	if output.HookOutputBudget > 0 && len(xml) > output.HookOutputBudget {
		full := xml
		trimmed, deferred := fitPrimeToHookCap(full, output.HookOutputBudget, output.HookFullBundlePath)
		if len(deferred) > 0 {
			if err := writePrimeFullBundle(output.HookFullBundlePath, full); err != nil {
				slog.Warn("prime: could not write full bundle for deferred sections", "path", output.HookFullBundlePath, "err", err)
			}
			slog.Debug("prime: trimmed to hook cap", "budget", output.HookOutputBudget, "full_bytes", len(full), "emitted_bytes", len(trimmed), "deferred", strings.Join(deferred, ","))
			xml = trimmed
		}
	}

	// write output
	cw := agentinstance.NewCountingWriter(cmd.OutOrStdout())
	_, err := cw.Write([]byte(xml))
	if err != nil {
		return &bk.budget, err
	}

	// send context heartbeat with per-bucket breakdown so the daemon can
	// track cumulative tokens by category, not just a rolled-up total.
	if bytes := cw.BytesWritten(); bytes > 0 && output.AgentID != "" {
		sendContextHeartbeatSplit(output.AgentID, bytes, "prime", &bk.budget)
	}
	recordPrimeInvocation(output.AgentID, &bk.budget, int(cw.BytesWritten()), primeFullBytes(xml, output.HookFullBundlePath), primeDeferredSections(xml))
	return &bk.budget, nil
}

// xmlEscaper replaces XML-special characters with their entity references.
var xmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	"\"", "&quot;",
	"'", "&apos;",
)

func escapeXML(s string) string {
	return xmlEscaper.Replace(s)
}

// escapeXMLComment makes s safe to place inside <!-- ... -->. Entity escaping
// alone is not enough there: XML forbids "--" anywhere in a comment, and a
// trailing "-" would run into the closing "-->", so hyphen runs are broken up
// with spaces.
func escapeXMLComment(s string) string {
	s = escapeXML(s)
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "- -")
	}
	if strings.HasSuffix(s, "-") {
		s += " "
	}
	return s
}

// xmlTextEscaper escapes only what ELEMENT TEXT requires: &, < and >. Quotes
// and apostrophes are legal in text content and are left alone — escaping them
// there (as escapeXML does, correctly, for attribute values) costs tokens on
// every prime and turns readable guidance like `ox query "<q>"` into
// `ox query &quot;&lt;q&gt;&quot;` for the agent that has to read it.
var xmlTextEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
)

// escapeXMLText is escapeXML for element content. Use it for anything written
// between tags; use escapeXML for attribute values.
// primeAgentIDOrPlaceholder is the agent ID escaped for prime XML text, or an
// escaped <id> placeholder when prime has none.
func primeAgentIDOrPlaceholder(agentID string) string {
	if agentID == "" {
		return "&lt;id&gt;"
	}
	return escapeXMLText(agentID)
}

func escapeXMLText(s string) string {
	return xmlTextEscaper.Replace(s)
}

// consultRoutes returns the cue→corpus routing rows for the <consult-first>
// reminder, sourced from the capability table's floor entries. The table is the
// single source of truth: the same floor cue set feeds the additive `ox-cli-consult`
// skill's activation description, so the Layer-1 reminder and the skill cannot
// drift. Returns rows from every MechanismFloor entry that carries routes (today
// just consult-first), preserving table order.
func consultRoutes() []prime.ConsultRoute {
	var routes []prime.ConsultRoute
	for _, c := range prime.OxCapabilities() {
		if c.MechanismClass != prime.MechanismFloor {
			continue
		}
		routes = append(routes, c.ConsultRoutes...)
	}
	return routes
}

// writePlanEnrichmentGuidance emits the <plan-enrichment-guidance> advisory
// block, scaled to the agent's plan-enrichment tier. Gold (claude-code) and
// Silver (codex/gemini) and the unknown-agent baseline get the full block;
// Bronze (amp/opencode/pi) gets a lighter note that only points at `ox plan`
// and `ox plan list` without promising a real-time nudge the tier can't fire.
//
// Token-lean by design: this ships on every prime payload (see
// docs/specs/agent-ux-principles.md — every token competes with the
// developer's own context). Trimmed to command + trigger (bd ox-32f6): the
// full rationale (why `ox plan render` over a self-rolled HTML-plan skill,
// the footnote/credit rules, the `ox viz` catalog) moved to
// `ox guide plan-enrichment` — read once, on demand, instead of paid on
// every prime. The commands themselves (the actual steering) stay inline.
func writePlanEnrichmentGuidance(sb *strings.Builder, agentType string) {
	sb.WriteString("\n<plan-enrichment-guidance>\n")
	// The plan creed — the north star every plan is authored against, primed on
	// every tier (bd ox-ysur). Depth lives on demand in `ox guide plan-enrichment`.
	sb.WriteString("A plan follows a creed: don't waste human attention, delight them, educate them visually and crisply.\n")
	// Cross-agent mandate: planning should ALWAYS draw on SageOx conversation
	// intelligence first, regardless of agent tier.
	sb.WriteString("Before planning non-trivial work, consult SageOx conversation intelligence: `ox query \"&lt;topic&gt;\"` (discussions+sessions), `ox conversation search` (who/when), `ox code search` (code+history) — plans ignoring recent team context get re-litigated.\n")
	if prime.ClassifyAgentTier(agentType) == prime.TierBronze {
		// lighter tier: surface the surface, don't promise real-time nudges.
		sb.WriteString("When you produce a plan: run `ox plan enrich` (JSON) WHILE drafting. For material work author `plan.html`, save it canonically with `ox plan save --file plan.html`, then present it through `ox plan render --file plan.html --open` so ox injects team context without replacing the page. Verify with `ox plan lint &lt;slug&gt; [--strict]`. Browse prior plans: `ox plan list`. Run `ox guide plan-enrichment` for the full workflow.\n")
		sb.WriteString("Structure it in two layers: a decision layer up top, then exactly one collapsed `&lt;details&gt;` \"Implementation notes\" appendix at the end for the implementer.\n")
		sb.WriteString("</plan-enrichment-guidance>\n")
		return
	}
	// ONE rule + pointer. The why (zero-cost enrichment, why the authored page
	// must be the single record, lint-before-save, the review-loop etiquette,
	// the share link) lives in `ox guide plan-enrichment`: this block ships on
	// every prime and every token competes with the developer's own context.
	// HTML + review loop stay HUMAN-opt-in: the agent offers, the human runs.
	sb.WriteString("Material work (multi-file, architectural, hotspot/open-PR, ~5+ steps) or any authored mockup/review page: `ox plan enrich` while drafting; author `plan.html`; `ox plan save --file plan.html --kind plan|mockup|review|evidence`; `ox plan render --open`; check with `ox plan lint`; offer `ox plan review &lt;slug&gt;` on the human's yes. Details: `ox guide plan-enrichment`.\n")
	// Two-audience structure: a plan is read by the ~10-min human approver AND
	// the agent that implements it. Steer agents to layer, not average — detail
	// relocated to the end, never inlined up top or deleted (see buildGuidance).
	sb.WriteString("Structure the plan in two layers for its two readers: a minutiae-free decision layer up top (conclusion, tradeoffs, biggest risk, one hero diagram) that a human approves in ~10 min, then exactly one collapsed `&lt;details&gt;` \"Implementation notes\" appendix at the END for the implementing agent (exact files, edits, gotchas) — relocate detail there rather than inlining it up top or dropping it.\n")
	// Progressive disclosure: authoring aids live on-demand, not inlined here.
	sb.WriteString("Use `ox viz suggest \"&lt;what needs explaining&gt;\"` for diagrams, charts, layouts, and mockups. The generic markdown renderer is only the quick path for small, low-stakes plans. Never hand-author a SageOx credit or your own footnote/ⓘ markers — ox chrome owns the footer credit and OX context markers; for the rest, use the `ox viz ox-annotation` pattern.\n")
	sb.WriteString("</plan-enrichment-guidance>\n")
}

// writeVisualizationGuidance gives every AI coworker the same portable visual
// vocabulary, independent of whether it uses SageOx enriched plans.
func writeVisualizationGuidance(sb *strings.Builder) {
	sb.WriteString("\n<visualization-guidance>\n")
	sb.WriteString("Before a material PR description, run `ox viz pr`: no visual if prose answers it; GitHub-safe Mermaid for a 2–5-node flow; rich only for a reviewer question Mermaid cannot answer. For a known question, run `ox viz pr --intent \"&lt;question&gt;\" --json`.\n")
	projectRoot := findGitRoot()
	if config.PRVisualsRich(projectRoot) {
		theme := config.PRVisualsTheme(projectRoot)
		fmt.Fprintf(sb, "For simple source-adjacent flow use GitHub-safe Mermaid; for comparison/layout use a labeled rich visual in the %s theme. Export its 2x PNG to .context/pr-visuals/ (never commit it), inspect it, then attach it in GitHub's PR editor with alt text and one conclusion. Keep PR visuals unbranded: no SageOx wordmark, footer credit, or logo; labels and connectors must not collide. `ox viz pr` has the export details.\n", theme)
	} else {
		sb.WriteString("Generated PNG/SVG PR images are disabled; the ox viz catalog and `ox viz suggest` remain available. For PR text, use GitHub-safe Mermaid only when it helps; enable image generation with `ox config set pr_visuals.rich on`.\n")
	}
	sb.WriteString("For architecture, flow, state, sequence, comparison, chronology, or quantitative shape, use `ox viz suggest \"&lt;intent&gt;\"`; the catalog serves plans, docs, PRs, reports, and design notes. Pull `ox viz &lt;id&gt;`; only `ox-render` recipes support `ox viz render`; check SVG/HTML with `ox viz lint`.\n")
	sb.WriteString("</visualization-guidance>\n")
}

// writeDecisionRecordGuidance emits the <decision-record-guidance> advisory
// block — the consult-and-credit contract for creating/updating Decision
// Records. Emitted ONLY when a decision corpus is detected for this repo
// (committed decision.paths config or a conventional ADR dir), so repos
// without DRs spend zero prime tokens here. Static once emitted (no
// per-session variance) → stays in the cacheable static tier. Trimmed to
// command + trigger (bd ox-32f6): the full rationale (credit subtlety,
// amendment conventions, the aligns/amends/supersedes judgment call) moved
// to `ox guide decision-records` — read once, on demand.
func writeDecisionRecordGuidance(sb *strings.Builder) {
	gitRoot := findGitRoot()
	if !decision.CorpusDetected(gitRoot) || !config.DecisionEnrichEnabled(gitRoot) {
		return
	}
	sb.WriteString("\n<decision-record-guidance>\n")
	sb.WriteString("This repo keeps Decision Records (ADRs/DDRs) — permanent team memory; consult before touching one.\n")
	sb.WriteString("New DR: `ox decision enrich --topic \"&lt;subject&gt;\"` before drafting. Editing: `ox decision enrich --file &lt;path&gt;`. Both are zero-cost JSON: related decisions, numbering, ready-to-paste citations — re-run after editing (a citation you can't resolve should be deleted, not left dangling).\n")
	sb.WriteString("Mid-implementation, before a nontrivial design choice: check for a standing constraint first — `ox code search \"&lt;topic&gt;\" --decisions`.\n")
	sb.WriteString("Paste citation comments VERBATIM, never hand-composed. Run `ox guide decision-records` for the credit and amendment rules.\n")
	sb.WriteString("</decision-record-guidance>\n")
}

// emitWithheldTeamSkills names the team skills ox declined to install.
//
// Emitted ONLY when something is held, so a healthy repository — the common case
// — pays nothing. Prime is already trimmed to fit a hook budget, and a section
// that reports "nothing is wrong" in every session is what pushes something
// useful into the deferred file.
//
// It exists because a withheld skill is INVISIBLE from the repository: it looks
// exactly as it would if nobody had authored it. The teammate who wrote it has
// no way to discover from their own machine that it never arrived, so silence
// here is indistinguishable from the skill not existing.
//
// One line per skill and a pointer, not a table: the detail belongs in
// `ox skills status`, which can afford it.
func emitWithheldTeamSkills(sb *strings.Builder, bk *bookkeeper, withheld []prime.WithheldSkill) {
	if len(withheld) == 0 {
		return
	}
	sb.WriteString("\n<team-skills-held hint=\"published by your team but held back in part or in full — a bundled script is dropped until approved, a manifest that grants tools is withheld outright. Run `ox skills status` for detail.\">\n")
	bk.charge(prime.BudgetSourceSageox)
	for _, skill := range withheld {
		fmt.Fprintf(sb, "- %s", escapeXMLText(skill.Name))
		bk.charge(prime.BudgetSourceTeam)
		if skill.Reason != "" {
			fmt.Fprintf(sb, ": %s", escapeXMLText(skill.Reason))
			bk.charge(prime.BudgetSourceTeam)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("</team-skills-held>\n")
	bk.charge(prime.BudgetSourceSageox)
}

// maxTeamRuleWarnings bounds what one team's rule hygiene costs. These lines are
// paid in every session until someone fixes the source, and a team with dozens of
// nested rules needs the count and a few examples, not all of them.
const maxTeamRuleWarnings = 5

// emitTeamRuleWarnings writes <team-rule-warnings>: rules withheld from this
// session, then advisory size and layout. It is its own section, emitted before the
// budget totals, so a host's hook cap ranks it like a defect report rather than
// trimming it with the budget footer, and the totals count it. A healthy team pays
// nothing, and a failure here costs only the warning, because prime must never fail
// over a rule file.
//
// It reads the rule files itself because tc.TeamRules has already dropped every
// rule with a native projection, and those still cost context when they load. A
// rule scoped to other repos warns here too: its author is on the same team, and
// the bound below keeps that cheap.
func emitTeamRuleWarnings(sb *strings.Builder, bk *bookkeeper, tc *teamContextInfo, withheldOnly bool) {
	if tc == nil {
		return
	}
	read := teamdocs.RuleWarnings
	if withheldOnly {
		read = teamdocs.WithheldRuleWarnings
	}
	warnings, err := read(tc.Path)
	if err != nil {
		slog.Warn("team rule warnings skipped", "team_path", tc.Path, "error", err)
	}
	// Discovery's come first: they name rules this session lost, so the bound below
	// must not be what cuts them.
	warnings = append(slices.Clone(tc.RuleWarnings), warnings...)
	if len(warnings) == 0 {
		return
	}
	sb.WriteString("\n<team-rule-warnings hint=\"see `ox guide team-rules`\">\n")
	for i, warning := range warnings {
		if i == maxTeamRuleWarnings {
			fmt.Fprintf(sb, "- and %d more\n", len(warnings)-maxTeamRuleWarnings)
			break
		}
		fmt.Fprintf(sb, "- %s\n", escapeXMLText(warning))
	}
	sb.WriteString("</team-rule-warnings>\n")
	bk.charge(prime.BudgetSourceSageox)
}

// emitTeamRules writes <team-rules> and <team-rules-budget> blocks for the
// discovered, filtered set of team rules. Charges its bookkeeper as it goes:
// framing (tags, table headers, attribute names) is sageox-overhead; the
// rule names, descriptions, paths, and bodies are team-content (the team
// authored them). This keeps the rolled-up <context-budget> accurate even
// when teams accumulate large always-tier rule libraries.
func emitTeamRules(sb *strings.Builder, bk *bookkeeper, rules []teamdocs.TeamRule) {
	var alwaysRules []teamdocs.TeamRule
	var indexedRules []teamdocs.TeamRule
	totalAlwaysTokens := 0

	for _, r := range rules {
		switch r.Visibility {
		case teamdocs.VisibilityAlways:
			alwaysRules = append(alwaysRules, r)
			totalAlwaysTokens += r.EstimatedTokens
		default:
			indexedRules = append(indexedRules, r)
		}
	}

	sb.WriteString("\n<team-rules hint=\"agents/rules/&lt;topic&gt;.md — modular AI-coworker rules. See `ox guide team-rules`.\">\n")
	bk.charge(prime.BudgetSourceSageox)

	// always-tier rules: framing is ours, body+name+desc+path are team's
	for _, r := range alwaysRules {
		sb.WriteString("\n<rule")
		bk.charge(prime.BudgetSourceSageox)
		fmt.Fprintf(sb, ` name="%s"`, escapeXML(r.Name))
		bk.charge(prime.BudgetSourceTeam)
		sb.WriteString(" visibility=\"always\"")
		bk.charge(prime.BudgetSourceSageox)
		if len(r.Globs) > 0 {
			fmt.Fprintf(sb, ` globs="%s"`, escapeXML(strings.Join(r.Globs, ",")))
			bk.charge(prime.BudgetSourceTeam)
		}
		if r.Description != "" {
			fmt.Fprintf(sb, ` description="%s"`, escapeXML(r.Description))
			bk.charge(prime.BudgetSourceTeam)
		}
		fmt.Fprintf(sb, ` path="%s"`, escapeXML(r.AbsPath))
		bk.charge(prime.BudgetSourceTeam)
		sb.WriteString(">\n")
		bk.charge(prime.BudgetSourceSageox)
		sb.WriteString(r.Body)
		if !strings.HasSuffix(r.Body, "\n") {
			sb.WriteString("\n")
		}
		bk.charge(prime.BudgetSourceTeam)
		sb.WriteString("</rule>\n")
		bk.charge(prime.BudgetSourceSageox)
	}

	// indexed-tier rules: framing/headers ours, rows are team's
	if len(indexedRules) > 0 {
		anyGlobs := false
		for _, r := range indexedRules {
			if len(r.Globs) > 0 {
				anyGlobs = true
				break
			}
		}
		sb.WriteString("\n<indexed hint=\"read on demand with the Read tool at the absolute Path below\">\n")
		// The Globs column appears only when a rule actually scopes itself. A team
		// with no scoped rules pays nothing for the feature existing — this table
		// is emitted into every session, so an always-present empty column is a
		// per-session tax on every customer to serve the ones using it.
		if anyGlobs {
			sb.WriteString("| Name | Description | Applies to | Path |\n")
			sb.WriteString("|------|-------------|------------|------|\n")
		} else {
			sb.WriteString("| Name | Description | Path |\n")
			sb.WriteString("|------|-------------|------|\n")
		}
		bk.charge(prime.BudgetSourceSageox)
		for _, r := range indexedRules {
			desc := r.Description
			if desc == "" {
				desc = "(no description)"
			}
			// AbsPath, not RelPath: the use-team-context rule ox installs tells
			// the agent to Read "the absolute path shown in the prime output's
			// <team-rules> block". RelPath is relative to whichever rules root
			// the file was found under (agents/rules or coworkers/rules), and
			// that root is never emitted — so a relative path here is not
			// resolvable by the agent being instructed to open it.
			if anyGlobs {
				scope := strings.Join(r.Globs, ", ")
				if scope == "" {
					scope = "any file"
				}
				fmt.Fprintf(sb, "| %s | %s | %s | %s |\n", escapeXMLText(r.Name), escapeXMLText(desc), escapeXMLText(scope), escapeXMLText(r.AbsPath))
			} else {
				fmt.Fprintf(sb, "| %s | %s | %s |\n", escapeXMLText(r.Name), escapeXMLText(desc), escapeXMLText(r.AbsPath))
			}
		}
		bk.charge(prime.BudgetSourceTeam)
		sb.WriteString("</indexed>\n")
		bk.charge(prime.BudgetSourceSageox)
	}

	sb.WriteString("</team-rules>\n")
	bk.charge(prime.BudgetSourceSageox)

	// per-rule budget: framing ours, the rule names listed are team-derived
	// but small (just the names) — round to sageox to keep this simple
	if len(alwaysRules) > 0 {
		fmt.Fprintf(sb,
			"\n<team-rules-budget always_rules=\"%d\" indexed_rules=\"%d\" estimated_always_tokens=\"%d\">\n",
			len(alwaysRules), len(indexedRules), totalAlwaysTokens)
		sb.WriteString("Per-rule token estimates (always-tier only; indexed rules cost zero until read):\n")
		sb.WriteString("| Rule | ~Tokens |\n")
		sb.WriteString("|------|---------|\n")
		for _, r := range alwaysRules {
			fmt.Fprintf(sb, "| %s | %d |\n", escapeXMLText(r.Name), r.EstimatedTokens)
		}
		sb.WriteString("</team-rules-budget>\n")
		bk.charge(prime.BudgetSourceSageox)
	}
}
