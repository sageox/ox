package adapterruntime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// collectWriter captures PushEvent output by writing to a temp file we can read back.
// We test the FileWatcher by providing a mock ReadFunc and verifying pushed events.

func TestFileWatcher_WatchAndPush(t *testing.T) {
	// create a temp session file
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// track calls to ReadFunc
	readCalled := make(chan struct{}, 10)
	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		entries := []adapterprotocol.RawEntry{
			{Role: adapterprotocol.RoleUser, Content: "hello"},
		}
		readCalled <- struct{}{}
		return entries, offset + 1, nil
	}

	// create writer to capture output
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writer := &Writer{w: w}

	fw, err := NewFileWatcher(writer, readFn)
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	// speed up debounce for test
	fw.debounce = 10 * time.Millisecond

	if err := fw.Watch("agent-1", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	// trigger a file write
	f, err := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line2\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	// wait for ReadFunc to be called
	select {
	case <-readCalled:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReadFunc call")
	}

	// give the event time to be written after ReadFunc returns
	time.Sleep(50 * time.Millisecond)

	// close the watcher first (stops writes), then close write end to read
	fw.Close()
	w.Close()

	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	if n == 0 {
		t.Fatal("no event written to output")
	}

	var evt adapterprotocol.Event
	if err := json.Unmarshal(buf[:n], &evt); err != nil {
		t.Fatalf("failed to parse event: %v (raw: %s)", err, buf[:n])
	}
	if evt.Event != "entries" {
		t.Errorf("event type = %q, want %q", evt.Event, "entries")
	}
	if evt.AgentID != "agent-1" {
		t.Errorf("agent ID = %q, want %q", evt.AgentID, "agent-1")
	}
}

func TestFileWatcher_Unwatch(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readCalled := make(chan struct{}, 10)
	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		readCalled <- struct{}{}
		return []adapterprotocol.RawEntry{{Role: adapterprotocol.RoleUser, Content: "hi"}}, offset + 1, nil
	}

	_, w, _ := os.Pipe()
	writer := &Writer{w: w}
	defer w.Close()

	fw, err := NewFileWatcher(writer, readFn)
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	fw.debounce = 10 * time.Millisecond

	if err := fw.Watch("agent-1", sessionFile, 0); err != nil {
		t.Fatal(err)
	}
	fw.Unwatch("agent-1")

	// write to file after unwatch — should NOT trigger read
	f, _ := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("after unwatch\n")
	f.Close()

	select {
	case <-readCalled:
		t.Error("ReadFunc called after Unwatch")
	case <-time.After(200 * time.Millisecond):
		// expected — no call
	}
}

func TestFileWatcher_NoEntriesNoPush(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readCalled := make(chan struct{}, 10)
	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		readCalled <- struct{}{}
		return nil, offset, nil // no new entries
	}

	r, w, _ := os.Pipe()
	writer := &Writer{w: w}

	fw, err := NewFileWatcher(writer, readFn)
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	fw.debounce = 10 * time.Millisecond

	if err := fw.Watch("agent-1", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	f, _ := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("more data\n")
	f.Close()

	// wait for read to happen
	select {
	case <-readCalled:
		// good, read was triggered
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReadFunc call")
	}

	// close write end and verify nothing was pushed
	w.Close()
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	if n > 0 {
		t.Errorf("unexpected event written when no entries returned: %s", buf[:n])
	}
}

func TestFileWatcher_MultipleAgentsSameFile(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "shared.jsonl")
	if err := os.WriteFile(sessionFile, []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	agentsSeen := make(chan string, 10)
	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		return []adapterprotocol.RawEntry{{Role: adapterprotocol.RoleUser, Content: "msg"}}, offset + 1, nil
	}

	_, w, _ := os.Pipe()
	writer := &Writer{w: w}
	defer w.Close()

	fw, err := NewFileWatcher(writer, readFn)
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	fw.debounce = 10 * time.Millisecond

	// watch same file for two agents
	if err := fw.Watch("agent-a", sessionFile, 0); err != nil {
		t.Fatal(err)
	}
	if err := fw.Watch("agent-b", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	// unwatch one — file should still be watched for the other
	fw.Unwatch("agent-a")

	fw.mu.Lock()
	_, aExists := fw.sessions["agent-a"]
	_, bExists := fw.sessions["agent-b"]
	fw.mu.Unlock()

	if aExists {
		t.Error("agent-a should be removed after Unwatch")
	}
	if !bExists {
		t.Error("agent-b should still exist after unwatching agent-a")
	}

	_ = agentsSeen // used for setup clarity
}

func TestFileWatcher_Close(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		return nil, offset, nil
	}

	_, w, _ := os.Pipe()
	writer := &Writer{w: w}
	defer w.Close()

	fw, err := NewFileWatcher(writer, readFn)
	if err != nil {
		t.Fatal(err)
	}

	if err := fw.Watch("agent-1", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	fw.Close()

	fw.mu.Lock()
	count := len(fw.sessions)
	fw.mu.Unlock()

	if count != 0 {
		t.Errorf("sessions not cleared after Close: got %d", count)
	}
}

func TestFileWatcher_DrainsMultiplePagesWhenPagedByteOffsetsEnabled(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	// Initial empty file, then one write of 20 bytes split across two 10-byte pages.
	if err := os.WriteFile(sessionFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		switch offset {
		case 0:
			return []adapterprotocol.RawEntry{{Role: "user", Content: "page-1"}}, 10, nil
		case 10:
			return []adapterprotocol.RawEntry{{Role: "assistant", Content: "page-2"}}, 20, nil
		default:
			return nil, offset, nil
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	fw, err := NewFileWatcher(&Writer{w: w}, readFn)
	if err != nil {
		t.Fatal(err)
	}
	fw.SetPagedByteOffsets(true)
	fw.debounce = 20 * time.Millisecond
	defer fw.Close()

	if err := fw.Watch("agent-paged", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	// Single write producing two pages must emit both bounded events without a second write.
	if err := os.WriteFile(sessionFile, []byte("0123456789abcdefghij"), 0o644); err != nil {
		t.Fatal(err)
	}

	events := make(chan adapterprotocol.Event, 4)
	go func() {
		dec := json.NewDecoder(r)
		for range 2 {
			var ev adapterprotocol.Event
			if err := dec.Decode(&ev); err != nil {
				return
			}
			events <- ev
		}
	}()

	var got []adapterprotocol.EntriesEventData
	for range 2 {
		select {
		case ev := <-events:
			var d adapterprotocol.EntriesEventData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatalf("unmarshal event data: %v", err)
			}
			got = append(got, d)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for paged events; got %d of 2", len(got))
		}
	}

	if got[0].NewOffset != 10 || got[0].Seq != 1 || got[0].Entries[0].Content != "page-1" {
		t.Errorf("page 1 mismatch: %+v", got[0])
	}
	if got[1].NewOffset != 20 || got[1].Seq != 2 || got[1].Entries[0].Content != "page-2" {
		t.Errorf("page 2 mismatch: %+v", got[1])
	}
}

func TestFileWatcher_SerializesOverlappingDrainsAndCapturesConcurrentWrite(t *testing.T) {
	dir := t.TempDir()
	sessionFile := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(sessionFile, []byte("0123456789abcdefghij"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	inRead := 0
	maxConcurrent := 0
	var seenOffsets []int64
	page1Entered := make(chan struct{})
	releasePage1 := make(chan struct{})

	readFn := func(file string, offset int64) ([]adapterprotocol.RawEntry, int64, error) {
		mu.Lock()
		inRead++
		if inRead > maxConcurrent {
			maxConcurrent = inRead
		}
		seenOffsets = append(seenOffsets, offset)
		mu.Unlock()
		defer func() {
			mu.Lock()
			inRead--
			mu.Unlock()
		}()

		switch offset {
		case 0:
			close(page1Entered)
			<-releasePage1
			return []adapterprotocol.RawEntry{{Role: "user", Content: "page-1"}}, 10, nil
		case 10:
			return []adapterprotocol.RawEntry{{Role: "assistant", Content: "page-2"}}, 20, nil
		case 20:
			info, _ := os.Stat(file)
			if info != nil && info.Size() >= 30 {
				return []adapterprotocol.RawEntry{{Role: "user", Content: "page-3"}}, 30, nil
			}
			return nil, 20, nil
		default:
			return nil, offset, nil
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	fw, err := NewFileWatcher(&Writer{w: w}, readFn)
	if err != nil {
		t.Fatal(err)
	}
	fw.SetPagedByteOffsets(true)
	fw.debounce = 5 * time.Millisecond
	defer fw.Close()

	if err := fw.Watch("agent-serial", sessionFile, 0); err != nil {
		t.Fatal(err)
	}

	// Start drain in background, wait until page 1 is in progress, then append
	// page 3 and trigger another scheduleRead while drain is active.
	go fw.readAndPush("agent-serial")
	<-page1Entered

	if err := os.WriteFile(sessionFile, []byte("0123456789abcdefghij0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	fw.scheduleRead(sessionFile)
	close(releasePage1)

	events := make(chan adapterprotocol.EntriesEventData, 6)
	go func() {
		dec := json.NewDecoder(r)
		for {
			var ev adapterprotocol.Event
			if err := dec.Decode(&ev); err != nil {
				return
			}
			var d adapterprotocol.EntriesEventData
			if err := json.Unmarshal(ev.Data, &d); err == nil {
				events <- d
			}
		}
	}()

	var got []adapterprotocol.EntriesEventData
	for range 3 {
		select {
		case d := <-events:
			got = append(got, d)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 3 serialized pages; got %d", len(got))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if maxConcurrent != 1 {
		t.Errorf("concurrent readFn calls = %d, want 1 (drains must be serialized)", maxConcurrent)
	}
	if len(seenOffsets) < 3 || seenOffsets[0] != 0 || seenOffsets[1] != 10 || seenOffsets[2] != 20 {
		t.Errorf("seenOffsets = %v, want prefix [0 10 20] with no duplicate page reads", seenOffsets)
	}
	for _, off := range seenOffsets[3:] {
		if off < 30 {
			t.Errorf("unexpected duplicate read at offset %d in %v", off, seenOffsets)
		}
	}
	if got[0].NewOffset != 10 || got[1].NewOffset != 20 || got[2].NewOffset != 30 {
		t.Errorf("event offsets = [%d %d %d], want [10 20 30]", got[0].NewOffset, got[1].NewOffset, got[2].NewOffset)
	}
}
