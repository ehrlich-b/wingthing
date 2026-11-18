package egg

// Interactive lifecycle is independent of PTY activity. The journal belongs to
// Wingthing; provider inputs are exact-session native records, never screens.
import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	agentpkg "github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/lineio"
	"github.com/ehrlich-b/wingthing/internal/sandbox"
	"github.com/ehrlich-b/wingthing/internal/sessionrole"

	"golang.org/x/sys/unix"
)

const maxLifecycleRecord = 1 << 20

// Leave room below 512 KiB for AES-GCM, base64 and the tunnel response wrapper.
const maxLifecycleResponse = 350 << 10
const maxLifecycleEvent = 128 << 10

type SessionEvent struct {
	Report            *SessionReport  `json:"report,omitempty"`
	Sequence          int64           `json:"sequence"`
	Type              string          `json:"type"`
	Source            string          `json:"source"`
	State             string          `json:"state,omitempty"`
	Role              string          `json:"role,omitempty"`
	Text              string          `json:"text,omitempty"`
	Raw               json.RawMessage `json:"raw,omitempty"`
	ProviderSessionID string          `json:"provider_session_id,omitempty"`
	TurnID            string          `json:"turn_id,omitempty"`
	Timestamp         string          `json:"timestamp,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	Truncated         bool            `json:"truncated,omitempty"`
	// Native record length, or serialized event length for legacy journal rows.
	OriginalBytes int64 `json:"original_bytes,omitempty"`
	ExitCode      *int  `json:"exit_code,omitempty"`
	// Import positions are persisted with each event in the same transaction.
	// This prevents duplicates if the reader or wing exits between imports.
	SourceKey    string `json:"source_key,omitempty"`
	SourceOffset int64  `json:"source_offset,omitempty"`
}

type SessionView struct {
	ReportCursor      int64          `json:"report_cursor,omitempty"`
	Report            *SessionReport `json:"report,omitempty"`
	ReportedAt        string         `json:"reported_at,omitempty"`
	SessionID         string         `json:"session_id"`
	Agent             string         `json:"agent"`
	ProviderSessionID string         `json:"provider_session_id,omitempty"`
	State             string         `json:"state"`
	Status            string         `json:"status"`
	StateSource       string         `json:"state_source"`
	StateCursor       int64          `json:"state_cursor"`
	StateObservedAt   string         `json:"state_observed_at,omitempty"`
	Reason            string         `json:"reason,omitempty"`
	Ready             bool           `json:"ready"`
	ProcessAlive      bool           `json:"process_alive"`
	// Cursor is the last delivered event, not the journal head when paginated.
	Cursor         int64          `json:"cursor"`
	HeadCursor     int64          `json:"head_cursor"`
	HasMore        bool           `json:"has_more"`
	SourceComplete bool           `json:"source_complete"` // false when native hooks/transcript import has not reached its source head
	Events         []SessionEvent `json:"events"`
}

type lifecycleJournal struct {
	readBudget        *lineio.ReadBudget
	root              *os.Root
	lock, file        *os.File
	events            []SessionEvent
	transcriptPending bool
	hooksPending      bool
}

func openLifecycleJournal(dir string) (*lifecycleJournal, error) {
	return openLifecycleJournalWithLock(dir, unix.LOCK_EX)
}

func openLifecycleJournalWithLock(dir string, lockFlags int, budgets ...*lineio.ReadBudget) (*lifecycleJournal, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	j := &lifecycleJournal{root: root}
	if len(budgets) > 0 {
		j.readBudget = budgets[0]
	}
	fail := func(err error) (*lifecycleJournal, error) { j.close(); return nil, err }
	j.lock, err = root.OpenFile("lifecycle.lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return fail(err)
	}
	if err = unix.Flock(int(j.lock.Fd()), lockFlags); err != nil {
		return fail(err)
	}
	j.file, err = root.OpenFile("lifecycle.jsonl", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return fail(err)
	}
	r := bufio.NewReader(j.readBudget.Wrap(j.file))
	var offset int64
	for {
		line, readErr := readLifecycleLine(r)
		if readErr == io.EOF {
			// A crash during the final append must not hide earlier committed events.
			if len(line) > 0 {
				if err = j.file.Truncate(offset); err != nil {
					return fail(err)
				}
			}
			break
		}
		if readErr != nil {
			return fail(readErr)
		}
		var event SessionEvent
		if err = json.Unmarshal(line, &event); err != nil {
			return fail(fmt.Errorf("invalid lifecycle journal at %d: %w", offset, err))
		}
		if event.Sequence != int64(len(j.events))+1 {
			return fail(errors.New("invalid lifecycle event sequence"))
		}
		j.events = append(j.events, event)
		offset += int64(len(line))
	}
	_, err = j.file.Seek(0, io.SeekEnd)
	if err != nil {
		return fail(err)
	}
	return j, nil
}

func readLifecycleLine(r *bufio.Reader) ([]byte, error) {
	data, size, err := lineio.Read(r, maxLifecycleRecord)
	if size > maxLifecycleRecord {
		return nil, errors.New("lifecycle record exceeds 1 MiB")
	}
	return data, err
}

func (j *lifecycleJournal) close() {
	if j.file != nil {
		_ = j.file.Close()
	}
	if j.lock != nil {
		_ = unix.Flock(int(j.lock.Fd()), unix.LOCK_UN)
		_ = j.lock.Close()
	}
	if j.root != nil {
		_ = j.root.Close()
	}
}

func (j *lifecycleJournal) append(event SessionEvent) error {
	event.Sequence = int64(len(j.events)) + 1
	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if len(data)+1 > maxLifecycleRecord {
		return errors.New("lifecycle record exceeds 1 MiB")
	}
	if _, err = j.file.Write(append(data, '\n')); err != nil {
		return err
	}
	if err = j.file.Sync(); err != nil {
		return err
	}
	j.events = append(j.events, event)
	return nil
}

// RecordSessionProcessEvent persists termination even when the transcript is
// absent. A killed/crashed provider is never reported as a completed turn.
func RecordSessionProcessEvent(dir, eventType, state, reason string) error {
	j, err := openLifecycleJournal(dir)
	if err != nil {
		return err
	}
	defer j.close()
	return j.append(SessionEvent{Type: eventType, State: state, Source: "egg_process", Reason: reason})
}

func recordSessionProcessExit(dir string, exitCode int, cancelled bool) error {
	j, err := openLifecycleJournal(dir)
	if err != nil {
		return err
	}
	defer j.close()
	event := SessionEvent{Type: "session_exit", Source: "egg_process", ExitCode: &exitCode, Reason: fmt.Sprintf("provider process exited with code %d", exitCode)}
	if exitCode != 0 || cancelled {
		event.State = "failed"
		if cancelled {
			event.Reason = "session cancelled by caller"
		}
	}
	return j.append(event)
}

func lifecycleHookDir(home, sessionID string) string {
	return filepath.Join(home, ".claude", "wingthing-events", sessionID)
}

func shellQuoteLifecycle(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// lifecycleStatus is the shared inventory vocabulary. Process/transcript
// activity alone cannot establish agent status, including for legacy eggs.
func lifecycleStatus(state string, hookEvidence, processAlive, sessionEnded bool) string {
	if !hookEvidence {
		return "unknown"
	}
	if sessionEnded && state == "completed" {
		return "done"
	}
	if !processAlive {
		return "exited"
	}
	switch state {
	case "working":
		return "working"
	case "needs_input":
		return "blocked"
	case "idle", "completed":
		return "idle"
	default:
		return "unknown"
	}
}

func lifecycleHookCommand(spool string) string {
	// Publish atomically in sequence order, including concurrent hook writers.
	return "umask 077; wt_hook_dir=" + shellQuoteLifecycle(spool) + "; wt_hook_file=$(mktemp \"$wt_hook_dir/event.XXXXXX\") || exit 0; cat > \"$wt_hook_file\" || exit 0; " +
		"while :; do " +
		"wt_hook_seq=$(LC_ALL=C ls \"$wt_hook_dir\" 2>/dev/null | sed -n 's/^seq\\.\\([0-9]\\{20\\}\\)\\.json$/\\1/p' | tail -n 1); " +
		"wt_hook_seq=$(printf '%020d' \"$(expr \"${wt_hook_seq:-0}\" + 1)\"); " +
		"ln \"$wt_hook_file\" \"$wt_hook_dir/seq.$wt_hook_seq.json\" 2>/dev/null && { rm -f \"$wt_hook_file\"; exit 0; }; " +
		"[ -e \"$wt_hook_dir/seq.$wt_hook_seq.json\" ] || break; done; mv \"$wt_hook_file\" \"$wt_hook_file.json\"; exit 0"
}

// ClaudeLifecycleArgs adds observational native hooks to this invocation only.
// It preserves supplied settings and leaves disableAllHooks effective. The spool
// is inside the provider's existing writable directory; no permissions change.
func ClaudeLifecycleArgs(args []string, home, sessionID, providerID string) ([]string, error) {
	return claudeLifecycleArgs(args, home, sessionID, providerID, "")
}

func providerOptionsEnd(args []string) int {
	for i, arg := range args {
		if arg == "--" {
			return i
		}
	}
	return len(args)
}

const claudeLifecycleSettingsFile = "claude-settings.json"

// prepareClaudeLifecycleArgs keeps merged credentials out of the process argv.
// Only this file, rather than the egg directory, is exposed to the sandbox.
func prepareClaudeLifecycleArgs(args []string, home, eggDir, providerID, cwd string, policies ...*sandbox.Config) ([]string, error) {
	out, err := claudeLifecycleArgs(args, home, filepath.Base(eggDir), providerID, cwd, policies...)
	if err != nil {
		return nil, err
	}
	settingsIndex := providerOptionsEnd(out) - 1
	metadata, err := sessionrole.Read(eggDir)
	if err != nil {
		return nil, err
	}
	if metadata.Role != "" {
		if err := sessionrole.ValidateClaudeArgs(args); err != nil {
			return nil, err
		}
		if err := validateAmbientRoleHooks(args, home, cwd, policies...); err != nil {
			return nil, err
		}
		prompt, err := sessionrole.Prompt(filepath.Dir(filepath.Dir(eggDir)), metadata.Role)
		if err != nil {
			return nil, err
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(out[settingsIndex]), &settings); err != nil {
			return nil, err
		}
		if err := sessionrole.AddHook(settings, prompt, filepath.Join(home, ".claude")); err != nil {
			return nil, err
		}
		data, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		out[settingsIndex] = string(data)
	}
	path, err := filepath.Abs(filepath.Join(eggDir, claudeLifecycleSettingsFile))
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &stat); err != nil {
		_ = f.Close()
		return nil, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		_ = f.Close()
		return nil, errors.New("lifecycle settings must be a regular file with one link")
	}
	if err = f.Chmod(0600); err == nil {
		err = f.Truncate(0)
	}
	if err == nil {
		_, err = io.WriteString(f, out[settingsIndex])
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(path)
		return nil, errors.Join(err, closeErr)
	}
	out[settingsIndex] = path
	return out, nil
}

func claudeLifecycleArgs(args []string, home, sessionID, providerID, cwd string, policies ...*sandbox.Config) ([]string, error) {
	if home == "" || !validLifecycleID(sessionID) || !validLifecycleID(providerID) {
		return nil, errors.New("exact session identity and provider home required for lifecycle hooks")
	}
	settings := map[string]any{}
	out := make([]string, 0, len(args)+2)
	optionsEnd := providerOptionsEnd(args)
	for i := 0; i < optionsEnd; i++ {
		value := ""
		if args[i] == "--settings" {
			if i+1 >= optionsEnd {
				return nil, errors.New("--settings requires a value")
			}
			i++
			value = args[i]
		} else if strings.HasPrefix(args[i], "--settings=") {
			value = strings.TrimPrefix(args[i], "--settings=")
		} else {
			out = append(out, args[i])
			continue
		}
		data := []byte(value)
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			if !filepath.IsAbs(value) {
				value = filepath.Join(cwd, value)
			}
			var policy *sandbox.Config
			if len(policies) > 0 {
				policy = policies[0]
			}
			f, err := openClaudeSettingsFile(value, policy)
			if err != nil {
				return nil, fmt.Errorf("read lifecycle settings: %w", err)
			}
			if err = validateClaudeSettingsFile(f, policy); err != nil {
				_ = f.Close()
				return nil, err
			}
			data, err = io.ReadAll(io.LimitReader(f, maxLifecycleRecord+1))
			if err == nil {
				err = validateClaudeSettingsFile(f, policy)
			}
			_ = f.Close()
			if err != nil {
				return nil, err
			}
		}
		if len(data) > maxLifecycleRecord {
			return nil, errors.New("lifecycle settings exceeds 1 MiB")
		}
		var next map[string]any
		if err := json.Unmarshal(data, &next); err != nil {
			return nil, errors.New("invalid Claude settings for lifecycle hooks")
		}
		for k, v := range next {
			settings[k] = v
		}
	}
	if disabled, _ := settings["disableAllHooks"].(bool); !disabled {
		spool := lifecycleHookDir(home, sessionID)
		if err := os.MkdirAll(spool, 0700); err != nil {
			return nil, err
		}
		hooks, _ := settings["hooks"].(map[string]any)
		if hooks == nil {
			hooks = map[string]any{}
		}
		// No stdout, decisions, permission changes, or provider-hook input logs.
		// Publication is one atomic exclusive link to the next sequence name, so a
		// record is visible only with an order greater than every record already
		// visible; equal mtimes cannot reorder it. A collision means a newer record
		// won the name, so retry (the hook timeout bounds this; an unpublished temp
		// is never imported). Only a failure without collision, e.g. a filesystem
		// without links, falls back to the legacy mtime-ordered name.
		command := lifecycleHookCommand(spool)
		for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Notification", "Stop", "StopFailure", "SessionEnd"} {
			entries, _ := hooks[event].([]any)
			if event == "Notification" {
				entries = append(entries, map[string]any{"matcher": "permission_prompt|elicitation_dialog|elicitation_url_dialog|idle_prompt", "hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}})
			} else {
				entries = append(entries, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}})
			}
			hooks[event] = entries
		}
		settings["hooks"] = hooks
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	out = append(out, "--settings", string(encoded))
	return append(out, args[optionsEnd:]...), nil
}

func validLifecycleID(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id && !strings.ContainsAny(id, "\x00\r\n") && len(id) <= 240
}

func recordedCodexSessionID(events []SessionEvent) string {
	for _, event := range events {
		if event.Source == "codex_hook" && event.Type == "session_ready" && validLifecycleID(event.ProviderSessionID) {
			return event.ProviderSessionID
		}
	}
	return ""
}

// SessionStart in this egg's own spool may announce /clear or /resume.
// Keep the launch binding as an allowed historical ID, but read the latest
// recorded conversation; a caller cannot introduce a new provider identity.
func recordedHookSessionID(events []SessionEvent, agent, fallback string) string {
	for _, event := range events {
		if event.Source == agent+"_hook" && event.Type == "session_ready" && validLifecycleID(event.ProviderSessionID) {
			fallback = event.ProviderSessionID
		}
	}
	return fallback
}

func providerSessionRecorded(events []SessionEvent, agent, launchID, id string) bool {
	if id == launchID {
		return true
	}
	for _, event := range events {
		if event.Source == agent+"_hook" && event.Type == "session_ready" && event.ProviderSessionID == id && validLifecycleID(id) {
			return true
		}
	}
	return false
}

// ReadSessionLifecycle imports exact native records into a durable journal and
// returns bounded cursor replay. State completion means the foreground turn;
// process_alive separately identifies whether this conversation can accept work.
func ReadSessionLifecycle(eggDir, agent, cwd, providerHome, exactProviderID string, processAlive bool, after int64, limit int) (SessionView, error) {
	return readSessionLifecycle(eggDir, agent, cwd, providerHome, exactProviderID, processAlive, after, limit, unix.LOCK_EX)
}

// TryReadSessionLifecycle returns immediately if another reader or importer
// holds the journal lock. Inventory callers can then display unknown status.
func TryReadSessionLifecycle(eggDir, agent, cwd, providerHome, exactProviderID string, processAlive bool, after int64, limit int) (SessionView, error) {
	return readSessionLifecycle(eggDir, agent, cwd, providerHome, exactProviderID, processAlive, after, limit, unix.LOCK_EX|unix.LOCK_NB)
}

func readSessionLifecycle(eggDir, agent, cwd, providerHome, exactProviderID string, processAlive bool, after int64, limit, lockFlags int, budgets ...*lineio.ReadBudget) (SessionView, error) {
	view := SessionView{SessionID: filepath.Base(eggDir), Agent: agent, ProviderSessionID: exactProviderID, State: "unknown", Status: "unknown", StateSource: "unsupported", ProcessAlive: processAlive, Events: []SessionEvent{}, Cursor: after, SourceComplete: true}
	if after < 0 || limit < 1 || limit > 200 {
		return view, errors.New("after_cursor must be non-negative and limit between 1 and 200")
	}
	j, err := openLifecycleJournalWithLock(eggDir, lockFlags, budgets...)
	if err != nil {
		return view, err
	}
	defer j.close()
	recordedID, err := recordedProviderSessionID(eggDir, agent)
	if err != nil {
		return view, err
	}
	launchID := recordedID
	recordedID = recordedHookSessionID(j.events, agent, recordedID)
	var providerRoot *os.File
	if providerHome != "" && (agent == "claude" || agent == "codex") {
		providerRoot, err = openProviderHome(providerHome)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return view, err
		}
		if providerRoot != nil {
			defer providerRoot.Close()
		}
	}
	if agent == "claude" || agent == "codex" {
		recordedID, err = j.importProviderHooks(providerRoot, filepath.Join("."+agent, "wingthing-events", view.SessionID), recordedID, agent)
		if err != nil {
			return view, err
		}
	}
	if exactProviderID != "" && !providerSessionRecorded(j.events, agent, launchID, exactProviderID) {
		return view, errors.New("provider session ID does not match this egg's recorded session")
	}
	exactProviderID = recordedID
	view.ProviderSessionID = recordedID
	processEnded := false
	var processEnd SessionEvent
	for _, event := range j.events {
		if event.Type == "session_exit" || event.Type == "session_failed" {
			processEnded = true
			processEnd = event
		}
	}
	if (agent == "claude" || agent == "codex") && validLifecycleID(exactProviderID) {
		if err = j.importTranscript(providerRoot, eggDir, cwd, exactProviderID, processEnded, agent); err != nil {
			return view, err
		}
	}
	var shellState SessionEvent
	var hookState SessionEvent
	hookEvidence, sessionEnded := false, false
	for _, event := range j.events {
		if (agent == "" || agent == "shell") && event.Source == "shell_report" && event.Report != nil && event.Report.Shell != nil && event.Report.Shell.SessionID == view.SessionID {
			shellState = event
		}
		if event.Type == "session_report" && event.Report != nil {
			view.Report, view.ReportedAt, view.ReportCursor = event.Report, event.Timestamp, event.Sequence
		}
		if event.State != "" && event.Type != "session_exit" {
			view.State = event.State
			view.StateSource = event.Source
			view.Reason = event.Reason
			view.StateCursor = event.Sequence
			view.StateObservedAt = event.Timestamp
		}
		if event.Source == "claude_hook" || event.Source == "codex_hook" {
			if event.State != "" {
				hookEvidence = true
				hookState = event
				sessionEnded = event.Type == "provider_session_end"
			}
			if event.Type == "provider_warning" && event.State == "unknown" {
				view.Ready = false
			}
		}
		if event.Type == "session_ready" || event.Type == "prompt_submitted" {
			view.Ready = true
		}
		view.HeadCursor = event.Sequence
	}
	if j.transcriptPending || j.hooksPending {
		view.SourceComplete = false
		view.HasMore = true
	}
	// Native hooks report provider transitions directly. Transcript flush may
	// arrive later; historical assistant/tool rows must not roll state back.
	if hookState.Sequence > 0 {
		view.State = hookState.State
		view.StateSource = hookState.Source
		view.Reason = hookState.Reason
		view.StateCursor = hookState.Sequence
		view.StateObservedAt = hookState.Timestamp
	}
	// Explicit stops and failures remain authoritative during native import.
	processInterrupted := processEnded && (processEnd.State == "failed" || processEnd.State == "stopped")
	if processEnded {
		// Older eggs recorded completed on exit code zero. Keep that fallback
		// when no native turn outcome exists, but preserve native evidence.
		if processInterrupted || (processEnd.State == "completed" && (view.StateSource == "egg_process" || view.StateSource == "unsupported")) {
			view.State = processEnd.State
			view.StateSource = processEnd.Source
			view.Reason = processEnd.Reason
			view.StateCursor = processEnd.Sequence
			view.StateObservedAt = processEnd.Timestamp
		}
		view.Ready = false
		view.ProcessAlive = false
		sessionEnded = true
	}
	if (j.hooksPending || (j.transcriptPending && hookState.Sequence == 0)) && !processInterrupted {
		view.Ready = false
		// Missing rows cannot dismiss an observed input request or unknown state.
		if hookState.State != "needs_input" && hookState.State != "unknown" {
			view.State = "working"
			view.StateSource = "native_import"
			view.StateCursor = 0
			view.StateObservedAt = ""
			view.Reason = "native lifecycle import has not reached the source head"
		}
	}
	if sessionEnded {
		view.Ready = false
	}
	if after > view.HeadCursor {
		return view, errors.New("after_cursor is ahead of this session's event history")
	}
	if agent != "claude" && hookState.Sequence == 0 && !processEnded {
		view.State = "unknown"
		view.StateSource = "unsupported"
		view.StateObservedAt = ""
		view.Ready = false
		view.Reason = "provider has no native interactive lifecycle adapter"
	}
	if !processAlive {
		view.Ready = false
		if !processEnded && !sessionEnded {
			view.State = "unknown"
			view.StateSource = "egg_process"
			view.StateObservedAt = ""
			view.Reason = "provider process unavailable without a recorded exit"
		}
	}
	if agent == "codex" && !validLifecycleID(view.ProviderSessionID) {
		if view.Reason != "" {
			view.Reason += "; "
		}
		view.Reason += "capture unavailable: provider session ID has not been recorded"
	}
	view.Status = lifecycleStatus(view.State, hookEvidence, view.ProcessAlive, sessionEnded)
	if shellState.Sequence > 0 {
		view.Ready = false // Reported waits never grant provider input or approval authority.
		view.State, view.StateSource, view.StateCursor, view.StateObservedAt = shellState.State, "shell_report", shellState.Sequence, shellState.Timestamp
		view.Reason = "explicitly reported by shell task"
		view.Status = map[string]string{"working": "working", "needs_input": "blocked", "completed": "done"}[shellState.State]
		if !view.ProcessAlive {
			view.Status = "exited"
			if shellState.State == "completed" && !processInterrupted {
				view.Status = "done"
			}
			if !processEnded && view.Status != "done" {
				view.State, view.StateSource, view.StateCursor, view.StateObservedAt = "unknown", "egg_process", 0, ""
				view.Reason = "shell process unavailable without a recorded exit"
			}
			if processEnded && view.Status != "done" {
				view.State, view.StateSource, view.StateCursor, view.StateObservedAt = processEnd.State, processEnd.Source, processEnd.Sequence, processEnd.Timestamp
				if view.State == "" {
					view.State = "stopped"
				}
				view.Reason = processEnd.Reason
			}
		}
	}
	encodedReason, _ := json.Marshal(view.Reason)
	if len(encodedReason) > maxLifecycleEvent {
		view.Reason = boundedLifecycleString(view.Reason)
	}
	// Size the complete JSON view, including metadata and escaped strings.
	// Keep cursor replay contiguous; a full page never skips the next event.
	encoded, err := json.Marshal(view)
	if err != nil {
		return view, err
	}
	responseBytes := len(encoded)
	for _, event := range j.events {
		if event.Sequence <= after {
			continue
		}
		event = boundedLifecycleEvent(event)
		encoded, err = json.Marshal(event)
		if err != nil {
			return view, err
		}
		if len(view.Events) >= limit || responseBytes+len(encoded)+1+32 > maxLifecycleResponse {
			view.HasMore = true
			break
		}
		view.Events = append(view.Events, event)
		view.Cursor = event.Sequence
		responseBytes += len(encoded) + 1
	}
	return view, nil
}

func boundedLifecycleEvent(event SessionEvent) SessionEvent {
	encoded, _ := json.Marshal(event)
	if len(encoded) > maxLifecycleEvent {
		if event.OriginalBytes == 0 {
			event.OriginalBytes = int64(len(encoded))
		}
		event.Raw = nil
		event.Truncated = true
		encoded, _ = json.Marshal(event)
		if len(encoded) > maxLifecycleEvent {
			event.Text = ""
			event.Reason = boundedLifecycleString(event.Reason)
			event.Role = boundedLifecycleString(event.Role)
			event.Timestamp = boundedLifecycleString(event.Timestamp)
		}
	}
	return event
}

func boundedLifecycleString(value string) string {
	if len(value) <= 512 {
		return value
	}
	value = value[:512]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func (j *lifecycleJournal) importTranscript(root *os.File, eggDir, cwd, id string, processEnded bool, agent string) error {
	var offset int64
	for _, e := range j.events {
		if e.SourceKey == "transcript" && e.ProviderSessionID == id && e.SourceOffset > offset {
			offset = e.SourceOffset
		}
	}
	source, _, err := openAgentSession(root, agent, cwd, Profile(agent).SessionDir, time.Time{}, id)
	if err != nil {
		return err
	}
	var reader io.Reader
	var gz *gzip.Reader
	if source != nil {
		defer func() { _ = source.Close() }()
		reader = source
	} else {
		archiveRoot, err := openProviderHome(eggDir)
		if err != nil {
			return err
		}
		defer archiveRoot.Close()
		metaFile, err := openProviderPath(archiveRoot, "chat.meta", false)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		meta, err := io.ReadAll(io.LimitReader(metaFile, maxRestoreChatMetadataBytes+1))
		_ = metaFile.Close()
		if err != nil {
			return err
		}
		if len(meta) > maxRestoreChatMetadataBytes {
			return errors.New("chat metadata is too large")
		}
		if ParseChatMeta(string(meta))["agent_session_id"] != id {
			return nil
		}
		source, err = openProviderPath(archiveRoot, "chat.jsonl.gz", false)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		gz, err = gzip.NewReader(source)
		if err != nil {
			return err
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	budget := j.readBudget
	sourceReader := budget.Wrap(reader)
	r := bufio.NewReader(sourceReader)
	var first []byte
	var firstSize int64
	if agent == "codex" {
		first, err = r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		var meta struct {
			Type    string `json:"type"`
			Payload struct {
				ID string `json:"id"`
			} `json:"payload"`
		}
		if err != nil || json.Unmarshal(first, &meta) != nil || meta.Type != "session_meta" || meta.Payload.ID != id {
			return errors.New("Codex transcript does not match the recorded provider session")
		}
		firstSize = int64(len(first))
		first = bytes.TrimSuffix(bytes.TrimSuffix(first, []byte{'\n'}), []byte{'\r'})
	}
	if offset > 0 && gz == nil && source != nil {
		info, e := source.Stat()
		if e != nil || info.Size() < offset {
			return errors.New("provider transcript was truncated")
		}
		if _, err := source.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		r.Reset(sourceReader)
	} else if offset > 0 {
		if offset < firstSize {
			return errors.New("provider transcript was truncated")
		}
		if err = budget.Replay(r, offset-firstSize); err != nil {
			return fmt.Errorf("provider transcript was truncated: %w", err)
		}
	}
	if offset > 0 {
		first = nil
	}
	startOffset := offset
	// Restore transcript context independently of hooks, including across the
	// bounded import batches and journal reopen. A hook may describe a newer
	// turn than the resumed transcript currently being imported.
	var transcriptTurnID string
	if agent == "codex" {
		for _, event := range j.events {
			if event.Source == "codex_transcript" && event.ProviderSessionID == id && event.TurnID != "" {
				transcriptTurnID = event.TurnID
			}
		}
	}
	for count := 0; count < 500; count++ {
		var line []byte
		var size int64
		var oversized bool
		var readErr error
		if first != nil {
			oversized = len(first) > agentpkg.MaxOutputLine
			line, size, first = first, firstSize, nil
		} else {
			line, size, oversized, readErr = budget.ReadRecord(r, agentpkg.MaxOutputLine)
		}
		if readErr == io.EOF {
			if size == 0 {
				return nil
			}
			if !processEnded {
				j.transcriptPending = true
				return nil // incomplete trailing JSON can still grow
			}
		}
		if readErr != nil && readErr != io.EOF {
			if errors.Is(readErr, lineio.ErrReadBudget) && offset > startOffset {
				j.transcriptPending = true
				return nil
			}
			return readErr
		}
		offset += size
		event := SessionEvent{Type: "provider_event", Source: agent + "_transcript", SourceKey: "transcript", SourceOffset: offset, ProviderSessionID: id}
		if oversized || readErr == io.EOF {
			event.Type = "provider_warning"
			event.Reason = "native transcript record exceeds 8 MiB; skipped"
			if !oversized {
				event.Reason = "unterminated native transcript record after provider exit; skipped"
			}
			event.Truncated = true
			event.OriginalBytes = size
			if err = j.append(event); err != nil {
				return err
			}
			continue
		}
		if agent == "codex" {
			parseCodexTranscriptEvent(&event, line, id)
			if event.TurnID != "" {
				transcriptTurnID = event.TurnID
			} else if event.Type == "message" {
				event.TurnID = transcriptTurnID
			}
			event = boundedLifecycleEvent(event)
			if event.Truncated {
				event.OriginalBytes = size
			}
			if err = j.append(event); err != nil {
				return err
			}
			continue
		}
		var record struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionId"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				StopReason string          `json:"stop_reason"`
			} `json:"message"`
		}
		if err = json.Unmarshal(line, &record); err != nil {
			event.Type = "provider_warning"
			event.Reason = "invalid native transcript record"
		} else if record.SessionID != "" && record.SessionID != id {
			event.Type = "provider_warning"
			event.Reason = "native record belongs to another provider session"
		} else {
			event.Raw = bytes.TrimSpace(line)
			event.Timestamp = record.Timestamp
			event.Role = record.Message.Role
			if record.Type == "user" || record.Type == "assistant" {
				event.Type = "message"
				event.Text = lifecycleMessageText(record.Message.Content)
				event.State = "working"
				if record.Type == "assistant" && record.Message.StopReason == "end_turn" {
					event.State = "completed"
					event.Reason = "foreground response ended"
				}
			}
			// Bound response data independently from native transcript size.
			if len(event.Raw) > maxLifecycleEvent {
				event.Raw = nil
				event.Truncated = true
			}
			if len(event.Text) > 64<<10 {
				event.Text = string([]rune(event.Text)[:min(len([]rune(event.Text)), 16000)])
				event.Truncated = true
			}
		}
		if kind, failed := nativeFailureKind("claude", line); failed {
			event.Type, event.State, event.Reason = "turn_failed", "failed", string(kind)
			event.Raw, event.Text, event.Role, event.Timestamp = nil, "", "", ""
		}
		event = boundedLifecycleEvent(event)
		if event.Truncated {
			event.OriginalBytes = size
		}
		if err = j.append(event); err != nil {
			return err
		}
	}
	if _, err = r.Peek(1); err != io.EOF {
		if err != nil && !errors.Is(err, lineio.ErrReadBudget) {
			return err
		}
		j.transcriptPending = true
	}
	return nil
}

func lifecycleMessageText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var result []string
	for _, b := range blocks {
		if b.Type == "text" {
			result = append(result, b.Text)
		}
	}
	return strings.Join(result, "\n")
}

func sequencedLifecycleHook(name string) bool {
	digits, ok := strings.CutSuffix(strings.TrimPrefix(name, "seq."), ".json")
	if !ok || len(digits) != 20 || !strings.HasPrefix(name, "seq.") {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (j *lifecycleJournal) importHooks(root *os.File, sessionID, providerID string) error {
	_, err := j.importProviderHooks(root, filepath.Join(".claude", "wingthing-events", sessionID), providerID, "claude")
	return err
}

func (j *lifecycleJournal) importCodexHooks(root *os.File, sessionID, providerID string) (string, error) {
	return j.importProviderHooks(root, filepath.Join(".codex", "wingthing-events", sessionID), providerID, "codex")
}

func (j *lifecycleJournal) importProviderHooks(root *os.File, spool, providerID, agent string) (string, error) {
	source := agent + "_hook"
	if providerID == "" && agent == "codex" {
		providerID = recordedCodexSessionID(j.events)
	}
	if root == nil {
		return providerID, nil
	}
	dir, err := openProviderPath(root, spool, true)
	if errors.Is(err, os.ErrNotExist) {
		return providerID, nil
	}
	if err != nil {
		return providerID, err
	}
	defer dir.Close()
	entryLimit := -1
	if j.readBudget != nil {
		entryLimit = 1001
	}
	entries, err := dir.ReadDir(entryLimit)
	if j.readBudget != nil && len(entries) > 1000 {
		entries = entries[:1000]
		j.hooksPending = true
	}
	if err != nil && err != io.EOF {
		return providerID, err
	}
	seen := map[string]bool{}
	for _, e := range j.events {
		if e.Source == source {
			seen[e.SourceKey] = true
		}
	}
	type hookFile struct {
		name     string
		modified time.Time
	}
	var files []hookFile
	for _, entry := range entries {
		if j.readBudget != nil {
			if err := j.readBudget.Err(); err != nil {
				return providerID, err
			}
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") && !seen["hook:"+entry.Name()] {
			var stat unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), entry.Name(), &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return providerID, err
			}
			if stat.Mode&unix.S_IFMT != unix.S_IFREG {
				return providerID, errors.New("native hook is not a regular file")
			}
			files = append(files, hookFile{entry.Name(), time.Unix(stat.Mtim.Unix())})
		}
	}
	// Sequenced names order by fixed-width publish sequence. Legacy names come
	// only from older producers or link-less filesystems and keep mtime order.
	sort.Slice(files, func(a, b int) bool {
		sa, sb := sequencedLifecycleHook(files[a].name), sequencedLifecycleHook(files[b].name)
		if sa || sb {
			if sa && sb {
				return files[a].name < files[b].name
			}
			return sb
		}
		if files[a].modified.Equal(files[b].modified) {
			return files[a].name < files[b].name
		}
		return files[a].modified.Before(files[b].modified)
	})
	for _, file := range files[:min(len(files), 500)] {
		f, err := openProviderPath(dir, file.name, false)
		if err != nil {
			return providerID, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return providerID, err
		}
		e := SessionEvent{Source: source, SourceKey: "hook:" + file.name, ProviderSessionID: providerID, Timestamp: file.modified.UTC().Format(time.RFC3339Nano)}
		var data []byte
		if info.Size() <= maxLifecycleRecord {
			data, err = io.ReadAll(j.readBudget.Wrap(io.LimitReader(f, maxLifecycleRecord+1)))
		}
		_ = f.Close()
		if err != nil {
			return providerID, err
		}
		if info.Size() > maxLifecycleRecord || len(data) > maxLifecycleRecord {
			e.Type = "provider_warning"
			e.State = "unknown"
			e.Reason = "native hook exceeds 1 MiB; skipped"
			e.Truncated = true
			e.OriginalBytes = info.Size()
			if err = j.append(e); err != nil {
				return providerID, err
			}
			continue
		}
		var hook struct {
			SessionID    string            `json:"session_id"`
			TurnID       string            `json:"turn_id"`
			Event        string            `json:"hook_event_name"`
			Prompt       string            `json:"prompt"`
			Notification string            `json:"notification_type"`
			Background   []json.RawMessage `json:"background_tasks"`
			ToolName     string            `json:"tool_name"`
		}
		if json.Unmarshal(data, &hook) != nil {
			return providerID, errors.New("invalid published native lifecycle hook")
		}
		// Claude /clear and /resume announce new conversations in this egg's
		// spool. Codex chooses a fresh main thread once; subagents cannot rebind it.
		if (agent == "claude" || providerID == "") && hook.Event == "SessionStart" && validLifecycleID(hook.SessionID) {
			providerID = hook.SessionID
		}
		e.ProviderSessionID = providerID
		if agent == "codex" && validLifecycleID(hook.TurnID) {
			e.TurnID = hook.TurnID
		}
		if providerID == "" || hook.SessionID != providerID {
			e.Type = "provider_warning"
			e.Reason = "native hook belongs to another provider session"
		} else {
			switch hook.Event {
			case "SessionStart":
				e.Type = "session_ready"
				e.State = "idle"
			case "UserPromptSubmit":
				e.Type = "prompt_submitted"
				e.State = "working"
				e.Text = hook.Prompt
			case "PreToolUse", "PostToolUse":
				e.Type = "tool_activity"
				e.State = "working"
				if agent == "codex" && hook.Event == "PreToolUse" && hook.ToolName == "request_user_input" {
					e.Type, e.State, e.Reason = "input_requested", "needs_input", "provider user input requested"
				} else if agent == "codex" && hook.Event == "PreToolUse" && strings.HasPrefix(hook.ToolName, "mcp__") {
					// Codex has no hook for elicitation inside an MCP call.
					// Until PostToolUse, it could be running or awaiting input.
					e.State, e.Reason = "unknown", "provider has no native MCP elicitation hook"
				}
			case "PreCompact", "PostCompact":
				e.Type, e.State = "provider_compaction", "working"
			case "Interrupt":
				e.Type, e.State = "turn_interrupted", "idle"
			case "PermissionRequest":
				e.Type = "input_requested"
				e.State = "needs_input"
				e.Reason = "provider permission decision requested"
			case "Notification":
				e.Type = "notification"
				if hook.Notification == "idle_prompt" {
					e.State = "idle"
				} else if hook.Notification == "permission_prompt" || hook.Notification == "elicitation_dialog" || hook.Notification == "elicitation_url_dialog" {
					e.State = "needs_input"
					e.Reason = hook.Notification
				}
			case "Stop":
				e.Type = "turn_completed"
				e.State = "completed"
				e.Reason = "native Stop observed for foreground response; other Stop hooks or later prompts may continue the conversation"
				if len(hook.Background) > 0 {
					e.State = "idle"
					e.Reason = "foreground response ended with background tasks pending"
				}
			case "StopFailure":
				e.Type = "turn_failed"
				e.State = "failed"
				e.Reason = "native provider reported a failed turn"
			case "SessionEnd":
				e.Type = "provider_session_end" // process termination is recorded separately
				e.State = "completed"
			default:
				e.Type = "provider_event"
			}
		}
		if e.Type == "turn_failed" {
			e.Reason = string(agentpkg.ClassifyProviderDiagnostic(string(data)))
			e.Raw = nil
			e.Text = ""
		}
		if len(e.Text) > 64<<10 {
			e.Text = ""
			e.Truncated = true
			e.OriginalBytes = int64(len(data))
		}
		e = boundedLifecycleEvent(e)
		if e.Truncated {
			e.OriginalBytes = int64(len(data))
		}
		if err = j.append(e); err != nil {
			return providerID, err
		}
	}
	if len(files) > 500 {
		j.hooksPending = true
	}
	return providerID, nil
}
