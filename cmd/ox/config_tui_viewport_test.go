package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMainView_ViewportClampingKeepsCursorVisible(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)
	require.Greater(t, len(m.displayOrder), 15, "need realistic number of settings")

	heights := []int{12, 20, 24, 35}
	testCursors := []struct {
		name         string
		cursor       int
		wantUpMore   bool
		wantDownMore bool
	}{
		{"top of list", 0, false, true},
		{"middle of list", len(m.displayOrder) / 2, true, true},
		{"bottom of list", len(m.displayOrder) - 1, true, false},
	}

	for _, h := range heights {
		for _, tc := range testCursors {
			t.Run(fmt.Sprintf("height=%d/%s", h, tc.name), func(t *testing.T) {
				m.height = h
				m.width = 80
				m.cursor = tc.cursor

				view := m.mainView(80)
				lines := strings.Split(view, "\n")

				// Clamped height must not exceed terminal height
				assert.LessOrEqual(t, len(lines), h, "mainView lines should not exceed m.height")

				// Selected row (cursor + active setting key) must be visible in the output
				selectedKey := m.items[m.displayOrder[tc.cursor]].setting.Key
				hasSelectedRow := false
				for _, line := range lines {
					if strings.Contains(line, "> ") && strings.Contains(line, selectedKey) {
						hasSelectedRow = true
						break
					}
				}
				assert.True(t, hasSelectedRow, "selected row '> %s' must be visible within viewport", selectedKey)

				// Help bar must remain visible even at compact heights
				assert.Contains(t, view, "q quit", "help bar must remain visible")

				// Check scroll indicators when list exceeds available rows
				allLines, _ := m.allSettingsLines(80 - 4)
				maxRows, _ := m.maxSettingsListRows(80-4, m.buildDetailPanel(80-4), 1)
				if maxRows > 0 && len(allLines) > maxRows {
					if tc.wantUpMore {
						assert.Contains(t, view, "↑ more", "expected scroll up indicator")
					}
					if tc.wantDownMore {
						assert.Contains(t, view, "↓ more", "expected scroll down indicator")
					}
				}
			})
		}
	}
}

func TestEditView_TelemetryRadioOptionsNearTop(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)

	// Locate telemetry setting
	telemetryCursor := -1
	for pos, itemIdx := range m.displayOrder {
		if m.items[itemIdx].setting.Key == "telemetry" {
			telemetryCursor = pos
			break
		}
	}
	require.GreaterOrEqual(t, telemetryCursor, 0, "telemetry setting must exist")

	m.cursor = telemetryCursor
	m.editing = true
	m.height = 24
	m.width = 80

	view := m.editView(80)
	lines := strings.Split(view, "\n")

	// Viewport height must not exceed 24 rows
	assert.LessOrEqual(t, len(lines), 24, "editView lines should fit within 24 rows")

	// Radio options must appear near top (within first 12 rows)
	radioLineIdx := -1
	for i, line := range lines {
		if strings.Contains(line, "●") || strings.Contains(line, "○") {
			radioLineIdx = i
			break
		}
	}
	require.GreaterOrEqual(t, radioLineIdx, 0, "radio button must be present in editView")
	assert.LessOrEqual(t, radioLineIdx, 12, "radio button must appear within the first 12 rows, found at row %d", radioLineIdx)

	// Extended LongDescription should be truncated with "..." to fit 24 rows
	assert.Contains(t, view, "...", "expected truncated LongDescription marker in editView")

	// Save and cancel hints must be visible
	assert.Contains(t, view, "enter save", "key hints must be visible in editView")
}

func TestEditView_MultiScopeSettingsRadioOptionsNearTop(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)

	tested := 0
	for pos, itemIdx := range m.displayOrder {
		setting := m.items[itemIdx].setting
		if len(setting.Levels) <= 1 || len(setting.ValidValues) == 0 {
			continue
		}
		tested++

		t.Run(setting.Key, func(t *testing.T) {
			m.cursor = pos
			m.editing = true
			m.editLevel = setting.Levels[0]
			m.editCursor = 0
			m.height = 24
			m.width = 80

			view := m.editView(80)
			lines := strings.Split(view, "\n")

			assert.LessOrEqual(t, len(lines), 24, "editView lines should fit within 24 rows")
			assert.Contains(t, view, "Scope:", "scope selector must be visible")

			radioLineIdx := -1
			for i, line := range lines {
				if strings.Contains(line, "●") || strings.Contains(line, "○") {
					radioLineIdx = i
					break
				}
			}
			require.GreaterOrEqual(t, radioLineIdx, 0, "radio button must be present in editView")
			assert.LessOrEqual(t, radioLineIdx, 12, "radio button must appear within the first 12 rows, found at row %d", radioLineIdx)
			assert.Contains(t, view, "tab scope", "scope switch hint must be visible")
			assert.Contains(t, view, "enter save", "save hint must be visible")
		})
	}
	require.Greater(t, tested, 0, "expected at least one multi-scope setting with radio options")
}

func TestMainView_CompactFooterWithLongSaveErrorAndLongValue(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{
			name:  "long single-line value",
			value: strings.Repeat("Co-Authored-By: SageOx ", 4),
		},
		{
			name:  "multiline value",
			value: "Co-Authored-By: SageOx\nLine 2\r\nLine 3\nLine 4\nLine 5\nLine 6",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupIsolatedUserConfig(t)
			m, err := newConfigModel(dir)
			require.NoError(t, err)

			// Select attribution.pr (or fall back to last item)
			targetCursor := len(m.displayOrder) - 1
			for pos, itemIdx := range m.displayOrder {
				if m.items[itemIdx].setting.Key == "attribution.pr" {
					targetCursor = pos
					break
				}
			}
			selectedItem := &m.items[m.displayOrder[targetCursor]]
			selectedItem.value.Value = tc.value

			m.cursor = targetCursor
			m.width = 80
			m.height = 12
			m.saveErr = "failed to write config file: permission denied while updating repository configuration on disk"

			view := m.mainView(80)
			lines := strings.Split(view, "\n")

			assert.LessOrEqual(t, len(lines), 12, "mainView lines should not exceed 12 rows")
			assert.Contains(t, view, "q quit", "navigation hints must remain visible with a long wrapped save error")

			hasSelectedRow := false
			for _, line := range lines {
				if strings.Contains(line, "> ") && strings.Contains(line, selectedItem.setting.Key) {
					hasSelectedRow = true
					break
				}
			}
			assert.True(t, hasSelectedRow, "selected row '> %s' must remain visible", selectedItem.setting.Key)
		})
	}
}

// The main view must fit whatever terminal it is given, at every height and
// with the cursor on every setting. Failure prevented: a height nobody tried
// (a split pane, a tiny tmux window) where the list slices out of range, or
// where the frame grows past the terminal and scrolls the cursor away.
func TestMainView_FitsEveryHeightAndCursor(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)

	// below this the frame, one list row and the help bar cannot all fit
	const usableHeight = 7

	for h := 1; h <= 40; h++ {
		for cursor := range m.displayOrder {
			// Every row at the cramped heights and a few roomy ones; the list's ends
			// and middle at the rest. The full grid took 8s under the race detector.
			last := len(m.displayOrder) - 1
			if h > 12 && h%10 != 0 && cursor != 0 && cursor != last/2 && cursor != last {
				continue
			}
			m.width, m.height, m.cursor = 80, h, cursor
			key := m.items[m.displayOrder[cursor]].setting.Key

			view := m.mainView(80)
			lines := strings.Split(view, "\n")

			require.LessOrEqual(t, len(lines), h, "height=%d cursor=%s: the view must not outgrow the terminal", h, key)
			require.True(t, strings.HasPrefix(lines[len(lines)-1], "╰"), "height=%d cursor=%s: the bottom border must be the last line", h, key)
			if h < usableHeight {
				continue
			}
			require.Contains(t, view, "q quit", "height=%d cursor=%s: the help bar must stay visible", h, key)
			selected := false
			for _, line := range lines {
				if strings.Contains(line, "> ") && strings.Contains(line, key) {
					selected = true
					break
				}
			}
			require.True(t, selected, "height=%d cursor=%s: the selected row must stay visible", h, key)
		}
	}
}

// Before the first window-size message the height is unknown (0). Nothing may
// be windowed or truncated then, or a slow terminal would open on a clipped
// screen. Failure prevented: an unknown size treated as a zero-row terminal.
func TestConfigViews_UnknownHeightShowsEverything(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)
	m.width, m.height = 80, 0

	maxRows, showDetail := m.maxSettingsListRows(76, m.buildDetailPanel(76), 1)
	assert.Zero(t, maxRows, "no row limit without a known height")
	assert.True(t, showDetail, "the detail panel shows without a known height")

	list := m.buildSettingsList(76)
	assert.NotContains(t, list, "more", "the full list has no scroll indicator")
	for _, idx := range m.displayOrder {
		assert.Contains(t, list, m.items[idx].setting.Key)
	}

	// the edit view keeps the whole long description too
	for pos, idx := range m.displayOrder {
		if m.items[idx].setting.Key == "telemetry" {
			m.cursor = pos
		}
	}
	m.editing = true
	item := m.items[m.displayOrder[m.cursor]]
	require.NotEmpty(t, item.setting.LongDescription)
	wrapped := strings.Split(m.wrapText(item.setting.LongDescription, 74), "\n")
	lastLine := strings.TrimSpace(wrapped[len(wrapped)-1])
	require.NotEmpty(t, lastLine)
	assert.Contains(t, m.editView(80), lastLine, "the last line of the long description is shown")
}

// With a known height the list is windowed to the rows the terminal has left,
// and a help bar measured as empty still counts as one row.
func TestBuildSettingsList_WindowsToTheKnownHeight(t *testing.T) {
	dir := setupIsolatedUserConfig(t)
	m, err := newConfigModel(dir)
	require.NoError(t, err)
	m.width, m.height, m.cursor = 80, 24, 0

	all, _ := m.allSettingsLines(76)
	list := strings.Split(m.buildSettingsList(76), "\n")
	assert.Less(t, len(list), len(all), "a 24-row terminal cannot show every setting")
	assert.Contains(t, list[len(list)-1], "↓ more")

	detail := m.buildDetailPanel(76)
	withOne, _ := m.maxSettingsListRows(76, detail, 1)
	withNone, _ := m.maxSettingsListRows(76, detail, 0)
	assert.Equal(t, withOne, withNone, "a zero-height help bar is budgeted as one row")
}
