package egg

import (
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

func TestLifecycleBoundedReadBudgetCancellationAndJournalIntegrity(t *testing.T) {
	dir, home, cwd, path := lifecycleFixture(t)
	lifecycleWrite(t, path, `{"type":"assistant","sessionId":"ours","message":{"role":"assistant","content":[{"type":"text","text":"native DNS helper"}],"stop_reason":"end_turn"}}`+"\n")
	budget := int64(32)
	if _, err := TryReadSessionLifecycleBounded(t.Context(), dir, "claude", cwd, home, "ours", true, 0, 10, &budget); !errors.Is(err, lineio.ErrReadBudget) {
		t.Fatalf("read bound: %v", err)
	}
	if budget != 0 {
		t.Fatalf("budget=%d", budget)
	}
	budget = 32 << 20
	view, err := TryReadSessionLifecycleBounded(t.Context(), dir, "claude", cwd, home, "ours", true, 0, 10, &budget)
	if err != nil || len(view.Events) != 1 || !strings.Contains(view.Events[0].Text, "DNS helper") {
		t.Fatalf("bounded retry: %+v %v", view, err)
	}
	journal, err := os.ReadFile(filepath.Join(dir, "lifecycle.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	budget = 16
	if _, err := TryReadSessionLifecycleBounded(t.Context(), dir, "claude", cwd, home, "ours", true, 0, 10, &budget); !errors.Is(err, lineio.ErrReadBudget) {
		t.Fatal("journal budget ignored", err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "lifecycle.jsonl"))
	if string(journal) != string(after) {
		t.Fatal("budget expiration truncated the journal")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	budget = 32 << 20
	if _, err := TryReadSessionLifecycleBounded(ctx, dir, "claude", cwd, home, "ours", true, 0, 10, &budget); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored", err)
	}
}

func TestLifecycleBoundedLongRecordThenCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, provider, ending string
		size                   int
		archived               bool
	}{
		{name: "claude_lf", provider: "claude", ending: "\n", size: agent.MaxOutputLine},
		{name: "codex_crlf", provider: "codex", ending: "\r\n", size: agent.MaxOutputLine},
		{name: "codex_archive_oversized", provider: "codex", ending: "\n", size: agent.MaxOutputLine + 1, archived: true},
		{name: "claude_over_source_budget", provider: "claude", ending: "\n", size: 13 << 20},
		{name: "codex_archive_over_shared_budget", provider: "codex", ending: "\n", size: 13 << 20, archived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home, cwd, sessionDir := transcriptFixture(t, tc.provider, "ours")
			path := filepath.Join(sessionDir, "ours.jsonl")
			meta := ""
			prefix := `{"type":"assistant","sessionId":"ours","message":{"role":"assistant","content":"long row"},"padding":"`
			completion := `{"type":"assistant","sessionId":"ours","message":{"role":"assistant","content":"done","stop_reason":"end_turn"}}`
			if tc.provider == "codex" {
				path = filepath.Join(sessionDir, "rollout-date-ours.jsonl")
				meta = `{"type":"session_meta","payload":{"id":"ours"}}` + tc.ending
				prefix = `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"long row"}]},"padding":"`
				completion = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}`
			}
			size := tc.size
			oversized := size > agent.MaxOutputLine
			const suffix = `"}`
			long := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix + tc.ending
			data := meta + long + completion + tc.ending
			if tc.archived {
				lifecycleWrite(t, filepath.Join(dir, "chat.meta"), "agent_session_id=ours\n")
				file, err := os.Create(filepath.Join(dir, "chat.jsonl.gz"))
				if err != nil {
					t.Fatal(err)
				}
				gz := gzip.NewWriter(file)
				_, writeErr := io.WriteString(gz, data)
				if err := errors.Join(writeErr, gz.Close(), file.Close()); err != nil {
					t.Fatal(err)
				}
			} else {
				lifecycleWrite(t, path, data)
			}

			const totalBudget = 12 << 20
			budget := int64(totalBudget)
			view, err := TryReadSessionLifecycleBounded(t.Context(), dir, tc.provider, cwd, home, "ours", true, 0, 10, &budget)
			if err != nil {
				t.Fatal(err)
			}
			wantEvents := 2
			if meta != "" {
				wantEvents++
			}
			if !view.SourceComplete || len(view.Events) != wantEvents {
				t.Fatalf("incomplete import: %+v", view)
			}
			row, done := view.Events[wantEvents-2], view.Events[wantEvents-1]
			charged := totalBudget - budget
			if row.SourceOffset != int64(len(meta)+len(long)) || done.SourceOffset != int64(len(data)) {
				t.Fatalf("incorrect offsets or budget: row=%d done=%d read=%d", row.SourceOffset, done.SourceOffset, totalBudget-budget)
			}
			if len(data) <= totalBudget && charged != int64(len(data)) || len(data) > totalBudget && (charged < agent.MaxOutputLine || budget <= 0) {
				t.Fatalf("incorrect byte charge: read=%d remaining=%d", charged, budget)
			}
			if oversized {
				if row.Type != "provider_warning" || !row.Truncated || row.OriginalBytes != int64(len(long)) {
					t.Fatalf("missing truncation warning: %+v", row)
				}
			} else if row.Type != "message" || row.Text != "long row" {
				t.Fatalf("long record was not parsed: %+v", row)
			}
			if tc.provider == "codex" {
				if string(done.Raw) != "" || done.Type != "provider_event" {
					t.Fatalf("completion row was not imported: %+v", done)
				}
			} else if done.State != "completed" || done.Text != "done" {
				t.Fatalf("completion state was not imported: %+v", done)
			}
			budget = totalBudget
			replay, err := TryReadSessionLifecycleBounded(t.Context(), dir, tc.provider, cwd, home, "ours", true, view.Cursor, 10, &budget)
			if err != nil || !replay.SourceComplete || len(replay.Events) != 0 || replay.HeadCursor != view.HeadCursor {
				t.Fatalf("reopened import replayed records or could not reach the end: %+v, %v", replay, err)
			}
			t.Logf("%s imported through byte %d after a %d-byte record (truncation warning=%t, charged=%d)", tc.provider, done.SourceOffset, size, oversized, charged)
		})
	}
}
