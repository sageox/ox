// Package antigravitypaths resolves Antigravity (agy) session storage paths
// and verifies repository ownership via Antigravity's conversation_summaries.db.
//
// Antigravity stores transcripts under its product-specific app data directory:
//
//   - CLI / Conductor ACP: ~/.gemini/antigravity-cli/brain/<uuid>/.system_generated/logs/transcript.jsonl
//   - Antigravity 2.0:     ~/.gemini/antigravity/brain/<uuid>/.system_generated/logs/transcript.jsonl
//   - Antigravity IDE:     ~/.gemini/antigravity-ide/brain/<uuid>/.system_generated/logs/transcript.jsonl
//   - Env override:        $ANTIGRAVITY_APP_DATA_DIR/brain/<uuid>/.system_generated/logs/transcript.jsonl
//
// The adapter, daemon allow-list, hook normalizer, and native importer share
// this package so every component agrees on supported roots and workspace
// ownership rules.
package antigravitypaths

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite; reads Antigravity conversation_summaries.db
)

// defaultRelativeAppDataDirs are the standard ~-relative Antigravity app data
// directories across CLI, desktop, and IDE surfaces.
var defaultRelativeAppDataDirs = []string{
	".gemini/antigravity-cli",
	".gemini/antigravity",
	".gemini/antigravity-ide",
}

const (
	// StatusRunning is the conversation_summaries.status value while a turn is active.
	StatusRunning = "CASCADE_RUN_STATUS_RUNNING"
)

var (
	// ErrInvalidConversationID reports a conversation ID that is not a canonical UUID.
	ErrInvalidConversationID = errors.New("invalid Antigravity conversation ID")
	// ErrInvalidSource reports a transcript path outside an allowed brain root or traversing a symlink.
	ErrInvalidSource = errors.New("invalid Antigravity transcript source")
)

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ConversationSummary holds the workspace and lifecycle metadata Antigravity
// records for one conversation in conversation_summaries.db.
type ConversationSummary struct {
	ConversationID       string
	Title                string
	WorkspacePaths       []string
	HasInvalidWorkspace  bool
	Status               string
	ParentConversationID string
	NestingDepth         int
	LastModified         time.Time
}

// IsSubagent reports whether the conversation is a child subagent thread rather
// than a top-level user conversation.
func (s ConversationSummary) IsSubagent() bool {
	return s.ParentConversationID != "" || s.NestingDepth > 0
}

// ValidateConversationID checks that id is Antigravity's canonical lowercase UUID form.
func ValidateConversationID(id string) error {
	if !canonicalUUID.MatchString(id) {
		return ErrInvalidConversationID
	}
	return nil
}

// AppDataDirs returns Antigravity's candidate app data directories.
// When $ANTIGRAVITY_APP_DATA_DIR is set to an absolute path, it acts as an
// explicit store override (matching CODEX_HOME / CLAUDE_CONFIG_DIR semantics)
// so callers and tests stay strictly isolated to that store. Otherwise all
// standard ~-relative Antigravity directories are returned.
func AppDataDirs(home string) []string {
	if override := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); override != "" {
		expanded := expandHome(override, home)
		if filepath.IsAbs(expanded) {
			return []string{filepath.Clean(expanded)}
		}
	}
	if home == "" {
		return nil
	}
	dirs := make([]string, 0, len(defaultRelativeAppDataDirs))
	for _, rel := range defaultRelativeAppDataDirs {
		dirs = append(dirs, filepath.Join(home, filepath.FromSlash(rel)))
	}
	return dedupePaths(dirs)
}

// CLISettingsPath returns the Antigravity CLI's (agy) user-wide settings.json,
// the only file agy reads its statusLine from. When $ANTIGRAVITY_APP_DATA_DIR
// is set to an absolute path, that directory is the store, as in AppDataDirs.
// It returns "" when neither the override nor home is available.
func CLISettingsPath(home string) string {
	if dir := CLIAppDataDir(home); dir != "" {
		return filepath.Join(dir, "settings.json")
	}
	return ""
}

// CLIAppDataDir returns the Antigravity CLI's app data directory, honoring
// $ANTIGRAVITY_APP_DATA_DIR as AppDataDirs does. It returns "" when neither the
// override nor home is available.
func CLIAppDataDir(home string) string {
	if override := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); override != "" {
		expanded := expandHome(override, home)
		if filepath.IsAbs(expanded) {
			return filepath.Clean(expanded)
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(defaultRelativeAppDataDirs[0]))
}

// BrainRoots returns the brain directories corresponding to AppDataDirs(home).
// The daemon allowlist and adapter discovery both call this so overrides stay
// aligned across process boundaries.
func BrainRoots(home string) []string {
	dirs := AppDataDirs(home)
	roots := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		roots = append(roots, filepath.Join(dir, "brain"))
	}
	return roots
}

// TranscriptPath returns the canonical compact JSONL transcript path for
// conversationID inside appDataDir.
func TranscriptPath(appDataDir, conversationID string) (string, error) {
	if err := ValidateConversationID(conversationID); err != nil {
		return "", err
	}
	if appDataDir == "" || !filepath.IsAbs(appDataDir) {
		return "", fmt.Errorf("%w: app data dir must be absolute", ErrInvalidSource)
	}
	return filepath.Join(filepath.Clean(appDataDir), "brain", conversationID, ".system_generated", "logs", "transcript.jsonl"), nil
}

// ConversationIDFromTranscriptPath extracts and validates the conversation UUID
// from a path shaped like <appDataDir>/brain/<uuid>/.system_generated/logs/transcript.jsonl.
func ConversationIDFromTranscriptPath(path string) (string, bool) {
	clean := filepath.Clean(path)
	if filepath.Base(clean) != "transcript.jsonl" {
		return "", false
	}
	logsDir := filepath.Dir(clean)
	if filepath.Base(logsDir) != "logs" {
		return "", false
	}
	sysDir := filepath.Dir(logsDir)
	if filepath.Base(sysDir) != ".system_generated" {
		return "", false
	}
	convDir := filepath.Dir(sysDir)
	convID := filepath.Base(convDir)
	if err := ValidateConversationID(convID); err != nil {
		return "", false
	}
	brainDir := filepath.Dir(convDir)
	if filepath.Base(brainDir) != "brain" {
		return "", false
	}
	return convID, true
}

// AppDataDirFromTranscriptPath returns the app data directory containing path
// when path has Antigravity's canonical brain/<uuid>/.system_generated/logs/transcript.jsonl layout.
func AppDataDirFromTranscriptPath(path string) (string, bool) {
	if _, ok := ConversationIDFromTranscriptPath(path); !ok {
		return "", false
	}
	// transcript.jsonl -> logs -> .system_generated -> <uuid> -> brain -> <appDataDir>
	appDir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Clean(path))))))
	if !filepath.IsAbs(appDir) {
		return "", false
	}
	return appDir, true
}

// ValidateTranscriptNoSymlink ensures transcriptPath sits cleanly beneath
// <appDataDir>/brain with no symlink components inside brain/.
func ValidateTranscriptNoSymlink(appDataDir, transcriptPath string) error {
	if !filepath.IsAbs(appDataDir) || !filepath.IsAbs(transcriptPath) {
		return fmt.Errorf("%w: paths must be absolute", ErrInvalidSource)
	}
	brainRoot := filepath.Join(filepath.Clean(appDataDir), "brain")
	cleanPath := filepath.Clean(transcriptPath)
	rel, err := filepath.Rel(brainRoot, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: transcript lies outside %s", ErrInvalidSource, brainRoot)
	}

	if info, lstatErr := os.Lstat(brainRoot); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink component %s is not permitted", ErrInvalidSource, brainRoot)
		}
	} else if !errors.Is(lstatErr, fs.ErrNotExist) {
		return fmt.Errorf("%w: inspect %s: %w", ErrInvalidSource, brainRoot, lstatErr)
	}

	cur := brainRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, lstatErr := os.Lstat(cur)
		if errors.Is(lstatErr, fs.ErrNotExist) {
			// Remaining components not yet created (pending transcript).
			return nil
		}
		if lstatErr != nil {
			return fmt.Errorf("%w: inspect %s: %w", ErrInvalidSource, cur, lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink component %s is not permitted", ErrInvalidSource, cur)
		}
	}
	return nil
}

// SummaryDBPath returns the path to conversation_summaries.db inside appDataDir.
func SummaryDBPath(appDataDir string) string {
	return filepath.Join(filepath.Clean(appDataDir), "conversation_summaries.db")
}

// LookupSummary reads one conversation's summary row from
// <appDataDir>/conversation_summaries.db. If the database does not exist or has
// no matching row, it returns (nil, false, nil).
func LookupSummary(appDataDir, conversationID string) (*ConversationSummary, bool, error) {
	if err := ValidateConversationID(conversationID); err != nil {
		return nil, false, err
	}
	db, exists, err := openSummaryDB(appDataDir)
	if err != nil || !exists {
		return nil, false, err
	}
	defer func() { _ = db.Close() }()

	row := db.QueryRow(`
		SELECT conversation_id, title, workspace_uris, status,
		       parent_conversation_id, nesting_depth, last_modified_time
		FROM conversation_summaries
		WHERE conversation_id = ?
	`, conversationID)

	summary, err := scanSummaryRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("query conversation summary %s: %w", conversationID, err)
	}
	return &summary, true, nil
}

// ListSummaries reads all conversation rows from
// <appDataDir>/conversation_summaries.db ordered by last_modified_time descending.
// If the database does not exist, it returns (nil, nil).
func ListSummaries(appDataDir string) ([]ConversationSummary, error) {
	db, exists, err := openSummaryDB(appDataDir)
	if err != nil || !exists {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`
		SELECT conversation_id, title, workspace_uris, status,
		       parent_conversation_id, nesting_depth, last_modified_time
		FROM conversation_summaries
		ORDER BY last_modified_time DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list conversation summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ConversationSummary
	for rows.Next() {
		s, scanErr := scanSummaryRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan conversation summary: %w", scanErr)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation summaries: %w", err)
	}
	return out, nil
}

func openSummaryDB(appDataDir string) (*sql.DB, bool, error) {
	dbPath := SummaryDBPath(appDataDir)
	info, err := os.Stat(dbPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", dbPath, err)
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("%s is a directory", dbPath)
	}

	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(1500)&_pragma=query_only(ON)",
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", dbPath, err)
	}
	return db, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSummaryRow(scanner rowScanner) (ConversationSummary, error) {
	var (
		s          ConversationSummary
		urisJSON   string
		lastModRaw any
	)
	if err := scanner.Scan(
		&s.ConversationID,
		&s.Title,
		&urisJSON,
		&s.Status,
		&s.ParentConversationID,
		&s.NestingDepth,
		&lastModRaw,
	); err != nil {
		return ConversationSummary{}, err
	}
	s.WorkspacePaths, s.HasInvalidWorkspace = parseWorkspaceURIs(urisJSON)
	s.LastModified = parseSQLiteTime(lastModRaw)
	return s, nil
}

// parseWorkspaceURIs decodes Antigravity's JSON workspace_uris column into clean
// absolute filesystem paths. If the JSON is malformed or ANY entry cannot be
// decoded to a local absolute path, it rejects the entire workspace list and
// returns hasInvalid=true so callers never authorize a conversation from a
// partial workspace list.
func parseWorkspaceURIs(raw string) (paths []string, hasInvalid bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil {
		return nil, true
	}
	var out []string
	for _, u := range uris {
		path, ok := decodeWorkspaceURI(u)
		if !ok {
			return nil, true
		}
		out = append(out, path)
	}
	return dedupePaths(out), false
}

// decodeWorkspaceURI converts a file:// URI or absolute path into a cleaned
// local filesystem path. Non-file schemes and relative paths are rejected.
func decodeWorkspaceURI(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "file" {
			return "", false
		}
		if u.Host != "" && u.Host != "localhost" {
			return "", false
		}
		raw = filepath.FromSlash(u.Path)
	} else if strings.Contains(raw, "://") {
		return "", false
	}
	// Cleaning ".." before resolving symlinks can change which repo is named.
	if !filepath.IsAbs(raw) || slices.Contains(strings.Split(filepath.ToSlash(raw), "/"), "..") {
		return "", false
	}
	return filepath.Clean(raw), true
}

// WorkspacesMatchRepo reports whether workspacePaths strictly belong to
// repoRoot. Every workspace path must lie inside repoRoot AND belong to the
// same Git repository (never a nested clone or submodule with a distinct .git
// common directory), so a multi-root or nested-repo workspace is never
// attributed to this repo's Ledger.
func WorkspacesMatchRepo(workspacePaths []string, repoRoot string) bool {
	if len(workspacePaths) == 0 || repoRoot == "" || !filepath.IsAbs(repoRoot) {
		return false
	}
	canonRepo, err := canonicalPathChecked(repoRoot)
	if err != nil {
		return false
	}
	repoCommon, repoIsGit, err := gitCommonDir(canonRepo)
	if err != nil {
		return false
	}
	for _, ws := range workspacePaths {
		if ws == "" || !filepath.IsAbs(ws) {
			return false
		}
		canonWS, wsCanonErr := canonicalPathChecked(ws)
		if wsCanonErr != nil || !pathWithin(canonRepo, canonWS) {
			return false
		}
		if repoIsGit {
			startDir, dirErr := nearestExistingDir(canonWS)
			if dirErr != nil {
				return false
			}
			wsCommon, wsIsGit, gitErr := gitCommonDir(startDir)
			if gitErr != nil || !wsIsGit || wsCommon != repoCommon {
				return false
			}
		} else {
			nested, nestedErr := hasNestedGitBelow(canonRepo, canonWS)
			if nestedErr != nil || nested {
				return false
			}
		}
	}
	return true
}

// HasGitBoundary reports whether dir itself has a .git entry (including a
// dangling symlink) or cannot be inspected (fail closed so hook root discovery
// never walks past an unreadable or broken nested repository into an
// initialized enclosing repo).
func HasGitBoundary(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	_, err := os.Lstat(filepath.Join(filepath.Clean(dir), ".git"))
	if err == nil {
		return true
	}
	return !errors.Is(err, fs.ErrNotExist)
}

func hasNestedGitBelow(parent, child string) (bool, error) {
	start, err := nearestExistingDir(child)
	if err != nil {
		return true, err
	}
	for cur := start; cur != "" && cur != parent; {
		_, statErr := os.Lstat(filepath.Join(filepath.Clean(cur), ".git"))
		if statErr == nil {
			return true, nil
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			return true, statErr
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return false, nil
}

func nearestExistingDir(p string) (string, error) {
	for cur := filepath.Clean(p); ; {
		_, err := os.Stat(cur)
		if err == nil {
			return cur, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur, nil
		}
		cur = parent
	}
}

// gitCommonDir walks up from dir to the nearest .git entry and returns its
// resolved common directory (handling both normal repos and worktrees/submodules
// whose .git is a gitdir pointer file). Unresolved existing .git entries
// (e.g. dangling symlinks) and non-ErrNotExist stat failures (e.g. EACCES)
// propagate so callers fail closed instead of climbing into an enclosing repo.
func gitCommonDir(dir string) (string, bool, error) {
	start, err := canonicalPathChecked(dir)
	if err != nil {
		return "", false, err
	}
	for cur := start; ; cur = filepath.Dir(cur) {
		dotGit := filepath.Join(cur, ".git")
		_, lerr := os.Lstat(dotGit)
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) {
				return "", false, lerr
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return "", false, nil
			}
			continue
		}
		info, statErr := os.Stat(dotGit)
		if statErr != nil {
			return "", false, statErr
		}
		if info.IsDir() {
			c, cErr := canonicalPathChecked(dotGit)
			if cErr != nil {
				return "", false, cErr
			}
			return c, true, nil
		}
		common, ok := gitCommonDirFromFile(dotGit, cur)
		if !ok {
			return "", false, fmt.Errorf("invalid gitdir file %s", dotGit)
		}
		return common, true, nil
	}
}

func canonicalPathChecked(p string) (string, error) {
	clean := filepath.Clean(p)
	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, base := filepath.Dir(clean), filepath.Base(clean)
	if parent == clean {
		return clean, nil
	}
	canonParent, err := canonicalPathChecked(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(canonParent, base), nil
}

func gitCommonDirFromFile(dotGit, base string) (string, bool) {
	f, err := os.Open(dotGit)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	line, _ := bufio.NewReader(f).ReadString('\n')
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return "", false
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(base, gitdir)
	}
	data, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		c, cErr := canonicalPathChecked(gitdir)
		if cErr != nil {
			return "", false
		}
		return c, true
	}
	common := strings.TrimSpace(string(data))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitdir, common)
	}
	c, cErr := canonicalPathChecked(common)
	if cErr != nil {
		return "", false
	}
	return c, true
}

func pathWithin(parent, child string) bool {
	if child == parent {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(parent, sep) {
		parent += sep
	}
	return strings.HasPrefix(child, parent)
}

func expandHome(p, home string) string {
	if p == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	return p
}

func dedupePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

func parseSQLiteTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		if t.Year() <= 1 {
			return time.Time{}
		}
		return t.UTC()
	case string:
		return parseSQLiteTimeString(t)
	case []byte:
		return parseSQLiteTimeString(string(t))
	default:
		return time.Time{}
	}
}

func parseSQLiteTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			if t.Year() <= 1 {
				return time.Time{}
			}
			return t.UTC()
		}
	}
	return time.Time{}
}
