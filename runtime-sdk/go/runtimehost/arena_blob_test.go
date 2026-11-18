package runtimehost

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/runtime-sdk/go/runtimehost/generated"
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
	if _, err := pool.Acquire(); err != ErrArenaPoolAbsent {
		t.Fatalf("acquire err %v", err)
	}
	if NewArenaPool(nil, 2) != nil {
		t.Fatal("a pool without workers")
	}
}

// blobKernel copies the input slab to the output slab, as ArenaBlobUnit does.
// When hold is set, the first exchange waits and then writes 0xEE to its output.
type blobKernel struct {
	arena   *Arena
	calls   atomic.Int32
	hold    chan struct{}
	started chan struct{}
}

func (k *blobKernel) Exchange(_ context.Context, _ string, raw []byte) error {
	call := k.calls.Add(1)
	at := bytes.Index(raw, []byte("BLBA"))
	if at < 0 {
		return errors.New("no blob request")
	}
	output, err := k.arena.ReadSlab(binary.LittleEndian.Uint32(raw[at+8:]))
	if err != nil {
		return err
	}
	if call == 1 && k.hold != nil {
		close(k.started)
		<-k.hold
		for i := range output {
			output[i] = 0xEE
		}
		return nil
	}
	input, err := k.arena.ReadSlab(binary.LittleEndian.Uint32(raw[at+4:]))
	if err != nil {
		return err
	}
	buffer, err := NewBuffer(raw)
	if err != nil {
		return err
	}
	var written [4]byte
	binary.LittleEndian.PutUint32(written[:], uint32(copy(output, input)))
	return buffer.SetOutputBytes(written[:])
}

func (k *blobKernel) Close() error   { return nil }
func (k *blobKernel) Restart() error { return nil }

func blobPool(t *testing.T, kernels ...*blobKernel) *ArenaPool {
	t.Helper()
	workers := make([]*processWorker, len(kernels))
	for i, kernel := range kernels {
		arena, err := NewArenaOver(make([]byte, generated.ARENA_MIN_BYTES))
		if err != nil {
			t.Fatal(err)
		}
		kernel.arena = arena
		workers[i] = &processWorker{logger: testLogger(t), mode: ProcessTransportStdio, testExchange: kernel, arena: arena}
	}
	pool := &ProcessPool{allWorkers: workers, exchangeTimeout: time.Minute}
	pool.bufferPool.New = newPooledBuffer
	return NewArenaPool(pool, len(kernels))
}

// An abandoned kernel keeps writing its output slab. The next caller must not
// stage into that arena until the kernel has ended.
func TestAbandonedBlobExchangeKeepsArenaUntilSettled(t *testing.T) {
	kernel := &blobKernel{hold: make(chan struct{}), started: make(chan struct{})}
	pool := blobPool(t, kernel)

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := pool.ExecuteBlob(ctx, "unit", bytes.Repeat([]byte{1}, 64), 4096)
		first <- err
	}()
	<-kernel.started
	cancel()
	if err := <-first; !errors.Is(err, ErrExchangeAbandoned) {
		t.Fatalf("first caller err = %v", err)
	}

	want := bytes.Repeat([]byte{0x22}, 32*1024)
	type result struct {
		out []byte
		err error
	}
	second := make(chan result, 1)
	go func() {
		out, err := pool.ExecuteBlob(context.Background(), "unit", want, 64*1024)
		second <- result{out, err}
	}()
	select {
	case got := <-second:
		t.Fatalf("second caller ran during the abandoned exchange: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	close(kernel.hold)
	got := <-second
	if got.err != nil {
		t.Fatal(got.err)
	}
	if !bytes.Equal(got.out, want) {
		t.Fatal("the abandoned exchange corrupted the next result")
	}
}

func TestArenaPoolSkipsBusyWorkerAndHonoursDeadline(t *testing.T) {
	busy, idle := &blobKernel{}, &blobKernel{}
	pool := blobPool(t, busy, idle)

	held, err := pool.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	// The other worker serves every call while the first lease is held.
	for range 4 {
		if _, err := pool.ExecuteBlob(context.Background(), "unit", []byte{1}, 64); err != nil {
			t.Fatal(err)
		}
	}
	if idle.calls.Load() != 4 || busy.calls.Load() != 0 {
		t.Fatalf("busy=%d idle=%d", busy.calls.Load(), idle.calls.Load())
	}

	second, err := pool.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := pool.ExecuteBlob(ctx, "unit", []byte{1}, 64); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if _, err := pool.AcquireContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired acquire err = %v", err)
	}

	held.Release()
	held.Release() // a second release must not add a worker
	second.Release()
	if got := len(pool.free); got != 2 {
		t.Fatalf("free workers = %d, want 2", got)
	}
}
