// Package lineio reads newline-delimited records with bounded memory.
package lineio

import (
	"bufio"
	"bytes"
)

// Read returns the first limit bytes of a line and the total bytes consumed,
// including the newline when present. A long line is drained before returning.
func Read(r *bufio.Reader, limit int) (line []byte, size int64, err error) {
	return read(r, limit, nil)
}

func read(r *bufio.Reader, limit int, budget *ReadBudget) (line []byte, size int64, err error) {
	for {
		part, err := r.ReadSlice('\n')
		size += int64(len(part))
		line = append(line, part[:min(len(part), limit-len(line))]...)
		if err != bufio.ErrBufferFull {
			return line, size, err
		}
		if budget != nil && size > int64(limit) {
			budget.draining = true
		}
	}
}

// ReadRecord reads a record whose byte limit excludes LF or CRLF. If it is
// oversized, the record is omitted and size still includes all consumed bytes.
func ReadRecord(r *bufio.Reader, limit int) (record []byte, size int64, oversized bool, err error) {
	return (*ReadBudget)(nil).ReadRecord(r, limit)
}

// ReadRecord meters the record prefix and drains a confirmed oversized suffix
// with fixed memory and cancellation. The reader must be backed by Wrap.
func (b *ReadBudget) ReadRecord(r *bufio.Reader, limit int) (record []byte, size int64, oversized bool, err error) {
	record, size, err = read(r, limit+2, b)
	if b != nil && b.draining {
		b.draining = false
		// ReadSlice can have read ahead into the next record while draining.
		b.charge(int64(r.Buffered()))
	}
	if size > int64(len(record)) {
		return nil, size, true, err
	}
	record = bytes.TrimSuffix(bytes.TrimSuffix(record, []byte{'\n'}), []byte{'\r'})
	if len(record) > limit {
		return nil, size, true, err
	}
	return record, size, false, err
}
