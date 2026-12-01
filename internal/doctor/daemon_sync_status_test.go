package doctor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/sageox/ox/internal/daemon"
)

// TestSyncStatusResult_AgreesWithSyncCounters pins that doctor never says
// "last sync: never" for a daemon whose counters show syncs.
//
// Failure prevented: on an online, logged-in Mac `ox doctor` reported Ledger
// "last sync: never" while `ox status` showed "Total syncs 100 (100 last
// hour)". A trial user's AI coworkers trusted doctor and built fixes for a
// sync outage that did not exist.
func TestSyncStatusResult_AgreesWithSyncCounters(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name        string
		status      *daemon.StatusData
		wantStatus  Status
		wantMessage string // substring
		wantNever   bool   // true: message must be exactly "never"
	}{
		{
			name: "counters show syncs, scheduler time zero, workspace synced: report the workspace time",
			status: &daemon.StatusData{
				Uptime: 2 * time.Hour, TotalSyncs: 100, SyncsLastHour: 100,
				Workspaces: map[string][]daemon.WorkspaceSyncStatus{
					"team-context": {{LastSync: now.Add(-5 * time.Minute)}},
				},
			},
			wantStatus:  StatusPass,
			wantMessage: "5m ago",
		},
		{
			name: "counters show syncs but no timestamp anywhere: unknown, never never",
			status: &daemon.StatusData{
				Uptime: 2 * time.Hour, TotalSyncs: 100, SyncsLastHour: 100,
			},
			wantStatus:  StatusWarn,
			wantMessage: "unknown",
		},
		{
			name: "restart: a time loaded from disk is not a sync, so doctor agrees with status 'not syncing'",
			status: &daemon.StatusData{
				Uptime: 2 * time.Hour,
				Workspaces: map[string][]daemon.WorkspaceSyncStatus{
					"ledger": {{LastSync: now.Add(-time.Second)}}, // stamped at startup
				},
			},
			wantStatus: StatusWarn,
			wantNever:  true,
		},
		{
			name:       "no syncs after the grace period: never",
			status:     &daemon.StatusData{Uptime: 2 * time.Hour},
			wantStatus: StatusWarn,
			wantNever:  true,
		},
		{
			name:        "no syncs inside the grace period: pending",
			status:      &daemon.StatusData{Uptime: time.Minute},
			wantStatus:  StatusSkip,
			wantMessage: "initial sync pending",
		},
		{
			name:        "last sync over an hour ago: warn with the age",
			status:      &daemon.StatusData{Uptime: 5 * time.Hour, LastSync: now.Add(-2 * time.Hour)},
			wantStatus:  StatusWarn,
			wantMessage: "2h ago",
		},
		{
			name:        "recent sync: pass",
			status:      &daemon.StatusData{Uptime: 5 * time.Hour, LastSync: now.Add(-time.Minute)},
			wantStatus:  StatusPass,
			wantMessage: "1m ago",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := syncStatusResult(tt.status)

			assert.Equal(t, tt.wantStatus, got.Status)
			if tt.wantNever {
				assert.Equal(t, "never", got.Message)
				return
			}
			assert.Contains(t, got.Message, tt.wantMessage)
			assert.NotEqual(t, "never", got.Message, "counted syncs can never read as 'never'")
		})
	}
}
