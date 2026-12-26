package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sageox/ox/internal/envutil"
	"github.com/sageox/ox/internal/mediapool"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adapterruntime"
	"github.com/sageox/ox/pkg/ndjson"
)

var (
	// ErrAdapterTimeout is returned when an adapter binary does not respond within the timeout.
	ErrAdapterTimeout = errors.New("adapter timed out")

	// ErrAdapterCrashed is returned when an adapter process exits unexpectedly.
	ErrAdapterCrashed = errors.New("adapter process crashed")

	// ErrInvalidResponse is returned when an adapter produces invalid JSON.
	ErrInvalidResponse = errors.New("adapter returned invalid response")

	// ErrProtocolMismatch is returned when an adapter's protocol version is incompatible.
	ErrProtocolMismatch = errors.New("adapter protocol version mismatch")

	// ErrAdapterOutputLimit is returned when an adapter writes more output than
	// the runtime will retain. A misbehaving adapter must not be able to grow the
	// daemon without bound before its subprocess timeout expires.
	ErrAdapterOutputLimit = errors.New("adapter output exceeded limit")
)

const (
	defaultOneShotOutputLimit = 64 * 1024 * 1024
	// After the adapter exits or is canceled, a descendant may keep the
	// inherited output pipes open. WaitDelay bounds that orphan case, not
	// normal copying: it must exceed scheduler jitter on a saturated host, or
	// a complete adapter answer is discarded with "WaitDelay expired before
	// I/O complete". oneShotTimeout stays the real deadline. Same order as
	// gitutil's gitWaitDelay.
	oneShotPipeDrainDelay = 2 * time.Second
)

// ExternalAdapter implements Adapter and IncrementalReader by calling an
// external adapter binary via subprocess (one-shot) or serve-mode pipe.
type ExternalAdapter struct {
	binaryPath string
	info       *adapterprotocol.InfoResponse

	// serve-mode state (lazily initialized)
	serveMu  sync.Mutex
	serveCmd *exec.Cmd
	serveIn  io.WriteCloser
	serveEnc *ndjson.Encoder
	serveSeq int

	// timeouts
	oneShotTimeout     time.Duration
	serveTimeout       time.Duration
	oneShotOutputLimit int
}

// NewExternalAdapter creates an ExternalAdapter wrapping the binary at the given path.
// It calls `info` to populate adapter metadata.
func NewExternalAdapter(binaryPath string) (*ExternalAdapter, error) {
	ea := &ExternalAdapter{
		binaryPath:         binaryPath,
		oneShotTimeout:     10 * time.Second,
		serveTimeout:       100 * time.Millisecond,
		oneShotOutputLimit: defaultOneShotOutputLimit,
	}

	// call info to get adapter metadata
	info, err := ea.callInfo()
	if err != nil {
		return nil, fmt.Errorf("adapter info failed: %w", err)
	}
	ea.info = info

	return ea, nil
}

// NewExternalAdapterWithInfo creates an ExternalAdapter with pre-populated info.
// Used when info has already been called (e.g., during discovery).
func NewExternalAdapterWithInfo(binaryPath string, info *adapterprotocol.InfoResponse) *ExternalAdapter {
	return &ExternalAdapter{
		binaryPath:         binaryPath,
		info:               info,
		oneShotTimeout:     10 * time.Second,
		serveTimeout:       100 * time.Millisecond,
		oneShotOutputLimit: defaultOneShotOutputLimit,
	}
}

// Name returns the adapter name from the info response.
func (ea *ExternalAdapter) Name() string {
	if ea.info != nil {
		return ea.info.Name
	}
	return ""
}

// Detect calls the adapter's detect subcommand.
func (ea *ExternalAdapter) Detect() bool {
	out, err := ea.execOneShot("detect")
	if err != nil {
		return false
	}
	var resp adapterprotocol.DetectResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return false
	}
	return resp.Detected
}

// FindSessionFile calls find-session via one-shot mode.
// The lookup.RepoRoot is passed directly to the adapter subprocess;
// no ambient state (env/cwd) is consulted.
func (ea *ExternalAdapter) FindSessionFile(lookup SessionLookup) (string, error) {
	if err := lookup.Validate(); err != nil {
		return "", fmt.Errorf("invalid session lookup: %w", err)
	}
	if err := adapterruntime.ValidateSessionSource(CanonicalAdapterName(ea.Name()), "", lookup.AgentSessionID, lookup.RepoRoot); err != nil {
		return "", err
	}
	args := []string{
		"--agent-id", lookup.AgentID,
		"--repo-root", lookup.RepoRoot,
		"--since", lookup.Since.UTC().Format(time.RFC3339),
	}
	if lookup.AgentSessionID != "" {
		args = append(args, "--agent-session-id", lookup.AgentSessionID)
	}
	if !lookup.StartedAt.IsZero() {
		args = append(args, "--started-at", lookup.StartedAt.UTC().Format(time.RFC3339Nano))
	}
	out, err := ea.execOneShot("find-session", args...)
	if err != nil {
		return "", err
	}

	var result adapterprotocol.FindSessionResult
	if err := json.Unmarshal(out, &result); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	if result.SessionFile == "" {
		return "", ErrSessionNotFound
	}
	if err := adapterruntime.ValidateSessionSource(CanonicalAdapterName(ea.Name()), result.SessionFile, lookup.AgentSessionID, lookup.RepoRoot); err != nil {
		return "", err
	}
	return result.SessionFile, nil
}

// Read calls the adapter's read subcommand.
func (ea *ExternalAdapter) Read(sessionPath string) ([]RawEntry, error) {
	return ea.ReadWithContext(context.Background(), sessionPath, ea.oneShotTimeout)
}

// ReadWithTimeout reads a session like Read, within a caller-chosen deadline.
// Importing a months-long transcript takes longer than the 10s a live capture
// batch allows; the output limit still applies, so an oversized session fails
// with ErrAdapterOutputLimit instead of being cut short.
func (ea *ExternalAdapter) ReadWithTimeout(sessionPath string, timeout time.Duration) ([]RawEntry, error) {
	return ea.ReadWithContext(context.Background(), sessionPath, timeout)
}

// ReadWithContext reads within the caller's lifetime and the adapter deadline.
// Cancellation stops the subprocess and its descendants before returning.
func (ea *ExternalAdapter) ReadWithContext(ctx context.Context, sessionPath string, timeout time.Duration) ([]RawEntry, error) {
	out, err := ea.execOneShotContext(ctx, timeout, "read", "--session-file", sessionPath)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.ReadResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return protocolToInternal(result.Entries), nil
}

// ReadMetadata calls the adapter's read-metadata subcommand.
func (ea *ExternalAdapter) ReadMetadata(sessionPath string) (*SessionMetadata, error) {
	out, err := ea.execOneShot("read-metadata", "--session-file", sessionPath)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.ReadMetadataResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &SessionMetadata{
		AgentVersion: result.AgentVersion,
		Model:        result.Model,
	}, nil
}

// Watch monitors a session file for new entries using fsnotify and ReadFromOffset.
// On each file change (debounced), calls ReadFromOffset to get new entries parsed
// by the external adapter binary.
func (ea *ExternalAdapter) Watch(ctx context.Context, sessionPath string) (<-chan RawEntry, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	if err := watcher.Add(sessionPath); err != nil {
		watcher.Close()
		return nil, err
	}

	// start at current file size so we only emit new entries
	var offset int64
	if fi, err := os.Stat(sessionPath); err == nil {
		offset = fi.Size()
	}

	ch := make(chan RawEntry, 100)

	go func() {
		defer close(ch)
		defer watcher.Close()

		const debounceDelay = 100 * time.Millisecond
		debounceTimer := time.NewTimer(0)
		if !debounceTimer.Stop() {
			<-debounceTimer.C
		}
		pendingRead := false

		for {
			select {
			case <-ctx.Done():
				debounceTimer.Stop()
				return

			case <-debounceTimer.C:
				if pendingRead {
					entries, newOffset, err := ea.ReadFromOffset(sessionPath, offset)
					if err == nil && len(entries) > 0 {
						offset = newOffset
						for _, entry := range entries {
							select {
							case ch <- entry:
							case <-ctx.Done():
								return
							}
						}
					} else if err == nil {
						offset = newOffset
					}
					pendingRead = false
				}

			case event, ok := <-watcher.Events:
				if !ok {
					debounceTimer.Stop()
					return
				}
				if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
					pendingRead = true
					if !debounceTimer.Stop() {
						select {
						case <-debounceTimer.C:
						default:
						}
					}
					debounceTimer.Reset(debounceDelay)
				}

			case _, ok := <-watcher.Errors:
				if !ok {
					debounceTimer.Stop()
					return
				}
			}
		}
	}()

	return ch, nil
}

// ReadForRecording tells Codex where to stop pairing tool calls across the
// recording boundary. Older adapters ignore the flag, so the writer must
// still enforce the boundary for every entry.
func ReadForRecording(reader IncrementalReader, path string, offset int64, startedAt time.Time) ([]RawEntry, int64, error) {
	ea, ok := reader.(*ExternalAdapter)
	if !ok || ea.Name() != "codex" || startedAt.IsZero() {
		return reader.ReadFromOffset(path, offset)
	}
	entries, next, _, err := ea.readFromOffsetPage(context.Background(), path, offset, ea.oneShotTimeout,
		"--recording-start", startedAt.Format(time.RFC3339Nano))
	return entries, next, err
}

// ReadFromOffset implements IncrementalReader via one-shot subprocess call.
func (ea *ExternalAdapter) ReadFromOffset(path string, offset int64) ([]RawEntry, int64, error) {
	return ea.ReadFromOffsetWithContext(context.Background(), path, offset, ea.oneShotTimeout)
}

// ReadFromOffsetWithContext is ReadFromOffset within the caller's lifetime and
// a caller-chosen deadline, as ReadWithContext is for Read. The deadline bounds
// each adapter subprocess; ctx bounds the whole read.
//
// Why it reads in pages: every caller treats one ReadFromOffset as everything
// up to the end of the transcript (a stop, a recovery and a finalize each make
// one read and finalize from it), but one subprocess response cannot pass
// oneShotOutputLimit. An adapter whose entries can outgrow that (pasted images,
// whole tool outputs) ends its read early at a record boundary, and this loop
// reads on from its cursor. Delete either half and a large catch-up either
// fails on every retry with the cursor stuck, or a stop leaves the rest of the
// session unread. The adapter half (adapterruntime.TailJSONLUntil) was removed
// once already for looking redundant: the page tests here and the claude
// adapter's TestCatchUpBacklogPagesUnderTheOutputLimit guard both halves.
func (ea *ExternalAdapter) ReadFromOffsetWithContext(ctx context.Context, path string, offset int64, timeout time.Duration) ([]RawEntry, int64, error) {
	entries, next, n, err := ea.readFromOffsetPage(ctx, path, offset, timeout)
	if err != nil {
		return nil, offset, err
	}
	if !pagedReadAdapters[CanonicalAdapterName(ea.Name())] {
		return entries, next, nil
	}
	// the end of the read is the file as it stood when the read began: records
	// appended after that are the next read's, as they were for a single read
	end := int64(-1)
	if info, statErr := os.Stat(path); statErr == nil {
		end = info.Size()
	}
	pages, total, largest := 1, n, n
	for next < end && pages < maxReadPages {
		more, after, n, err := ea.readFromOffsetPage(ctx, path, next, timeout)
		if err != nil {
			// all or nothing, as one read was: the caller retries from offset
			return nil, offset, err
		}
		if after < next {
			// a cursor that moves back means the file changed under the read
			// (replaced or rewritten): nothing read can be trusted to line up,
			// so the whole read fails and the caller retries from offset
			return nil, offset, fmt.Errorf("%w: page cursor moved back from %d to %d", ErrInvalidResponse, next, after)
		}
		if after == next {
			break // only an unterminated record is left
		}
		entries = append(entries, more...)
		next, pages, total, largest = after, pages+1, total+n, max(largest, n)
	}
	args := []any{"adapter", ea.Name(), "pages", pages, "entries", len(entries), "response_bytes", total, "largest_page_bytes", largest, "from_offset", offset, "to_offset", next, "file_size", end}
	switch {
	case pages >= maxReadPages && next < end:
		// the cursor is exact, so nothing is skipped: the next read resumes here
		slog.WarnContext(ctx, "adapter_read_paged", append(args, "outcome", "page_limit", "bytes_left", end-next)...)
	case pages > 1:
		slog.InfoContext(ctx, "adapter_read_paged", append(args, "outcome", "drained")...)
	default:
		slog.DebugContext(ctx, "adapter_read_paged", append(args, "outcome", "drained")...)
	}
	return entries, next, nil
}

// pagedReadAdapters are the adapters that end a read early to keep their
// response under the output limit. Only their cursors are byte offsets into
// the transcript the size check above can compare; another adapter's cursor
// may count rows or messages (opencode, gemini), and it always reads to the end.
var pagedReadAdapters = map[string]bool{
	"claude-code": true,
	"antigravity": true,
}

// maxReadPages bounds one paged read. A page ends early only when the next
// record would push the response past the adapter's budget (48 MiB for
// claude-code), so even a backlog of a few GiB drains in far fewer pages; the
// bound exists for an adapter whose cursor creeps forward a few bytes a page.
const maxReadPages = 64

// readFromOffsetPage is one read-from-offset subprocess call, returning the
// response size for the read's summary log.
func (ea *ExternalAdapter) readFromOffsetPage(ctx context.Context, path string, offset int64, timeout time.Duration, extra ...string) ([]RawEntry, int64, int, error) {
	args := []string{"--session-file", path, "--offset", fmt.Sprintf("%d", offset)}
	out, err := ea.execOneShotContext(ctx, timeout, "read-from-offset", append(args, extra...)...)
	if err != nil {
		return nil, offset, 0, err
	}

	var result adapterprotocol.ReadFromOffsetResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, offset, 0, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return protocolToInternal(result.Entries), result.NewOffset, len(out), nil
}

// ImportSession reads an entire session by its native session ID.
func (ea *ExternalAdapter) ImportSession(sessionID, repoRoot string) (*adapterprotocol.ImportSessionResult, error) {
	if err := adapterruntime.ValidateSessionSource(CanonicalAdapterName(ea.Name()), "", sessionID, repoRoot); err != nil {
		return nil, err
	}
	out, err := ea.execOneShot("import-session",
		"--session-id", sessionID,
		"--repo-root", repoRoot,
	)
	if err != nil {
		return nil, fmt.Errorf("import-session: %w", err)
	}
	var result adapterprotocol.ImportSessionResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("import-session: unmarshal: %w", err)
	}
	return &result, nil
}

// CapturePrior delegates session capture to the adapter, which owns the
// agent-specific session discovery and parsing logic.
func (ea *ExternalAdapter) CapturePrior(params adapterprotocol.CapturePriorParams) (*adapterprotocol.CapturePriorResult, error) {
	if err := adapterruntime.ValidateSessionSource(CanonicalAdapterName(ea.Name()), "", params.SessionID, params.RepoRoot); err != nil {
		return nil, err
	}
	args := []string{
		"--repo-root", params.RepoRoot,
		"--agent-id", params.AgentID,
	}
	if params.SessionID != "" {
		args = append(args, "--session-id", params.SessionID)
	}
	if params.Title != "" {
		args = append(args, "--title", params.Title)
	}
	out, err := ea.execOneShot("capture-prior", args...)
	if err != nil {
		return nil, fmt.Errorf("capture-prior: %w", err)
	}
	var result adapterprotocol.CapturePriorResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("capture-prior: unmarshal: %w", err)
	}
	return &result, nil
}

// Info returns the cached adapter info.
func (ea *ExternalAdapter) Info() *adapterprotocol.InfoResponse {
	return ea.info
}

// BinaryPath returns the path to the adapter binary.
func (ea *ExternalAdapter) BinaryPath() string {
	return ea.binaryPath
}

// Diagnose calls the adapter's diagnose subcommand.
func (ea *ExternalAdapter) Diagnose(repoRoot, scope, version string) (*adapterprotocol.DiagnoseResult, error) {
	args := []string{"--repo-root", repoRoot, "--scope", scope}
	if version != "" {
		args = append(args, "--version", version)
	}
	out, err := ea.execOneShot("diagnose", args...)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.DiagnoseResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// InstallHooks calls the adapter's install-hooks subcommand.
func (ea *ExternalAdapter) InstallHooks(repoRoot, scope string) (*adapterprotocol.InstallHooksResponse, error) {
	out, err := ea.execOneShot("install-hooks", "--repo-root", repoRoot, "--scope", scope)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.InstallHooksResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// UninstallHooks calls the adapter's uninstall-hooks subcommand.
func (ea *ExternalAdapter) UninstallHooks(repoRoot, scope string) (*adapterprotocol.UninstallHooksResponse, error) {
	out, err := ea.execOneShot("uninstall-hooks", "--repo-root", repoRoot, "--scope", scope)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.UninstallHooksResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// CheckHooks calls the adapter's check-hooks subcommand.
func (ea *ExternalAdapter) CheckHooks(repoRoot, scope string) (*adapterprotocol.CheckHooksResponse, error) {
	out, err := ea.execOneShot("check-hooks", "--repo-root", repoRoot, "--scope", scope)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.CheckHooksResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// InstallRules calls the adapter's install-rules subcommand.
func (ea *ExternalAdapter) InstallRules(repoRoot, version string) (*adapterprotocol.InstallRulesResponse, error) {
	out, err := ea.execOneShot("install-rules", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.InstallRulesResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// CheckRules calls the adapter's check-rules subcommand.
func (ea *ExternalAdapter) CheckRules(repoRoot, version string) (*adapterprotocol.CheckRulesResponse, error) {
	out, err := ea.execOneShot("check-rules", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.CheckRulesResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// UninstallRules calls the adapter's uninstall-rules subcommand.
func (ea *ExternalAdapter) UninstallRules(repoRoot, version string) (*adapterprotocol.UninstallRulesResponse, error) {
	out, err := ea.execOneShot("uninstall-rules", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.UninstallRulesResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// InstallCommands calls the adapter's install-commands subcommand.
func (ea *ExternalAdapter) InstallCommands(repoRoot, version string) (*adapterprotocol.InstallCommandsResponse, error) {
	out, err := ea.execOneShot("install-commands", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.InstallCommandsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// CheckCommands calls the adapter's check-commands subcommand.
func (ea *ExternalAdapter) CheckCommands(repoRoot, version string) (*adapterprotocol.CheckCommandsResponse, error) {
	out, err := ea.execOneShot("check-commands", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.CheckCommandsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// UninstallCommands calls the adapter's uninstall-commands subcommand.
func (ea *ExternalAdapter) UninstallCommands(repoRoot, version string) (*adapterprotocol.UninstallCommandsResponse, error) {
	out, err := ea.execOneShot("uninstall-commands", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.UninstallCommandsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// InstallSkills calls the adapter's install-skills subcommand.
func (ea *ExternalAdapter) InstallSkills(repoRoot, version string) (*adapterprotocol.InstallSkillsResponse, error) {
	return ea.InstallSkillsNamed(repoRoot, version)
}

// InstallSkillsNamed installs only the supplied skills. With no names it
// preserves the adapter's default set; opt-in capability bundles pass names.
func (ea *ExternalAdapter) InstallSkillsNamed(repoRoot, version string, names ...string) (*adapterprotocol.InstallSkillsResponse, error) {
	args := []string{"--repo-root", repoRoot, "--version", version}
	for _, name := range names {
		args = append(args, "--skill", name)
	}
	out, err := ea.execOneShot("install-skills", args...)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.InstallSkillsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

func (ea *ExternalAdapter) InstallSkillsBundle(repoRoot, version string, bundles ...string) (*adapterprotocol.InstallSkillsResponse, error) {
	args := []string{"--repo-root", repoRoot, "--version", version}
	for _, bundle := range bundles {
		args = append(args, "--bundle", bundle)
	}
	out, err := ea.execOneShot("install-skills", args...)
	if err != nil {
		return nil, err
	}
	var result adapterprotocol.InstallSkillsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}
	return &result, nil
}

// CheckSkills calls the adapter's check-skills subcommand.
func (ea *ExternalAdapter) CheckSkills(repoRoot, version string) (*adapterprotocol.CheckSkillsResponse, error) {
	return ea.CheckSkillsNamed(repoRoot, version)
}

func (ea *ExternalAdapter) CheckSkillsNamed(repoRoot, version string, names ...string) (*adapterprotocol.CheckSkillsResponse, error) {
	args := []string{"--repo-root", repoRoot, "--version", version}
	for _, name := range names {
		args = append(args, "--skill", name)
	}
	out, err := ea.execOneShot("check-skills", args...)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.CheckSkillsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// UninstallSkills calls the adapter's uninstall-skills subcommand.
func (ea *ExternalAdapter) UninstallSkills(repoRoot, version string) (*adapterprotocol.UninstallSkillsResponse, error) {
	out, err := ea.execOneShot("uninstall-skills", "--repo-root", repoRoot, "--version", version)
	if err != nil {
		return nil, err
	}

	var result adapterprotocol.UninstallSkillsResponse
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &result, nil
}

// --- internal helpers ---

func (ea *ExternalAdapter) callInfo() (*adapterprotocol.InfoResponse, error) {
	out, err := ea.execOneShot("info")
	if err != nil {
		return nil, err
	}

	var info adapterprotocol.InfoResponse
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}

	return &info, nil
}

// execOneShot runs a one-shot subcommand and returns stdout bytes.
// Pre-validates --repo-root before spawning the subprocess to fail fast
// with a clear error instead of letting the adapter silently produce garbage.
func (ea *ExternalAdapter) execOneShot(subcommand string, args ...string) ([]byte, error) {
	return ea.execOneShotWithin(ea.oneShotTimeout, subcommand, args...)
}

// execOneShotWithin is execOneShot with a caller-chosen deadline.
func (ea *ExternalAdapter) execOneShotWithin(timeout time.Duration, subcommand string, args ...string) ([]byte, error) {
	return ea.execOneShotContext(context.Background(), timeout, subcommand, args...)
}

// execOneShotContext runs one subprocess with bounded combined output and caller
// cancellation. Caller errors retain their identity; the adapter deadline and
// output limit keep their distinct sentinels.
func (ea *ExternalAdapter) execOneShotContext(parent context.Context, timeout time.Duration, subcommand string, args ...string) ([]byte, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if subcommand == "find-session" {
		if err := validateRepoRootArg(args, true); err != nil {
			return nil, fmt.Errorf("pre-flight check for %s %s: %w", ea.binaryPath, subcommand, err)
		}
	}

	cmdArgs := append([]string{subcommand}, args...)
	timeoutCtx, timeoutCancel := context.WithTimeout(parent, timeout)
	defer timeoutCancel()
	ctx, outputCancel := context.WithCancel(timeoutCtx)
	defer outputCancel()

	cmd := exec.CommandContext(ctx, ea.binaryPath, cmdArgs...)
	cmd.Env = ea.buildEnv()
	cmd.WaitDelay = oneShotPipeDrainDelay

	limit := ea.oneShotOutputLimit
	if limit <= 0 {
		limit = defaultOneShotOutputLimit
	}
	budget := newOutputBudget(limit, outputCancel)
	stdout := newBoundedBuffer(budget)
	stderr := newBoundedBuffer(budget)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := runOneShotCommand(cmd)
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if timeoutCtx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%w: %s %s", ErrAdapterTimeout, ea.binaryPath, subcommand)
	}
	if budget.wasExceeded() {
		return nil, fmt.Errorf("%w (%d bytes): %s %s", ErrAdapterOutputLimit, limit, ea.binaryPath, subcommand)
	}
	if err != nil {
		// check for error response in stdout (adapter may exit non-zero with a JSON error)
		if stdout.Len() > 0 {
			var errResp struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(stdout.Bytes(), &errResp) == nil && errResp.Error != "" {
				return nil, fmt.Errorf("adapter error: %s", errResp.Error)
			}
		}
		return nil, fmt.Errorf("adapter %s %s failed: %w (stderr: %s)",
			ea.binaryPath, subcommand, err, stderr.String())
	}

	return bytes.TrimSpace(stdout.Bytes()), nil
}

// outputBudget bounds stdout and stderr together. The first overflow cancels
// the subprocess so an adapter that ignores a broken pipe cannot continue
// consuming CPU until the ordinary timeout.
type outputBudget struct {
	mu        sync.Mutex
	remaining int
	exceeded  bool
	cancel    context.CancelFunc
}

func newOutputBudget(limit int, cancel context.CancelFunc) *outputBudget {
	return &outputBudget{remaining: limit, cancel: cancel}
}

func (b *outputBudget) claim(want int) (allowed int, exceeded bool) {
	b.mu.Lock()
	allowed = min(want, b.remaining)
	b.remaining -= allowed
	if allowed < want {
		exceeded = true
		b.exceeded = true
	}
	cancel := b.cancel
	b.mu.Unlock()

	if exceeded && cancel != nil {
		cancel()
	}
	return allowed, exceeded
}

func (b *outputBudget) wasExceeded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exceeded
}

// boundedBuffer implements io.Writer while retaining only bytes granted by a
// shared output budget.
type boundedBuffer struct {
	buf    bytes.Buffer
	budget *outputBudget
}

func newBoundedBuffer(budget *outputBudget) boundedBuffer {
	return boundedBuffer{budget: budget}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	allowed, exceeded := b.budget.claim(len(p))
	if allowed > 0 {
		_, _ = b.buf.Write(p[:allowed])
	}
	if exceeded {
		return allowed, ErrAdapterOutputLimit
	}
	return allowed, nil
}

func (b *boundedBuffer) Len() int       { return b.buf.Len() }
func (b *boundedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *boundedBuffer) String() string { return b.buf.String() }

// validateRepoRootArg scans CLI args for --repo-root and validates the value
// before spawning the subprocess. Delegates path validation to
// adapterruntime.ValidateRepoRoot (single implementation, includes 500ms stat
// timeout for NFS resilience).
// When requireRepoRoot is true (find-session), the absence of --repo-root is an error —
// the adapter must not fall back to cwd for session discovery.
func validateRepoRootArg(args []string, requireRepoRoot bool) error {
	for i := 0; i < len(args)-1; i++ {
		if args[i] != "--repo-root" {
			continue
		}
		root := args[i+1]
		if err := adapterruntime.ValidateRepoRoot(root); err != nil {
			return fmt.Errorf("--repo-root: %w", err)
		}
		return nil
	}
	if requireRepoRoot {
		return fmt.Errorf("--repo-root is required for find-session but was not provided")
	}
	return nil
}

// buildEnv constructs a sanitized environment for the adapter subprocess.
// Only allowlisted variables, OX_* protocol vars, and adapter-declared
// required_env vars are included. Daemon secrets are never leaked.
func (ea *ExternalAdapter) buildEnv() []string {
	var requiredEnv []string
	if ea.info != nil {
		requiredEnv = ea.info.RequiredEnv
	}
	return envutil.SanitizedEnv(os.Environ(), requiredEnv)
}

// protocolToInternal converts protocol RawEntry slice to internal RawEntry slice.
func protocolToInternal(entries []adapterprotocol.RawEntry) []RawEntry {
	result := make([]RawEntry, len(entries))
	for i, e := range entries {
		ts, _ := time.Parse(time.RFC3339, e.Timestamp)
		result[i] = RawEntry{
			Timestamp:   ts,
			Role:        e.Role,
			Content:     e.Content,
			ToolName:    e.ToolName,
			ToolInput:   e.ToolInput,
			ToolOutput:  e.ToolOutput,
			IsError:     e.IsError,
			CallID:      e.CallID,
			Media:       stageMedia(e.Media),
			Start:       e.Start,
			End:         e.End,
			CaptureFrom: e.CaptureFrom,
		}
	}
	return result
}

// stageMedia moves a pasted image's bytes out of the entry and onto disk, where
// the live session drain finds them by digest. The returned ref carries no
// bytes, so they flow no further than here. An image that cannot be staged
// becomes a skipped one, so the stream declares a gap instead of citing bytes
// that never reach the server.
func stageMedia(m *adapterprotocol.MediaRef) *adapterprotocol.MediaRef {
	if m == nil {
		return nil
	}
	ref := *m
	ref.Data = nil
	if m.Skipped != "" || len(m.Data) == 0 {
		if ref.Skipped == "" {
			ref.Skipped = adapterprotocol.MediaSkippedMalformed
		}
		return &ref
	}
	if err := mediapool.Put("", m.SHA256, m.Data); err != nil {
		slog.Warn("media_stage_failed", "sha256", m.SHA256, "size", m.Size, "error", err)
		ref.Skipped = adapterprotocol.MediaSkippedMalformed
	}
	return &ref
}

// Close shuts down any serve-mode process.
func (ea *ExternalAdapter) Close() error {
	ea.serveMu.Lock()
	defer ea.serveMu.Unlock()

	if ea.serveCmd != nil && ea.serveCmd.Process != nil {
		// send shutdown request
		if ea.serveEnc != nil {
			shutReq := adapterprotocol.Request{
				ID:     ea.nextSeqLocked(),
				Method: adapterprotocol.MethodShutdown,
			}
			_ = ea.serveEnc.Encode(shutReq)
		}
		if ea.serveIn != nil {
			ea.serveIn.Close()
		}
		// wait briefly then force-kill
		done := make(chan error, 1)
		go func() { done <- ea.serveCmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			ea.serveCmd.Process.Kill()
			<-done
		}
		ea.serveCmd = nil
	}
	return nil
}

func (ea *ExternalAdapter) nextSeqLocked() int {
	ea.serveSeq++
	return ea.serveSeq
}

// hasCapability checks if the adapter declares a specific capability.
// HasCapability returns true if the adapter reports the given capability.
func (ea *ExternalAdapter) HasCapability(cap string) bool {
	if ea.info == nil {
		return false
	}
	for _, c := range ea.info.Capabilities {
		if c == cap {
			return true
		}
	}
	return false
}
