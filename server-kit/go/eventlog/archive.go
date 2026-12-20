package eventlog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
)

// An archive segment is the minified, simplified form of settled event log
// rows. It keeps the binary envelope, which already carries the correlation
// ID, metadata, schema version, payload encoding, and timestamp. It also
// keeps the few columns a reader needs to scan without a decode. It drops the
// delivery bookkeeping (claims, attempts, errors) and the JSONB metadata copy.
//
// Layout before zstd compression, all integers as varints:
//
//	"FEA1" | count | count × record
//	record = id | created_at (unix µs) | flags | event_id | event_type |
//	         organization_id | envelope
//
// Strings and the envelope are length-prefixed. flags bit 0 means the row
// was published; bit 1 means it reached max attempts unpublished (a dead
// letter). The segment is self-checking through ArchiveSegment.SHA256.
const archiveMagic = "FEA1"

// ArchiveContentType is the media type of a compressed archive segment.
const ArchiveContentType = "application/vnd.foundation.eventlog-archive+zstd"

// DefaultArchiveMaxDecoded bounds a decoded segment in ReadArchive.
const DefaultArchiveMaxDecoded = 256 << 20

const (
	archiveFlagPublished  = 1 << 0
	archiveFlagDeadLetter = 1 << 1
)

var (
	// ErrArchiveSinkRequired reports maintenance with no archive sink and no DiscardWithoutArchive.
	ErrArchiveSinkRequired = errors.New("eventlog archive sink is required, or set DiscardWithoutArchive")
	// ErrArchiveCorrupt reports an archive segment that fails its integrity check.
	ErrArchiveCorrupt = errors.New("eventlog archive segment is corrupt")
)

// ArchivedEvent is one row in an archive segment.
type ArchivedEvent struct {
	ID             int64
	CreatedAt      time.Time
	EventID        string
	EventType      string
	OrganizationID string
	Envelope       []byte
	Published      bool
	DeadLetter     bool
}

// ArchiveSegment is one compressed batch of archived rows.
//
// Key names the UTC day of the rows and their ID range. It is stable for the
// same rows: a retry after a crash writes the same key.
// A sink must make the segment durable before WriteArchive returns, because
// the rows are deleted after it returns.
type ArchiveSegment struct {
	Key       string
	Source    string // partition or table the rows came from
	FirstID   int64
	LastID    int64
	Rows      int
	FirstAt   time.Time
	LastAt    time.Time
	Payload   []byte // zstd-compressed segment
	RawBytes  int    // size before compression
	SHA256    string // hex digest of Payload
	CreatedAt time.Time
}

// ArchiveSink stores archive segments durably.
type ArchiveSink interface {
	WriteArchive(ctx context.Context, segment ArchiveSegment) error
}

// ArchiveSinkFunc adapts a function to ArchiveSink. Use it to write segments
// to an object store, for example with objectstore.Store.PutBytes and
// ArchiveContentType.
type ArchiveSinkFunc func(ctx context.Context, segment ArchiveSegment) error

// WriteArchive calls f.
func (f ArchiveSinkFunc) WriteArchive(ctx context.Context, segment ArchiveSegment) error {
	return f(ctx, segment)
}

// DirArchiveSink writes segments as files under a root directory. It writes a
// temporary file, syncs it, renames it into place, and syncs the directory.
type DirArchiveSink struct {
	Root string
}

// WriteArchive stores one segment at Root/Key.
func (d DirArchiveSink) WriteArchive(ctx context.Context, segment ArchiveSegment) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(d.Root) == "" {
		return errors.New("eventlog dir archive sink requires a root")
	}
	clean := filepath.Clean(filepath.FromSlash(segment.Key))
	if clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return fmt.Errorf("eventlog archive key %q is not a relative path", segment.Key)
	}
	path := filepath.Join(d.Root, clean)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return writeFileDurable(dir, path, segment.Payload)
}

func writeFileDurable(dir, path string, payload []byte) error {
	tmp, err := os.CreateTemp(dir, ".segment-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	// #nosec G304 -- dir is filepath.Dir(path) of the caller-provided archive path.
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := handle.Sync()
	closeErr := handle.Close()
	return errors.Join(syncErr, closeErr)
}

// archiveKey names a file by the UTC day of its rows and their ID range:
// <prefix>/2026-11-10/2026-11-10_120-4810.fea.zst. Every row in a file has
// the same day, so the name says what the file holds.
func archiveKey(prefix string, first ArchivedEvent, lastID int64) string {
	day := first.CreatedAt.UTC().Format(time.DateOnly)
	name := fmt.Sprintf("%s/%s_%d-%d.fea.zst", day, day, first.ID, lastID)
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		return prefix + "/" + name
	}
	return name
}

// buildArchiveSegment encodes and compresses rows. rows must be non-empty and
// in ascending ID order.
func buildArchiveSegment(prefix, source string, rows []ArchivedEvent, now time.Time) (ArchiveSegment, error) {
	if len(rows) == 0 {
		return ArchiveSegment{}, errors.New("eventlog archive segment needs rows")
	}
	raw := encodeArchive(rows)
	payload, err := compress.CompressZstd(raw)
	if err != nil {
		return ArchiveSegment{}, err
	}
	digest := sha256.Sum256(payload)
	first, last := rows[0], rows[len(rows)-1]
	return ArchiveSegment{
		Key:       archiveKey(prefix, first, last.ID),
		Source:    source,
		FirstID:   first.ID,
		LastID:    last.ID,
		Rows:      len(rows),
		FirstAt:   first.CreatedAt.UTC(),
		LastAt:    last.CreatedAt.UTC(),
		Payload:   payload,
		RawBytes:  len(raw),
		SHA256:    hex.EncodeToString(digest[:]),
		CreatedAt: now.UTC(),
	}, nil
}

func encodeArchive(rows []ArchivedEvent) []byte {
	size := len(archiveMagic) + binary.MaxVarintLen64
	for i := range rows {
		size += 6*binary.MaxVarintLen64 + len(rows[i].EventID) + len(rows[i].EventType) +
			len(rows[i].OrganizationID) + len(rows[i].Envelope)
	}
	out := make([]byte, 0, size)
	out = append(out, archiveMagic...)
	out = binary.AppendUvarint(out, uint64(len(rows)))
	for i := range rows {
		row := &rows[i]
		var flags uint64
		if row.Published {
			flags |= archiveFlagPublished
		}
		if row.DeadLetter {
			flags |= archiveFlagDeadLetter
		}
		out = binary.AppendVarint(out, row.ID)
		out = binary.AppendVarint(out, row.CreatedAt.UnixMicro())
		out = binary.AppendUvarint(out, flags)
		out = appendArchiveBytes(out, []byte(row.EventID))
		out = appendArchiveBytes(out, []byte(row.EventType))
		out = appendArchiveBytes(out, []byte(row.OrganizationID))
		out = appendArchiveBytes(out, row.Envelope)
	}
	return out
}

func appendArchiveBytes(out, value []byte) []byte {
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}

// ReadArchive decodes a compressed segment. maxDecoded bounds the decoded
// size; zero or less uses DefaultArchiveMaxDecoded.
func ReadArchive(payload []byte, maxDecoded int64) ([]ArchivedEvent, error) {
	if maxDecoded <= 0 {
		maxDecoded = DefaultArchiveMaxDecoded
	}
	raw, err := compress.DecompressWithEncodingLimit(payload, compress.EncodingZstd, maxDecoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrArchiveCorrupt, err)
	}
	if !strings.HasPrefix(string(raw[:min(len(raw), len(archiveMagic))]), archiveMagic) {
		return nil, fmt.Errorf("%w: bad magic", ErrArchiveCorrupt)
	}
	reader := archiveReader{buf: raw[len(archiveMagic):]}
	count := reader.uvarint()
	// Each record takes at least seven bytes, so a larger count is corrupt.
	if reader.err != nil || count > uint64(len(reader.buf))/7 {
		return nil, fmt.Errorf("%w: bad count", ErrArchiveCorrupt)
	}
	rows := make([]ArchivedEvent, 0, count)
	for i := range count {
		rows = append(rows, reader.record())
		if reader.err != nil {
			return nil, fmt.Errorf("%w: record %d: %v", ErrArchiveCorrupt, i, reader.err)
		}
	}
	if len(reader.buf) != 0 {
		return nil, fmt.Errorf("%w: %d trailing bytes", ErrArchiveCorrupt, len(reader.buf))
	}
	return rows, nil
}

type archiveReader struct {
	buf []byte
	err error
}

func (r *archiveReader) record() ArchivedEvent {
	// Fields are read one statement at a time, in wire order.
	var event ArchivedEvent
	event.ID = r.varint()
	event.CreatedAt = time.UnixMicro(r.varint()).UTC()
	flags := r.uvarint()
	event.Published = flags&archiveFlagPublished != 0
	event.DeadLetter = flags&archiveFlagDeadLetter != 0
	event.EventID = string(r.bytes())
	event.EventType = string(r.bytes())
	event.OrganizationID = string(r.bytes())
	event.Envelope = r.bytes()
	return event
}

func (r *archiveReader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	value, n := binary.Uvarint(r.buf)
	if n <= 0 {
		r.err = errors.New("bad uvarint")
		return 0
	}
	r.buf = r.buf[n:]
	return value
}

func (r *archiveReader) varint() int64 {
	if r.err != nil {
		return 0
	}
	value, n := binary.Varint(r.buf)
	if n <= 0 {
		r.err = errors.New("bad varint")
		return 0
	}
	r.buf = r.buf[n:]
	return value
}

func (r *archiveReader) bytes() []byte {
	size := r.uvarint()
	if r.err != nil {
		return nil
	}
	if size > uint64(len(r.buf)) {
		r.err = errors.New("length past end")
		return nil
	}
	value := append([]byte(nil), r.buf[:size]...)
	r.buf = r.buf[size:]
	return value
}
