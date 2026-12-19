package projectiongw

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"

	"github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/realtime"
)

var (
	errDatagramMalformed = errors.New("projectiongw: malformed realtime datagram")
	errDatagramKind      = errors.New("projectiongw: a realtime datagram carries a kind that may not travel by datagram")
	errDatagramOversize  = errors.New("projectiongw: realtime datagram over the size limit")
	errDatagramRate      = errors.New("projectiongw: realtime datagram over the rate limit")
)

// datagramPeer is the part of a WebTransport session that the path uses.
type datagramPeer interface {
	SendDatagram([]byte) error
	ReceiveDatagram(context.Context) ([]byte, error)
	CloseWithError(webtransport.SessionErrorCode, string) error
	Context() context.Context
}

// datagramSession is one participant's datagram path on one lane.
type datagramSession struct {
	endpoint *RealtimeDatagramEndpoint
	lane     *RealtimeLane
	subject  string
	peer     datagramPeer
	// out holds pooled frame buffers, by pointer so a release costs nothing.
	out chan *[]byte
	// limit is the largest datagram the path carries now.
	limit     atomic.Int64
	done      chan struct{}
	closed    atomic.Bool
	closeOnce sync.Once

	// The uplink budget and strikes. Only readLoop touches them.
	tokens   float64
	refilled time.Time
	strikes  int
}

var datagramBuffers = sync.Pool{New: func() any { b := make([]byte, 0, 2048); return &b }}

func newDatagramSession(e *RealtimeDatagramEndpoint, lane *RealtimeLane, subject string, peer datagramPeer) *datagramSession {
	s := &datagramSession{
		endpoint: e, lane: lane, subject: subject, peer: peer,
		out: make(chan *[]byte, e.config.QueueDepth), done: make(chan struct{}),
		tokens: lane.datagramBurst, refilled: e.now(),
	}
	s.limit.Store(int64(e.config.MaxDatagramBytes))
	return s
}

// queue copies the datagram-kind records of one frame into a frame for tick,
// and queues it. It never blocks: a full queue drops its oldest frame.
func (s *datagramSession) queue(tick uint32, records [][]byte, down *[256]bool) {
	bp, _ := datagramBuffers.Get().(*[]byte)
	frame := realtime.AppendHeader((*bp)[:0], tick, 0)
	count := 0
	for _, r := range records {
		if len(r) > 0 && down[r[0]] {
			frame = append(frame, r...)
			count++
		}
	}
	patchRecordCount(frame, count)
	*bp = frame
	s.endpoint.counts.framesQueued.Add(1)
	// Bounded: each turn frees a slot unless another sender takes it first.
	for range cap(s.out) + 1 {
		select {
		case s.out <- bp:
			return
		default:
		}
		select {
		case old := <-s.out:
			s.endpoint.counts.framesDropped.Add(1)
			releaseDatagramBuffer(old)
		default:
		}
	}
	s.endpoint.counts.framesDropped.Add(1)
	releaseDatagramBuffer(bp)
}

func releaseDatagramBuffer(bp *[]byte) {
	if cap(*bp) > 64<<10 {
		return
	}
	*bp = (*bp)[:0]
	datagramBuffers.Put(bp)
}

// writeLoop sends queued frames, each cut into datagrams that fit the path.
func (s *datagramSession) writeLoop() {
	scratch := make([]byte, 0, s.endpoint.config.MaxDatagramBytes)
	for {
		select {
		case <-s.done:
			return
		case bp := <-s.out:
			err := s.sendFrame(*bp, &scratch)
			releaseDatagramBuffer(bp)
			if err != nil {
				s.endpoint.counts.sendErrors.Add(1)
				s.close("send failed")
				return
			}
		}
	}
}

// sendFrame sends one frame. When the path is smaller than the limit, the
// limit shrinks and the frame is cut again. A reader takes a record sent
// twice as the same sample.
func (s *datagramSession) sendFrame(frame []byte, scratch *[]byte) error {
	// Bounded: each turn shrinks the limit by at least 64 bytes.
	for range s.endpoint.config.MaxDatagramBytes/64 + 1 {
		limit := int(s.limit.Load())
		err := splitRealtimeFrame(frame, limit, scratch, func(datagram []byte) error {
			if err := s.peer.SendDatagram(datagram); err != nil {
				return err
			}
			s.endpoint.counts.datagramsSent.Add(1)
			return nil
		})
		var tooLarge *quic.DatagramTooLargeError
		if !errors.As(err, &tooLarge) {
			return err
		}
		next := min(int(tooLarge.MaxDatagramPayloadSize), limit-64)
		if next < minRealtimeDatagramBytes {
			return err
		}
		s.limit.Store(int64(next))
	}
	return errDatagramOversize
}

// splitRealtimeFrame cuts a realtime frame into frames of at most limit bytes,
// between records, each with the original tick. scratch is reused, so emit
// must not keep the slice it is given.
func splitRealtimeFrame(frame []byte, limit int, scratch *[]byte, emit func([]byte) error) error {
	reader, err := realtime.NewReader(frame)
	if err != nil {
		return err
	}
	tick := reader.Header.Tick
	buf := realtime.AppendHeader((*scratch)[:0], tick, 0)
	defer func() { *scratch = buf[:0] }()
	count := 0
	for {
		kind, payload, ok := reader.Next()
		if !ok {
			break
		}
		size := realtime.RecordHeaderBytes + len(payload)
		if realtime.HeaderBytes+size > limit {
			return errDatagramOversize
		}
		if len(buf)+size > limit {
			patchRecordCount(buf, count)
			if err := emit(buf); err != nil {
				return err
			}
			buf, count = realtime.AppendHeader(buf[:0], tick, 0), 0
		}
		buf = realtime.AppendRecord(buf, kind, payload)
		count++
	}
	if err := reader.Err(); err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	patchRecordCount(buf, count)
	return emit(buf)
}

// patchRecordCount writes a frame header's record count in place.
func patchRecordCount(frame []byte, count int) {
	// #nosec G115 -- a datagram holds far fewer than 0xffff records.
	frame[2], frame[3] = byte(count), byte(count>>8)
}

// readLoop admits uplink datagrams until the session ends.
func (s *datagramSession) readLoop() {
	ctx := s.peer.Context()
	for {
		payload, err := s.peer.ReceiveDatagram(ctx)
		if err != nil {
			s.close("receive ended")
			return
		}
		s.endpoint.counts.received.Add(1)
		if err := s.admit(payload); err != nil {
			s.strikes++
			if s.strikes >= s.endpoint.config.MaxStrikes {
				s.close("too many refused datagrams")
				return
			}
			continue
		}
		s.endpoint.counts.applied.Add(1)
	}
}

// admit checks one uplink datagram's size, rate and records, and passes it to
// the lane. A refused datagram changes nothing and is never answered.
func (s *datagramSession) admit(payload []byte) error {
	counts := &s.endpoint.counts
	if len(payload) > s.endpoint.config.MaxDatagramBytes {
		counts.oversize.Add(1)
		return errDatagramOversize
	}
	now := s.endpoint.now()
	s.tokens = min(s.lane.datagramBurst, s.tokens+now.Sub(s.refilled).Seconds()*s.lane.datagramPerSecond)
	s.refilled = now
	if s.tokens < 1 {
		counts.overRate.Add(1)
		return errDatagramRate
	}
	s.tokens--
	if err := s.lane.checkUplinkDatagram(payload); err != nil {
		if errors.Is(err, errDatagramKind) {
			counts.wrongKind.Add(1)
		} else {
			counts.malformed.Add(1)
		}
		return err
	}
	if err := s.lane.config.InboundDatagram(s.subject, payload); err != nil {
		counts.refused.Add(1)
		return err
	}
	return nil
}

func (s *datagramSession) close(reason string) {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.done)
		s.lane.detachDatagram(s)
		s.endpoint.forget(s)
		s.endpoint.counts.closed.Add(1)
		_ = s.peer.CloseWithError(0, reason)
	})
}
