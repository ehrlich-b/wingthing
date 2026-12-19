package lineio

import (
	"bufio"
	"context"
	"errors"
	"strings"
	"testing"
)

type cancelAfterRead struct {
	*strings.Reader
	cancel context.CancelFunc
}

func (r cancelAfterRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestReadBudgetCancelsOversizedDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	remaining := int64(16)
	budget := NewReadBudget(ctx, &remaining)
	source := cancelAfterRead{Reader: strings.NewReader(strings.Repeat("x", 64) + "\ndone\n"), cancel: cancel}
	r := bufio.NewReaderSize(budget.Wrap(source), 16)
	_, size, oversized, err := budget.ReadRecord(r, 8)
	if size != 16 || !oversized || remaining != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("size=%d oversized=%t remaining=%d error=%v", size, oversized, remaining, err)
	}
}
