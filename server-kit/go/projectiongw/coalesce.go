package projectiongw

// Coalesced writes: one syscall for every frame a connection has due.
//
// The fan-out soak in ovasabi (docs/foundation/realtime_websocket_handover.md,
// F1) measured about 60% of CPU in socket syscalls, at one write a frame a
// subscriber, while Hermes and the hub took under 2%. A player following its
// own cell and eight neighbours received nine frames a tick and paid nine
// writes.
//
// The coalescer keeps the wire unchanged: the client still reads one
// WebSocket message a frame. The server builds the frame headers itself
// (server frames are unmasked) and hands headers and payloads to the kernel in
// one vectored write (`net.Buffers`, writev on TCP). Off TCP (for example TLS)
// it copies the batch into one buffer and writes once.
//
// It writes under the same mutex as the gorilla writer that sends pings, and a
// gorilla `WriteMessage` leaves nothing buffered, so the two never interleave
// inside a frame. Compression is never negotiated by `projectionUpgrader`; a
// compressed connection could not be written this way.

import (
	"encoding/binary"
	"net"
	"runtime"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// coalesceMaxFrames bounds one batch, so one write never holds the lock
	// for a long stream of frames.
	coalesceMaxFrames = 64
	// coalesceMaxBytes bounds the bytes one batch carries.
	coalesceMaxBytes = 256 << 10
	// coalesceQueue is the frames the multiplexed writer may hold. When it is
	// full, scope pumps wait, their hub queues fill, and the hub's slow-consumer
	// drop and resync take over, as before.
	coalesceQueue = 256
)

// outFrame is one WebSocket message to send.
type outFrame struct {
	text    bool
	payload []byte
	chunks  [][]byte // when set, the message is these pieces in order; payload is ignored
}

func (f outFrame) size() int {
	if f.chunks == nil {
		return len(f.payload)
	}
	n := 0
	for _, c := range f.chunks {
		n += len(c)
	}
	return n
}

func frameOut(frame Frame) outFrame {
	return outFrame{payload: frame.Envelope, chunks: frame.Chunks}
}

// coalescer writes batches of frames to one connection.
type coalescer struct {
	conn    *websocket.Conn
	raw     net.Conn
	tcp     bool
	mu      *sync.Mutex
	wait    time.Duration
	headers []byte
	spans   []int
	scratch []byte
	vectors net.Buffers // the vectored write; WriteTo advances it
	backing net.Buffers // the array vectors is cut from, reused
	batch   []outFrame
	out     chan outFrame
}

func newCoalescer(conn *websocket.Conn, mu *sync.Mutex, wait time.Duration) *coalescer {
	raw := conn.NetConn()
	_, tcp := raw.(*net.TCPConn)
	return &coalescer{conn: conn, raw: raw, tcp: tcp, mu: mu, wait: wait,
		headers: make([]byte, 0, coalesceMaxFrames*10), spans: make([]int, 0, coalesceMaxFrames+1),
		backing: make(net.Buffers, 0, 4*coalesceMaxFrames)}
}

// write sends every frame in batch with one write.
func (c *coalescer) write(batch []outFrame) error {
	if len(batch) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.headers = c.headers[:0]
	c.spans = append(c.spans[:0], 0)
	for _, f := range batch {
		opcode := byte(websocket.BinaryMessage)
		if f.text {
			opcode = websocket.TextMessage
		}
		c.headers = appendFrameHeader(c.headers, opcode, f.size())
		c.spans = append(c.spans, len(c.headers))
	}
	if err := c.raw.SetWriteDeadline(time.Now().Add(c.wait)); err != nil {
		return err
	}
	if c.tcp {
		buffers := c.backing[:0]
		for i, f := range batch {
			buffers = append(buffers, c.headers[c.spans[i]:c.spans[i+1]])
			if f.chunks != nil {
				for _, chunk := range f.chunks {
					if len(chunk) > 0 {
						buffers = append(buffers, chunk)
					}
				}
			} else if len(f.payload) > 0 {
				buffers = append(buffers, f.payload)
			}
		}
		c.backing = buffers[:0]
		// A field, not a local: a local's address would escape and allocate.
		c.vectors = buffers
		_, err := c.vectors.WriteTo(c.raw)
		return err
	}
	c.scratch = c.scratch[:0]
	for i, f := range batch {
		c.scratch = append(c.scratch, c.headers[c.spans[i]:c.spans[i+1]]...)
		if f.chunks != nil {
			for _, chunk := range f.chunks {
				c.scratch = append(c.scratch, chunk...)
			}
		} else {
			c.scratch = append(c.scratch, f.payload...)
		}
	}
	_, err := c.raw.Write(c.scratch)
	if cap(c.scratch) > 4*coalesceMaxBytes {
		c.scratch = nil // do not pin a burst's buffer for the connection's life
	}
	return err
}

// appendFrameHeader appends an unmasked, final WebSocket frame header (RFC 6455 §5.2).
func appendFrameHeader(dst []byte, opcode byte, n int) []byte {
	dst = append(dst, 0x80|opcode)
	switch {
	case n < 126:
		return append(dst, byte(n))
	case n <= 0xffff:
		dst = append(dst, 126)
		return binary.BigEndian.AppendUint16(dst, uint16(n))
	default:
		dst = append(dst, 127)
		return binary.BigEndian.AppendUint64(dst, uint64(n))
	}
}

// gather starts a batch with first and adds whatever next yields without
// waiting. It yields the processor once first, so frames a broadcast is still
// fanning out (one apply reaches every cell within microseconds) join the
// batch instead of each waking the writer.
func (c *coalescer) gather(first outFrame, next func() (outFrame, bool)) []outFrame {
	c.batch = append(c.batch[:0], first)
	bytes := first.size()
	runtime.Gosched()
	for len(c.batch) < coalesceMaxFrames && bytes < coalesceMaxBytes {
		f, ok := next()
		if !ok {
			break
		}
		c.batch = append(c.batch, f)
		bytes += f.size()
	}
	return c.batch
}

// run is the multiplexed connection's single writer: scope pumps queue frames
// on out, and run writes whatever is due in one write.
func (c *coalescer) run(done <-chan struct{}, cancel func()) {
	next := func() (outFrame, bool) {
		select {
		case f := <-c.out:
			return f, true
		default:
			return outFrame{}, false
		}
	}
	for {
		select {
		case <-done:
			return
		case f := <-c.out:
			if err := c.write(c.gather(f, next)); err != nil {
				cancel()
				return
			}
		}
	}
}

// queue hands a frame to the writer, or reports false when the connection is closing.
func (c *coalescer) queue(done <-chan struct{}, f outFrame) bool {
	select {
	case c.out <- f:
		return true
	case <-done:
		return false
	}
}
