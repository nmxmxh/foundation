package runtimehost

import (
	"encoding/binary"
	"testing"
)

func TestArenaBlobRequestLayout(t *testing.T) {
	payload := packArenaBlobRequest(7, 9)
	if len(payload) != ArenaBlobRequestBytes {
		t.Fatalf("len %d", len(payload))
	}
	// "ABLB" little-endian, as ovrt_native::ARENA_BLOB_MAGIC reads it.
	if string(payload[0:4]) != "BLBA" || binary.LittleEndian.Uint32(payload[4:]) != 7 || binary.LittleEndian.Uint32(payload[8:]) != 9 {
		t.Fatalf("payload % x", payload)
	}
}

func TestArenaPoolAbsent(t *testing.T) {
	var pool *ArenaPool
	if _, err := pool.ExecuteBlob(t.Context(), "unit", []byte{1}, 8); err != ErrArenaPoolAbsent {
		t.Fatalf("err %v", err)
	}
	if NewArenaPool(nil, 2) != nil {
		t.Fatal("a pool without workers")
	}
}
