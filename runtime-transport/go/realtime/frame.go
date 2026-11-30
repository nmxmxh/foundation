// Package realtime is the realtime lane's hot plane: the binary realtime
// frame, version 1 (specified in foundation/v1/realtime.proto).
//
//	header 8 B   magic 0x52 · version u8 · record count u16 · tick u32
//	record       kind u8 · length u16 · payload
//
// Writers encode a record once and share it: a per-subscriber frame is a
// header plus a list of shared records (projectiongw Frame.Chunks), written in
// one vectored write without copying. Readers walk records in place, with no
// allocation, and skip kinds they do not know.
package realtime

import (
	"encoding/binary"
	"errors"
)

const (
	// Magic is the first byte of every realtime frame.
	Magic byte = 0x52
	// Version is the frame version this package reads and writes.
	Version byte = 1
	// HeaderBytes is the size of a frame header.
	HeaderBytes = 8
	// RecordHeaderBytes is the size of a record's kind and length.
	RecordHeaderBytes = 3
	// MaxPayloadBytes is the largest record payload.
	MaxPayloadBytes = 0xffff
	// MaxRecords is the most records one frame counts.
	MaxRecords = 0xffff
	// FirstFoundationKind starts the kinds reserved for Foundation; 1 to 127
	// belong to the application, and 0 is never used.
	FirstFoundationKind byte = 128
)

var (
	// ErrFrame reports a frame that is not a version 1 realtime frame.
	ErrFrame = errors.New("realtime: malformed frame")
	// ErrRecord reports a record that does not fit its frame or its bounds.
	ErrRecord = errors.New("realtime: malformed record")
)

// AppendHeader appends a frame header.
func AppendHeader(dst []byte, tick uint32, records int) []byte {
	dst = append(dst, Magic, Version)
	// #nosec G115 -- clamped to [0, MaxRecords] (0xffff).
	dst = binary.LittleEndian.AppendUint16(dst, uint16(max(0, min(records, MaxRecords))))
	return binary.LittleEndian.AppendUint32(dst, tick)
}

// AppendRecord appends one record. The payload must be at most MaxPayloadBytes.
// A longer payload is cut there, so the bytes past the length field are never
// read as more records.
func AppendRecord(dst []byte, kind byte, payload []byte) []byte {
	payload = payload[:min(len(payload), MaxPayloadBytes)]
	dst = append(dst, kind)
	// #nosec G115 -- cut to MaxPayloadBytes (0xffff) above.
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(payload)))
	return append(dst, payload...)
}

// BeginRecord appends a record header for a payload of n bytes the caller
// appends next, so a record is written in place without a temporary payload.
func BeginRecord(dst []byte, kind byte, n int) []byte {
	dst = append(dst, kind)
	// #nosec G115 -- clamped to [0, MaxPayloadBytes] (0xffff).
	return binary.LittleEndian.AppendUint16(dst, uint16(max(0, min(n, MaxPayloadBytes))))
}

// Header is a decoded frame header.
type Header struct {
	Tick    uint32
	Records int
}

// Reader walks a frame's records in place.
type Reader struct {
	Header Header
	rest   []byte
	seen   int
	err    error
}

// NewReader checks a frame's header and returns a reader over its records.
func NewReader(frame []byte) (Reader, error) {
	if len(frame) < HeaderBytes || frame[0] != Magic || frame[1] != Version {
		return Reader{}, ErrFrame
	}
	return Reader{
		Header: Header{Records: int(binary.LittleEndian.Uint16(frame[2:])), Tick: binary.LittleEndian.Uint32(frame[4:])},
		rest:   frame[HeaderBytes:],
	}, nil
}

// Next returns the next record. The payload aliases the frame. It returns
// false at the end, or on a malformed record (see Err).
func (r *Reader) Next() (kind byte, payload []byte, ok bool) {
	if r.err != nil || len(r.rest) == 0 {
		if r.err == nil && r.seen != r.Header.Records {
			r.err = ErrRecord
		}
		return 0, nil, false
	}
	if len(r.rest) < RecordHeaderBytes {
		r.err = ErrRecord
		return 0, nil, false
	}
	kind = r.rest[0]
	n := int(binary.LittleEndian.Uint16(r.rest[1:]))
	if kind == 0 || len(r.rest) < RecordHeaderBytes+n {
		r.err = ErrRecord
		return 0, nil, false
	}
	payload = r.rest[RecordHeaderBytes : RecordHeaderBytes+n : RecordHeaderBytes+n]
	r.rest = r.rest[RecordHeaderBytes+n:]
	r.seen++
	return kind, payload, true
}

// Err reports a malformed record, or a frame whose count disagrees with its records.
func (r *Reader) Err() error { return r.err }
