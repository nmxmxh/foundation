package eventlog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
)

func sampleArchiveRows() []ArchivedEvent {
	at := time.Date(2026, 11, 1, 3, 4, 5, 123456000, time.UTC)
	return []ArchivedEvent{
		{ID: 7, CreatedAt: at, EventID: "evt_a", EventType: "order:place:success", OrganizationID: "org_1", Envelope: []byte{1, 2, 3}, Published: true},
		{ID: 9, CreatedAt: at.Add(time.Second), EventID: "evt_b", EventType: "order:place:failed", Envelope: []byte{}, DeadLetter: true},
	}
}

func TestArchiveSegmentRoundTrip(t *testing.T) {
	rows := sampleArchiveRows()
	segment, err := buildArchiveSegment("/cold/", DefaultTable, rows, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if segment.Key != "cold/2026-11-01/2026-11-01_7-9.fea.zst" {
		t.Fatalf("Key = %q", segment.Key)
	}
	if segment.Rows != 2 || segment.FirstID != 7 || segment.LastID != 9 || len(segment.SHA256) != 64 || segment.RawBytes == 0 {
		t.Fatalf("segment = %+v", segment)
	}
	got, err := ReadArchive(segment.Payload, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows[1].Envelope = nil // an empty envelope decodes as an empty slice
	got[1].Envelope = nil
	if !reflect.DeepEqual(got, rows) {
		t.Fatalf("round trip = %+v, want %+v", got, rows)
	}
	if key := archiveKey("", rows[0], 9); key != "2026-11-01/2026-11-01_7-9.fea.zst" {
		t.Fatalf("key without prefix = %q", key)
	}
	if _, err := buildArchiveSegment("p", "s", nil, time.Now()); err == nil {
		t.Fatal("empty segment must fail")
	}
}

func TestReadArchiveRejectsCorruptSegments(t *testing.T) {
	raw := encodeArchive(sampleArchiveRows())
	zstd := func(b []byte) []byte {
		out, err := compress.CompressZstd(b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	cases := map[string][]byte{
		"not zstd":   []byte("plain text"),
		"bad magic":  zstd([]byte("XXXX\x01")),
		"short":      zstd([]byte("FE")),
		"no count":   zstd([]byte(archiveMagic)),
		"huge count": zstd(append([]byte(archiveMagic), 0xff, 0x01)),
		"truncated":  zstd(raw[:len(raw)-2]),
		"trailing":   zstd(append(append([]byte(nil), raw...), 0)),
		"bad length": zstd(append([]byte(archiveMagic), 1, 2, 2, 0, 0x7f)),
	}
	for name, payload := range cases {
		if _, err := ReadArchive(payload, 0); !errors.Is(err, ErrArchiveCorrupt) {
			t.Errorf("%s: error = %v, want ErrArchiveCorrupt", name, err)
		}
	}
	if _, err := ReadArchive(zstd(raw), 4); !errors.Is(err, ErrArchiveCorrupt) {
		t.Errorf("decoded size above the bound must fail, got %v", err)
	}
}

func TestDirArchiveSink(t *testing.T) {
	root := t.TempDir()
	sink := DirArchiveSink{Root: root}
	ctx := context.Background()
	segment := ArchiveSegment{Key: "eventlog/2026-11-01/a.fea.zst", Payload: []byte("payload")}
	if err := sink.WriteArchive(ctx, segment); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "eventlog", "2026-11-01", "a.fea.zst")); err != nil || string(got) != "payload" {
		t.Fatalf("written = %q, %v", got, err)
	}
	segment.Payload = []byte("rewrite")
	if err := sink.WriteArchive(ctx, segment); err != nil {
		t.Fatalf("rewriting the same key must succeed: %v", err)
	}
	for _, key := range []string{"../escape", "/abs/key", "."} {
		if err := sink.WriteArchive(ctx, ArchiveSegment{Key: key}); err == nil {
			t.Errorf("key %q must be rejected", key)
		}
	}
	if err := (DirArchiveSink{}).WriteArchive(ctx, segment); err == nil {
		t.Error("empty root must be rejected")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := sink.WriteArchive(cancelled, segment); err == nil {
		t.Error("cancelled context must be rejected")
	}
	blocker := filepath.Join(root, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (DirArchiveSink{Root: blocker}).WriteArchive(ctx, segment); err == nil {
		t.Error("a root that is a file must fail")
	}
}

func TestArchiveSinkFunc(t *testing.T) {
	var got string
	sink := ArchiveSinkFunc(func(_ context.Context, s ArchiveSegment) error {
		got = s.Key
		return nil
	})
	if err := sink.WriteArchive(context.Background(), ArchiveSegment{Key: "k"}); err != nil || got != "k" {
		t.Fatalf("ArchiveSinkFunc = %q, %v", got, err)
	}
}
