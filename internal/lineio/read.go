// Package lineio reads newline-delimited records with bounded memory.
package lineio

import (
	"bufio"
	"bytes"
	"io"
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
	b.endDrain(r)
	return recordResult(record, size, limit, err)
}

// InspectRecord streams one physical line to inspect, retaining the same
// capped prefix as ReadRecord. A successful inspector must read through EOF.
func (b *ReadBudget) InspectRecord(r *bufio.Reader, limit int, inspect func(io.Reader) error) ([]byte, int64, bool, error) {
	stream := recordStream{reader: r, budget: b, limit: limit + 2}
	defer b.endDrain(r)
	err := inspect(&stream)
	if stream.err != nil && stream.err != io.EOF {
		err = stream.err
	} else if err == nil {
		err = stream.err
	}
	return recordResult(stream.prefix, stream.size, limit, err)
}

func (b *ReadBudget) endDrain(r *bufio.Reader) {
	if b != nil && b.draining {
		b.draining = false
		// ReadSlice can have read ahead into the next record while draining.
		b.charge(int64(r.Buffered()))
	}
}

func recordResult(record []byte, size int64, limit int, err error) ([]byte, int64, bool, error) {
	if size > int64(len(record)) {
		return nil, size, true, err
	}
	record = bytes.TrimSuffix(bytes.TrimSuffix(record, []byte{'\n'}), []byte{'\r'})
	if len(record) > limit {
		return nil, size, true, err
	}
	return record, size, false, err
}

type recordStream struct {
	reader  *bufio.Reader
	budget  *ReadBudget
	limit   int
	prefix  []byte
	pending []byte
	size    int64
	ended   bool
	err     error
}

func (s *recordStream) Read(p []byte) (int, error) {
	if len(s.pending) == 0 && !s.ended {
		part, err := s.reader.ReadSlice('\n')
		s.pending = part
		s.size += int64(len(part))
		s.prefix = append(s.prefix, part[:min(len(part), s.limit-len(s.prefix))]...)
		if err != bufio.ErrBufferFull {
			s.ended, s.err = true, err
		} else if s.budget != nil && s.size > int64(s.limit) {
			s.budget.draining = true
		}
	}
	if len(s.pending) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		return 0, io.EOF
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}
