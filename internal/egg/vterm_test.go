package egg

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	pb "github.com/ehrlich-b/wingthing/internal/egg/pb"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func closeTerminalForTest(t *testing.T, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close terminal: %v", err)
	}
}

func writeTerminalForTest(t *testing.T, writer io.Writer, data []byte) {
	t.Helper()
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
}

func TestVTermBasicOutput(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	writeTerminalForTest(t, v, []byte("hello world"))
	snap := v.Snapshot()
	if !strings.Contains(string(snap), "hello world") {
		t.Errorf("snapshot missing basic output, got:\n%s", snap)
	}
}

func TestVTermScrollbackCapture(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	// Write 50 lines to a 10-row terminal — each \r\n at the bottom scrolls.
	// First scroll happens at line 9's \r\n, last at line 49's \r\n = 41 scrolls.
	for i := range 50 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}

	if got := v.ScrollbackLen(); got != 41 {
		t.Errorf("scrollback len = %d, want 41", got)
	}
}

func TestVTermScrollbackRingWrap(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	// Write enough lines to exceed the 50k ring cap.
	// 60000 lines on 10-row terminal = 59991 scroll events.
	// Ring cap 50000 keeps last 50000.
	total := maxScrollbackLines + 10000
	for i := range total {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %06d\r\n", i)))
	}

	if got := v.ScrollbackLen(); got != maxScrollbackLines {
		t.Errorf("scrollback len = %d, want %d (ring cap)", got, maxScrollbackLines)
	}

	// Oldest surviving line: total scrolls = total - 10 + 1 = 59991
	// Ring keeps last 50000, so oldest surviving scroll index = 59991-50000 = 9991
	// That scroll corresponds to line 9991 (scroll N evicts line N)
	snap := string(v.Snapshot())
	if strings.Contains(snap, "line 009990") {
		t.Error("snapshot should not contain line 009990 (dropped by ring)")
	}
	if !strings.Contains(snap, "line 009991") {
		t.Error("snapshot should contain line 009991 (oldest surviving)")
	}
}

func TestVTermANSIColors(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	// Write colored text that scrolls off
	for i := range 15 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("\x1b[31mred line %d\x1b[m\r\n", i)))
	}

	snap := string(v.Snapshot())
	// Scrollback lines should contain SGR sequences
	if !strings.Contains(snap, "\x1b[31m") {
		t.Error("snapshot missing color SGR in scrollback")
	}
}

func TestVTermCursorPosition(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	// Move cursor to row 5, col 10 (1-based in ANSI: \x1b[5;10H)
	writeTerminalForTest(t, v, []byte("\x1b[5;10H"))
	snap := string(v.Snapshot())

	// Snapshot should restore cursor at same position
	if !strings.Contains(snap, "\x1b[5;10H") {
		t.Errorf("snapshot missing cursor restore at row 5 col 10, got:\n%s", snap)
	}
}

func TestVTermScreenClear(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	// Write lines that scroll into scrollback
	for i := range 20 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}
	sbBefore := v.ScrollbackLen()

	// ESC[2J clears the grid but NOT scrollback
	writeTerminalForTest(t, v, []byte("\x1b[2J"))

	if got := v.ScrollbackLen(); got != sbBefore {
		t.Errorf("ESC[2J changed scrollback len from %d to %d", sbBefore, got)
	}
}

func TestVTermScrollbackClear(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	for i := range 20 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}
	if v.ScrollbackLen() == 0 {
		t.Fatal("scrollback should have lines before clear")
	}

	// ESC[3J clears scrollback
	writeTerminalForTest(t, v, []byte("\x1b[3J"))

	if got := v.ScrollbackLen(); got != 0 {
		t.Errorf("scrollback len after ESC[3J = %d, want 0", got)
	}
}

func TestVTermFullReset(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	for i := range 20 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}
	if v.ScrollbackLen() == 0 {
		t.Fatal("scrollback should have lines before reset")
	}

	// ESC c (RIS) clears everything including scrollback
	writeTerminalForTest(t, v, []byte("\x1bc"))

	if got := v.ScrollbackLen(); got != 0 {
		t.Errorf("scrollback len after ESC c = %d, want 0", got)
	}
}

func TestVTermAltScreen(t *testing.T) {
	v := NewVTerm(80, 10)
	defer closeTerminalForTest(t, v)

	// Write lines that scroll into scrollback
	for i := range 15 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}
	sbBefore := v.ScrollbackLen()

	// Enter alt screen
	writeTerminalForTest(t, v, []byte("\x1b[?1049h"))

	// Write more lines that scroll — should NOT be captured
	for i := range 20 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("alt %d\r\n", i)))
	}

	if got := v.ScrollbackLen(); got != sbBefore {
		t.Errorf("alt screen scrollback = %d, want %d (unchanged)", got, sbBefore)
	}

	// Exit alt screen
	writeTerminalForTest(t, v, []byte("\x1b[?1049l"))

	// Scrollback should still be from before alt screen
	if got := v.ScrollbackLen(); got != sbBefore {
		t.Errorf("after alt screen exit scrollback = %d, want %d", got, sbBefore)
	}
}

func TestVTermResize(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	writeTerminalForTest(t, v, []byte("before resize\r\n"))
	v.Resize(120, 40)
	writeTerminalForTest(t, v, []byte("after resize"))

	snap := string(v.Snapshot())
	if !strings.Contains(snap, "before resize") {
		t.Error("snapshot missing content from before resize")
	}
	if !strings.Contains(snap, "after resize") {
		t.Error("snapshot missing content from after resize")
	}
}

func TestVTermCursorVisibility(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	// Hide cursor
	writeTerminalForTest(t, v, []byte("\x1b[?25l"))
	snap := string(v.Snapshot())
	if !strings.Contains(snap, "\x1b[?25l") {
		t.Error("snapshot should contain cursor hide when cursor is hidden")
	}

	// Show cursor
	writeTerminalForTest(t, v, []byte("\x1b[?25h"))
	snap = string(v.Snapshot())
	if !strings.Contains(snap, "\x1b[?25h") {
		t.Error("snapshot should contain cursor show when cursor is visible")
	}
}

func TestVTermRoundTrip(t *testing.T) {
	v1 := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v1)

	// Write content that creates scrollback + active grid
	for i := range 40 {
		writeTerminalForTest(t, v1, []byte(fmt.Sprintf("line %02d: some content here\r\n", i)))
	}
	writeTerminalForTest(t, v1, []byte("\x1b[5;10Hcursor here"))

	snap := v1.Snapshot()

	// Feed snapshot to a fresh VTerm — grid should match
	v2 := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v2)
	writeTerminalForTest(t, v2, snap)

	// Compare grid renders
	v1.mu.Lock()
	render1 := v1.emu.Render()
	v1.mu.Unlock()

	v2.mu.Lock()
	render2 := v2.emu.Render()
	v2.mu.Unlock()

	if render1 != render2 {
		t.Errorf("grid mismatch after round-trip\n--- v1 ---\n%s\n--- v2 ---\n%s", render1, render2)
	}
}

func TestVTermMultiLineScroll(t *testing.T) {
	v := NewVTerm(80, 5)
	defer closeTerminalForTest(t, v)

	// Single large write that scrolls many lines at once
	var buf strings.Builder
	for i := range 20 {
		fmt.Fprintf(&buf, "bulk line %d\r\n", i)
	}
	writeTerminalForTest(t, v, []byte(buf.String()))

	// Should have 15 lines in scrollback (20 written - 5 visible rows)
	// The exact count depends on how many lines the VTE considers scrolled off
	if got := v.ScrollbackLen(); got == 0 {
		t.Error("expected scrollback lines after bulk write")
	}
}

func TestVTermEmptySnapshot(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	// Snapshot of fresh terminal should not panic and should contain grid
	snap := v.Snapshot()
	if len(snap) == 0 {
		t.Error("empty VTerm snapshot should not be zero-length")
	}
	// Should have home cursor, grid, cursor restore, cursor visibility
	s := string(snap)
	if !strings.Contains(s, "\x1b[H") {
		t.Error("snapshot missing home cursor")
	}
	if !strings.Contains(s, "\x1b[?25h") {
		t.Error("snapshot missing cursor visibility restore")
	}
}

func TestVTermSnapshotFormat(t *testing.T) {
	v := NewVTerm(80, 5)
	defer closeTerminalForTest(t, v)

	// Write enough to get scrollback
	for i := range 10 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
	}

	snap := string(v.Snapshot())

	// Should contain: scrollback lines, padding, style reset, home, grid, cursor
	if !strings.Contains(snap, "\x1b[m\x1b[H") {
		t.Error("snapshot missing style reset + home cursor sequence")
	}
}

func TestVTermConcurrentWriteResize(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	done := make(chan struct{})

	// Concurrent writes
	go func() {
		for i := range 1000 {
			writeTerminalForTest(t, v, []byte(fmt.Sprintf("line %d\r\n", i)))
		}
		close(done)
	}()

	// Concurrent resizes
	for range 100 {
		v.Resize(80+1, 24+1)
		v.Resize(80, 24)
	}

	<-done

	// Should not panic or deadlock — just verify we can take a snapshot
	snap := v.Snapshot()
	if len(snap) == 0 {
		t.Error("snapshot should not be empty after concurrent writes")
	}
}

func TestReplayBackpressureCountsRetriedWriteOnce(t *testing.T) {
	replay := newReplayBuffer("")
	reader := replay.Register(0)
	defer replay.Unregister(reader)
	replay.Write(make([]byte, maxReplaySize))

	done := make(chan struct{})
	go func() {
		replay.Write([]byte("x"))
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for replay.Stats().Written != int64(maxReplaySize+1) {
		if time.Now().After(deadline) {
			t.Fatal("overflowing write did not enter backpressure")
		}
		time.Sleep(time.Millisecond)
	}
	if data, _ := replay.ReadAfter(reader); len(data) != maxReplaySize {
		t.Fatalf("reader received %d bytes before retry, want %d", len(data), maxReplaySize)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("backpressured write did not resume")
	}
	if got := replay.Stats().Written; got != int64(maxReplaySize+1) {
		t.Fatalf("total written after retry = %d, want %d", got, maxReplaySize+1)
	}
}

// TestVTermSnapshotGridMatchesEmulator verifies the snapshot grid section
// matches what the underlying emulator renders.
func TestVTermSnapshotGridMatchesEmulator(t *testing.T) {
	v := NewVTerm(40, 10)
	defer closeTerminalForTest(t, v)

	// Write content that stays on grid (no scrollback)
	writeTerminalForTest(t, v, []byte("row 1 content\r\n"))
	writeTerminalForTest(t, v, []byte("row 2 content\r\n"))
	writeTerminalForTest(t, v, []byte("\x1b[31mcolored row 3\x1b[m"))

	v.mu.Lock()
	gridRender := v.emu.Render()
	v.mu.Unlock()

	snap := string(v.Snapshot())

	// Grid should appear in the snapshot after the home cursor
	if !strings.Contains(snap, gridRender) {
		t.Errorf("snapshot doesn't contain exact grid render\n--- grid ---\n%q\n--- snap ---\n%q", gridRender, snap)
	}
}

// TestVTermWithRealVT feeds a snapshot to the upstream VT library's emulator
// and verifies it produces a correct grid. This simulates what xterm.js would do.
func TestVTermWithRealVT(t *testing.T) {
	v := NewVTerm(80, 24)
	defer closeTerminalForTest(t, v)

	// Create a session with scrollback
	for i := range 30 {
		writeTerminalForTest(t, v, []byte(fmt.Sprintf("history line %d\r\n", i)))
	}
	writeTerminalForTest(t, v, []byte("current prompt $ "))

	snap := v.Snapshot()

	// Feed to a plain vt.Emulator (simulating xterm.js)
	emu := vt.NewEmulator(80, 24)
	defer closeTerminalForTest(t, emu)
	writeTerminalForTest(t, emu, snap)

	grid := emu.Render()
	if !strings.Contains(grid, "current prompt $") {
		t.Errorf("xterm simulation grid missing prompt content:\n%s", grid)
	}
}

// TestVTermAuditReplay replays a real audit.pty.gz recording through VTerm,
// takes a snapshot, feeds it to a fresh VT emulator, and verifies the grid matches.
func TestVTermAuditReplay(t *testing.T) {
	auditPath := os.ExpandEnv("$HOME/.wingthing/eggs/913ca06c/audit.pty.gz")
	if _, err := os.Stat(auditPath); err != nil {
		t.Skipf("audit recording not found at %s", auditPath)
	}

	f, err := os.Open(auditPath)
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	defer func() { _ = f.Close() }()

	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gr.Close() }()

	buf := make([]byte, 64*1024)
	var allData []byte
	for {
		n, readErr := gr.Read(buf)
		if n > 0 {
			allData = append(allData, buf[:n]...)
		}
		if readErr != nil {
			break
		}
	}

	// Parse V2 header
	if len(allData) < 4 || string(allData[:4]) != "WTA2" {
		t.Fatal("audit recording is not V2 format")
	}
	pos := 4
	cols, n := binary.Uvarint(allData[pos:])
	if n <= 0 {
		t.Fatal("failed to read cols from header")
	}
	pos += n
	rows, n := binary.Uvarint(allData[pos:])
	if n <= 0 {
		t.Fatal("failed to read rows from header")
	}
	pos += n

	t.Logf("audit recording: %dx%d, %d bytes decompressed", cols, rows, len(allData))

	// Create VTerm with recorded dimensions
	v := NewVTerm(int(cols), int(rows))
	defer closeTerminalForTest(t, v)

	// Replay frames
	var frameCount, resizeCount int
	for pos < len(allData) {
		// delta_ms
		_, n := binary.Uvarint(allData[pos:])
		if n <= 0 {
			break
		}
		pos += n

		// frame_type
		frameType, n := binary.Uvarint(allData[pos:])
		if n <= 0 {
			break
		}
		pos += n

		// data_len
		dataLen, n := binary.Uvarint(allData[pos:])
		if n <= 0 {
			break
		}
		pos += n

		if pos+int(dataLen) > len(allData) {
			break
		}
		chunk := allData[pos : pos+int(dataLen)]
		pos += int(dataLen)

		if frameType == 1 {
			// Resize frame
			rCols, cn := binary.Uvarint(chunk)
			if cn <= 0 {
				continue
			}
			rRows, rn := binary.Uvarint(chunk[cn:])
			if rn <= 0 {
				continue
			}
			v.Resize(int(rCols), int(rRows))
			resizeCount++
		} else {
			// Output frame
			writeTerminalForTest(t, v, chunk)
			frameCount++
		}
	}

	t.Logf("replayed %d output frames, %d resize frames", frameCount, resizeCount)
	t.Logf("scrollback: %d lines", v.ScrollbackLen())

	// Take snapshot
	snap := v.Snapshot()
	t.Logf("snapshot: %d bytes", len(snap))

	if len(snap) == 0 {
		t.Fatal("snapshot is empty after audit replay")
	}

	// Feed snapshot to a fresh VT emulator — verify grid matches
	v.mu.Lock()
	origCols, origRows := v.cols, v.rows
	origRender := v.emu.Render()
	origPos := v.emu.CursorPosition()
	v.mu.Unlock()

	emu := vt.NewEmulator(origCols, origRows)
	defer closeTerminalForTest(t, emu)
	writeTerminalForTest(t, emu, snap)

	snapRender := emu.Render()
	snapPos := emu.CursorPosition()

	if origRender != snapRender {
		// Show first divergence for debugging
		for i := range min(len(origRender), len(snapRender)) {
			if origRender[i] != snapRender[i] {
				start := max(0, i-40)
				end := min(len(origRender), i+40)
				t.Errorf("grid diverges at byte %d\n  orig: %q\n  snap: %q", i, origRender[start:end], snapRender[start:min(len(snapRender), end)])
				break
			}
		}
		if len(origRender) != len(snapRender) {
			t.Errorf("grid render lengths differ: orig=%d snap=%d", len(origRender), len(snapRender))
		}
	}

	if origPos != snapPos {
		t.Errorf("cursor position mismatch: orig=%v snap=%v", origPos, snapPos)
	}

	t.Logf("round-trip grid match: OK (%d bytes, cursor at %v)", len(origRender), origPos)
}

// --- Async VTerm tests ---
// These test the runVTermLoop goroutine, vtermMsg channel, and fence mechanism.
// No PTY, gRPC, or sandbox needed — just replayBuffer + VTerm + channel.

type asyncVTermHarness struct {
	replay  *replayBuffer
	vterm   *VTerm
	vtermCh chan vtermMsg
	done    chan struct{}
}

func newAsyncVTermHarness(cols, rows, chSize int) *asyncVTermHarness {
	h := &asyncVTermHarness{
		replay:  newReplayBuffer(""),
		vterm:   NewVTerm(cols, rows),
		vtermCh: make(chan vtermMsg, chSize),
		done:    make(chan struct{}),
	}
	go runVTermLoop(h.vterm, h.vtermCh, h.done)
	return h
}

func (h *asyncVTermHarness) writeAndEnqueue(data []byte) {
	h.replay.Write(data)
	offset := h.replay.WritePosition()
	select {
	case h.vtermCh <- vtermMsg{data: data, offset: offset}:
	default:
	}
}

func (h *asyncVTermHarness) fence() vtermFenceResult {
	fenceCh := make(chan vtermFenceResult, 1)
	h.vtermCh <- vtermMsg{fence: fenceCh}
	return <-fenceCh
}

func (h *asyncVTermHarness) close() {
	close(h.done)
}

func TestAsyncVTermFenceBasic(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	h.writeAndEnqueue([]byte("hello "))
	h.writeAndEnqueue([]byte("world"))

	result := h.fence()

	snap := string(result.Snapshot)
	if !strings.Contains(snap, "hello world") {
		t.Errorf("fence snapshot missing content, got:\n%s", snap)
	}

	expectedOffset := h.replay.WritePosition()
	if result.Offset != expectedOffset {
		t.Errorf("fence offset = %d, want %d", result.Offset, expectedOffset)
	}
}

func TestAsyncVTermFenceStreamBoundary(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	h.writeAndEnqueue([]byte("A"))
	h.writeAndEnqueue([]byte("B"))

	result := h.fence()
	fenceOffset := result.Offset

	// Write more after the fence
	h.writeAndEnqueue([]byte("C"))
	h.writeAndEnqueue([]byte("D"))

	// Register a cursor at the fence offset and read after
	cursor := h.replay.Register(fenceOffset)
	defer h.replay.Unregister(cursor)

	data, _ := h.replay.ReadAfter(cursor)
	if string(data) != "CD" {
		t.Errorf("ReadAfter fence returned %q, want %q", string(data), "CD")
	}
}

func TestAsyncVTermFenceDuringHeavyOutput(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	chunkSize := 1024
	totalChunks := 1000
	chunk := make([]byte, chunkSize)
	for i := range chunk {
		chunk[i] = 'X'
	}

	// Writer goroutine
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for range totalChunks {
			h.writeAndEnqueue(chunk)
		}
	}()

	// Wait a bit for some data to flow, then fence
	<-writerDone

	result := h.fence()

	totalWritten := h.replay.WritePosition()
	if result.Offset > totalWritten {
		t.Errorf("fence offset %d > total written %d", result.Offset, totalWritten)
	}
	if result.Offset == 0 {
		t.Error("fence offset should not be 0 after heavy output")
	}
	if len(result.Snapshot) == 0 {
		t.Error("fence snapshot should not be empty")
	}
}

func TestAsyncVTermFenceResizeOrdering(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	h.writeAndEnqueue([]byte("before resize\r\n"))

	// Send resize through channel
	h.vtermCh <- vtermMsg{resize: &vtermResize{120, 40}}

	h.writeAndEnqueue([]byte("after resize"))

	result := h.fence()

	snap := string(result.Snapshot)
	if !strings.Contains(snap, "after resize") {
		t.Errorf("fence snapshot missing post-resize content, got:\n%s", snap)
	}
}

func TestAsyncVTermChannelSkip(t *testing.T) {
	// Tiny buffer — messages will be dropped
	h := newAsyncVTermHarness(80, 24, 4)
	defer h.close()

	totalWrites := 100
	for i := range totalWrites {
		data := []byte(fmt.Sprintf("line %d\r\n", i))
		h.replay.Write(data)
		offset := h.replay.WritePosition()
		select {
		case h.vtermCh <- vtermMsg{data: data, offset: offset}:
		default:
			// Dropped — expected with tiny buffer
		}
	}

	result := h.fence()

	// Key invariant: replay has everything, even if VTerm missed some
	replaySnap, replayOffset := h.replay.Snapshot()
	if result.Offset > replayOffset {
		t.Errorf("fence offset %d > replay offset %d", result.Offset, replayOffset)
	}

	// Replay should have all 100 lines
	replayStr := string(replaySnap)
	if !strings.Contains(replayStr, "line 99") {
		t.Error("replay missing last line — replay integrity broken")
	}
}

func TestAsyncVTermSessionExitDuringFence(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)

	h.writeAndEnqueue([]byte("some output"))

	// Close done — goroutine exits
	close(h.done)

	// Fence should not hang — simulate the attach handler's pattern
	fenceCh := make(chan vtermFenceResult, 1)
	select {
	case h.vtermCh <- vtermMsg{fence: fenceCh}:
		// Enqueued — but nobody reads it since goroutine exited
		select {
		case <-fenceCh:
			// If we get a result before done, that's fine
		case <-time.After(100 * time.Millisecond):
			// Expected — goroutine exited, fence never processed
		}
	default:
		// Channel might be full or goroutine already exited — also fine
	}
	// Key: no hang, no panic
}

func TestAsyncVTermReattachDuringActiveOutput(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	// Simulate active output with a writer goroutine
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := range 500 {
			h.writeAndEnqueue([]byte(fmt.Sprintf("stream %d\r\n", i)))
		}
	}()

	// Fence mid-stream (simulates reattach)
	result := h.fence()
	fenceOffset := result.Offset

	<-writerDone

	// Register cursor at fence offset
	cursor := h.replay.Register(fenceOffset)
	defer h.replay.Unregister(cursor)

	data, _ := h.replay.ReadAfter(cursor)
	totalWritten := h.replay.WritePosition()
	streamBytes := totalWritten - fenceOffset

	if int64(len(data)) != streamBytes {
		t.Errorf("stream bytes: got %d from ReadAfter, expected %d (totalWritten=%d, fenceOffset=%d)",
			len(data), streamBytes, totalWritten, fenceOffset)
	}
}

func TestAsyncVTermConcurrentFenceAndWrites(t *testing.T) {
	h := newAsyncVTermHarness(80, 24, 256)
	defer h.close()

	// 4 writer goroutines
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 250 {
				h.writeAndEnqueue([]byte(fmt.Sprintf("w%d\r\n", i)))
			}
		}()
	}

	// 8 concurrent fences
	fenceResults := make(chan vtermFenceResult, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := h.fence()
			fenceResults <- result
		}()
	}

	wg.Wait()
	close(fenceResults)

	for result := range fenceResults {
		if result.Offset < 0 {
			t.Errorf("negative fence offset: %d", result.Offset)
		}
		if len(result.Snapshot) == 0 {
			t.Error("empty fence snapshot")
		}
	}
}

func TestVTermSurvivesTerminalQueries(t *testing.T) {
	v := NewVTerm(80, 24)
	defer v.Close()
	done := make(chan struct{})
	go func() {
		// Claude Code 2.1.292's startup queries: XTVERSION, kitty keyboard, DA1.
		_, _ = v.Write([]byte("\x1b[>0q\x1b[?u\x1b[c\x1b[6n"))
		_, _ = v.Write([]byte("after queries"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("VTerm.Write blocked on a terminal query reply")
	}
	if !strings.Contains(string(v.Snapshot()), "after queries") {
		t.Fatal("output after the queries is missing from the snapshot")
	}
}

type slowViewerStream struct {
	pb.Egg_SessionServer
	ctx      context.Context
	id       string
	gateAt   int
	sends    int
	entered  chan struct{}
	gateDone chan struct{}
	release  chan struct{}
	output   chan []byte
}

func (s *slowViewerStream) Context() context.Context { return s.ctx }

func (s *slowViewerStream) Recv() (*pb.SessionMsg, error) {
	if s.id != "" {
		id := s.id
		s.id = ""
		return &pb.SessionMsg{
			SessionId: id,
			Payload:   &pb.SessionMsg_Attach{Attach: true},
			AttachOptions: &pb.AttachOptions{
				ReadOnly: true, NativeTerminal: true,
			},
		}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *slowViewerStream) Send(msg *pb.SessionMsg) error {
	s.sends++
	if s.sends == s.gateAt {
		close(s.entered)
		defer close(s.gateDone)
		select {
		case <-s.release:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	select {
	case s.output <- msg.GetOutput():
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func consumeViewerBytes(ctx context.Context, output <-chan []byte, want []byte) error {
	for len(want) > 0 {
		select {
		case chunk := <-output:
			if !bytes.HasPrefix(want, chunk) {
				return fmt.Errorf("out-of-order output: got %q, want prefix of %q", chunk[:min(24, len(chunk))], want[:min(24, len(want))])
			}
			want = want[len(chunk):]
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestSlowViewerReleasesPTY(t *testing.T) {
	t.Run("live", func(t *testing.T) { testSlowViewer(t, false, false) })
	t.Run("snapshot", func(t *testing.T) { testSlowViewer(t, true, false) })
	t.Run("resumes", func(t *testing.T) { testSlowViewer(t, false, true) })
}

func testSlowViewer(t *testing.T, gateSnapshot, resume bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
		_ = slave.Close()
		_ = master.Close()
		t.Fatal(err)
	}
	replay := newReplayBuffer("")
	replay.cursorGrace = 250 * time.Millisecond
	snapshot := []byte("initial snapshot")
	replay.Write(snapshot)
	sess := &Session{ID: "viewer-test", ptmx: master, replay: replay, done: make(chan struct{}), vtermCh: make(chan vtermMsg, 1), StartedAt: time.Now()}
	server := &Server{session: sess}
	var workers sync.WaitGroup
	workers.Go(func() { server.readPTY(sess) })
	workers.Go(func() {
		for {
			select {
			case <-sess.vtermCh:
			case <-sess.done:
				return
			}
		}
	})
	release := make(chan struct{})
	releaseGate := sync.OnceFunc(func() { close(release) })
	defer func() {
		cancel()
		releaseGate()
		close(sess.done)
		_ = slave.Close()
		_ = master.Close()
		workers.Wait()
	}()
	attach := func(gateAt int) (*slowViewerStream, <-chan error) {
		streamCtx, stop := context.WithCancel(ctx)
		stream := &slowViewerStream{
			ctx: streamCtx, id: sess.ID, gateAt: gateAt, entered: make(chan struct{}), gateDone: make(chan struct{}),
			release: release, output: make(chan []byte, 1),
		}
		result := make(chan error, 1)
		workers.Go(func() {
			defer stop()
			result <- server.Session(stream)
		})
		return stream, result
	}
	fast, _ := attach(0)
	gateAt := 2
	if gateSnapshot {
		gateAt = 1
	}
	slow, slowResult := attach(gateAt)
	if err := consumeViewerBytes(ctx, fast.output, snapshot); err != nil {
		t.Fatalf("healthy initial snapshot: %v", err)
	}
	if !gateSnapshot {
		if err := consumeViewerBytes(ctx, slow.output, snapshot); err != nil {
			t.Fatalf("slow initial snapshot: %v", err)
		}
	}
	waitForGate := func() {
		select {
		case <-slow.entered:
		case <-ctx.Done():
			t.Fatal("slow viewer did not enter gated Send")
		}
	}
	if gateSnapshot {
		waitForGate()
	}
	prefix := []byte(">")
	writeTerminalForTest(t, slave, prefix)
	if err := consumeViewerBytes(ctx, fast.output, prefix); err != nil {
		t.Fatalf("healthy prefix: %v", err)
	}
	heldOffset := len(snapshot)
	if !gateSnapshot {
		waitForGate()
		heldOffset += len(prefix)
	}

	const blockSize = 4096
	burst := make([]byte, 0, maxReplaySize+2*blockSize)
	for i := range maxReplaySize/blockSize + 2 {
		burst = append(burst, bytes.Repeat([]byte(fmt.Sprintf("%08d", i)), blockSize/8)...)
	}
	marker := []byte("end of PTY output")
	produced := make(chan error, 1)
	workers.Go(func() {
		writeAndAcknowledge := func(data []byte) error {
			if _, err := slave.Write(data); err != nil {
				return err
			}
			return consumeViewerBytes(ctx, fast.output, data)
		}
		for block := range slices.Chunk(burst, blockSize) {
			if err := writeAndAcknowledge(block); err != nil {
				produced <- err
				return
			}
		}
		produced <- writeAndAcknowledge(marker)
	})

	// Written includes the pending append and Position only includes bytes
	// committed to replay. Their difference proves the reader hit backpressure.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		replay.mu.Lock()
		written, position := replay.written, replay.trimmed+int64(len(replay.buf))
		replay.mu.Unlock()
		if written > position && written > int64(heldOffset+maxReplaySize) {
			t.Logf("PTY overflow entered: written=%d replay_end=%d", written, position)
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("PTY reader did not enter overflow with the slow Send gated")
		}
	}

	if resume {
		releaseGate()
		if err := consumeViewerBytes(ctx, slow.output, bytes.Join([][]byte{prefix, burst, marker}, nil)); err != nil {
			t.Fatalf("viewer that resumed within the grace period missed output: %v", err)
		}
	}

	select {
	case err := <-produced:
		if err != nil {
			t.Fatalf("healthy viewer missed the marker with the slow Send gated: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("healthy viewer missed the marker with the slow Send gated")
	}

	if resume {
		if got := replay.Stats().Readers; got != 2 {
			t.Fatalf("readers after recovering within the grace period = %d, want 2", got)
		}
		return
	}
	select {
	case err := <-slowResult:
		if status.Code(err) != codes.DataLoss || !strings.Contains(err.Error(), "terminal output gap") {
			t.Fatalf("slow viewer RPC returned %v, want an explicit output gap", err)
		}
	case <-ctx.Done():
		t.Fatal("slow viewer RPC did not return an output gap")
	}
	select {
	case <-slow.gateDone:
	case <-ctx.Done():
		t.Fatal("slow Send did not exit on RPC cancellation")
	}
}
