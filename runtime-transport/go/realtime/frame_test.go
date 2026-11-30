package realtime

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

type vectors struct {
	Frames []struct {
		Name    string `json:"name"`
		Tick    uint32 `json:"tick"`
		Records []struct {
			Kind    byte   `json:"kind"`
			Payload string `json:"payload"`
		} `json:"records"`
		Hex string `json:"hex"`
	} `json:"frames"`
	Malformed []struct {
		Name string `json:"name"`
		Hex  string `json:"hex"`
	} `json:"malformed"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("../../schemas/foundation/v1/realtime_frame_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestFrameVectors writes and reads every golden frame; the TS codec reads the
// same file, so the two languages cannot drift.
func TestFrameVectors(t *testing.T) {
	v := loadVectors(t)
	for _, f := range v.Frames {
		out := AppendHeader(nil, f.Tick, len(f.Records))
		for _, r := range f.Records {
			payload, _ := hex.DecodeString(r.Payload)
			out = AppendRecord(out, r.Kind, payload)
		}
		if got := hex.EncodeToString(out); got != f.Hex {
			t.Fatalf("%s: wrote %s, want %s", f.Name, got, f.Hex)
		}
		reader, err := NewReader(out)
		if err != nil || reader.Header.Tick != f.Tick || reader.Header.Records != len(f.Records) {
			t.Fatalf("%s: header %+v %v", f.Name, reader.Header, err)
		}
		for i := 0; ; i++ {
			kind, payload, ok := reader.Next()
			if !ok {
				if i != len(f.Records) || reader.Err() != nil {
					t.Fatalf("%s: stopped at %d: %v", f.Name, i, reader.Err())
				}
				break
			}
			if kind != f.Records[i].Kind || hex.EncodeToString(payload) != f.Records[i].Payload {
				t.Fatalf("%s: record %d = %d %x", f.Name, i, kind, payload)
			}
		}
	}
	for _, m := range v.Malformed {
		raw, _ := hex.DecodeString(m.Hex)
		reader, err := NewReader(raw)
		if err != nil {
			continue
		}
		for {
			if _, _, ok := reader.Next(); !ok {
				break
			}
		}
		if reader.Err() == nil {
			t.Fatalf("%s: accepted", m.Name)
		}
	}
}

func TestBeginRecordWritesInPlace(t *testing.T) {
	out := BeginRecord(nil, 5, 2)
	out = append(out, 0xaa, 0xbb)
	if hex.EncodeToString(out) != "050200aabb" {
		t.Fatalf("%x", out)
	}
}

func BenchmarkReadFrame(b *testing.B) {
	frame := AppendHeader(nil, 1, 64)
	payload := make([]byte, 22)
	for range 64 {
		frame = AppendRecord(frame, 2, payload)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for b.Loop() {
		reader, _ := NewReader(frame)
		for {
			if _, _, ok := reader.Next(); !ok {
				break
			}
		}
	}
}

func TestReaderRejectsTruncatedRecordHeader(t *testing.T) {
	frame := append(AppendHeader(nil, 1, 1), 1, 0)
	reader, err := NewReader(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := reader.Next(); ok {
		t.Fatal("a truncated record header was accepted")
	}
	if reader.Err() != ErrRecord {
		t.Fatalf("err = %v", reader.Err())
	}
}

// TestAppendRecordKeepsFramingPastTheLimit fails if bytes past the length field stay in the frame.
func TestAppendRecordKeepsFramingPastTheLimit(t *testing.T) {
	frame := AppendHeader(nil, 1, 2)
	frame = AppendRecord(frame, 5, make([]byte, MaxPayloadBytes+300))
	frame = AppendRecord(frame, 6, []byte{9})
	reader, err := NewReader(frame)
	if err != nil {
		t.Fatal(err)
	}
	if kind, payload, ok := reader.Next(); !ok || kind != 5 || len(payload) != MaxPayloadBytes {
		t.Fatalf("first record = (%d, %d bytes, %v)", kind, len(payload), ok)
	}
	if kind, payload, ok := reader.Next(); !ok || kind != 6 || len(payload) != 1 {
		t.Fatalf("second record = (%d, %v, %v): framing lost", kind, payload, ok)
	}
}
