package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/errkind"
	"github.com/sageox/ox/internal/identity"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/livesession"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/sessionid"
	"github.com/spf13/cobra"
)

var sessionUploadCmd = &cobra.Command{
	Use:   "upload <session-name>",
	Short: "Publish a held or unuploaded session to the ledger",
	Long: `Publish a session to the ledger.

This is how a session held on this machine (session_publishing: manual) is
published: nothing else uploads it. It also publishes a session whose content
was left in the local cache (an interrupted stop or an orphaned recording), and
retries one whose stop failed during the network phase. Publishing uploads the
content, writes meta.json, commits, and pushes; the summary is generated
afterward in the background.

The session-name can be the full directory name or just the agent ID suffix.

Example:
  ox session upload 2026-01-06T14-32-ryan-Ox7f3a
  ox session upload Ox7f3a`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectRoot, err := requireProjectRoot()
		if err != nil {
			return err
		}

		ledgerPath, err := resolveLedgerPath()
		if err != nil {
			return err
		}

		// A held or cache-only session is published from its cache copy
		// (GH #1019, #1077); anything else keeps the Ledger-folder path below.
		name, cacheDir, ok, findErr := findPublishableCacheSession(ledgerPath, args[0])
		if findErr != nil {
			return findErr
		}
		if ok {
			fmt.Printf("Publishing session %s...\n", name)
			if err := publishCachedSession(projectRoot, ledgerPath, name, cacheDir); err != nil {
				if errors.Is(err, api.ErrReadOnly) {
					fmt.Println("\nUpload skipped — you have read-only access to this public repo.")
					fmt.Println("To upload sessions, request team membership from an admin.")
					return nil
				}
				return fmt.Errorf("publish %s: %w", name, err)
			}
			if config.GetAgentSummarizer(projectRoot) == config.AgentSummarizerOff {
				fmt.Printf("Session %s published to the ledger; no summary is generated (agent.summarizer: off)\n", name)
				return nil
			}
			fmt.Printf("Session %s published to the ledger; its summary is generated in the background\n", name)
			return nil
		}

		sessionsDir := filepath.Join(ledgerPath, "sessions")

		sessionName, err := resolveSessionInDir(sessionsDir, args[0])
		if err != nil {
			return err
		}

		sessionPath := filepath.Join(sessionsDir, sessionName)

		// verify session directory exists
		if _, err := os.Stat(sessionPath); os.IsNotExist(err) {
			return errkind.Errorf(errkind.Usage, "session not found: %s", sessionName)
		}

		// verify at least one content file exists
		if !hasContentFiles(sessionPath) {
			return errkind.Errorf(errkind.Usage, "no content files found in session %s\nExpected at least one of: raw.jsonl, summary.md, session.md", sessionName)
		}

		// validate raw.jsonl data quality before uploading
		rawPath := filepath.Join(sessionPath, ledgerFileRaw)
		if _, err := os.Stat(rawPath); err == nil {
			if validation := validateRawJSONLFile(rawPath); len(validation.Errors) > 0 {
				fmt.Fprintf(os.Stderr, "warning: session data has issues:\n")
				for _, e := range validation.Errors {
					fmt.Fprintf(os.Stderr, "  - %s\n", e)
				}
				fmt.Fprintln(os.Stderr, "Uploading anyway — run 'ox session lint' for details.")
			}
		}

		// build or create meta.json first (before LFS upload) to preserve metadata even if LFS fails
		meta, err := buildSessionMeta(sessionPath, sessionName, projectRoot, nil)
		if err != nil {
			return fmt.Errorf("build meta.json: %w", err)
		}

		// guard: never upload a session with zero substantive entries.
		// A pointer stub gets its own message — telling someone their
		// already-uploaded session "has no substantive entries" is actively
		// misleading, since the transcript exists and is simply not local.
		switch session.ClassifyRawFile(rawPath) {
		case session.RawPointerStub:
			return errkind.Errorf(errkind.Usage, "session %s is already uploaded — its content lives in the ledger content store, "+
				"not on disk. Run `ox session download %s` if you need a local copy", sessionName, sessionName)
		case session.RawMissing:
			return errkind.Errorf(errkind.Usage, "session %s has no readable %s — nothing to upload", sessionName, ledgerFileRaw)
		case session.RawHeaderOnly:
			return errkind.Errorf(errkind.Usage, "session %s holds no conversation entries (only header/footer lines) — nothing to upload", sessionName)
		case session.RawSubstantive:
			// ok to upload
		}

		if err := lfs.WriteSessionMeta(sessionPath, meta); err != nil {
			return fmt.Errorf("write meta.json: %w", err)
		}

		// upload content files to LFS
		fmt.Printf("Uploading session %s...\n", sessionName)
		fileRefs, err := publishSessionLFSContext(cmd.Context(), projectRoot, sessionPath)
		if err != nil {
			if errors.Is(err, api.ErrReadOnly) {
				fmt.Println("\nUpload skipped — you have read-only access to this public repo.")
				fmt.Println("To upload sessions, request team membership from an admin.")
				return nil
			}
			return fmt.Errorf("upload: %w", err)
		}

		// update meta.json with LFS file references
		meta.Files = fileRefs
		if err := lfs.WriteSessionMeta(sessionPath, meta); err != nil {
			return fmt.Errorf("update meta.json with LFS refs: %w", err)
		}

		// ensure sessions/.gitignore exists
		if err := ensureSessionsGitignore(sessionsDir); err != nil {
			return fmt.Errorf("ensure .gitignore: %w", err)
		}

		// commit and push
		if err := commitAndPushLedger(ledgerPath, sessionName); err != nil {
			return fmt.Errorf("commit and push: %w", err)
		}

		fmt.Printf("Session %s uploaded successfully\n", sessionName)
		return nil
	},
}

// hasContentFiles checks if a session directory has at least one content file.
func hasContentFiles(sessionPath string) bool {
	contentFiles := []string{
		ledgerFileRaw,
		ledgerFileSummaryMD,
		ledgerFileSessionMD,
	}
	for _, name := range contentFiles {
		if _, err := os.Stat(filepath.Join(sessionPath, name)); err == nil {
			return true
		}
	}
	return false
}

// buildSessionMeta reads existing meta.json or constructs one from the directory name.
// If fileRefs is nil, Files field is initialized as empty map.
// If fileRefs is non-nil, Files field is updated with the provided references.
func buildSessionMeta(sessionPath, sessionName, projectRoot string, fileRefs map[string]lfs.FileRef) (*lfs.SessionMeta, error) {
	// try reading existing meta.json first
	meta, err := lfs.ReadSessionMeta(sessionPath)
	if err == nil {
		// update the file manifest
		if fileRefs != nil {
			meta.Files = fileRefs
		} else if meta.Files == nil {
			meta.Files = make(map[string]lfs.FileRef)
		}
		return meta, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		// meta.json exists but couldn't be read/parsed — refuse to proceed.
		// Silently falling through to "construct from directory name" here
		// would mint a fresh SessionID and rotate away from whatever
		// identity the unreadable file held. See PreservedSessionID doc.
		return nil, fmt.Errorf("read existing meta.json (refusing to silently rotate SessionID): %w", err)
	}

	// no existing meta.json — construct from directory name
	ts, username, agentID := parseSessionDirName(sessionName)

	rawPath := filepath.Join(sessionPath, ledgerFileRaw)

	// count entries in raw.jsonl if present
	entryCount := countJSONLLines(rawPath)

	// read summary if present
	summary := readFileString(filepath.Join(sessionPath, ledgerFileSummaryMD))

	// initialize Files with empty map if nil
	if fileRefs == nil {
		fileRefs = make(map[string]lfs.FileRef)
	}

	// durable ID via the shared resolver: no preserved meta.json exists (the
	// read above returned NotExist), so the raw-header carrier is the only
	// possible source before minting fresh.
	sessionID := session.ResolveOrMintSessionID("", session.ReadHeaderSessionID(rawPath))

	ep := endpoint.GetForProject(projectRoot)
	return sessionMetaBase(sessionName, firstNonEmpty(username, identity.AttributionDisplayName(ep, config.GetDisplayName()), "unknown"), agentID, "unknown", ts, projectRoot, sessionID).
		EntryCount(entryCount).
		Summary(summary).
		WithFiles(fileRefs).
		Build(), nil
}

// parseSessionDirName extracts timestamp, username, and agent ID from a session
// directory name in the format: YYYY-MM-DDTHH-MM-<username>-<agentID>
func parseSessionDirName(name string) (createdAt time.Time, username, agentID string) {
	// try parsing the timestamp prefix (16 chars: "2006-01-02T15-04")
	const tsLayout = "2006-01-02T15-04"
	const tsLen = 16

	if len(name) > tsLen+1 && name[tsLen] == '-' {
		if t, err := time.Parse(tsLayout, name[:tsLen]); err == nil {
			createdAt = t
			rest := name[tsLen+1:] // everything after timestamp-

			// the last segment after '-' is the agent ID
			if lastDash := strings.LastIndex(rest, "-"); lastDash >= 0 {
				username = rest[:lastDash]
				agentID = rest[lastDash+1:]
				if user, recordingID, ok := strings.Cut(username, "--"); ok && sessionid.IsValidSessionID(recordingID) {
					username = user
				}
			} else {
				agentID = rest
			}
			return
		}
	}

	// fallback: just use the last segment as agent ID
	if lastDash := strings.LastIndex(name, "-"); lastDash >= 0 {
		agentID = name[lastDash+1:]
	} else {
		agentID = name
	}
	return
}

// countJSONLLines counts lines in a JSONL file. Returns 0 if file doesn't exist.
func countJSONLLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	count := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		count++
	}
	return count
}

// readFileString reads a file and returns its content as a string.
// Returns empty string if the file doesn't exist or can't be read.
func readFileString(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// firstNonEmpty returns the first non-empty string from the arguments.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// findPublishableCacheSession resolves arg against every local cache location
// and returns a session whose content is there and is not yet published: it is
// held, the Ledger has no entry or only a draft placeholder for it, or an
// earlier publish left a pending retry. An already-published session is never
// returned, so publishing cannot replay it. A candidate that must not be
// published from (cachePublishBlocker) is an error, not a fallthrough.
func findPublishableCacheSession(ledgerPath, arg string) (name, cacheDir string, ok bool, err error) {
	resolved, err := resolvePublishName(ledgerPath, arg)
	if err != nil || resolved == "" {
		return "", "", false, err
	}
	for _, dir := range session.HeldSessionDirs(ledgerPath) {
		candidate := filepath.Join(dir, resolved)
		if session.ClassifyRawFile(filepath.Join(candidate, ledgerFileRaw)) != session.RawSubstantive {
			continue
		}
		if !cacheSessionUnpublished(ledgerPath, resolved, candidate) {
			continue
		}
		if blockErr := cachePublishBlocker(candidate); blockErr != nil {
			return "", "", false, blockErr
		}
		return resolved, candidate, true, nil
	}
	return "", "", false, nil
}

// resolvePublishName resolves arg to one session name across every cache
// location and the Ledger's sessions/, or "" when nothing matches. A suffix
// that matches more than one session is an error, never a guess: a /clear
// starts a new session under the same agent ID, so the same suffix routinely
// names several sessions, and guessing publishes one the coworker did not name.
func resolvePublishName(ledgerPath, arg string) (string, error) {
	found := map[string]bool{}
	for _, dir := range append(session.HeldSessionDirs(ledgerPath), filepath.Join(ledgerPath, "sessions")) {
		resolved, err := resolveSessionInDir(dir, arg)
		if err != nil {
			return "", err
		}
		if _, statErr := os.Stat(filepath.Join(dir, resolved)); statErr == nil {
			found[resolved] = true
		}
	}
	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}
	sort.Strings(names)
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		return names[0], nil
	default:
		return "", fmt.Errorf("ambiguous session name %q matches %d sessions: %s; pass the full name",
			arg, len(names), strings.Join(names, ", "))
	}
}

// cacheSessionUnpublished reports whether the cache copy at candidate is work
// still waiting to be published: held, left with a pending retry, or with no
// Ledger entry beyond a draft placeholder.
func cacheSessionUnpublished(ledgerPath, name, candidate string) bool {
	if session.IsHeld(candidate) {
		return true
	}
	if _, err := os.Stat(filepath.Join(candidate, session.UploadRetryPendingFile)); err == nil {
		return true
	}
	ledgerMeta, err := lfs.ReadSessionMeta(filepath.Join(ledgerPath, "sessions", name))
	return errors.Is(err, os.ErrNotExist) || (err == nil && ledgerMeta.IsDraft())
}

// cachePublishBlocker reports why the cache folder at dir must not be
// published from. It reads the folder the transcript is copied from, never
// the Ledger copy, which has no .recording.json: a recording still owns the
// folder (live, or quarantined for an ownership review, #1065), or it is a
// read-only copy downloaded from the Ledger, which may be a teammate's.
func cachePublishBlocker(dir string) error {
	name := filepath.Base(dir)
	if lfs.HasDownloadedMarker(dir) {
		return fmt.Errorf("session %s is a copy downloaded from the ledger, not a session recorded on this machine; there is nothing to publish", name)
	}
	state, err := session.ReadRecordingStateFile(dir)
	if err != nil {
		return fmt.Errorf("session %s has a recording state that cannot be read; run 'ox doctor' before publishing: %w", name, err)
	}
	if state == nil {
		return nil
	}
	if state.SourceRejected {
		return fmt.Errorf("session %s is held back for ownership review and was not uploaded; run 'ox agent %s session recover --release-quarantine %s' to re-check it", name, state.AgentID, name)
	}
	return fmt.Errorf("session %s is still recording; stop it first with 'ox agent %s session stop'", name, state.AgentID)
}

// filesNotPublished lists what in the cache folder the Ledger holds no
// identical copy of. A file counts as published when the manifest entry for it
// has the same hash and size (LFS), or the Ledger file has the same bytes
// (git-stored, like summary.json); a copy the retry broke off partway matches
// neither. Dotfiles and the live stream's files are local state, never
// content. A directory, an unreadable file, and every file when the manifest
// cannot be read count as unpublished.
func filesNotPublished(cacheDir, ledgerSessionDir string) []string {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return []string{cacheDir}
	}
	meta, metaErr := lfs.ReadSessionMeta(ledgerSessionDir)
	var missing []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || livesession.IsLocalFile(name) {
			continue
		}
		if e.IsDir() || metaErr != nil || !sameAsPublished(filepath.Join(cacheDir, name), filepath.Join(ledgerSessionDir, name), meta.Files[name]) {
			missing = append(missing, name)
		}
	}
	return missing
}

// sameAsPublished reports whether the content at cachePath is what the Ledger
// published under that name: ref's hash and size for an LFS file, otherwise
// the same bytes in the Ledger folder.
func sameAsPublished(cachePath, ledgerPath string, ref lfs.FileRef) bool {
	if ref.IsLFS() && ref.OID != "" {
		sum, size, err := sha256OfFile(cachePath)
		return err == nil && size == ref.Size && sum == ref.BareOID()
	}
	cached, err := os.ReadFile(cachePath)
	if err != nil {
		return false
	}
	published, err := os.ReadFile(ledgerPath)
	return err == nil && bytes.Equal(cached, published)
}

// sha256OfFile streams a file's sha256, as a bare hex digest, and its size.
func sha256OfFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// publishCachedSession publishes a session from its cache copy through the
// same upload path doctor's retry uses, synchronously. The hold is released
// only after the commit lands. With a summarizer, .needs-summary is written
// first so the daemon summarizes the published session instead of mistaking
// the cache copy for a read-only download; with agent.summarizer=off the cache
// copy is removed once the commit lands, so the daemon never sees it.
func publishCachedSession(projectRoot, ledgerPath, sessionName, cacheDir string) error {
	// re-checked here: the folder can change between lookup and publish
	if err := cachePublishBlocker(cacheDir); err != nil {
		return err
	}
	rawPath := filepath.Join(cacheDir, ledgerFileRaw)
	meta, entryCount, err := readCacheSessionMeta(rawPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", ledgerFileRaw, err)
	}
	if entryCount == 0 {
		return fmt.Errorf("session %s holds no conversation entries — nothing to publish", sessionName)
	}
	orphan := orphanedSession{SessionName: sessionName, CachePath: cacheDir, Meta: meta, EntryCount: entryCount}
	// Names have minute precision, so a different session can already be in
	// the Ledger under this one. Publishing would replace its transcript under
	// its session ID, and its links would show this session instead.
	if err := session.CheckLedgerSessionDestination(filepath.Join(ledgerPath, "sessions", sessionName), sessionName, orphanUploadIdentity(orphan)); err != nil {
		return err
	}
	summarize := config.GetAgentSummarizer(projectRoot) != config.AgentSummarizerOff
	if summarize {
		if err := session.WriteNeedsSummaryMarker(cacheDir, rawPath, filepath.Join(ledgerPath, "sessions", sessionName)); err != nil {
			return fmt.Errorf("request summary: %w", err)
		}
	}

	effects := productionSessionUploadEffects()
	effects.uploadLFS = publishSessionLFS // the explicit publish releases the hold
	if err := retrySessionUploadWithEffects(projectRoot, ledgerPath, orphan, effects); err != nil {
		return err
	}

	if !summarize {
		// The commit landed. Left in place, this copy would be summarized by
		// the daemon, which never reads agent.summarizer. It is removed only
		// when every file in it reached the Ledger: anything else would be
		// lost with it, and a copy kept is worth more than a summary skipped.
		ledgerSessionDir := filepath.Join(ledgerPath, "sessions", sessionName)
		if missing := filesNotPublished(cacheDir, ledgerSessionDir); len(missing) > 0 {
			slog.Warn("published session cache copy kept: some files did not reach the ledger", "session", sessionName, "files", missing)
		} else {
			agentwork.PruneSessionCache(slog.Default(), cacheDir) // an unfinished live stream keeps its files
		}
	}
	for _, dir := range session.HeldSessionDirs(ledgerPath) {
		if err := session.ClearHoldMarker(filepath.Join(dir, sessionName)); err != nil {
			slog.Warn("published session still marked held", "session", sessionName, "dir", dir, "error", err)
		}
	}
	_ = os.Remove(filepath.Join(cacheDir, session.UploadRetryPendingFile))
	return nil
}
