package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/logger"
	"github.com/sageox/ox/internal/upgrade"
	"github.com/sageox/ox/internal/useragent"
	"github.com/sageox/ox/internal/version"
)

// checkForUpdates checks GitHub for newer releases
func checkForUpdates() checkResult {
	if auth.EnvTokenIsTeamFamily(endpoint.GetForProject(findGitRoot())) {
		return SkippedCheck("ox version", "team token", "")
	}
	latestVersion, err := getLatestGitHubRelease()
	if err != nil {
		// fail gracefully - network/API issues shouldn't break doctor
		return checkResult{
			name:    "ox version",
			skipped: true,
			message: "check unavailable",
		}
	}

	// warm version cache for prime (side effect)
	writeVersionCacheFromDoctor(latestVersion)

	currentVersion := strings.TrimPrefix(version.Version, "v")
	latestVersion = strings.TrimPrefix(latestVersion, "v")

	if currentVersion == latestVersion {
		return checkResult{
			name:    "ox version",
			passed:  true,
			message: fmt.Sprintf("v%s (latest)", currentVersion),
		}
	}

	// compare versions - if latest is newer, suggest update
	if isNewerVersion(latestVersion, currentVersion) {
		return checkResult{
			name:    "ox version",
			passed:  true,
			warning: true,
			message: fmt.Sprintf("v%s → v%s available", currentVersion, latestVersion),
			detail:  "Run 'ox upgrade' to update",
		}
	}

	// current is same or newer (dev build)
	return checkResult{
		name:    "ox version",
		passed:  true,
		message: fmt.Sprintf("v%s", currentVersion),
	}
}

// Like scripts/install.sh, read the public release redirect first. Shared IPs
// can exhaust GitHub's anonymous API quota. Never follow the redirect or use
// its destination as a download URL.
func latestReleaseRedirect(ctx context.Context) string {
	const releases = "https://github.com/sageox/ox/releases/"
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, releases+"latest", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", useragent.String())
	client := http.Client{
		Timeout:       500 * time.Millisecond, // reserve half the deadline for the API
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	v, ok := strings.CutPrefix(resp.Header.Get("Location"), releases+"tag/v")
	if resp.StatusCode != http.StatusFound || !ok || !upgrade.IsValidVersion(v) {
		return ""
	}
	return "v" + v
}

// getLatestGitHubRelease shares one deadline across the redirect and API fallback.
func getLatestGitHubRelease() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	if tag := latestReleaseRedirect(ctx); tag != "" {
		return tag, nil
	}

	url := "https://api.github.com/repos/sageox/ox/releases/latest"
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	// only User-Agent for external API; no X-Orchestrator
	req.Header.Set("User-Agent", useragent.String())

	logger.LogHTTPRequest("GET", url)
	start := time.Now()

	resp, err := http.DefaultClient.Do(req)
	duration := time.Since(start)
	if err != nil {
		logger.LogHTTPError("GET", url, err, duration)
		return "", err
	}
	defer resp.Body.Close()

	logger.LogHTTPResponse("GET", url, resp.StatusCode, duration)

	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		return "", fmt.Errorf("GitHub API rate limit exceeded (HTTP %d), try again later", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api returned %d", resp.StatusCode)
	}

	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", err
	}

	return release.TagName, nil
}

// isNewerVersion returns true if a is newer than b (simple semver comparison)
func isNewerVersion(a, b string) bool {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")

	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		var aNum, bNum int
		_, _ = fmt.Sscanf(aParts[i], "%d", &aNum)
		_, _ = fmt.Sscanf(bParts[i], "%d", &bNum)
		if aNum > bNum {
			return true
		}
		if aNum < bNum {
			return false
		}
	}
	return len(aParts) > len(bParts)
}

// containsString checks if a string slice contains a value
func containsString(slice []string, val string) bool {
	for _, s := range slice {
		if s == val {
			return true
		}
	}
	return false
}
