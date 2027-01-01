package daemon

import (
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slogDiscard returns a logger that drops everything below a level no record
// uses, so tests stay quiet. Shared across daemon tests.
func slogDiscard() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

// --- ChangeAccumulator collapse/settle tests ---

func TestAccumulator_CollapseWrites(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/config.go", ChangeModified, false)
	acc.AddChange("src/config.go", ChangeModified, false)
	acc.AddChange("src/config.go", ChangeModified, false)

	var changes []FileChange
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 1
	}, 10*time.Second, 10*time.Millisecond)
	require.Len(t, changes, 1)
	assert.Equal(t, "src/config.go", changes[0].Path)
	assert.Equal(t, ChangeModified, changes[0].ChangeType)
}

func TestAccumulator_CreateThenDelete(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("tmp/scratch.txt", ChangeCreated, false)
	acc.AddChange("tmp/scratch.txt", ChangeDeleted, false)

	// wait until pending events are fully settled, then verify suppression
	require.Eventually(t, func() bool {
		return acc.PendingCount() == 0
	}, 10*time.Second, 10*time.Millisecond)
	changes := acc.DrainSettled()
	assert.Nil(t, changes, "create+delete of same file should be suppressed")
}

func TestAccumulator_DeleteThenCreate(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/config.go", ChangeDeleted, false)
	acc.AddChange("src/config.go", ChangeCreated, false)

	var changes []FileChange
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 1
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, ChangeModified, changes[0].ChangeType, "delete+create = atomic save = modified")
}

func TestAccumulator_CreateThenModify(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/new.go", ChangeCreated, false)
	acc.AddChange("src/new.go", ChangeModified, false)

	var changes []FileChange
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 1
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, ChangeCreated, changes[0].ChangeType, "create+write should stay as created")
}

func TestAccumulator_SettleTimer(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(100 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/foo.go", ChangeModified, false)

	// before settle period
	changes := acc.DrainSettled()
	assert.Nil(t, changes, "changes should not be available before settle period")

	// wait for settle
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 1
	}, 10*time.Second, 10*time.Millisecond)
}

func TestAccumulator_DrainClears(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/foo.go", ChangeModified, false)

	var changes []FileChange
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 1
	}, 10*time.Second, 10*time.Millisecond)

	// second drain should return nil
	changes = acc.DrainSettled()
	assert.Nil(t, changes)
}

func TestAccumulator_MultipleFiles(t *testing.T) {
	t.Parallel()
	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	acc.AddChange("src/a.go", ChangeCreated, false)
	acc.AddChange("src/b.go", ChangeModified, false)
	acc.AddChange("src/c.go", ChangeDeleted, false)

	var changes []FileChange
	require.Eventually(t, func() bool {
		changes = acc.DrainSettled()
		return len(changes) == 3
	}, 10*time.Second, 10*time.Millisecond)

	byPath := make(map[string]ChangeType)
	for _, c := range changes {
		byPath[c.Path] = c.ChangeType
	}
	assert.Equal(t, ChangeCreated, byPath["src/a.go"])
	assert.Equal(t, ChangeModified, byPath["src/b.go"])
	assert.Equal(t, ChangeDeleted, byPath["src/c.go"])
}

// Virtual time prevents scheduler delays from settling the first event before
// the second is added, and checks the exact reset boundary.
func TestAccumulator_SettleResetsOnNewEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		acc := NewChangeAccumulator(100 * time.Millisecond)
		defer acc.Stop()
		acc.AddChange("src/foo.go", ChangeModified, false)
		time.Sleep(60 * time.Millisecond)
		acc.AddChange("src/bar.go", ChangeModified, false)
		require.Nil(t, acc.DrainSettled())
		time.Sleep(99 * time.Millisecond)
		synctest.Wait()
		require.Nil(t, acc.DrainSettled(), "a new event must restart the full settle period")
		time.Sleep(time.Millisecond)
		synctest.Wait()
		changes := acc.DrainSettled()
		require.Len(t, changes, 2)
		paths := []string{changes[0].Path, changes[1].Path}
		require.ElementsMatch(t, []string{"src/foo.go", "src/bar.go"}, paths)
	})
}

// --- OnSettled callback tests ---

// TestChangeAccumulator_OnSettledCallback verifies that the onSettled callback
// fires after changes settle.
// Failure prevented: ChangeAccumulator settles but codedb never learns about it.
func TestChangeAccumulator_OnSettledCallback(t *testing.T) {
	t.Parallel()

	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	called := make(chan struct{}, 1)
	acc.SetOnSettled(func() {
		select {
		case called <- struct{}{}:
		default:
		}
	})

	acc.AddChange("src/main.go", ChangeModified, false)

	select {
	case <-called:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("onSettled callback not called after settle")
	}
}

// TestChangeAccumulator_OnSettledNotCalledAfterStop verifies that the callback
// doesn't fire after the accumulator is stopped.
// Failure prevented: stale callback fires during daemon shutdown.
func TestChangeAccumulator_OnSettledNotCalledAfterStop(t *testing.T) {
	t.Parallel()

	for _, lateSettle := range []bool{false, true} {
		name := "timer canceled"
		if lateSettle {
			name = "late settle after stop"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				acc := NewChangeAccumulator(100 * time.Millisecond)
				defer acc.Stop()

				var count int64
				acc.SetOnSettled(func() {
					atomic.AddInt64(&count, 1)
				})
				acc.AddChange("src/main.go", ChangeModified, false)
				acc.Stop()

				if lateSettle {
					// Model a timer callback already dispatched before Stop:
					// Timer.Stop cannot prevent it from entering settle later.
					acc.settle()
				}
				// Virtual time cannot overrun the stop ordering on a busy runner.
				time.Sleep(200 * time.Millisecond)
				synctest.Wait()

				assert.Equal(t, int64(0), atomic.LoadInt64(&count), "callback should not fire after Stop()")
				assert.Empty(t, acc.DrainSettled(), "stopped changes should not be published")
			})
		})
	}
}

// TestChangeAccumulator_OnSettledNotCalledWhenEmpty verifies that the callback
// doesn't fire when there are no pending changes (settle with empty pending).
// Failure prevented: spurious dirty overlay rebuilds when no files changed.
func TestChangeAccumulator_OnSettledNotCalledWhenEmpty(t *testing.T) {
	t.Parallel()

	acc := NewChangeAccumulator(50 * time.Millisecond)
	defer acc.Stop()

	var count int64
	acc.SetOnSettled(func() {
		atomic.AddInt64(&count, 1)
	})

	// add and drain before settle
	acc.AddChange("src/main.go", ChangeModified, false)

	// wait for first settle to fire callback
	require.Eventually(t, func() bool {
		return atomic.LoadInt64(&count) == 1
	}, 10*time.Second, 10*time.Millisecond)

	// no new events — next settle timer shouldn't fire the callback
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int64(1), atomic.LoadInt64(&count), "callback should not fire with no pending changes")
}
