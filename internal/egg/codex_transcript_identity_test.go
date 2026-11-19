package egg

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/lineio"
)

const codexMetadataCompletion = `{"timestamp":"completion","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}`

func TestLifecycleCodexMetadataRecords(t *testing.T) {
	for _, tc := range []struct {
		name, ending string
		size         int
		lateID, gzip bool
	}{
		{name: "8MiB_LF", ending: "\n", size: agent.MaxOutputLine, lateID: true},
		{name: "8MiB_CRLF_gzip", ending: "\r\n", size: agent.MaxOutputLine, gzip: true},
		{name: "13MiB_early", ending: "\n", size: 13 << 20},
		{name: "13MiB_late", ending: "\n", size: 13 << 20, lateID: true},
		{name: "13MiB_gzip_early", ending: "\n", size: 13 << 20, gzip: true},
		{name: "13MiB_gzip_late", ending: "\r\n", size: 13 << 20, lateID: true, gzip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home, cwd, sessionDir := transcriptFixture(t, "codex", "ours")
			path := filepath.Join(sessionDir, "rollout-date-ours.jsonl")
			if tc.gzip {
				lifecycleWrite(t, filepath.Join(dir, "chat.meta"), "agent_session_id=ours\n")
				path = filepath.Join(dir, "chat.jsonl.gz")
			}
			prefix := `{"type":"session_meta","timestamp":"metadata","payload":{"id":"ours","ignored":"`
			suffix := `"}}`
			if tc.lateID {
				prefix = `{"timestamp":"metadata","payload":{"ignored":[{"id":"foreign"},true,false,null,-3.14e+2,"`
				suffix = `"],"ID":"o\u0075rs"},"t\u0079pe":"session_meta"}`
			}
			first := prefix + strings.Repeat("x", tc.size-len(prefix)-len(suffix)) + suffix + tc.ending
			data := first + codexMetadataCompletion + tc.ending
			appendCodexMetadataFixture(t, path, data, tc.gzip)
			const totalBudget = 12 << 20
			read := func(after int64) (SessionView, int64) {
				t.Helper()
				remaining := int64(totalBudget)
				v, err := TryReadSessionLifecycleBounded(t.Context(), dir, "codex", cwd, home, "ours", true, after, 10, &remaining)
				if err != nil || !v.SourceComplete || v.HasMore {
					t.Fatalf("incomplete source: %+v, %v", v, err)
				}
				return v, totalBudget - remaining
			}
			v, charged := read(0)
			if len(v.Events) != 2 {
				t.Fatalf("want exactly metadata and completion: %+v", v.Events)
			}
			meta, done := v.Events[0], v.Events[1]
			if meta.SourceOffset != int64(len(first)) || done.SourceOffset != int64(len(data)) || done.Type != "provider_event" || done.Timestamp != "completion" {
				t.Fatalf("incorrect metadata/next record: %+v, %+v", meta, done)
			}
			oversized := tc.size > agent.MaxOutputLine
			if oversized {
				if meta.Type != "provider_warning" || !meta.Truncated || meta.OriginalBytes != int64(len(first)) || charged < agent.MaxOutputLine || charged >= totalBudget {
					t.Fatalf("oversized metadata: %+v, charged=%d", meta, charged)
				}
			} else if meta.Type != "provider_event" || meta.Timestamp != "metadata" || meta.Truncated || charged != int64(len(data)) {
				t.Fatalf("metadata at limit: %+v, charged=%d", meta, charged)
			}
			for range 2 {
				reopened, _ := read(v.HeadCursor)
				if reopened.HeadCursor != v.HeadCursor || len(reopened.Events) != 0 {
					t.Fatalf("reopen duplicated records: %+v", reopened)
				}
			}
			next := `{"timestamp":"appended","type":"event_msg","payload":{"type":"task_complete"}}` + tc.ending
			appendCodexMetadataFixture(t, path, next, tc.gzip)
			resumed, _ := read(v.HeadCursor)
			if len(resumed.Events) != 1 || resumed.Events[0].Timestamp != "appended" || resumed.Events[0].SourceOffset != int64(len(data)+len(next)) {
				t.Fatalf("incorrect resume after append: %+v", resumed)
			}
			t.Logf("metadata offset=%d warning=%t charged=%d, completion offset=%d, resumed offset=%d", meta.SourceOffset, oversized, charged, done.SourceOffset, resumed.Events[0].SourceOffset)
		})
	}
}

func appendCodexMetadataFixture(t *testing.T, path, data string, compressed bool) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	var sink io.WriteCloser = file
	if compressed {
		sink = gzip.NewWriter(file)
	}
	_, writeErr := io.WriteString(sink, data)
	err = errors.Join(writeErr, sink.Close())
	if compressed {
		err = errors.Join(err, file.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleRejectsCodexMetadataIdentity(t *testing.T) {
	padding := strings.Repeat("x", 13<<20)
	for _, tc := range []struct{ name, prefix, suffix string }{
		{"foreign_id", `{"type":"session_meta","payload":{"ignored":"`, `","id":"foreign"}}`},
		{"foreign_type", `{"payload":{"id":"ours"},"ignored":"`, `","type":"Session_meta"}`},
		{"nested_id", `{"type":"session_meta","payload":{"nested":{"id":"ours"},"ignored":"`, `"}}`},
		{"wrong_id_type", `{"type":"session_meta","payload":{"ignored":"`, `","id":30,"id":"ours"}}`},
		{"later_foreign_id", `{"type":"session_meta","payload":{"id":"ours","ignored":"`, `","id":"foreign"}}`},
		{"invalid_escape", `{"type":"session_meta","payload":{"id":"ours","ignored":"`, `\u00yz"}}`},
		{"invalid_nested_value", `{"type":"session_meta","payload":{"id":"ours","ignored":"`, `","nested":[true,0,]}}`},
		{"invalid_number", `{"type":"session_meta","payload":{"id":"ours","ignored":"`, `","nested":{"num":01}}}`},
		{"trailing_data", `{"type":"session_meta","payload":{"id":"ours","ignored":"`, `"}}{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home, cwd, sessionDir := transcriptFixture(t, "codex", "ours")
			path := filepath.Join(sessionDir, "rollout-date-ours.jsonl")
			lifecycleWrite(t, path, tc.prefix+padding+tc.suffix+"\n"+codexMetadataCompletion+"\n")
			budget := int64(12 << 20)
			_, err := TryReadSessionLifecycleBounded(t.Context(), dir, "codex", cwd, home, "ours", true, 0, 10, &budget)
			if !errors.Is(err, errCodexTranscriptIdentity) {
				t.Fatalf("expected identity rejection, got %v", err)
			}
			journal, err := os.ReadFile(filepath.Join(dir, "lifecycle.jsonl"))
			if err != nil || len(journal) != 0 {
				t.Fatalf("journal changed on rejection: %q, %v", journal, err)
			}
		})
	}
}

func TestLifecycleCodexMetadataCancellation(t *testing.T) {
	for _, cancelAt := range []int{1 << 20, 10 << 20} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const start = `{"type":"session_meta","payload":{"ignored":"`
		const end = `","id":"ours"}}` + "\n" + codexMetadataCompletion + "\n"
		source := &cancelCodexMetadataReader{
			Reader: strings.NewReader(start + strings.Repeat("x", 13<<20) + end),
			cancel: cancel,
			left:   cancelAt,
		}
		remaining := int64(12 << 20)
		budget := lineio.NewReadBudget(ctx, &remaining)
		_, _, _, err := budget.InspectRecord(bufio.NewReader(budget.Wrap(source)), agent.MaxOutputLine, func(r io.Reader) error {
			return validateCodexTranscriptIdentity(r, "ours")
		})
		if !errors.Is(err, context.Canceled) || source.left != 0 {
			t.Fatalf("cancel at %d: remaining before cancel=%d, err=%v", cancelAt, source.left, err)
		}
		t.Logf("canceled metadata at byte %d with %d metered bytes remaining", cancelAt, remaining)
	}
}

type cancelCodexMetadataReader struct {
	io.Reader
	cancel context.CancelFunc
	left   int
}

func (r *cancelCodexMetadataReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.left -= n
	if r.left <= 0 {
		r.cancel()
	}
	return n, err
}
