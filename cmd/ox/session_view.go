package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/contexttrace"
	"github.com/sageox/ox/internal/session/contextuse"
	"github.com/spf13/cobra"
)

var sessionViewCmd = &cobra.Command{
	Use:   "view [session-name | ses_… | cnv_… | https://sageox.ai/c/ses_…]",
	Short: "View a session",
	Long: `View a session in your preferred format.

Without arguments, shows the most recent session in the web viewer.
Default format is configurable via 'ox config set view_format web|text|json'.

Examples:
  ox session view                         # open in web viewer (default)
  ox session view 2026-01-06T14-32-ryan   # specific session in web viewer
  ox session view --text                  # view local session in terminal (markdown)
  ox session view --json                  # view local session as structured JSON
  ox session view --context                  # show what context the AI coworker had
  ox session view --context --json            # context trace as structured JSON
  ox session view --input /path/to/raw.jsonl

Live sessions (ses_/cnv_ ids or a pasted sageox.ai /c/ses_… link) are rendered
by the server as agent-readable markdown, starting with a Status: line that says
whether the session is still live:
  ox session view ses_<id>                 # markdown, with live/finished status
  ox session view https://sageox.ai/c/ses_<id>
  ox session view ses_<id> --since <cursor> --budget 20000
  ox session view ses_<id> --layer clyr_<id>
  ox session view ses_<id> --follow        # print new turns until it finishes
  ox session view ses_<id> --json`,
	RunE: runSessionView,
}

func init() {
	sessionCmd.AddCommand(sessionViewCmd)
	sessionViewCmd.Flags().Bool("text", false, "view local session in terminal (markdown)")
	sessionViewCmd.Flags().Bool("json", false, "view local session as structured JSON")
	sessionViewCmd.Flags().Bool("latest", false, "show most recent session")
	sessionViewCmd.Flags().StringP("input", "i", "", "input JSONL file path")
	sessionViewCmd.Flags().Bool("context", false, "show context trace (what context was available and influenced decisions)")
	sessionViewCmd.Flags().Bool("metadata", false, "show only metadata (no entries)")
	sessionViewCmd.Flags().Int("limit", 0, "limit number of entries shown (0 = all)")
	sessionViewCmd.Flags().String("since", "", "live session: only turns after this cursor (next_since from a previous view)")
	sessionViewCmd.Flags().Int("budget", 0, "live session: approximate token budget (server default 12000, max 60000)")
	sessionViewCmd.Flags().String("layer", "", "live session: read one layer by clyr_ id")
	sessionViewCmd.Flags().Bool("follow", false, "live session: keep reading new turns every 15s until it is no longer live")
}

func runSessionView(cmd *cobra.Command, args []string) error {
	// live (v3) sessions: ses_/cnv_ ids and /c/ links go to the server render
	if len(args) > 0 && looksLikeLiveViewArg(args[0]) {
		ref, ok := parseLiveViewRef(args[0])
		if !ok {
			return fmt.Errorf("%q is not a valid live session id or link; expected ses_<id>, cnv_<id>, or https://sageox.ai/c/ses_<id>", truncateShareArg(args[0]))
		}
		return runLiveSessionView(cmd, ref)
	}
	textFlag, _ := cmd.Flags().GetBool("text")
	jsonFlag, _ := cmd.Flags().GetBool("json")
	contextFlag, _ := cmd.Flags().GetBool("context")
	inputPath, _ := cmd.Flags().GetString("input")
	metadataOnly, _ := cmd.Flags().GetBool("metadata")
	entryLimit, _ := cmd.Flags().GetInt("limit")

	// determine format
	format := ""
	flagCount := 0
	if textFlag {
		format = "text"
		flagCount++
	}
	if jsonFlag {
		format = "json"
		flagCount++
	}
	if flagCount > 1 {
		return errkind.Errorf(errkind.Usage, "specify only one of --text or --json")
	}
	if format == "" {
		cfg, err := config.LoadUserConfig()
		if err != nil {
			format = "web"
		} else {
			format = cfg.GetViewFormat()
		}
	}

	// resolve session
	var storedSession *session.StoredSession
	var store *session.Store
	var projectRoot string

	if inputPath != "" {
		// read from arbitrary file path
		st, err := session.ReadSessionFromPath(inputPath)
		if err != nil {
			if errors.Is(err, session.ErrSessionNotFound) {
				return fmt.Errorf("file not found: %s", inputPath)
			}
			return fmt.Errorf("read session: %w", err)
		}
		storedSession = st
	} else {
		// use managed store
		var storeErr error
		store, projectRoot, storeErr = newSessionStore()
		if storeErr != nil {
			return storeErr
		}

		if len(args) > 0 {
			name := args[0]
			// ensure .jsonl extension for lookup
			if !strings.HasSuffix(name, ".jsonl") {
				name += ".jsonl"
			}
			// session name without .jsonl (used for folder-based lookups)
			sessionName := strings.TrimSuffix(name, ".jsonl")

			if format == "web" && !contextFlag {
				// web view only needs the session name to build the URL.
				// viewAsWeb validates meta.json exists in the ledger.
				return viewAsWeb(sessionName, projectRoot)
			}

			// context trace only needs the session name, not full session data
			if contextFlag {
				return runContextTrace(cmd.OutOrStdout(), store, sessionName, projectRoot, jsonFlag, entryLimit)
			}

			// local formats: try local cache first, then fall back to ledger
			st, err := store.ReadSession(name)
			if err != nil {
				if errors.Is(err, session.ErrSessionNotFound) {
					st = tryReadFromLedger(name)
					if st == nil {
						// check if stub needs download; auto-download if user confirms
						if dl := store.CheckNeedsDownload(name); dl != "" {
							if !cli.ConfirmYesNo(fmt.Sprintf("Session %q is not downloaded locally. Download now?", name), true) {
								return nil
							}
							ledgerPath, ledgerErr := resolveLedgerPath()
							if ledgerErr != nil {
								return fmt.Errorf("session needs download but ledger not available: %w", ledgerErr)
							}
							sessionsDir := filepath.Join(ledgerPath, "sessions")
							if err := hydrateFromLedgerContext(cmd.Context(), projectRoot, sessionsDir, dl, false); err != nil {
								return fmt.Errorf("download failed: %w\n\nTry manually: ox session download %s", err, dl)
							}
							// re-read the now-downloaded session
							st, err = store.ReadSession(name)
							if err != nil {
								return fmt.Errorf("read session after download: %w", err)
							}
						} else if msg := draftViewNotice(sessionName); msg != "" {
							// A draft placeholder is published but no turn
							// data has landed yet. Erroring "not found" here
							// while `ox session list` happily shows the row is
							// actively misleading — say what is actually true.
							fmt.Fprintln(cmd.OutOrStdout(), msg)
							return nil
						} else {
							return errkind.Errorf(errkind.Usage, "session %q not found\nRun 'ox session list' to see available sessions", args[0])
						}
					}
				} else {
					return fmt.Errorf("read session %q: %w", args[0], err)
				}
			}
			storedSession = st
		} else {
			// no args: latest session
			latest, err := store.GetLatest()
			if err != nil {
				if errors.Is(err, session.ErrNoSessions) {
					fmt.Println()
					fmt.Println(sessionEmptyStyle.Render("  No sessions found."))
					fmt.Println()
					cli.PrintHint("Start a recording with 'ox agent <id> session start' to capture your development session.")
					return nil
				}
				return fmt.Errorf("get latest session: %w", err)
			}

			if format == "web" && !contextFlag {
				return viewAsWeb(latest.SessionName, projectRoot)
			}

			// context trace only needs the session name, not full session data
			if contextFlag {
				// find latest session that actually has a context trace
				latestName := latestSessionWithContextTrace()
				if latestName == "" {
					latestName = latest.SessionName // fallback
				}
				return runContextTrace(cmd.OutOrStdout(), store, latestName, projectRoot, jsonFlag, entryLimit)
			}

			st, err := store.ReadSession(latest.Filename)
			if err != nil {
				return fmt.Errorf("read session %q: %w", latest.Filename, err)
			}
			storedSession = st
		}
	}

	// dispatch to renderer
	switch format {
	case "web":
		return viewAsWeb(storedSession.Info.SessionName, projectRoot)
	case "text":
		traceSessionViewed(projectRoot, storedSession)
		return viewAsText(store, storedSession, projectRoot)
	case "json":
		traceSessionViewed(projectRoot, storedSession)
		return viewAsJSON(cmd.OutOrStdout(), storedSession, metadataOnly, entryLimit)
	default:
		return fmt.Errorf("unknown view format: %s", format)
	}
}

// runContextTrace resolves and renders context-trace events for a session.
func runContextTrace(w io.Writer, store *session.Store, sessionName, projectRoot string, jsonOutput bool, limit int) error {
	events, err := resolveContextTrace(store, sessionName, projectRoot)
	if err != nil {
		return fmt.Errorf("resolve context trace for %s: %w", sessionName, err)
	}
	if len(events) == 0 {
		fmt.Fprintln(w)
		printShowField(w, "Session", sessionName)
		fmt.Fprintln(w)
		fmt.Fprintln(w, cli.StyleDim.Render("  No context trace available for this session."))
		cli.PrintHintTo(w, "Context tracing records what team knowledge was provided during ox agent prime.")
		cli.PrintHintTo(w, "Sessions recorded before context tracing was added won't have this data.")
		fmt.Fprintln(w)
		return nil
	}
	if jsonOutput {
		return viewContextTraceJSON(w, events, sessionName, limit)
	}
	viewContextTraceText(w, events, sessionName)
	return nil
}

// latestSessionWithContextTrace finds the most recent session that has a
// context-trace.jsonl, searching across the XDG cache, ledger, and ledger cache.
// Returns empty string if none found.
func latestSessionWithContextTrace() string {
	var best string

	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return best
	}

	// scan ledger cache (where recordings land before upload)
	cacheSessionsDir := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	best = findLatestWithContextTrace(cacheSessionsDir, best)

	// scan ledger sessions dir (uploaded sessions)
	ledgerSessionsDir := filepath.Join(ledgerPath, "sessions")
	best = findLatestWithContextTrace(ledgerSessionsDir, best)

	return best
}

// findLatestWithContextTrace scans a sessions directory for the most recent
// session that has a context-trace.jsonl file. Returns the best candidate
// (compared by name, which is timestamp-sortable).
func findLatestWithContextTrace(sessionsDir, currentBest string) string {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return currentBest
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name <= currentBest {
			continue // not newer
		}
		tracePath := filepath.Join(sessionsDir, name, contexttrace.FileName)
		if info, statErr := os.Stat(tracePath); statErr == nil && info.Size() > 0 {
			if !lfs.IsPointerFile(tracePath) {
				currentBest = name
			}
		}
	}
	return currentBest
}

// tryReadFromLedger attempts to read a full session from the ledger.
// Returns nil if the ledger is unavailable, the session isn't found,
// or the JSONL content isn't on disk (e.g., only in LFS).
func tryReadFromLedger(name string) *session.StoredSession {
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return nil
	}
	ledgerStore, err := session.NewStore(ledgerPath)
	if err != nil {
		return nil
	}
	st, err := ledgerStore.ReadSession(name)
	if err != nil {
		return nil
	}
	return st
}

// traceSessionViewed records a session `ox session view` put in front of the
// AI coworker (text or JSON — the web view opens a browser, not the model's
// context) as a surfaced item in its session trace. Best-effort and silent:
// no project, no agent ID, or no live recording, no trace.
func traceSessionViewed(projectRoot string, st *session.StoredSession) {
	if projectRoot == "" || st == nil {
		return
	}
	agentID := traceAgentIDFromEnv()
	if agentID == "" {
		return
	}
	cfg, _ := config.LoadProjectConfig(projectRoot)
	meta := viewedSessionMeta(st)
	traceProvidedHits(projectRoot, agentID, contexttrace.SourceOnDemand, contexttrace.MechanismRetrieval,
		[]providedHit{sessionProvidedHit(cfg, st, meta)})
}

// viewedSessionMeta finds the viewed session's meta.json: beside its content
// file first, then in the Ledger. nil when neither has one.
func viewedSessionMeta(st *session.StoredSession) *lfs.SessionMeta {
	if st.Info.FilePath != "" {
		if m, err := lfs.ReadSessionMeta(filepath.Dir(st.Info.FilePath)); err == nil {
			return m
		}
	}
	if st.Info.SessionName == "" {
		return nil
	}
	ledgerPath, err := resolveLedgerPath()
	if err != nil {
		return nil
	}
	if m, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", st.Info.SessionName)); err == nil {
		return m
	}
	return nil
}

// sessionProvidedHit builds the surfaced item for a viewed session: ref = its
// ses_ id (the folder name when meta.json is missing), title = meta title,
// url = the /c/ link, else the name-based view link.
func sessionProvidedHit(cfg *config.ProjectConfig, st *session.StoredSession, meta *lfs.SessionMeta) providedHit {
	name := st.Info.SessionName
	ref, title := name, st.Info.Title
	if meta != nil {
		if meta.SessionName == "" {
			meta.SessionName = name
		}
		ref = meta.EffectiveSessionID()
		if meta.Title != "" {
			title = meta.Title
		}
	}
	url := buildConversationURL(cfg, ref)
	if url == "" {
		url = buildSessionURL(cfg, name)
	}
	if ref == "" {
		ref = strings.TrimSuffix(st.Info.Filename, ".jsonl")
	}
	return providedHit{SurfacedRef: contextuse.SurfacedRef{Ref: ref, RefType: "session", Title: title, URL: url}}
}
