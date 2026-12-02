package status

import (
	"fmt"
	"strings"
	"time"
)

// InferSemantic auto-detects value semantic type from context.
// Returns one of: "success", "error", "highlight", "muted", "default".
func InferSemantic(label, value string) string {
	valueLower := strings.ToLower(value)
	labelLower := strings.ToLower(label)

	// success indicators
	if valueLower == "logged in" || valueLower == "yes" ||
		valueLower == "initialized" || valueLower == "enabled" ||
		valueLower == "true" {
		return "success"
	}

	// error/negative indicators
	if valueLower == "not logged in" || valueLower == "no" ||
		valueLower == "not initialized" || valueLower == "none" ||
		valueLower == "disabled" || valueLower == "false" {
		return "error"
	}

	// highlight important user identity data in gold
	if labelLower == "user" || labelLower == "email" {
		return "highlight"
	}

	// muted for technical details (IDs, paths, directories)
	if strings.Contains(labelLower, "id") ||
		strings.Contains(labelLower, "path") ||
		strings.Contains(labelLower, "directory") ||
		strings.Contains(labelLower, "file") ||
		strings.Contains(labelLower, "expires") {
		return "muted"
	}

	return "default"
}

// FormatTimeAgo formats a time as a human-readable relative time.
func FormatTimeAgo(t time.Time) string {
	now := time.Now()
	diff := now.Sub(t)

	switch {
	case diff < time.Minute:
		return "just now"
	case diff < time.Hour:
		mins := int(diff.Minutes())
		if mins == 1 {
			return "1 minute ago"
		}
		return fmt.Sprintf("%d minutes ago", mins)
	case diff < 24*time.Hour:
		hours := int(diff.Hours())
		if hours == 1 {
			return "1 hour ago"
		}
		return fmt.Sprintf("%d hours ago", hours)
	case diff < 7*24*time.Hour:
		days := int(diff.Hours() / 24)
		if days == 1 {
			return "1 day ago"
		}
		return fmt.Sprintf("%d days ago", days)
	default:
		weeks := int(diff.Hours() / 24 / 7)
		if weeks == 1 {
			return "1 week ago"
		}
		return fmt.Sprintf("%d weeks ago", weeks)
	}
}

// CompactAge formats elapsed time since t in the shortest useful form:
// "now", "5m", "2h", "3d", "2w". Used in dense status views (e.g. the
// knowledge-bubble tree) where FormatTimeAgo ("2 hours ago") is too wide.
// A zero time renders as "—".
func CompactAge(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	diff := time.Since(t)
	switch {
	case diff < time.Minute:
		return "now"
	case diff < time.Hour:
		return fmt.Sprintf("%dm", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh", int(diff.Hours()))
	case diff < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(diff.Hours()/24))
	default:
		return fmt.Sprintf("%dw", int(diff.Hours()/24/7))
	}
}

// FormatEndpointDisplay returns a shorter display name for an endpoint URL.
// e.g., "https://api.test.sageox.ai" -> "api.test.sageox.ai"
func FormatEndpointDisplay(endpointURL string) string {
	if endpointURL == "" {
		return "(default)"
	}
	// strip protocol prefix for cleaner display
	endpointURL = strings.TrimPrefix(endpointURL, "https://")
	endpointURL = strings.TrimPrefix(endpointURL, "http://")
	return endpointURL
}

// ExtractGitHost extracts the hostname from a git clone URL.
// Handles both HTTPS (https://git.example.com/...) and SSH (git@git.example.com:...) URLs.
// Returns empty string if parsing fails.
func ExtractGitHost(cloneURL string) string {
	if cloneURL == "" {
		return ""
	}

	// handle SSH URLs (git@host:path)
	if strings.Contains(cloneURL, "@") && !strings.Contains(cloneURL, "://") {
		// git@git.example.com:user/repo.git -> git.example.com
		parts := strings.SplitN(cloneURL, "@", 2)
		if len(parts) == 2 {
			hostPart := strings.SplitN(parts[1], ":", 2)
			if len(hostPart) >= 1 {
				return hostPart[0]
			}
		}
		return ""
	}

	// handle HTTPS URLs
	cloneURL = strings.TrimPrefix(cloneURL, "https://")
	cloneURL = strings.TrimPrefix(cloneURL, "http://")

	// remove credentials if present (oauth2:token@host)
	if idx := strings.Index(cloneURL, "@"); idx != -1 {
		cloneURL = cloneURL[idx+1:]
	}

	// extract host (before first /)
	if idx := strings.Index(cloneURL, "/"); idx != -1 {
		return cloneURL[:idx]
	}
	return cloneURL
}

// FormatTokenCount formats a token count in human-readable form (e.g., "3.1K", "1.2M").
func FormatTokenCount(tokens int) string {
	if tokens < 1000 {
		return fmt.Sprintf("%d", tokens)
	}
	if tokens < 1_000_000 {
		return fmt.Sprintf("%.1fK", float64(tokens)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
}

// FormatDurationShort formats a duration in a short human-readable form.
func FormatDurationShort(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fh", d.Hours())
}

// UnpushedWarnThreshold is the number of unpushed commits at which a Ledger or
// Team Context stops being "behind by a normal amount" and gets a warning.
// One or two commits are the daemon's ordinary push batching; three or more
// mean pushes are not landing (for example a commit nothing pushes, #1477).
const UnpushedWarnThreshold = 3

// RepoSyncSummary describes what a repo holds that the remote does not:
// uncommitted files and unpushed commits, or "synced" when it holds neither.
// `ox status` (text and JSON) builds its repo line from this one function.
func RepoSyncSummary(s GitRepoStatus) string {
	var parts []string
	if s.UncommittedCount > 0 {
		parts = append(parts, fmt.Sprintf("%d uncommitted", s.UncommittedCount))
	}
	if s.AheadCount > 0 {
		noun := "commits"
		if s.AheadCount == 1 {
			noun = "commit"
		}
		parts = append(parts, fmt.Sprintf("%d unpushed %s", s.AheadCount, noun))
	}
	if len(parts) == 0 {
		return "synced"
	}
	return strings.Join(parts, ", ")
}

// FormatGitRepoStatus formats the git repo status for display.
// Returns a human-readable status string and a semantic type for styling.
func FormatGitRepoStatus(s GitRepoStatus) (string, string) {
	if !s.Exists {
		return "not found", "error"
	}

	if s.Error != "" {
		return s.Error, "error"
	}

	result := RepoSyncSummary(s)

	if s.HasLastSync {
		result += fmt.Sprintf(" (%s)", FormatTimeAgo(s.LastSync))
	}

	switch {
	case s.UncommittedCount > 0 || s.AheadCount >= UnpushedWarnThreshold:
		return result, "warning"
	case s.AheadCount > 0:
		return result, "highlight"
	default:
		return result, "success"
	}
}

// EstimateTokens estimates token count from byte count (~4 bytes per token for English/code).
func EstimateTokens(bytes int64) int {
	return int(bytes / 4)
}
