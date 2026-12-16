package gitserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/logger"
)

var (
	// ErrPathExists is returned when the checkout path already exists and is not empty
	ErrPathExists = errors.New("path already exists and is not empty")

	// ErrNoCredentials is returned when credentials are not available
	ErrNoCredentials = errors.New("git credentials not available")

	// ErrCloneFailed is returned when git clone fails
	ErrCloneFailed = errors.New("git clone failed")

	// ErrEmptyURL is returned when an empty repo URL is provided
	ErrEmptyURL = errors.New("repo URL cannot be empty")
)

// CheckoutOptions configures the checkout behavior
type CheckoutOptions struct {
	// Depth sets shallow clone depth (0 = full clone)
	Depth int

	// Branch specifies the branch to checkout (empty = default branch)
	Branch string

	// SingleBranch clones only the specified branch (or default branch if Branch is empty)
	SingleBranch bool

	// PartialClone enables --filter=blob:none (treeless clone, blobs fetched on demand)
	PartialClone bool

	// Sparse enables --sparse (sparse checkout mode)
	Sparse bool

	// NoCheckout enables --no-checkout (skip working tree creation after clone)
	NoCheckout bool

	// Quiet enables --quiet (no progress or "Cloning into" line; errors only)
	Quiet bool

	// Output receives git's stderr: its progress and error messages. Nil
	// streams them to os.Stderr.
	Output io.Writer
}

// DefaultCheckoutPath returns the default checkout path for a repo.
// For ledger repos, defaults to sibling directory of the working directory.
// For team repos, defaults to a team-specific subdirectory.
func DefaultCheckoutPath(repoName, workDir string) string {
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	parentDir := filepath.Dir(workDir)
	return filepath.Join(parentDir, repoName)
}

// repoNameFromURL extracts the repository name from a git URL.
// Returns empty string if parsing fails or URL is empty.
func repoNameFromURL(repoURL string) string {
	if repoURL == "" {
		return ""
	}

	// handle SSH URLs (git@host:path/repo.git)
	if isSSHURL(repoURL) {
		parts := strings.Split(repoURL, ":")
		if len(parts) == 2 {
			path := parts[1]
			base := filepath.Base(path)
			return strings.TrimSuffix(base, ".git")
		}
		return ""
	}

	// handle HTTPS URLs
	parsed, err := url.Parse(repoURL)
	if err != nil {
		return ""
	}

	// url.Parse("") returns no error but has empty path
	if parsed.Path == "" {
		return ""
	}

	base := filepath.Base(parsed.Path)
	// filepath.Base returns "." for empty paths
	if base == "." || base == "/" {
		return ""
	}
	return strings.TrimSuffix(base, ".git")
}

// CloneFromURLWithEndpoint clones using endpoint-specific credentials.
// Falls back to default credentials if no endpoint-specific ones exist.
func CloneFromURLWithEndpoint(ctx context.Context, repoURL, path, endpointURL string, opts *CheckoutOptions) error {
	if repoURL == "" {
		return ErrEmptyURL
	}

	creds, err := LoadCredentialsForEndpoint(endpointURL)
	if err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	if creds == nil {
		return ErrNoCredentials
	}

	return cloneRepo(ctx, repoURL, path, creds, opts)
}

// cloneRepo performs the actual git clone operation with credentials
func cloneRepo(ctx context.Context, repoURL, path string, creds *GitCredentials, opts *CheckoutOptions) error {
	// validate path
	if err := validateCheckoutPath(path); err != nil {
		return err
	}

	// build authenticated URL
	authURL, err := BuildAuthURL(repoURL, creds)
	if err != nil {
		return fmt.Errorf("failed to build authenticated URL: %w", err)
	}

	// build git clone command. Hardening:
	//   - protocol.{file,ext}.allow=never closes file:// and ext::sh:// transports
	//     (CVE-2017-1000117 class) even if a submodule or redirect tries to coerce
	//     them. The auth flow already pins https://, but this is belt-and-suspenders.
	//   - "--" before the URL stops option parsing so a hostile URL starting with
	//     "-" is treated as positional, never as a flag.
	//   - GitHTTPTimeoutFlags make curl abort a transfer that stops making
	//     progress, so a dead link fails in seconds instead of holding the
	//     clone until the caller's deadline.
	args := append(gitutil.GitHTTPTimeoutFlags(),
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"clone",
		"--config", gitutil.NoAutoMaintenance,
	)

	if opts != nil {
		if opts.PartialClone {
			args = append(args, "--filter=blob:none")
		}
		if opts.Depth > 0 {
			args = append(args, "--depth", fmt.Sprintf("%d", opts.Depth))
		}
		if opts.Sparse {
			args = append(args, "--sparse")
		}
		if opts.NoCheckout {
			args = append(args, "--no-checkout")
		}
		if opts.Quiet {
			args = append(args, "--quiet")
		}
		if opts.SingleBranch {
			args = append(args, "--single-branch")
		}
		if opts.Branch != "" {
			args = append(args, "--branch", opts.Branch)
		}
	}

	args = append(args, "--", authURL, path)

	// log without exposing token
	logger.Debug("git clone", "repo", sanitizeURL(repoURL), "path", path)

	// Cancel the whole Git process group so a stalled transport child cannot
	// prevent Git from cleaning up its incomplete checkout.
	cmd := gitutil.NewNetworkCmd(ctx, args...)
	// Retain the clone's output-drain bound, including on Windows where the
	// shared runner cannot terminate the whole process group.
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = os.Stderr // show git progress/errors
	if opts != nil && opts.Output != nil {
		cmd.Stderr = opts.Output
	}
	_, targetErr := os.Lstat(path)
	if err := cmd.Run(); err != nil {
		// Remove a target this clone created: Git cannot clean up when
		// cancellation has to SIGKILL it, and it keeps a repository whose
		// checkout failed. A pre-existing directory or symlink belongs to
		// the caller.
		if errors.Is(targetErr, os.ErrNotExist) {
			if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
				return fmt.Errorf("%w: %w; remove incomplete checkout: %w", ErrCloneFailed, err, cleanupErr)
			}
		}
		// sanitize args to prevent credential leaks in error messages
		safeArgs := make([]string, len(args))
		copy(safeArgs, args)
		for i, arg := range safeArgs {
			if strings.Contains(arg, "@") && (strings.HasPrefix(arg, "https://") || strings.HasPrefix(arg, "http://")) {
				safeArgs[i] = sanitizeURL(arg)
			}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("%w: exit code %d\n  debug: git %s", ErrCloneFailed, exitErr.ExitCode(), strings.Join(safeArgs, " "))
		}
		return fmt.Errorf("%w: %w\n  debug: git %s", ErrCloneFailed, err, strings.Join(safeArgs, " "))
	}

	// strip lfs config that git-lfs may have injected during clone
	// (prevents HTTP 403 on push when filter.lfs.required=true is global)
	gitutil.StripLFSConfig(path)

	logger.Info("repository cloned", "path", path)
	return nil
}

// validateCheckoutPath ensures the path is valid for checkout
func validateCheckoutPath(path string) error {
	// convert to absolute path
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// check if path exists
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			// path doesn't exist - this is fine, git will create it
			return nil
		}
		return fmt.Errorf("failed to check path: %w", err)
	}

	// path exists - check if it's an empty directory
	if !info.IsDir() {
		return fmt.Errorf("%w: path is a file", ErrPathExists)
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return fmt.Errorf("failed to read directory: %w", err)
	}

	if len(entries) > 0 {
		return fmt.Errorf("%w: %s", ErrPathExists, absPath)
	}

	return nil
}

// isSSHURL checks if the URL is an SSH-style git URL (git@host:path format)
func isSSHURL(repoURL string) bool {
	// SSH URLs look like: git@github.com:user/repo.git
	// They don't have a scheme and contain a colon after the host
	return strings.Contains(repoURL, "@") && !strings.Contains(repoURL, "://")
}

// isLocalRemote returns true for file:// URLs or bare filesystem paths.
// These are local git remotes that never need credential injection.
func isLocalRemote(repoURL string) bool {
	if strings.HasPrefix(repoURL, "file://") {
		return true
	}
	// bare path: starts with / and has no :// scheme
	if strings.HasPrefix(repoURL, "/") && !strings.Contains(repoURL, "://") {
		return true
	}
	return false
}

// BuildAuthURL embeds credentials into the git URL for authentication.
// Uses the PAT token with oauth2 username for GitLab-style auth.
// SSH URLs are returned unchanged since they use SSH key auth.
// Supports https:// URLs and http://localhost URLs (for local development).
func BuildAuthURL(repoURL string, creds *GitCredentials) (string, error) {
	if creds == nil || creds.Token == "" {
		return repoURL, nil
	}

	// SSH URLs use key-based auth, not token auth
	if isSSHURL(repoURL) {
		return repoURL, nil
	}

	parsed, err := url.Parse(repoURL)
	if err != nil {
		return "", fmt.Errorf("invalid repo URL: %w", err)
	}

	// add auth for https URLs
	if parsed.Scheme == "https" {
		parsed.User = url.UserPassword("oauth2", creds.Token)
		return parsed.String(), nil
	}

	// add auth for http://localhost URLs (local development)
	// this is safe because traffic never leaves the machine
	if parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1") {
		parsed.User = url.UserPassword("oauth2", creds.Token)
		return parsed.String(), nil
	}

	// don't add credentials to other http:// URLs (security risk)
	return repoURL, nil
}

// sanitizeURL removes credentials from a URL for logging.
// Returns the original string for SSH URLs or unparseable URLs.
func sanitizeURL(repoURL string) string {
	// SSH URLs don't need sanitization
	if isSSHURL(repoURL) {
		return repoURL
	}

	parsed, err := url.Parse(repoURL)
	if err != nil {
		return repoURL
	}
	parsed.User = nil
	return parsed.String()
}

// IsGitInstalled checks if git is available in PATH
func IsGitInstalled() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// GetGitVersion returns the installed git version
func GetGitVersion() (string, error) {
	cmd := exec.Command("git", "--version")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	// output is "git version X.Y.Z"
	version := strings.TrimSpace(string(output))
	return strings.TrimPrefix(version, "git version "), nil
}
