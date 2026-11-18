// Package lineio reads newline-delimited records with bounded memory.
package lineio

import (
	"bufio"
	"bytes"
)

// Read returns the first limit bytes of a line and the total bytes consumed,
// including the newline when present. A long line is drained before returning.
func Read(r *bufio.Reader, limit int) (line []byte, size int64, err error) {
	for {
		part, err := r.ReadSlice('\n')
		size += int64(len(part))
		line = append(line, part[:min(len(part), limit-len(line))]...)
		if err != bufio.ErrBufferFull {
			return line, size, err
		}
	}
}

// ReadRecord reads a record whose byte limit excludes LF or CRLF. If it is
// oversized, the record is omitted and size still includes all consumed bytes.
func ReadRecord(r *bufio.Reader, limit int) (record []byte, size int64, oversized bool, err error) {
	record, size, err = Read(r, limit+2)
	if size > int64(len(record)) {
		return nil, size, true, err
	}
	record = bytes.TrimSuffix(bytes.TrimSuffix(record, []byte{'\n'}), []byte{'\r'})
	if len(record) > limit {
		return nil, size, true, err
	}
	return record, size, false, err
}
