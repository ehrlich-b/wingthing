package lineio

import (
	"bufio"
	"context"
	"errors"
	"io"
)

var ErrReadBudget = errors.New("record read budget reached")

// ReadBudget meters reads against one or more shared byte counters. Only
// discarded record suffixes and replay of committed offsets bypass the meter.
type ReadBudget struct {
	ctx       context.Context
	remaining []*int64
	draining  bool
}

func NewReadBudget(ctx context.Context, remaining ...*int64) *ReadBudget {
	return &ReadBudget{ctx: ctx, remaining: remaining}
}

func (b *ReadBudget) Err() error { return b.ctx.Err() }

func (b *ReadBudget) charge(n int64) {
	for _, left := range b.remaining {
		*left = max(0, *left-n)
	}
}

func (b *ReadBudget) Wrap(r io.Reader) io.Reader {
	if b == nil {
		return r
	}
	return budgetReader{reader: r, budget: b}
}

type budgetReader struct {
	reader io.Reader
	budget *ReadBudget
}

func (r budgetReader) Read(p []byte) (int, error) {
	b := r.budget
	if err := b.Err(); err != nil {
		return 0, err
	}
	if b.draining {
		return r.reader.Read(p)
	}
	left := int64(len(p))
	for _, remaining := range b.remaining {
		left = min(left, *remaining)
	}
	if left <= 0 {
		return 0, ErrReadBudget
	}
	n, err := r.reader.Read(p[:left])
	b.charge(int64(n))
	return n, err
}

// Replay advances a wrapped stream through a previously committed offset.
// Compressed streams must decompress these bytes again to reach new records.
func (b *ReadBudget) Replay(r *bufio.Reader, size int64) error {
	if b == nil {
		_, err := io.CopyN(io.Discard, r, size)
		return err
	}
	buffered := int64(r.Buffered())
	b.draining = true
	n, err := io.CopyN(io.Discard, r, size)
	b.draining = false
	if n >= buffered {
		b.charge(int64(r.Buffered()))
	}
	return err
}
