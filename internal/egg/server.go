package egg

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/creack/pty"
	agentpkg "github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/config"
	pb "github.com/ehrlich-b/wingthing/internal/egg/pb"
	"github.com/ehrlich-b/wingthing/internal/permissions"
	"github.com/ehrlich-b/wingthing/internal/sandbox"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	maxReplaySize     = 2 * 1024 * 1024 // 2 MiB replay buffer — trim at safe cut points
	replayCursorGrace = time.Second
)

var errReplayGap = status.Error(codes.DataLoss, "terminal output gap: viewer fell behind; attach again")

// Terminal escape sequences used as safe cut points for buffer trimming.
var (
	syncEnd   = []byte("\x1b[?2026l")   // end of synchronized update frame (Claude, Codex)
	eraseLine = []byte("\x1b[2K\x1b[G") // erase line + column 1 (Cursor)
)

// Server implements the Egg gRPC service — wraps a SINGLE process.
// Each egg is its own child process with its own socket/PID/token in ~/.wingthing/eggs/<session-id>/.
type Server struct {
	pb.UnimplementedEggServer

	dir               string // ~/.wingthing/eggs/<session-id>/
	token             string
	session           *Session
	mu                sync.RWMutex
	grpcServer        *grpc.Server
	listener          net.Listener
	metaMu            sync.Mutex
	exclusiveInput    bool
	inputLease        inputLease
	inputMu           sync.Mutex
	runTurns          *runTurnRuntime
	permissions       *permissions.Broker
	permissionStarted chan int
}

// Session holds a single PTY process and its state.
type Session struct {
	ID             string
	PID            int
	processGroupID int
	codexRun       bool
	nonblockInput  bool
	Agent          string
	Kind           string
	Command        []string
	CWD            string
	Network        string // summary: "none", "*", or comma-separated domains
	RenderedConfig string // effective egg config as YAML (after merge/resolve)
	Cols           uint32
	Rows           uint32
	StartedAt      time.Time
	ptmx           *os.File
	replay         *replayBuffer
	vterm          *VTerm        // server-side VTE — only accessed by runVTermLoop goroutine
	vtermCh        chan vtermMsg // async vterm processing channel
	resizeOnce     sync.Once
	resizeGate     chan struct{} // orders PTY and emulator resizes
	useVTE         bool          // when true, attach sends VTerm snapshot instead of replay buffer
	sb             sandbox.Sandbox
	cmd            *exec.Cmd
	mu             sync.Mutex
	lastOutput     time.Time     // last PTY output timestamp
	lastInput      time.Time     // last user input timestamp
	idleTimeout    time.Duration // 0 = disabled
	done           chan struct{} // closed when process exits
	exitCode       int
	ptyReadGate    <-chan struct{} // optional test synchronization before the first read
	ptyClosed      chan<- struct{} // optional test notification
	ptyDraining    chan<- struct{} // optional test notification
	ptyCutoff      chan<- struct{} // optional test notification
	ptyReaderDone  chan struct{}
	ptyStop        chan struct{}
	ptyReaped      chan struct{}
	ptySlave       *os.File
	vtermStop      chan struct{}
	vtermDone      chan struct{}
	cancelled      bool
	debug          bool
	audit          bool
	auditor        *inputAuditor // nil when audit disabled
	auditWriter    *gzip.Writer  // nil when audit disabled or after PTY exit
	auditFile      *os.File      // underlying file for audit flush
	auditStart     time.Time     // start time for audit timestamps
	auditLastMS    uint64        // last frame timestamp for delta encoding
	auditFrames    int           // frame count since last flush
	auditErr       error         // first recording failure; suppresses repeated writes/logs
	auditMu        sync.Mutex    // protects auditWriter/auditLastMS/auditFrames
}

// RunConfig holds everything needed to start a single egg session.
type RunConfig struct {
	Harness            *HarnessConfig
	CodexNativeSandbox bool
	LaunchPolicy       *LaunchPolicySelection
	Agent              string
	Kind               string
	// Command replaces the agent entirely; AgentArgs extends the agent's own
	// invocation and keeps the session an agent session. They are alternatives.
	Command      []string
	AgentArgs    []string
	InitialRun   *RunTurnRequest // host-admitted Codex prompt, reserved before launch
	CWD          string
	Shell        string
	FS           []string // "rw:./", "deny:~/.ssh"
	Network      []string // domain list
	LocalPorts   []int    // host loopback ports forwarded into the network namespace
	NetworkMode  string   // ""/"enforce" or "observe"
	AgentDomains string   // ""/"merge" or "none"
	Env          map[string]string
	Rows         uint32
	Cols         uint32

	DangerouslySkipPermissions bool
	CPULimit                   time.Duration
	MemLimit                   uint64
	MaxFDs                     uint32
	PidLimit                   uint32
	Debug                      bool
	Audit                      bool
	Trace                      bool          // wrap sandbox command with strace (Linux only)
	VTE                        bool          // use VTerm snapshot for reconnect instead of replay buffer
	RenderedConfig             string        // effective egg config as YAML (after merge/resolve)
	UserHome                   string        // per-user home directory (relay sessions only)
	SkipHostAgentEnv           bool          // shared hosts keep provider credentials in UserHome
	IdleTimeout                time.Duration // 0 = disabled; self-terminate after this much idle
	ResumeSessionID            string        // agent session ID to resume (from chat.meta)
	ProviderSessionID          string        // exact native session ID used for capture
	ToolNames                  []string      // names of privileged tools (for shim generation)
	ToolSocketPath             string        // path to tool.sock (set by wing, empty = no tools)
	OuterBoundary              bool          // explicit trusted-host marker from the parent process
	ProtectedWriteTargets      []string      // host-owned paths the final sandbox policy must keep unwritable (empty = no contract)
	RoostPolicyPaths           []string      // administrator-configured root policy files
	OmitBrowserBridge          bool          // no browser request file, shim, BROWSER/WT_SESSION_DIR env, PATH entry or mount
}

// replayBuffer is an append-only (bounded) log of PTY output.
// Readers use cursor-based reads (ReadAfter) instead of subscriber channels,
// so attached viewers see every byte in order until they disconnect or fall behind.
// readerCursor tracks an active reader's position in the buffer.
type readerCursor struct {
	offset int64
	gap    chan struct{} // closed when a writer must trim unread bytes
}

type replayBuffer struct {
	mu           sync.Mutex
	buf          []byte
	trimmed      int64         // total bytes ever trimmed from front
	written      int64         // total bytes ever written
	notify       chan struct{} // closed+replaced on Write to wake readers
	advanced     chan struct{} // closed+replaced when a reader advances (unblocks writer)
	readers      []*readerCursor
	cursorGrace  time.Duration
	trimPreamble []byte // snapshot-only preamble after raw buffer trim
	cursorRow    int    // last known absolute cursor row (1-based)
	cursorCol    int    // last known absolute cursor col (1-based)
	modes        terminalModes
	marginResets []int64 // absolute offsets where a resize cleared a scroll region
}

type replayStats struct {
	BufSize int
	Written int64
	Trimmed int64
	Readers int
}

func (r *replayBuffer) Stats() replayStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return replayStats{
		BufSize: len(r.buf),
		Written: r.written,
		Trimmed: r.trimmed,
		Readers: len(r.readers),
	}
}

func newReplayBuffer(agent string) *replayBuffer {
	return &replayBuffer{
		buf:          make([]byte, 0, 64*1024),
		notify:       make(chan struct{}),
		advanced:     make(chan struct{}),
		cursorGrace:  replayCursorGrace,
		trimPreamble: agentPreamble(agent),
	}
}

// Register adds a reader at the given absolute offset. Returns a cursor
// that must be passed to ReadAfter and eventually Unregister.
func (r *replayBuffer) Register(offset int64) *readerCursor {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := &readerCursor{offset: offset, gap: make(chan struct{})}
	r.readers = append(r.readers, c)
	return c
}

// Unregister removes a reader. May unblock a backpressured writer.
func (r *replayBuffer) Unregister(c *readerCursor) {
	r.mu.Lock()
	for i, rc := range r.readers {
		if rc == c {
			r.readers = slices.Delete(r.readers, i, i+1)
			break
		}
	}
	// Unblock writer — no reader holding back trim anymore.
	ch := r.advanced
	r.advanced = make(chan struct{})
	r.mu.Unlock()
	close(ch)
}

// Write appends PTY data. If a safe cut would overtake a reader, give
// readers time to advance before retiring the ones that still block the cut.
func (r *replayBuffer) Write(p []byte) {
	var deadline time.Time
	var timer *time.Timer
	r.mu.Lock()
	trackCursorPos(p, &r.cursorRow, &r.cursorCol)
	r.written += int64(len(p))
	for {
		r.buf = append(r.buf, p...)
		cut := 0
		if excess := len(r.buf) - maxReplaySize; excess > 0 {
			cut = findSafeCut(r.buf, excess)
		}
		cutOffset := r.trimmed + int64(cut)
		blocksTrim := func(c *readerCursor) bool { return cutOffset > c.offset }
		if cut > 0 && slices.ContainsFunc(r.readers, blocksTrim) {
			if deadline.IsZero() {
				deadline = time.Now().Add(r.cursorGrace)
				timer = time.NewTimer(time.Until(deadline))
				defer timer.Stop()
			}
			if time.Now().Before(deadline) {
				// Only publish the append after it can be retained.
				r.buf = r.buf[:len(r.buf)-len(p)]
				advanced, notify := r.advanced, r.notify
				r.notify = make(chan struct{})
				r.mu.Unlock()
				close(notify)
				select {
				case <-advanced:
				case <-timer.C:
				}
				r.mu.Lock()
				continue
			}
			r.readers = slices.DeleteFunc(r.readers, func(c *readerCursor) bool {
				if !blocksTrim(c) {
					return false
				}
				close(c.gap)
				return true
			})
		}
		if cut > 0 {
			r.buf = append(r.buf[:0], r.buf[cut:]...)
			r.trimmed = cutOffset
		}
		r.modes.write(p)
		notify := r.notify
		r.notify = make(chan struct{})
		r.mu.Unlock()
		close(notify)
		return
	}
}

// Snapshot returns a copy of the entire buffer and the absolute end offset.
func (r *replayBuffer) Snapshot() ([]byte, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]byte, len(r.buf))
	copy(cp, r.buf)
	return cp, r.trimmed + int64(len(r.buf))
}

// AttachmentSnapshot restores presentation without moving the raw replay cursor.
func (r *replayBuffer) AttachmentSnapshot() ([]byte, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var snapshot []byte
	if r.trimmed > 0 {
		snapshot = r.buildTrimPreamble()
		snapshot = append(snapshot, r.modes.restoreSelected(alternateMode)...)
	}
	last := 0
	for _, offset := range r.marginResets {
		if at := int(offset - r.trimmed); at >= last {
			snapshot = append(append(snapshot, r.buf[last:at]...), marginReset...)
			last = at
		}
	}
	snapshot = append(snapshot, r.buf[last:]...)
	return r.modes.replaySnapshot(snapshot), r.trimmed + int64(len(r.buf))
}

// DECSTBM homes the cursor, so the reset is wrapped in DECSC/DECRC.
var marginReset = []byte("\x1b7\x1b[r\x1b8")

// Resized records that the terminal dropped its scroll region, as every
// terminal does when its size changes. The resize is not in the PTY stream, so
// a replay into a fresh terminal would otherwise keep a region sized for the
// old screen (macOS ncurses sets one at startup and never sets it again).
func (r *replayBuffer) Resized() {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := &r.modes.decoder
	// Only a point between sequences and codepoints can take the reset.
	if !r.modes.margins || d.utf8Remaining > 0 || d.state != escapeGround && d.state != escapeStart && d.state != escapeCSI {
		return
	}
	r.modes.margins = false
	kept := r.marginResets[:0]
	for _, offset := range r.marginResets {
		if offset >= r.trimmed {
			kept = append(kept, offset)
		}
	}
	r.marginResets = kept
	if offset := r.trimmed + int64(len(r.buf)-len(d.pending)); offset >= r.trimmed {
		r.marginResets = append(r.marginResets, offset)
	}
}

// WritePosition returns the absolute end offset without copying the buffer.
func (r *replayBuffer) WritePosition() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trimmed + int64(len(r.buf))
}

// ReadAfter returns data after the cursor's current offset and advances the cursor.
// With no new data, returns a wait channel. A retired cursor returns neither.
func (r *replayBuffer) ReadAfter(c *readerCursor) (data []byte, wait <-chan struct{}) {
	r.mu.Lock()
	select {
	case <-c.gap:
		r.mu.Unlock()
		return nil, nil
	default:
	}
	relOff := c.offset - r.trimmed
	if relOff < 0 {
		relOff = 0
	}
	if int(relOff) >= len(r.buf) {
		w := r.notify
		r.mu.Unlock()
		return nil, w
	}
	cp := make([]byte, len(r.buf)-int(relOff))
	copy(cp, r.buf[int(relOff):])
	c.offset = r.trimmed + int64(len(r.buf))
	ch := r.advanced
	r.advanced = make(chan struct{})
	r.mu.Unlock()
	close(ch) // signal writer that cursor advanced (may unblock backpressure)
	return cp, nil
}

// Bytes returns a copy of the current buffer.
func (r *replayBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.buf...)
}

// agentPreamble returns the terminal mode sequences an agent sets at startup.
// Re-injected after replay buffer trims so reconnecting clients get correct state.
// If the agent is actively outputting, recent data overrides these anyway.
func agentPreamble(agent string) []byte {
	switch agent {
	case "claude":
		// Hide hardware cursor (Claude renders its own in the TUI),
		// bracketed paste, and synchronized updates. Cursor position is
		// tracked separately and injected at trim time.
		return []byte("\x1b[?25l\x1b[?2004h\x1b[?2026h")
	default:
		return nil
	}
}

// buildTrimPreamble returns the full preamble to inject after a trim:
// static mode sequences + last known cursor position.
func (r *replayBuffer) buildTrimPreamble() []byte {
	if len(r.trimPreamble) == 0 && r.cursorRow == 0 {
		return nil
	}
	var out []byte
	out = append(out, r.trimPreamble...)
	if r.cursorRow > 0 {
		out = append(out, []byte(fmt.Sprintf("\x1b[%d;%dH", r.cursorRow, r.cursorCol))...)
	}
	return out
}

// trackCursorPos scans PTY output for absolute cursor position sequences
// (CSI row;col H) and updates the tracked position. TUI apps like Claude
// use absolute positioning extensively, so this captures the cursor location
// accurately without needing to track relative movements.
func trackCursorPos(data []byte, row *int, col *int) {
	for i := 0; i < len(data); i++ {
		if data[i] != '\x1b' {
			continue
		}
		i++
		if i >= len(data) || data[i] != '[' {
			continue
		}
		i++
		// Parse CSI parameters: digits and semicolons until final byte.
		start := i
		for i < len(data) && ((data[i] >= '0' && data[i] <= '9') || data[i] == ';') {
			i++
		}
		if i >= len(data) {
			break
		}
		final := data[i]
		if final != 'H' && final != 'f' {
			continue
		}
		// CUP — Cursor Position: ESC [ row ; col H
		params := data[start:i]
		r, c := 1, 1
		semi := bytes.IndexByte(params, ';')
		if semi >= 0 {
			if semi > 0 {
				if v, err := strconv.Atoi(string(params[:semi])); err == nil {
					r = v
				}
			}
			if semi+1 < len(params) {
				if v, err := strconv.Atoi(string(params[semi+1:])); err == nil {
					c = v
				}
			}
		} else if len(params) > 0 {
			if v, err := strconv.Atoi(string(params)); err == nil {
				r = v
			}
		}
		*row = r
		*col = c
	}
}

// findSafeCut searches forward from minOffset for the nearest safe cut point.
// Returns an offset into buf where we can trim without corrupting terminal state.
// Safe cut points (in priority order):
//  1. End of a sync-update frame (\x1b[?2026l) — used by Claude, Codex
//  2. Erase-line + column-reset (\x1b[2K\x1b[G]) — used by Cursor
//  3. CRLF boundary — last resort for plain-text agents
//  4. minOffset itself — if nothing better found within search window
func findSafeCut(buf []byte, minOffset int) int {
	// Search up to 64KB past minOffset for a safe boundary.
	searchEnd := minOffset + 64*1024
	if searchEnd > len(buf) {
		searchEnd = len(buf)
	}
	window := buf[minOffset:searchEnd]

	// Try sync-frame end first (Claude, Codex).
	if idx := bytes.Index(window, syncEnd); idx >= 0 {
		return utf8SafeCut(buf, minOffset+idx+len(syncEnd))
	}

	// Try erase-line + column-reset (Cursor).
	if idx := bytes.Index(window, eraseLine); idx >= 0 {
		return utf8SafeCut(buf, minOffset+idx)
	}

	// Fall back to nearest CRLF.
	if idx := bytes.Index(window, []byte("\r\n")); idx >= 0 {
		return utf8SafeCut(buf, minOffset+idx+2)
	}

	return utf8SafeCut(buf, minOffset)
}

// utf8SafeCut moves a proposed byte cut back at most one UTF-8 sequence. PTY
// output can contain arbitrary bytes, so an invalid run of continuation bytes
// retains the original cut instead of causing an unbounded backwards scan.
func utf8SafeCut(data []byte, offset int) int {
	if offset <= 0 {
		return 0
	}
	if offset >= len(data) {
		return len(data)
	}
	adjusted := offset
	for steps := 0; steps < utf8.UTFMax-1 && adjusted > 0 && !utf8.RuneStart(data[adjusted]); steps++ {
		adjusted--
	}
	if utf8.RuneStart(data[adjusted]) {
		return adjusted
	}
	return offset
}

// NewServer creates a new per-session egg server.
// dir is the session directory: ~/.wingthing/eggs/<session-id>/
func NewServer(dir string) (*Server, error) {
	if err := ValidateSocketPath(filepath.Join(dir, "egg.sock")); err != nil {
		return nil, err
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}
	return &Server{
		dir:            dir,
		token:          fmt.Sprintf("%x", tokenBytes),
		exclusiveInput: config.Channel() == "preview",
	}, nil
}

// RunSession is the core lifecycle: create sandbox, start agent in PTY, serve gRPC, exit when done.
func (s *Server) RunSession(ctx context.Context, rc RunConfig) (runErr error) {
	sandbox.SweepStaleDirectories()
	if rc.Agent == "codex" && rc.InitialRun != nil {
		if err := ValidateInitialCodexPrompt(rc.InitialRun.Prompt); err != nil {
			return err
		}
	}
	stage, reason := "admission/policy", "preparation_failed"
	var launch PreparedLaunch
	defer func() {
		if runErr != nil && ((rc.Agent == "claude" && rc.LaunchPolicy != nil) || reason == "claude_missing" || reason == "codex_missing") {
			runErr = ProjectLaunchFailure(runErr, rc.LaunchPolicy, launch, stage, reason)
		}
	}()
	if err := ValidateSocketPath(filepath.Join(s.dir, "egg.sock")); err != nil {
		return err
	}
	defer func() {
		if runErr != nil {
			if err := RecordSessionProcessEvent(s.dir, "session_failed", "failed", "egg startup or control process failed"); err != nil {
				log.Printf("egg: persist lifecycle failure: %v", err)
			}
		}
	}()
	if err := validatePTYSize(rc.Cols, rc.Rows); err != nil {
		return err
	}
	if rc.Agent == "codex" && len(rc.Command) == 0 && rc.ResumeSessionID != "" {
		if !validLifecycleID(rc.ResumeSessionID) || (rc.ProviderSessionID != "" && rc.ProviderSessionID != rc.ResumeSessionID) {
			return errors.New("Codex resume ID does not match the launch provider binding")
		}
		rc.ProviderSessionID = rc.ResumeSessionID
	}
	name, args := sessionCommand(rc)
	if len(rc.Command) > 0 {
		if rc.Kind == "" {
			rc.Kind = "command"
		}
	} else {
		if name == "" {
			return fmt.Errorf("unsupported agent: %s", rc.Agent)
		}
		if rc.Kind == "" {
			rc.Kind = "agent"
		}
	}

	sessionPolicy := runConfigPolicy(rc)
	if rc.OuterBoundary && RequiresSandbox(sessionPolicy, rc.Agent) {
		return errors.New("outer-boundary mode cannot be combined with filesystem, network, environment, or resource restrictions")
	}
	hasSandbox := !rc.OuterBoundary
	var driver Driver = LegacyDriver{}
	if err := ValidatePreviewClaudeBoundary(rc.Agent, rc.Command, rc.OuterBoundary); err != nil {
		return err
	}
	if err := ValidateProtectedWriteTargetBoundary(rc.ProtectedWriteTargets, hasSandbox); err != nil {
		return err
	}
	binPath, err := exec.LookPath(name)
	if err != nil {
		if len(rc.Command) == 0 && (rc.Agent == "claude" || rc.Agent == "codex") {
			stage, reason = "provider startup", rc.Agent+"_missing"
		}
		return fmt.Errorf("command %q not found: %v", name, err)
	}
	if hasSandbox {
		if _, probeErr := driver.Probe(); probeErr != nil {
			stage, reason = "provider startup", "sandbox_unavailable"
			return fmt.Errorf("sandbox not available: %s\nrun: wt doctor --fix", probeErr)
		}
	}

	// Resolve symlinks so the real binary path works inside namespaces
	// (e.g. ~/.local/bin/claude -> ~/.claude/bin/claude)
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		binPath = resolved
	}
	log.Printf("egg: command binary: %s", binPath)

	// Caller selection and profile reinjection are shared with preparation.
	envMap := LaunchEnvironment(rc, rc.Env, os.Environ())
	// Prepend ~/.local/bin to PATH so agents like Claude Code find their
	// native installation and don't warn about missing PATH entries.
	home := envMap["HOME"]
	lifecycleSettingsPath := ""
	defer func() {
		if lifecycleSettingsPath != "" {
			_ = os.Remove(lifecycleSettingsPath)
		}
	}()
	hostHome, _ := os.UserHomeDir()
	browserRequestsPath, shimDir := "", ""
	if !rc.OmitBrowserBridge {
		browserRequestsPath = filepath.Join(s.dir, "browser-requests")
		shimDir = filepath.Join(s.dir, "shims")
	}
	toolBinary := ""
	if rc.ToolSocketPath != "" && len(rc.ToolNames) > 0 {
		toolBinary, err = os.Executable()
		if err != nil {
			return fmt.Errorf("locate wt binary for sandbox mounts: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(toolBinary); err == nil {
			toolBinary = resolved
		}
	}
	previewClaudeOSHome := ""
	if config.Channel() == "preview" && runtime.GOOS == "darwin" && rc.Agent == "claude" && len(rc.Command) == 0 {
		previewClaudeOSHome, _, err = PreviewClaudeOSContext(rc.UserHome)
		if err != nil {
			return err
		}
	}
	var requirements *LaunchRequirements
	if rc.LaunchPolicy != nil {
		requirements = &LaunchRequirements{PolicySource: rc.LaunchPolicy.Path, PolicyBase: rc.LaunchPolicy.Base, Rules: rc.LaunchPolicy.Rules}
	}
	prepared, err := driver.Prepare(rc, LaunchPreparationOptions{
		Binary: binPath, Home: home, HostHome: hostHome, EggDir: s.dir,
		ProviderURL: envMap["WT_PROVIDER_BASE_URL"], BrowserRequestsPath: browserRequestsPath,
		ToolBinary: toolBinary, PreviewClaudeOSHome: previewClaudeOSHome, Environment: envMap,
		CodexCapability: InstalledCodexCapability{},
		Requirements:    requirements,
	}, NativeLaunchState())
	launch = prepared
	lifecycleSettingsPath = prepared.LifecycleSettingsPath
	if err != nil {
		return err
	}
	// Consume the checks from this preparation; do not assess or launch twice.
	if rc.Agent == "claude" {
		for _, check := range prepared.Checks {
			if check.Status == LaunchFail && launchFailureReason(check.Code) != "" {
				return errors.New("configured policy blocks prepared launch")
			}
		}
	}
	args = prepared.Args
	envMap = prepared.Environment
	if rc.Agent == "claude" && len(rc.Command) == 0 && lifecycleSettingsPath != "" && rc.Harness == nil {
		cleanup, permissionErr := s.preparePermissions(ctx, home, lifecycleSettingsPath, rc.ProviderSessionID, envMap, hasSandbox)
		if permissionErr != nil {
			return permissionErr
		}
		defer cleanup()
		if s.permissions != nil {
			prepared.Sandbox.DenyWrite = append(prepared.Sandbox.DenyWrite, filepath.Dir(permissions.Socket(home, filepath.Base(s.dir))))
			if socket := permissionSocketForSandbox(home, filepath.Base(s.dir)); socket != "" {
				prepared.Sandbox.AllowSockets = append(prepared.Sandbox.AllowSockets, socket)
			}
		}
	}
	// Preparation merges the data-home environment again. Apply the Mac
	// credential account context only after that final merge, while keeping
	// sandbox mounts, lifecycle hooks and history rooted in the data home.
	if previewClaudeOSHome != "" {
		if _, err := ApplyPreviewClaudeOSContext(envMap, rc.UserHome); err != nil {
			return err
		}
	}
	codexRun := prepared.CodexRun
	if home != "" {
		localBin := filepath.Join(home, ".local", "bin")
		if p, ok := envMap["PATH"]; ok {
			envMap["PATH"] = localBin + ":" + p
		} else {
			envMap["PATH"] = localBin + ":/usr/bin:/bin"
		}
	}

	// Snapshot agent config before session so we can restore on exit
	var configSnap *ConfigSnapshot
	snapshotOwnedByProcess := false
	defer func() {
		if !snapshotOwnedByProcess {
			configSnap.Close()
		}
	}()

	networkPolicy := prepared.Policy
	mergedDomains := networkPolicy.Domains
	netNeed := prepared.Sandbox.NetworkNeed

	// A sandboxed Linux process has no route except the inherited relay. Proxy
	// setup therefore fails closed instead of degrading to advisory env vars.
	var domainProxy *sandbox.DomainProxy
	if hasSandbox {
		domainProxy, err = sandbox.StartPolicyProxyWithMode(netNeed, mergedDomains, networkPolicy.Mode)
		if err != nil {
			return fmt.Errorf("start enforcing network proxy: %w", err)
		}
		if domainProxy != nil {
			proxyURL := fmt.Sprintf("http://127.0.0.1:%d", domainProxy.Port())
			envMap["HTTPS_PROXY"] = proxyURL
			envMap["HTTP_PROXY"] = proxyURL
			envMap["NODE_USE_ENV_PROXY"] = "1" // node 22.18+ native proxy support
		}
	}
	// Keep proxy ownership scoped to this RunSession even when a later sandbox,
	// PTY, socket, or metadata setup step fails. Close is idempotent, so the
	// normal process-exit cleanup below may still release it eagerly.
	defer func() {
		if domainProxy != nil {
			domainProxy.Close()
		}
	}()

	// Browser open interception shim. The request file is the only writable
	// object from the session directory exposed to a sandbox; logs, metadata,
	// tokens, and control sockets remain outside its writable mount set.
	// OmitBrowserBridge drops the whole optional bridge (file, shim, env, PATH
	// entry and mount) instead of granting any write exception.
	if !rc.OmitBrowserBridge {
		if err := installBrowserBridge(envMap, s.dir, browserRequestsPath, shimDir); err != nil {
			return err
		}
	}

	// Generate tool shims for privileged tools (called via wt tool-call).
	// Tool shims live in the .tools dir (parent of ToolSocketPath) which gets
	// mounted read-only into the sandbox — separate from the session dir so
	// audit logs, chat data, etc. are never exposed to the sandboxed agent.
	if rc.ToolSocketPath != "" && len(rc.ToolNames) > 0 {
		toolsDir := filepath.Dir(rc.ToolSocketPath)
		envMap["WT_TOOL_SOCKET"] = rc.ToolSocketPath
		wtBin, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locate wt binary for tool shims: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(wtBin); err == nil {
			wtBin = resolved
		}
		for _, name := range rc.ToolNames {
			toolShim := fmt.Sprintf("#!/bin/sh\nexec \"%s\" tool-call %s \"$@\"\n", wtBin, name)
			if err := os.WriteFile(filepath.Join(toolsDir, name), []byte(toolShim), 0o755); err != nil {
				return fmt.Errorf("write tool shim %q: %w", name, err)
			}
		}
		if path, ok := envMap["PATH"]; ok {
			envMap["PATH"] = toolsDir + ":" + path
		} else if shimDir != "" {
			envMap["PATH"] = toolsDir + ":" + shimDir + ":/usr/bin:/bin"
		} else {
			envMap["PATH"] = toolsDir + ":/usr/bin:/bin"
		}
	}

	// Build envSlice AFTER proxy and OS-context setup.
	var envSlice []string
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}

	sessionID := filepath.Base(s.dir)

	// Build sandbox and command
	stage, reason = "provider startup", "provider_failed"
	var sb sandbox.Sandbox
	var cmd *exec.Cmd

	if hasSandbox {
		sbCfg := prepared.Sandbox
		if domainProxy != nil {
			sbCfg.ProxyPort = domainProxy.Port()
		}
		sbCfg.AllowSockets = sandboxAllowedSockets(rc.ToolSocketPath, envMap)
		if s.permissions != nil {
			if socket := permissionSocketForSandbox(home, filepath.Base(s.dir)); socket != "" {
				sbCfg.AllowSockets = append(sbCfg.AllowSockets, socket)
			}
		}
		configSnap = SnapshotAgentConfig(rc.Agent, rc.UserHome, &sbCfg)
		sb, err = driver.Open(sbCfg)
		if err != nil {
			return fmt.Errorf("sandbox: %w", err)
		}
		cmd, err = sb.Exec(context.Background(), binPath, args)
		if err != nil {
			if destroyErr := sb.Destroy(); destroyErr != nil {
				log.Printf("egg: destroy sandbox after exec failure: %v", destroyErr)
			}
			return fmt.Errorf("sandbox exec: %v", err)
		}
		cmd.Env = envSlice
		if rc.CWD != "" {
			cmd.Dir = rc.CWD
		}
	} else {
		configSnap = SnapshotAgentConfig(rc.Agent, rc.UserHome)
		log.Printf("SECURITY: egg runs in outer-boundary mode with the full authority of the local OS user; Wingthing filesystem, network, syscall, and resource isolation is disabled")
		cmd = exec.CommandContext(context.Background(), binPath, args...)
		cmd.Env = envSlice
		if rc.CWD != "" {
			cmd.Dir = rc.CWD
		}
	}

	// Graceful termination
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second

	// Prepare the control endpoint before starting the child. Once the PTY has
	// started, every subsequent failure path has to terminate and reap an
	// untrusted process. Binding the socket and durably creating its credentials
	// first makes endpoint setup atomic and prevents a permissions or filesystem
	// error from leaving an unreachable agent running in the background.
	lis, err := s.prepareEndpoint()
	if err != nil {
		if sb != nil {
			_ = sb.Destroy()
		}
		return err
	}
	endpointOwnedByServer := false
	defer func() {
		if !endpointOwnedByServer {
			s.closeEndpoint(lis)
		}
	}()

	networkSummary := networkSummaryFromDomains(mergedDomains)
	sess := &Session{
		ID: sessionID, codexRun: codexRun, Agent: rc.Agent, Kind: rc.Kind,
		Command: append([]string(nil), rc.Command...), CWD: rc.CWD,
		Network: networkSummary, RenderedConfig: rc.RenderedConfig,
		StartedAt: time.Now(), idleTimeout: rc.IdleTimeout, Cols: rc.Cols, Rows: rc.Rows,
		replay: newReplayBuffer(rc.Agent), vterm: NewVTerm(int(rc.Cols), int(rc.Rows)),
		vtermCh: make(chan vtermMsg, 256), useVTE: rc.VTE, sb: sb, cmd: cmd,
		done: make(chan struct{}), ptyReaderDone: make(chan struct{}), ptyStop: make(chan struct{}), ptyReaped: make(chan struct{}), vtermStop: make(chan struct{}), vtermDone: make(chan struct{}), debug: rc.Debug, audit: rc.Audit,
	}
	captureHome := home
	processStarted := make(chan struct{})
	startupComplete := false
	s.runTurns = s.sessionRunTurns(sess, captureHome, rc.ProviderSessionID)
	s.runTurns.backend.Started = processStarted
	kill := s.runTurns.backend.Kill
	s.runTurns.backend.Kill = func() ([]RunDescendant, error) {
		<-processStarted
		if sess.PID == 0 {
			return nil, nil
		}
		return kill()
	}
	defer func() {
		if !startupComplete {
			close(processStarted)
			s.runTurns.stopActive()
			_ = sess.vterm.Close()
			if sb != nil {
				if err := sb.Destroy(); err != nil {
					log.Printf("egg: destroy sandbox after startup failure: %v", err)
				}
			}
		}
	}()
	if rc.InitialRun != nil {
		if err := s.runTurns.startInitialCodex(*rc.InitialRun); err != nil {
			return fmt.Errorf("reserve initial native turn: %w", err)
		}
	}

	size := &pty.Winsize{Cols: uint16(rc.Cols), Rows: uint16(rc.Rows)}
	ptmx, slave, err := startSessionPTY(cmd, size)
	if err != nil {
		if sb != nil {
			if destroyErr := sb.Destroy(); destroyErr != nil {
				log.Printf("egg: destroy sandbox after PTY failure: %v", destroyErr)
			}
		}
		// Detect namespace creation failures that race with or otherwise slip
		// past the capability probe. Name the actual failed outer operation and
		// let the sandbox package provide platform-specific (including WSL2)
		// guidance rather than guessing at a security profile.
		if strings.Contains(err.Error(), "operation not permitted") || strings.Contains(err.Error(), "permission denied") {
			return fmt.Errorf("start sandboxed PTY with user/mount/PID/network namespaces: %v. %s", err, sandbox.CapabilityFailureHelp())
		}
		return fmt.Errorf("start pty: %v", err)
	}
	if s.permissionStarted != nil {
		s.permissionStarted <- cmd.Process.Pid
	}
	cancellableInput, err := s.prepareSessionPTYInput(ptmx, rc, codexRun)
	if err != nil {
		_ = ptmx.Close()
		_ = slave.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if sb != nil {
			_ = sb.Destroy()
		}
		return fmt.Errorf("prepare cancellable PTY input: %w", err)
	}

	// Apply post-start hooks (rlimits on Linux)
	if sb != nil {
		if psErr := sb.PostStart(cmd.Process.Pid); psErr != nil {
			log.Printf("egg: sandbox post-start warning: %v", psErr)
		}
	}

	sess.PID, sess.processGroupID = cmd.Process.Pid, cmd.Process.Pid
	sess.ptmx, sess.nonblockInput, sess.ptySlave = ptmx, cancellableInput, slave

	// Set up input auditor if audit is enabled
	if rc.Audit {
		auditPath := filepath.Join(s.dir, "audit.log")
		auditor, auditErr := newInputAuditor(auditPath)
		if auditErr != nil {
			log.Printf("egg: audit log failed: %v", auditErr)
		} else {
			sess.auditor = auditor
			log.Printf("egg: audit enabled → %s", auditPath)
		}
	}

	s.mu.Lock()
	s.session = sess
	s.mu.Unlock()

	log.Printf("egg: session %s kind=%s agent=%s command=%q pid=%d network=%s fs=%d", sessionID, rc.Kind, rc.Agent, rc.Command, cmd.Process.Pid, networkSummary, len(rc.FS))

	// The agent's own terminal title labels the session in browser lists.
	sess.vterm.OnTitle(func(title string) {
		if err := WriteSessionTitle(s.dir, title); err != nil {
			log.Printf("egg: save session title: %v", err)
		}
	})

	// VTerm async processing goroutine — must start before readPTY
	go func() { defer close(sess.vtermDone); runVTermLoop(sess.vterm, sess.vtermCh, sess.vtermStop) }()

	// Read PTY output (with first-byte timing)
	go func() { defer close(sess.ptyReaderDone); s.readPTY(sess) }()

	// Watchdog: if no PTY output within 15s, dump diagnostic info
	go s.startupWatchdog(sess)

	// Idle timeout self-termination (safety net if wing dies)
	if sess.idleTimeout > 0 {
		go s.idleWatchdog(sess)
	}

	// Periodic chat history capture (runs outside sandbox, on host filesystem)
	providerIdentityVerified := rc.Agent != "claude" || rc.ProviderSessionID != ""
	if profile := Profile(rc.Agent); profile.SessionDir != "" && captureHome != "" && providerIdentityVerified {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := CaptureSessionHistory(rc.Agent, rc.CWD, s.dir, captureHome, sess.StartedAt, rc.ProviderSessionID); err != nil {
						log.Printf("egg: chat capture: %v", err)
					}
				case <-sess.done:
					return
				}
			}
		}()
	}

	// Write session metadata so the wing can read it on reclaim
	metaPath := filepath.Join(s.dir, "egg.meta")
	isolationMode := "outer-boundary"
	if hasSandbox {
		isolationMode = "wingthing-sandbox"
	}
	nativeRun := len(rc.Command) == 0 && (codexRun || (rc.Agent == "claude" && rc.ProviderSessionID != ""))
	metaContent := fmt.Sprintf("agent=%s\nkind=%s\ncommand=%s\ncwd=%s\nnetwork=%s\nisolation=%s\ncols=%d\nrows=%d\nstarted_at=%d\nstarted_at_nanos=%d\nprovider_session_id=%s\nprovider_home=%s\nnative_run=%t\n",
		rc.Agent, rc.Kind, formatCommand(rc.Command), rc.CWD, networkSummary, isolationMode, rc.Cols, rc.Rows, sess.StartedAt.Unix(), sess.StartedAt.UnixNano(), rc.ProviderSessionID, captureHome, nativeRun)
	if rc.InitialRun != nil {
		metaContent += "initial_run_id=" + rc.InitialRun.RunID + "\n"
	}
	if err := atomicWritePrivate(metaPath, []byte(metaContent)); err != nil {
		log.Printf("egg: warning: write meta: %v", err)
	}
	if err := RecordSessionProcessEvent(s.dir, "session_started", "starting", "provider process started; awaiting native readiness"); err != nil {
		log.Printf("egg: persist lifecycle startup: %v", err)
	}

	s.grpcServer = grpc.NewServer(
		grpc.ChainUnaryInterceptor(recoveryUnary, s.authUnary),
		grpc.ChainStreamInterceptor(recoveryStream, s.authStream),
	)
	pb.RegisterEggServer(s.grpcServer, s)
	RegisterRunTurnRPC(s.grpcServer, s)
	registerPermissionRPC(s.grpcServer, s)

	log.Printf("egg: serving on %s (pid %d)", lis.Addr(), os.Getpid())

	// Wait for process exit in background
	snapshotOwnedByProcess = true
	go func() {
		exitCode := reapSession(sess, cmd)
		configSnap.Restore()
		if sess.sb != nil {
			if diagPath := sess.sb.DiagLog(); diagPath != "" {
				if data, readErr := os.ReadFile(diagPath); readErr == nil && len(data) > 0 {
					logsDir := filepath.Join(filepath.Dir(filepath.Dir(s.dir)), "logs")
					if err := os.MkdirAll(logsDir, 0o700); err != nil {
						log.Printf("egg: create diagnostic log directory: %v", err)
					} else if err := atomicWritePrivate(filepath.Join(logsDir, sessionID+".deny_init.log"), data); err != nil {
						log.Printf("egg: preserve sandbox diagnostic: %v", err)
					}
				} else if readErr != nil {
					log.Printf("egg: read sandbox diagnostic: %v", readErr)
				}
			}
			if tracePath := sess.sb.TraceLog(); tracePath != "" {
				if data, readErr := os.ReadFile(tracePath); readErr == nil && len(data) > 0 {
					logsDir := filepath.Join(filepath.Dir(filepath.Dir(s.dir)), "logs")
					if len(data) > 10*1024*1024 {
						data = data[len(data)-10*1024*1024:]
					}
					if err := os.MkdirAll(logsDir, 0o700); err != nil {
						log.Printf("egg: create trace log directory: %v", err)
					} else if err := atomicWritePrivate(filepath.Join(logsDir, sessionID+".strace.log"), data); err != nil {
						log.Printf("egg: preserve sandbox trace: %v", err)
					}
				} else if readErr != nil {
					log.Printf("egg: read sandbox trace: %v", readErr)
				}
			}
			if err := sess.sb.Destroy(); err != nil {
				log.Printf("egg: destroy sandbox: %v", err)
			}
		}
		// Tear down the namespace bridge before releasing the host proxy's
		// loopback port. Otherwise a local process can win the brief port-reuse
		// race and receive connections from a still-live sandbox relay.
		if domainProxy != nil {
			domainProxy.Close()
		}

		// Final chat history capture (gets the complete conversation)
		if profile := Profile(rc.Agent); profile.SessionDir != "" && captureHome != "" && providerIdentityVerified {
			if err := CaptureSessionHistory(rc.Agent, rc.CWD, s.dir, captureHome, sess.StartedAt, rc.ProviderSessionID); err != nil {
				log.Printf("egg: final chat capture: %v", err)
			}
		}
		if _, err := ReadSessionLifecycle(s.dir, rc.Agent, rc.CWD, captureHome, rc.ProviderSessionID, true, 0, 1); err != nil {
			log.Printf("egg: final native lifecycle import: %v", err)
		}
		sess.mu.Lock()
		cancelled := sess.cancelled
		sess.mu.Unlock()
		if err := recordSessionProcessExit(s.dir, exitCode, cancelled); err != nil {
			log.Printf("egg: persist lifecycle exit: %v", err)
		}
		// Do not let the egg leave before its accepted run outcome is durable.
		s.runTurns.awaitProcessExit()

		// Give gRPC a moment to send exit_code, then stop
		time.Sleep(500 * time.Millisecond)
		s.grpcServer.GracefulStop()
	}()

	startupComplete = true
	close(processStarted)
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.grpcServer.Serve(lis)
	}()
	endpointOwnedByServer = true

	select {
	case <-ctx.Done():
		s.shutdown()
		return ctx.Err()
	case err := <-errCh:
		if err != nil {
			s.shutdown()
		} else {
			s.cleanup()
		}
		return err
	}
}

// ValidateProtectedWriteTargetBoundary refuses a protected set that no sandbox policy
// will enforce. It is an early, typed refusal only; overlap enforcement happens
// against the final emitted policy in sandbox.New.
func ValidateProtectedWriteTargetBoundary(targets []string, hasSandbox bool) error {
	if len(targets) == 0 {
		return nil
	}
	if err := sandbox.ValidateProtectedWriteTargets(targets); err != nil {
		return err
	}
	if !hasSandbox {
		return &sandbox.ProtectedWriteTargetError{Reason: "outer-boundary mode has no sandbox policy to enforce protected write targets; refusing nonempty protected set"}
	}
	return nil
}

// installBrowserBridge creates the session's browser request file and open
// shims and points BROWSER and PATH at them.
func installBrowserBridge(envMap map[string]string, sessionDir, browserRequestsPath, shimDir string) error {
	browserRequests, err := os.OpenFile(browserRequestsPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create browser request file: %w", err)
	}
	if err := browserRequests.Close(); err != nil {
		return fmt.Errorf("close browser request file: %w", err)
	}
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		return fmt.Errorf("create browser shim directory: %w", err)
	}
	shimScript := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$WT_SESSION_DIR/browser-requests\"\n"
	shimPath := filepath.Join(shimDir, "wt-browser")
	if err := os.WriteFile(shimPath, []byte(shimScript), 0o755); err != nil {
		return fmt.Errorf("write browser shim: %w", err)
	}
	if err := installBrowserShimAlias(shimDir, "open", shimScript); err != nil {
		return fmt.Errorf("link open browser shim: %w", err)
	}
	if err := installBrowserShimAlias(shimDir, "xdg-open", shimScript); err != nil {
		return fmt.Errorf("link xdg-open browser shim: %w", err)
	}
	envMap["BROWSER"] = "wt-browser"
	envMap["WT_SESSION_DIR"] = sessionDir
	if path, ok := envMap["PATH"]; ok {
		envMap["PATH"] = shimDir + ":" + path
	} else {
		envMap["PATH"] = shimDir + ":/usr/bin:/bin"
	}
	return nil
}

func installBrowserShimAlias(dir, name, script string) error {
	path := filepath.Join(dir, name)
	if config.Channel() == "preview" {
		// Preview's state preflight rejects artifact aliases. These tiny
		// generated wrappers must be regular files so inspection/restart works.
		return os.WriteFile(path, []byte(script), 0755)
	}
	return os.Symlink("wt-browser", path)
}

// sandboxAllowedSockets converts already-filtered endpoint environment into
// explicit Seatbelt exceptions. SSH_AUTH_SOCK reaches envMap only when the egg
// deliberately opted in (shared-host policy strips it unconditionally), but a
// macOS proxy profile still starts with deny network* and therefore needs the
// live Unix socket named separately.
func sandboxAllowedSockets(toolSocket string, envMap map[string]string) []string {
	var sockets []string
	if toolSocket != "" {
		sockets = append(sockets, toolSocket)
	}

	sshSocket := strings.TrimSpace(envMap["SSH_AUTH_SOCK"])
	if sshSocket == "" || !filepath.IsAbs(sshSocket) {
		return sockets
	}
	sshSocket = filepath.Clean(sshSocket)
	if resolved, err := filepath.EvalSymlinks(sshSocket); err == nil {
		sshSocket = resolved
	}
	info, err := os.Stat(sshSocket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return sockets
	}
	for _, existing := range sockets {
		if existing == sshSocket {
			return sockets
		}
	}
	return append(sockets, sshSocket)
}

// prepareEndpoint creates the local control endpoint as one transaction. It is
// deliberately called before the PTY starts, so any failure here is guaranteed
// not to strand an agent process with no way to attach or terminate it.
func (s *Server) prepareEndpoint() (net.Listener, error) {
	sockPath := filepath.Join(s.dir, "egg.sock")
	if err := ValidateSocketPath(sockPath); err != nil {
		return nil, err
	}
	tokenPath := filepath.Join(s.dir, "egg.token")
	pidPath := filepath.Join(s.dir, "egg.pid")

	if err := os.Remove(sockPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	fail := func(step string, err error) (net.Listener, error) {
		s.closeEndpoint(lis)
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		return fail("secure socket", err)
	}
	if err := os.WriteFile(tokenPath, []byte(s.token), 0o600); err != nil {
		return fail("write token", err)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return fail("write pid", err)
	}
	if os.Getenv("WT_EGG_LAUNCH_GUARD_FD") == "3" {
		_ = syscall.Close(3)
		_ = os.Unsetenv("WT_EGG_LAUNCH_GUARD_FD")
	}
	s.listener = lis
	return lis, nil
}

func (s *Server) closeEndpoint(lis net.Listener) {
	if lis != nil {
		_ = lis.Close()
	}
	_ = os.Remove(filepath.Join(s.dir, "egg.sock"))
	_ = os.Remove(filepath.Join(s.dir, "egg.token"))
	_ = os.Remove(filepath.Join(s.dir, "egg.pid"))
}

func runConfigPolicy(rc RunConfig) *EggConfig {
	policy := &EggConfig{
		FS: rc.FS,
		Network: NetworkField{
			Domains: rc.Network, LocalPorts: rc.LocalPorts,
			Mode: rc.NetworkMode, AgentDomains: rc.AgentDomains,
		},
		Resources: EggResources{MaxFDs: rc.MaxFDs, MaxPids: rc.PidLimit},
		Trace:     rc.Trace,

		RoostPolicyPaths: append([]string(nil), rc.RoostPolicyPaths...),
	}
	if rc.OuterBoundary {
		policy.Env = EnvField{"*"}
	}
	if rc.CPULimit > 0 {
		policy.Resources.CPU = rc.CPULimit.String()
	}
	if rc.MemLimit > 0 {
		policy.Resources.Memory = strconv.FormatUint(rc.MemLimit, 10)
	}
	return policy
}

func (s *Server) shutdown() {
	log.Println("egg: shutting down...")
	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	if sess != nil && sess.cmd != nil && sess.cmd.Process != nil {
		sess.mu.Lock()
		sess.cancelled = true
		sess.mu.Unlock()
		if err := sess.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			log.Printf("egg: signal session during shutdown: %v", err)
		}
		time.Sleep(3 * time.Second)
		if err := sess.cmd.Process.Signal(syscall.Signal(0)); err == nil {
			if err := sess.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				log.Printf("egg: kill session during shutdown: %v", err)
			}
		}
		if sess.sb != nil {
			if err := sess.sb.Destroy(); err != nil {
				log.Printf("egg: destroy sandbox during shutdown: %v", err)
			}
		}
	}
	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
	}
	s.cleanup()
}

func (s *Server) cleanup() {
	// Preserve egg.log to persistent log dir before removing the session directory.
	// Logs are not audits — always keep them so `wt support` can capture crash reasons.
	s.preserveEggLog()

	for _, name := range []string{"egg.sock", "egg.token", "egg.pid", claudeLifecycleSettingsFile} {
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !os.IsNotExist(err) {
			log.Printf("egg: remove %s during cleanup: %v", name, err)
		}
	}
	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	// Keep session dir if audit recordings or chat history exist
	hasAudit := sess != nil && sess.audit
	if !hasAudit && !HasRetainedSessionData(s.dir) {
		if err := os.RemoveAll(s.dir); err != nil {
			log.Printf("egg: remove session directory: %v", err)
		}
	}
}

// preserveEggLog copies the session's egg.log to ~/.wingthing/logs/<session-id>.log,
// pruning old logs to keep at most 20.
func (s *Server) preserveEggLog() {
	src := filepath.Join(s.dir, "egg.log")
	data, err := os.ReadFile(src)
	if err != nil || len(data) == 0 {
		return
	}
	logsDir := filepath.Join(filepath.Dir(filepath.Dir(s.dir)), "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		log.Printf("egg: create persistent log directory: %v", err)
		return
	}
	sessionID := filepath.Base(s.dir)
	dst := filepath.Join(logsDir, sessionID+".log")
	if err := atomicWritePrivate(dst, data); err != nil {
		log.Printf("egg: preserve log: %v", err)
		return
	}

	// Prune: keep most recent 20 logs
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		log.Printf("egg: list persistent logs: %v", err)
		return
	}
	type persistentLog struct {
		name    string
		modTime time.Time
	}
	logs := make([]persistentLog, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".log" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			log.Printf("egg: stat persistent log %s: %v", entry.Name(), err)
			continue
		}
		logs = append(logs, persistentLog{name: entry.Name(), modTime: info.ModTime()})
	}
	if len(logs) <= 20 {
		return
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].modTime.Before(logs[j].modTime) })
	for _, entry := range logs[:len(logs)-20] {
		if err := os.Remove(filepath.Join(logsDir, entry.name)); err != nil && !os.IsNotExist(err) {
			log.Printf("egg: prune persistent log %s: %v", entry.name, err)
		}
	}
}

// startSessionPTY retains the slave until the reaped child's queued output is read.
func startSessionPTY(cmd *exec.Cmd, size *pty.Winsize) (*os.File, *os.File, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, nil, err
	}
	if err = pty.Setsize(master, size); err == nil {
		if cmd.Stdin == nil {
			cmd.Stdin = slave
		}
		if cmd.Stdout == nil {
			cmd.Stdout = slave
		}
		if cmd.Stderr == nil {
			cmd.Stderr = slave
		}
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
		err = cmd.Start()
	}
	if err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

// reapSession waits for the child and publishes its exit.
func reapSession(sess *Session, cmd *exec.Cmd) int {
	exitCode := 0
	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	if sess.ptyReaped != nil {
		close(sess.ptyReaped)
	}
	// The child is reaped, but descendants may still have the slave open.
	// Keep the reader and its consumer alive until EOF, with a bounded cutoff.
	if sess.ptyDraining != nil {
		close(sess.ptyDraining)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-sess.ptyReaderDone:
	case <-timer.C:
		log.Printf("egg: session %s PTY drain timed out; forcing cutoff", sess.ID)
		close(sess.ptyStop)
		if sess.ptyCutoff != nil {
			close(sess.ptyCutoff)
		}
		if err := sess.ptmx.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("egg: close PTY: %v", err)
		}
		<-sess.ptyReaderDone
	}
	if err := sess.ptmx.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		log.Printf("egg: close PTY: %v", err)
	}
	if sess.ptyClosed != nil {
		close(sess.ptyClosed)
	}
	if sess.vtermStop != nil {
		close(sess.vtermStop)
		<-sess.vtermDone
	}
	sess.mu.Lock()
	sess.exitCode = exitCode
	sess.mu.Unlock()
	close(sess.done)
	log.Printf("egg: session %s exited with code %d", sess.ID, exitCode)
	return exitCode
}

func (s *Server) readPTY(sess *Session) {
	if sess.auditor != nil {
		defer sess.auditor.Close()
	}
	defer func() {
		if sess.ptySlave != nil {
			_ = sess.ptySlave.Close()
		}
	}()
	var debugFile *os.File
	if sess.debug {
		path := "/tmp/wt-pty-" + sess.Agent + "-" + sess.ID + ".bin"
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			log.Printf("egg: debug: cannot open %s: %v", path, err)
		} else {
			debugFile = f
			defer func() {
				if err := f.Close(); err != nil {
					log.Printf("egg: close PTY debug file: %v", err)
				}
			}()
			log.Printf("egg: debug: writing raw PTY output to %s", path)
		}
	}

	// PTY stream audit: gzipped V2 varint delta format for replay
	if sess.audit {
		path := filepath.Join(s.dir, "audit.pty.gz")
		f, gw, err := createPTYAudit(path, sess.Cols, sess.Rows)
		if err != nil {
			log.Printf("egg: audit pty recording failed: %v", err)
		} else {
			sess.auditMu.Lock()
			sess.auditWriter = gw
			sess.auditFile = f
			sess.auditStart = sess.StartedAt
			sess.auditMu.Unlock()
			defer func() {
				sess.auditMu.Lock()
				sess.auditWriter = nil
				sess.auditFile = nil
				sess.auditMu.Unlock()
				if err := gw.Close(); err != nil {
					log.Printf("egg: close PTY audit compressor: %v", err)
				}
				if err := f.Sync(); err != nil {
					log.Printf("egg: sync PTY audit: %v", err)
				}
				if err := f.Close(); err != nil {
					log.Printf("egg: close PTY audit: %v", err)
				}
			}()
		}
	}

	if sess.ptyReadGate != nil {
		<-sess.ptyReadGate
	}
	buf := make([]byte, 4096)
	firstByte := true
	for {
		raw, err := sess.ptmx.SyscallConn()
		if err != nil {
			return
		}
		var n int
		var readErr error
		if err = raw.Control(func(fd uintptr) { n, readErr = unix.Read(int(fd), buf) }); err == nil {
			err = readErr
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) {
			if sess.ptySlave != nil && sess.ptyReaped != nil {
				select {
				case <-sess.ptyReaped:
					_ = sess.ptySlave.Close()
					sess.ptySlave = nil
				default:
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			err = waitPTYReady(ctx, sess.ptmx, unix.POLLIN)
			cancel()
			if err == nil || errors.Is(err, context.DeadlineExceeded) {
				continue
			}
		}
		if n == 0 && err == nil {
			return
		}
		if n > 0 {
			if firstByte {
				log.Printf("egg: first PTY output from pid %d after %s (%d bytes)", sess.PID, time.Since(sess.StartedAt).Round(time.Millisecond), n)
				firstByte = false
			}
			data := make([]byte, n)
			copy(data, buf[:n])
			sess.replay.Write(data)
			sess.mu.Lock()
			sess.lastOutput = time.Now()
			sess.mu.Unlock()
			if debugFile != nil {
				if _, err := debugFile.Write(data); err != nil {
					log.Printf("egg: write PTY debug file: %v", err)
					debugFile = nil
				}
			}
			sess.writeAuditFrame(0, data)
			offset := sess.replay.WritePosition()
			select {
			case sess.vtermCh <- vtermMsg{data: data, offset: offset}:
			case <-sess.ptyStop:
				return
			case <-sess.done:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func createPTYAudit(path string, cols, rows uint32) (*os.File, *gzip.Writer, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".audit-pty-*.tmp")
	if err != nil {
		return nil, nil, err
	}
	temporaryPath := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return nil, nil, err
	}
	gw := gzip.NewWriter(f)
	if _, err := gw.Write([]byte("WTA2")); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := writeVarint(gw, uint64(cols)); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := writeVarint(gw, uint64(rows)); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := gw.Flush(); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := f.Sync(); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	committed = true
	return f, gw, nil
}

// writeAuditFrame writes a V2 audit frame (delta_ms, frame_type, data_len, data).
func (sess *Session) writeAuditFrame(frameType uint64, data []byte) {
	sess.auditMu.Lock()
	defer sess.auditMu.Unlock()
	if sess.auditWriter == nil {
		return
	}
	ms := uint64(time.Since(sess.auditStart).Milliseconds())
	delta := ms - sess.auditLastMS
	sess.auditLastMS = ms
	if err := writeVarint(sess.auditWriter, delta); err != nil {
		sess.failAuditLocked(err)
		return
	}
	if err := writeVarint(sess.auditWriter, frameType); err != nil {
		sess.failAuditLocked(err)
		return
	}
	if err := writeVarint(sess.auditWriter, uint64(len(data))); err != nil {
		sess.failAuditLocked(err)
		return
	}
	if _, err := sess.auditWriter.Write(data); err != nil {
		sess.failAuditLocked(err)
		return
	}
	sess.auditFrames++
	if sess.auditFrames%100 == 0 {
		if err := sess.auditWriter.Flush(); err != nil {
			sess.failAuditLocked(err)
			return
		}
		if sess.auditFile != nil {
			if err := sess.auditFile.Sync(); err != nil {
				sess.failAuditLocked(err)
			}
		}
	}
}

func (sess *Session) failAuditLocked(err error) {
	if sess.auditErr == nil {
		sess.auditErr = err
		log.Printf("egg: PTY audit recording stopped after write failure: %v", err)
	}
	sess.auditWriter = nil
}

// writeAuditResize writes a resize event to the audit stream.
func (sess *Session) writeAuditResize(cols, rows uint32) {
	var buf [20]byte
	n := binary.PutUvarint(buf[:], uint64(cols))
	n += binary.PutUvarint(buf[n:], uint64(rows))
	sess.writeAuditFrame(1, buf[:n])
}

// writeVarint writes a protobuf-style unsigned varint.
func writeVarint(w io.Writer, v uint64) error {
	var buf [10]byte
	n := binary.PutUvarint(buf[:], v)
	_, err := w.Write(buf[:n])
	return err
}

// Kill terminates the session.
func (s *Server) Kill(ctx context.Context, req *pb.KillRequest) (*pb.KillResponse, error) {
	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	if sess == nil {
		return nil, status.Error(codes.NotFound, "no session")
	}
	sess.mu.Lock()
	sess.cancelled = true
	sess.mu.Unlock()
	if s.runTurns != nil {
		s.runTurns.stopActive()
	}
	if err := terminateSession(ctx, sess, 3*time.Second); err != nil {
		return nil, status.Errorf(codes.Internal, "terminate session: %v", err)
	}
	return &pb.KillResponse{}, nil
}

const sessionKillWait = 2 * time.Second

// Give cooperative processes a grace period, then kill the entire owned group.
// Cancellation also escalates: it must not strand a TERM-ignoring provider.
// Even callers without a deadline get a bounded wait for cmd.Wait and group
// termination; a stuck reaper or surviving member is an error, never success.
func terminateSession(ctx context.Context, sess *Session, grace time.Duration) error {
	if sess == nil || sess.cmd == nil || sess.cmd.Process == nil {
		return nil
	}

	// Capture ownership while the leader is still present. Its descendants
	// keep the same group after Wait reaps the leader.
	pgid := sessionOwnedGroupID(sess)
	if err := signalSessionGroup(sess, pgid, syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("signal: %w", err)
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-sess.done:
	case <-ctx.Done():
	case <-timer.C:
	}

	if err := signalSessionGroup(sess, pgid, syscall.SIGKILL); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errors.Join(ctx.Err(), fmt.Errorf("kill after %s grace period: %w", grace, err))
	}
	// Reaping must continue even if the RPC context was cancelled. The normal
	// cmd.Wait goroutine owns the child; never call Wait a second time here.
	waitCtx, cancel := context.WithTimeout(context.Background(), sessionKillWait)
	defer cancel()
	waitErr := waitSessionTermination(waitCtx, sess.done, pgid)
	return errors.Join(ctx.Err(), waitErr)
}

func waitSessionTermination(ctx context.Context, done <-chan struct{}, pgid int) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		reaped := false
		select {
		case <-done:
			reaped = true
		default:
		}
		live := false
		if pgid != 0 {
			var err error
			live, err = sessionProcessGroupAlive(ctx, pgid)
			if err != nil {
				// The bounded wait can expire during the process inventory.
				// Preserve its deadline/cancellation and the reaper result;
				// unavailable inventory must never imply an empty group.
				if ctx.Err() != nil {
					return fmt.Errorf("session did not terminate after SIGKILL (child reaped=%t, group inventory unverified): %w", reaped, errors.Join(ctx.Err(), err))
				}
				return err
			}
		}
		if reaped && !live {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("session did not terminate after SIGKILL (child reaped=%t, live group members=%t): %w", reaped, live, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Resize changes the terminal dimensions.
func (s *Server) Resize(ctx context.Context, req *pb.ResizeRequest) (*pb.ResizeResponse, error) {
	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	if sess == nil {
		return nil, status.Error(codes.NotFound, "no session")
	}
	if err := validatePTYSize(req.Cols, req.Rows); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.exclusiveInput {
		if err := s.inputLease.resize(ctx, req.AttachmentId, req.InputEpoch, req.AttachmentToken, func(ctx context.Context) error { return s.resizeSession(ctx, sess, req.Rows, req.Cols) }); err != nil {
			return nil, err
		}
		return &pb.ResizeResponse{}, nil
	}
	if err := s.resizeSession(ctx, sess, req.Rows, req.Cols); err != nil {
		return nil, err
	}
	return &pb.ResizeResponse{}, nil
}

func (s *Server) resizeSession(ctx context.Context, sess *Session, rows, cols uint32) error {
	sess.resizeOnce.Do(func() { sess.resizeGate = make(chan struct{}, 1) })
	select {
	case sess.resizeGate <- struct{}{}:
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	case <-sess.done:
		return status.Error(codes.Unavailable, "session has ended")
	}
	defer func() { <-sess.resizeGate }()
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	select {
	case <-sess.done:
		return status.Error(codes.Unavailable, "session has ended")
	default:
	}
	// Queue the emulator resize before signalling the child through the PTY.
	// A full queue must not silently discard a change and leave snapshots at
	// the old size while the child redraws at the new one.
	// The decision lets the consumer discard a cancelled or failed resize.
	// Reserve queue space first, then commit only after the PTY accepts the
	// dimensions, before releasing the gate for the next resize.
	decision := make(chan bool, 1)
	select {
	case sess.vtermCh <- vtermMsg{resize: &vtermResize{int(cols), int(rows)}, resizeDecision: decision}:
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	case <-sess.done:
		return status.Error(codes.Unavailable, "session has ended")
	}
	if err := ctx.Err(); err != nil {
		decision <- false
		return status.FromContextError(err).Err()
	}
	select {
	case <-sess.done:
		decision <- false
		return status.Error(codes.Unavailable, "session has ended")
	default:
	}
	size := &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}
	var err error
	if s.exclusiveInput || sess.nonblockInput {
		// os.File.Fd (used by pty.Setsize) can restore blocking mode on Linux.
		var raw syscall.RawConn
		raw, err = sess.ptmx.SyscallConn()
		if err == nil {
			var resizeErr error
			err = raw.Control(func(fd uintptr) {
				resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: uint16(rows), Col: uint16(cols)})
			})
			err = errors.Join(err, resizeErr)
		}
	} else {
		err = pty.Setsize(sess.ptmx, size)
	}
	if err != nil {
		decision <- false
		return status.Errorf(codes.Internal, "resize PTY: %v", err)
	}
	decision <- true
	if sess.replay != nil {
		sess.replay.Resized()
	}
	sess.writeAuditResize(cols, rows)
	if err := s.updateMetaDimensions(cols, rows); err != nil {
		log.Printf("egg: update terminal metadata: %v", err)
	}
	return nil
}

func (s *Server) Status(ctx context.Context, req *pb.StatusRequest) (*pb.StatusResponse, error) {
	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	if sess == nil {
		return nil, status.Error(codes.NotFound, "no session")
	}
	st := sess.replay.Stats()
	lease := s.inputLease.info(nil)
	idleSec := int64(sess.idleDuration().Seconds())
	return &pb.StatusResponse{
		SessionId:      sess.ID,
		Agent:          sess.Agent,
		BufferBytes:    int64(st.BufSize),
		TotalWritten:   st.Written,
		TotalTrimmed:   st.Trimmed,
		Readers:        int32(st.Readers),
		UptimeSeconds:  int64(time.Since(sess.StartedAt).Seconds()),
		RenderedConfig: sess.RenderedConfig,
		IdleSeconds:    idleSec,
		WriterId:       lease.WriterId, WriterOwner: lease.WriterOwner, InputEpoch: lease.InputEpoch,
		ProcessPid: int32(sess.PID), NativeTerminal: true,
	}, nil
}

// Session implements the bidirectional PTY I/O stream.
func (s *Server) Session(stream pb.Egg_SessionServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}

	s.mu.RLock()
	sess := s.session
	s.mu.RUnlock()
	if sess == nil {
		return status.Error(codes.NotFound, "no session")
	}

	sessionID := msg.SessionId
	if options := msg.AttachOptions; options != nil {
		if len(options.Owner) > 128 {
			return status.Error(codes.InvalidArgument, "attachment owner label must be at most 128 bytes")
		}
		if options.ReadOnly && (options.Claim || options.Takeover || options.Rows != 0 || options.Cols != 0) {
			return status.Error(codes.PermissionDenied, "read-only attachment cannot claim, take over, or resize")
		}
		if options.Rows != 0 || options.Cols != 0 {
			if err := validatePTYSize(options.Cols, options.Rows); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
		}
	}
	readOnly := msg.AttachOptions.GetReadOnly()
	var attachment *inputAttachment
	if s.exclusiveInput {
		attachment = s.inputLease.register(msg.AttachOptions)
		defer s.inputLease.release(attachment)
		if options := msg.AttachOptions; options != nil && (options.Claim || options.Takeover) {
			if err := s.inputLease.claim(attachment, options.Takeover); err != nil {
				return err
			}
		}
	}
	if options := msg.AttachOptions; options != nil && options.Rows != 0 {
		resize := func(ctx context.Context) error { return s.resizeSession(ctx, sess, options.Rows, options.Cols) }
		if s.exclusiveInput {
			if err := s.inputLease.mutation(stream.Context(), attachment, resize); err != nil {
				return err
			}
		} else if err := resize(stream.Context()); err != nil {
			return err
		}
	}
	// Pin replay during snapshot acquisition. Once the snapshot is copied,
	// advance the cursor to its end before sending it.
	cursor := sess.replay.Register(0)
	defer sess.replay.Unregister(cursor)
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	var snapshot []byte
	var startOffset int64
	native := msg.AttachOptions.GetNativeTerminal()
	var browser browserPresentation
	present := func(data []byte) []byte {
		if native {
			return data
		}
		return browser.write(data)
	}

	if msg.GetAttach() {
		// Full replay as first message, then cursor starts after snapshot.
		if sess.useVTE && sess.vterm != nil {
			fenceCh := make(chan vtermFenceResult, 1)
			select {
			case sess.vtermCh <- vtermMsg{fence: fenceCh}:
				select {
				case result := <-fenceCh:
					snapshot = result.Snapshot
					startOffset = result.Offset
					if snapshot == nil {
						snapshot, startOffset = sess.replay.AttachmentSnapshot()
					}
				case <-cursor.gap:
					return errReplayGap
				case <-ctx.Done():
					return ctx.Err()
				case <-sess.done:
					snapshot, startOffset = sess.replay.AttachmentSnapshot()
				case <-time.After(5 * time.Second):
					log.Printf("egg: vterm fence timeout, falling back to replay")
					snapshot, startOffset = sess.replay.AttachmentSnapshot()
				}
			case <-cursor.gap:
				return errReplayGap
			case <-ctx.Done():
				return ctx.Err()
			case <-sess.done:
				snapshot, startOffset = sess.replay.AttachmentSnapshot()
			case <-time.After(5 * time.Second):
				log.Printf("egg: vterm fence enqueue timeout, falling back to replay")
				snapshot, startOffset = sess.replay.AttachmentSnapshot()
			}
		} else {
			snapshot, startOffset = sess.replay.AttachmentSnapshot()
		}
	} else {
		// Non-attach (initial session): start cursor at current position.
		startOffset = sess.replay.WritePosition()
	}

	sess.replay.mu.Lock()
	cursor.offset = startOffset
	advanced := sess.replay.advanced
	sess.replay.advanced = make(chan struct{})
	sess.replay.mu.Unlock()
	close(advanced)

	if msg.GetAttach() {
		first := &pb.SessionMsg{
			SessionId:      sessionID,
			AttachmentInfo: s.inputLease.info(attachment),
			Payload:        &pb.SessionMsg_Output{Output: present(snapshot)},
		}
		// The initial send must finish before live output or input handling.
		// Returning a gap status closes the RPC even when Send is blocked.
		sent := make(chan error, 1)
		go func() { sent <- stream.Send(first) }()
		select {
		case err := <-sent:
			if err != nil {
				return err
			}
		case <-cursor.gap:
			return errReplayGap
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Output goroutine: deliver cursor reads in PTY order.
	go func() {
		for {
			data, wait := sess.replay.ReadAfter(cursor)
			if data != nil {
				if err := stream.Send(&pb.SessionMsg{
					SessionId: sessionID,
					Payload:   &pb.SessionMsg_Output{Output: present(data)},
				}); err != nil {
					return
				}
				continue
			}
			// No new data — wait for buffer write, process exit, or client disconnect.
			select {
			case <-wait:
			case <-sess.done:
				// Drain any remaining data after process exit.
				if data, _ := sess.replay.ReadAfter(cursor); data != nil {
					if err := stream.Send(&pb.SessionMsg{
						SessionId: sessionID,
						Payload:   &pb.SessionMsg_Output{Output: present(data)},
					}); err != nil {
						return
					}
				}
				if !native {
					if tail := browser.finish(); len(tail) > 0 {
						if err := stream.Send(&pb.SessionMsg{SessionId: sessionID, Payload: &pb.SessionMsg_Output{Output: tail}}); err != nil {
							return
						}
					}
				}
				sess.mu.Lock()
				code := sess.exitCode
				sess.mu.Unlock()
				_ = stream.Send(&pb.SessionMsg{
					SessionId: sessionID,
					Payload:   &pb.SessionMsg_ExitCode{ExitCode: int32(code)},
				})
				return
			case <-cursor.gap:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	// Recv may block while an old writer is revoked. Returning from the RPC
	// cancels its output cursor without stopping the session process.
	type incoming struct {
		message *pb.SessionMsg
		err     error
	}
	incomingCh := make(chan incoming)
	go func() {
		for {
			message, err := stream.Recv()
			select {
			case incomingCh <- incoming{message, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var revoked <-chan struct{}
	if attachment != nil {
		revoked = attachment.revoked
	}
	for {
		var msg *pb.SessionMsg
		var err error
		select {
		case item := <-incomingCh:
			msg, err = item.message, item.err
		case <-revoked:
			return status.Error(codes.Aborted, "terminal attachment taken over; attach again to request control")
		case <-cursor.gap:
			return errReplayGap
		case <-ctx.Done():
			return ctx.Err()
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		switch p := msg.Payload.(type) {
		case *pb.SessionMsg_Input:
			if readOnly {
				return status.Error(codes.PermissionDenied, "read-only attachment cannot write")
			}
			writeInput := func(ctx context.Context) error {
				s.inputMu.Lock()
				defer s.inputMu.Unlock()
				sess.mu.Lock()
				sess.lastInput = time.Now()
				sess.mu.Unlock()
				if sess.auditor != nil {
					sess.auditor.Process(p.Input)
				}
				var err error
				if s.exclusiveInput || sess.nonblockInput {
					err = writePTYInput(ctx, sess.ptmx, p.Input)
				} else {
					_, err = sess.ptmx.Write(p.Input)
				}
				if err != nil {
					return status.Errorf(codes.Unavailable, "write PTY input: %v", err)
				}
				return nil
			}
			if s.exclusiveInput {
				if err := s.inputLease.mutation(stream.Context(), attachment, writeInput); err != nil {
					return err
				}
			} else if err := writeInput(stream.Context()); err != nil {
				return err
			}
		case *pb.SessionMsg_Resize:
			if readOnly {
				return status.Error(codes.PermissionDenied, "read-only attachment cannot resize")
			}
			if err := validatePTYSize(p.Resize.Cols, p.Resize.Rows); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
			resize := func(ctx context.Context) error { return s.resizeSession(ctx, sess, p.Resize.Rows, p.Resize.Cols) }
			if s.exclusiveInput {
				if err := s.inputLease.mutation(stream.Context(), attachment, resize); err != nil {
					return err
				}
			} else if err := resize(stream.Context()); err != nil {
				return err
			}
		case *pb.SessionMsg_Detach:
			if p.Detach {
				return nil
			}
		}
	}
}

func validatePTYSize(cols, rows uint32) error {
	if cols == 0 || rows == 0 || cols > 65535 || rows > 65535 {
		return fmt.Errorf("terminal size must be between 1 and 65535 columns and rows")
	}
	return nil
}

func formatCommand(command []string) string {
	quoted := make([]string, 0, len(command))
	for _, arg := range command {
		quoted = append(quoted, strconv.Quote(arg))
	}
	return strings.Join(quoted, " ")
}

// agentCommand returns the command and args for an interactive agent session.
func agentCommand(agentName string, dangerouslySkip bool, resumeSessionID string, extra ...string) (string, []string) {
	name, args, ok := agentpkg.InteractiveInvocation(agentName, dangerouslySkip, resumeSessionID, extra...)
	if !ok {
		return "", nil
	}
	return name, args
}

// sessionCommand resolves what a session actually executes. An explicit Command
// replaces the agent entirely and the session becomes an opaque command;
// AgentArgs extends the agent's own invocation and the session stays an agent
// session, keeping the agent's sandbox profile and resume semantics.
func sessionCommand(rc RunConfig) (string, []string) {
	if len(rc.Command) > 0 {
		return rc.Command[0], append([]string(nil), rc.Command[1:]...)
	}
	return agentCommand(rc.Agent, rc.DangerouslySkipPermissions && !(rc.Agent == "codex" && rc.CodexNativeSandbox), rc.ResumeSessionID, rc.AgentArgs...)
}

// Recovery interceptors
func recoveryUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := make([]byte, 16384)
			n := runtime.Stack(stack, false)
			log.Printf("egg: PANIC in %s: %v\n%s", info.FullMethod, r, stack[:n])
			err = status.Errorf(codes.Internal, "egg panic in %s: %v", info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}

func recoveryStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := make([]byte, 16384)
			n := runtime.Stack(stack, false)
			log.Printf("egg: PANIC in %s: %v\n%s", info.FullMethod, r, stack[:n])
			err = status.Errorf(codes.Internal, "egg panic in %s: %v", info.FullMethod, r)
		}
	}()
	return handler(srv, ss)
}

// Auth interceptors
func (s *Server) authUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := s.checkToken(ctx); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (s *Server) authStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := s.checkToken(ss.Context()); err != nil {
		return err
	}
	return handler(srv, ss)
}

func (s *Server) checkToken(ctx context.Context) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing metadata")
	}
	tokens := md.Get("authorization")
	if len(tokens) == 0 || tokens[0] != s.token {
		return status.Error(codes.Unauthenticated, "invalid token")
	}
	return nil
}

// updateMetaDimensions rewrites egg.meta with updated cols/rows values.
func (s *Server) updateMetaDimensions(cols, rows uint32) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	metaPath := filepath.Join(s.dir, "egg.meta")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "cols=") {
			lines[i] = fmt.Sprintf("cols=%d", cols)
		} else if strings.HasPrefix(line, "rows=") {
			lines[i] = fmt.Sprintf("rows=%d", rows)
		}
	}
	return atomicWritePrivate(metaPath, []byte(strings.Join(lines, "\n")))
}

// installRoot returns the top-level directory under home for a binary path.
// e.g., ~/.bun/install/global/.../bin -> ~/.bun
//       ~/.local/bin               -> ~/.local

// startupWatchdog logs diagnostic info if no PTY output within 15 seconds.
func (s *Server) startupWatchdog(sess *Session) {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()

	select {
	case <-sess.done:
		return
	case <-timer.C:
	}

	// Check if we got any output
	if len(sess.replay.Bytes()) > 0 {
		return // got output, all good
	}

	log.Printf("egg: WATCHDOG: no output from pid %d after 15s — dumping diagnostics", sess.PID)

	// Is the process still alive?
	if sess.cmd != nil && sess.cmd.Process != nil {
		if err := sess.cmd.Process.Signal(syscall.Signal(0)); err != nil {
			log.Printf("egg: WATCHDOG: process %d is DEAD: %v", sess.PID, err)
		} else {
			log.Printf("egg: WATCHDOG: process %d is ALIVE but producing no output", sess.PID)
		}
	}

	// Dump process tree under our PID
	if out, err := exec.Command("ps", "-o", "pid,ppid,stat,wchan,command", "-p", strconv.Itoa(sess.PID)).CombinedOutput(); err == nil {
		log.Printf("egg: WATCHDOG: ps output:\n%s", string(out))
	}

	// On macOS, check for sandbox denials in the unified log
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("log", "show", "--predicate",
			"eventMessage contains \"deny\" AND process == \"sandbox-exec\"",
			"--last", "30s", "--style", "compact").CombinedOutput(); err == nil {
			lines := strings.TrimSpace(string(out))
			if lines != "" && !strings.HasPrefix(lines, "Filtering the log data") {
				log.Printf("egg: WATCHDOG: sandbox denials:\n%s", lines)
			} else {
				log.Printf("egg: WATCHDOG: no sandbox denials in last 30s")
			}
		}
	}

	// Also try to find child processes (sandbox-exec spawns the real process)
	if out, err := exec.Command("pgrep", "-P", strconv.Itoa(sess.PID)).CombinedOutput(); err == nil {
		childPids := strings.TrimSpace(string(out))
		if childPids != "" {
			log.Printf("egg: WATCHDOG: child PIDs of %d: %s", sess.PID, childPids)
			for _, cpid := range strings.Fields(childPids) {
				if out2, err := exec.Command("ps", "-o", "pid,stat,wchan,command", "-p", cpid).CombinedOutput(); err == nil {
					log.Printf("egg: WATCHDOG: child %s:\n%s", cpid, string(out2))
				}
			}
		}
	}

	// Second watchdog at 30s with lsof
	timer2 := time.NewTimer(15 * time.Second)
	defer timer2.Stop()
	select {
	case <-sess.done:
		return
	case <-timer2.C:
	}

	if len(sess.replay.Bytes()) > 0 {
		return
	}

	log.Printf("egg: WATCHDOG: still no output at 30s, checking open files")
	if out, err := exec.Command("lsof", "-p", strconv.Itoa(sess.PID)).CombinedOutput(); err == nil {
		// Just log first 50 lines to avoid spam
		lines := strings.Split(string(out), "\n")
		if len(lines) > 50 {
			lines = lines[:50]
		}
		log.Printf("egg: WATCHDOG: lsof (first 50 lines):\n%s", strings.Join(lines, "\n"))
	}
}

// idleDuration returns how long since the last PTY I/O (input or output).
// If no I/O has occurred, returns time since session start.
func (sess *Session) idleDuration() time.Duration {
	sess.mu.Lock()
	lastIO := sess.lastOutput
	if sess.lastInput.After(lastIO) {
		lastIO = sess.lastInput
	}
	sess.mu.Unlock()
	if lastIO.IsZero() {
		return time.Since(sess.StartedAt)
	}
	return time.Since(lastIO)
}

// idleWatchdog terminates the egg if no PTY I/O for idleTimeout.
// Safety net: if the wing dies, the egg can still self-terminate.
func (s *Server) idleWatchdog(sess *Session) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-sess.done:
			return
		case <-ticker.C:
		}
		idle := sess.idleDuration()
		if idle > sess.idleTimeout {
			log.Printf("egg: idle timeout (%s idle, limit %s) — terminating", idle.Round(time.Second), sess.idleTimeout)
			if err := terminateSession(context.Background(), sess, 5*time.Second); err != nil {
				log.Printf("egg: terminate idle session: %v", err)
			}
			return
		}
	}
}

// networkSummaryFromDomains returns a short description of the network config.
func networkSummaryFromDomains(domains []string) string {
	if len(domains) == 0 {
		return "none"
	}
	for _, d := range domains {
		if d == "*" {
			return "*"
		}
	}
	return strings.Join(domains, ",")
}

func installRoot(binDir, home string) string {
	rel, err := filepath.Rel(home, binDir)
	if err != nil {
		return binDir
	}
	parts := strings.SplitN(rel, string(filepath.Separator), 2)
	return filepath.Join(home, parts[0])
}
