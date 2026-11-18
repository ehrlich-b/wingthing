package agent

import (
	"bufio"
	"io"
	"log/slog"

	"github.com/ehrlich-b/wingthing/internal/lineio"
)

// MaxOutputLine is the largest provider JSON record to decode, excluding its
// line ending. Larger records are skipped so the next event can still be read.
const MaxOutputLine = 8 << 20

func readProviderLines(r io.Reader, provider string, handle func(string)) error {
	reader := bufio.NewReader(r)
	for {
		line, size, oversized, err := lineio.ReadRecord(reader, MaxOutputLine)
		if oversized {
			slog.Warn("oversized agent event skipped", "provider", provider, "record_bytes", size, "limit", MaxOutputLine)
		} else if len(line) > 0 || err == nil {
			handle(string(line))
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
