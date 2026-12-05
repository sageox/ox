// Package livesummary writes the summary a live coding session closes with: the
// summarizer, prompt and validators `ox session import` uses, run through the
// CLI of the agent that recorded the session (the person's own login and
// model). Both closers use it: `ox session stop`, and the daemon when it
// finishes the close a SessionEnd hook asked for.
package livesummary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/pkg/sessionsummary"
)

// Bounded is the summary for a session of the given agent (any adapter name),
// or none for a failure or a timeout, so the close never waits on it longer
// than livesession.SummaryBudget and never fails because of it. entries are
// raw.jsonl-shaped lines, already redacted.
func Bounded(ctx context.Context, log *slog.Logger, adapterName string, entries []map[string]any) livesession.Summary {
	agent := adapters.CanonicalAdapterName(adapterName)
	runner := Runner(agent)
	return livesession.BoundedSummary(ctx, livesession.SummaryRun{
		Log: log.With("agent", agent),
		Summarize: func(ctx context.Context) (livesession.Summary, error) {
			return Summarize(ctx, runner, agent, sessionsummary.EntriesFromRaw(entries))
		},
	})
}

// ForStream is Bounded over a stream's own spool: exactly what the stream
// carries, so a conversation resumed after an agent exit is summarized whole.
func ForStream(ctx context.Context, log *slog.Logger, dir string, st livesession.State) livesession.Summary {
	stored, err := session.ReadSessionFromPath(filepath.Join(dir, "spool.jsonl"))
	if err != nil {
		log.WarnContext(ctx, "live_session_summary", "outcome", "error", "error", "read spool")
		return livesession.Summary{}
	}
	return Bounded(ctx, log, st.Agent, stored.Entries)
}

// Runner is the summarizer CLI for an agent, or nil for one whose
// CLI cannot summarize a transcript headless: its sessions close without one.
func Runner(agent string) agentwork.Runner {
	switch agent {
	case "claude-code", "codex", "gemini":
		name := agent
		if agent == "claude-code" {
			name = "claude"
		}
		return agentwork.NewRunner(name, slog.Default())
	}
	return nil
}

// Summarize generates the summary markdown for entries, with the quality
// category the summarizer gave the session. A single attempt: the stop is
// waiting, and a rejected or failed answer is not worth a retry the budget may
// not cover.
func Summarize(ctx context.Context, runner agentwork.Runner, agent string, entries []sessionsummary.Entry) (livesession.Summary, error) {
	// The prefilter leaves a session of more than RichnessMinEntries entries
	// to the model however little was typed. A close keeps the typed-text
	// floor at any length: an agent with no summarizer CLI (see Runner) would
	// close that session with no summary.
	if stub, thin := sessionsummary.MaybeBuildSkipSummary(entries); thin || sessionsummary.TerseUser(entries) {
		// every close carries a summary (owner ruling, 2026-11-20): a session
		// too thin to be worth a model call is summarized by what the person
		// asked. Not the Ledger's stub: it echoes whole prompts, and a long one
		// would push the summary past the wire limit, which drops it.
		resp := promptSummary(entries, "Brief session", "A brief session.")
		// The prefilter's verdict (skip) is the one the Ledger's finalize gives
		// this session. A longer session with a short prompt gets none: the
		// Ledger leaves that one to the model, and no model ran here. No entries
		// get none either: a close sends a summary only for a stream that holds
		// a prompt, so none means the transcript could not be read.
		if thin && len(entries) > 0 {
			resp.QualityCategory = stub.QualityCategory
		}
		return summaryOf(resp), nil
	}
	if runner == nil || !runner.Available() {
		return livesession.Summary{}, fmt.Errorf("no summarizer CLI available for agent %q", agent)
	}
	workDir, err := os.MkdirTemp("", "ox-live-summary-*")
	if err != nil {
		return livesession.Summary{}, fmt.Errorf("summary workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }() // scratch dir; nothing to flush

	model := ""
	if agent == "claude-code" {
		model = sessionsummary.DefaultSummaryModel()
	}
	prompt := sessionsummary.BuildInlineSummaryPrompt(sessionsummary.TrimEntriesForBudget(entries, sessionsummary.ImportPromptBudget))
	res, err := runner.Run(ctx, agentwork.RunRequest{
		Prompt: prompt, WorkDir: workDir, Model: model, Isolated: true, TimeoutOverride: livesession.SummaryBudget,
	})
	if err != nil {
		// the runner's error can quote up to 2 KiB of the CLI's stdout or
		// stderr, which is transcript-derived model text, and BoundedSummary
		// logs this error: keep only the cancel or deadline cause
		if ctxErr := ctx.Err(); ctxErr != nil {
			return livesession.Summary{}, fmt.Errorf("run summarizer: %w", ctxErr)
		}
		return livesession.Summary{}, errors.New("run summarizer failed")
	}
	if res.ExitCode != 0 {
		return livesession.Summary{}, fmt.Errorf("summarizer exited with code %d", res.ExitCode)
	}
	resp, err := sessionsummary.ParseAndValidate(res.Output, len(entries))
	if err != nil {
		// the validator's error quotes the rejected title, summary or outcome,
		// which are transcript content and must not reach any log
		return livesession.Summary{}, errors.New("summary validation failed")
	}
	if sessionsummary.IsSkipCategory(resp) {
		// The model judged it not worth sharing, and may then leave out its
		// title and summary. A live close still carries one: the model's own
		// when it wrote a summary, else what the person asked under the
		// model's title. A title alone is no summary: the viewer's card shows
		// the body under the title, so it would show nothing.
		if strings.TrimSpace(resp.Summary) != "" {
			return summaryOf(resp), nil
		}
		title := strings.TrimSpace(resp.Title)
		if title == "" {
			title = "Routine session"
		}
		brief := promptSummary(entries, title, "A routine session.")
		brief.QualityCategory = resp.QualityCategory
		return summaryOf(brief), nil
	}
	return summaryOf(resp), nil
}

// summaryOf is resp's markdown, with its quality category when that is skip or
// share. The markdown is never empty: promptSummary titles its response, a
// model's skip comes here only with summary text, and validation requires a
// shared summary's title.
func summaryOf(resp *sessionsummary.SummarizeResponse) livesession.Summary {
	summary := livesession.Summary{Text: Markdown(resp)}
	// the category is model output and is not secret-scanned like the text
	switch resp.QualityCategory {
	case sessionsummary.QualityCategorySkip, sessionsummary.QualityCategoryShare:
		summary.QualityCategory = resp.QualityCategory
	}
	return summary
}

// promptsShown and promptRunes bound promptSummary: a session summarized by
// what the person asked shows the first few prompts, each cut to a sentence
// or two. That says what the session was about without restating the
// transcript the page already shows, and keeps the summary far below the
// close's wire limit (sessionstream.MaxSummaryBytes) however long a prompt is.
const (
	promptsShown = 3
	promptRunes  = 200
)

// promptSummary is the summary of a session no model summary covers: lead,
// then the person's first prompts, in order. With no prompt to quote (none
// typed, or every one withheld as a secret) it is the lead and a fixed line,
// never nil: every close carries a summary.
// The entries are what the stream carried (see the callers), so a prompt the
// stream withheld as a secret is never copied here.
func promptSummary(entries []sessionsummary.Entry, title, lead string) *sessionsummary.SummarizeResponse {
	var prompts []string
	total := 0
	for _, e := range entries {
		c := strings.TrimSpace(e.Content)
		if e.Type != sessionsummary.EntryTypeUser || c == "" {
			continue
		}
		total++
		if len(prompts) < promptsShown {
			if r := []rune(c); len(r) > promptRunes {
				c = strings.TrimSpace(string(r[:promptRunes])) + "…"
			}
			prompts = append(prompts, c)
		}
	}
	if len(prompts) == 0 {
		return &sessionsummary.SummarizeResponse{Title: title, Summary: lead + " No prompt is available to quote."}
	}
	var b strings.Builder
	b.WriteString(lead + " Asked:")
	for _, p := range prompts {
		b.WriteString("\n- " + strings.Join(strings.Fields(p), " "))
	}
	if more := total - len(prompts); more > 0 {
		fmt.Fprintf(&b, "\n\n(and %d more)", more)
	}
	return &sessionsummary.SummarizeResponse{Title: title, Summary: b.String()}
}

// Markdown is the summary.md body the viewer shows: title, one
// paragraph, key actions. The close scans it for secrets before it is sent.
func Markdown(resp *sessionsummary.SummarizeResponse) string {
	var b strings.Builder
	if t := strings.TrimSpace(resp.Title); t != "" {
		b.WriteString("# " + t + "\n\n")
	}
	if s := strings.TrimSpace(resp.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}
	var actions []string
	for _, a := range resp.KeyActions {
		if a = strings.TrimSpace(a); a != "" {
			actions = append(actions, "- "+a)
		}
	}
	if len(actions) > 0 {
		b.WriteString("## Key actions\n\n" + strings.Join(actions, "\n") + "\n")
	}
	return strings.TrimSpace(b.String())
}
