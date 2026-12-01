//go:build !short

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/config"
)

// cloudDoctorDetail runs checkCloudDoctor against a project whose endpoint is
// endpointURL and returns the single "Cloud doctor" warning it must produce.
func cloudDoctorDetail(t *testing.T, endpointURL string) string {
	t.Helper()
	t.Setenv("SAGEOX_ENDPOINT", endpointURL)

	gitRoot, cleanup := setupTempGitRepo(t)
	defer cleanup()
	restoreCwd := changeToDir(t, gitRoot)
	defer restoreCwd()
	requireSageoxDir(t, gitRoot)

	cfg := &config.ProjectConfig{RepoID: "repo_test123", ConfigVersion: config.CurrentConfigVersion}
	if err := config.SaveProjectConfig(gitRoot, cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	results := checkCloudDoctor()
	if len(results) != 1 {
		t.Fatalf("expected 1 Cloud doctor warning, got %d", len(results))
	}
	if results[0].name != "Cloud doctor" || !results[0].warning {
		t.Fatalf("expected a Cloud doctor warning, got %+v", results[0])
	}
	return results[0].detail
}

// TestCheckCloudDoctor_NamesTheCauseOfFailure pins that `ox doctor` says
// "offline" only when no connection was made.
//
// Failure prevented: a 401, a 404 or a 503 from the doctor API printed "Could
// not reach SageOx cloud — this is normal when offline. No action needed." on
// an online machine. A trial user's AI coworkers read that line, concluded the
// network was down, and built fixes for a fault that did not exist.
func TestCheckCloudDoctor_NamesTheCauseOfFailure(t *testing.T) {
	status := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	tests := []struct {
		name         string
		endpoint     func() string
		wantContains []string
		wantOmits    []string
	}{
		{
			name:         "HTTP 503 names the status and does not claim offline",
			endpoint:     func() string { return status(http.StatusServiceUnavailable) },
			wantContains: []string{"HTTP 503"},
			wantOmits:    []string{"offline", "No action needed"},
		},
		{
			name:         "HTTP 401 names the status and points at login",
			endpoint:     func() string { return status(http.StatusUnauthorized) },
			wantContains: []string{"HTTP 401", "ox login"},
			wantOmits:    []string{"offline", "No action needed"},
		},
		{
			name:         "HTTP 404 names the status and does not claim offline",
			endpoint:     func() string { return status(http.StatusNotFound) },
			wantContains: []string{"HTTP 404"},
			wantOmits:    []string{"offline", "No action needed"},
		},
		{
			name: "a refused connection is offline and says which error",
			endpoint: func() string {
				srv := httptest.NewServer(http.NotFoundHandler())
				url := srv.URL
				srv.Close() // nothing listens here any more
				return url
			},
			wantContains: []string{"offline", "connect"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			detail := cloudDoctorDetail(t, tt.endpoint())
			for _, want := range tt.wantContains {
				if !strings.Contains(detail, want) {
					t.Errorf("detail %q should contain %q", detail, want)
				}
			}
			for _, omit := range tt.wantOmits {
				if strings.Contains(detail, omit) {
					t.Errorf("detail %q must not contain %q", detail, omit)
				}
			}
		})
	}
}
