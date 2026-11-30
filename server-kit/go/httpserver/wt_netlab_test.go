//go:build netlab

package httpserver

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"

	kitcompress "github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

func wtNetlabRoundTrip(t *testing.T, stream *webtransport.Stream, eventType string) (time.Duration, int, int) {
	t.Helper()
	request, err := requested(eventType, extension.Object{}).ToBinary()
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	var hdr [wtFrameHeaderBytes]byte
	hdr[0] = websocket.BinaryMessage
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(request)))
	frame := append(hdr[:], request...)

	_ = stream.SetReadDeadline(time.Now().Add(60 * time.Second))
	start := time.Now()
	if _, err := stream.Write(frame); err != nil {
		t.Fatalf("wt write: %v", err)
	}
	var respHdr [wtFrameHeaderBytes]byte
	if _, err := io.ReadFull(stream, respHdr[:]); err != nil {
		t.Fatalf("wt read header: %v", err)
	}
	n := binary.BigEndian.Uint32(respHdr[1:])
	data := make([]byte, n)
	if _, err := io.ReadFull(stream, data); err != nil {
		t.Fatalf("wt read payload: %v", err)
	}
	elapsed := time.Since(start)

	raw := data
	if kitcompress.IsRuntimeFrame(data) {
		if raw, err = kitcompress.DecodeRuntimeFrame(data, 0); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
	}
	env, err := events.FromBinary(raw)
	if err != nil || env.EventType != eventType[:len(eventType)-len("requested")]+"success" {
		t.Fatalf("response = (%q, %v)", env.EventType, err)
	}
	return elapsed, len(data), len(raw)
}

func TestWTNetlab(t *testing.T) {
	log := kitlogger.Default()
	reg := registry.New(nil, graceful.NewHandler(), log)
	for _, n := range netlabSizes {
		records := netlabRecords(n)
		eventType := fmt.Sprintf("netlab:rows_%d:v1:requested", n)
		if err := reg.Register(eventType, func(context.Context, extension.Object) (any, error) {
			return map[string]any{"records": records}, nil
		}); err != nil {
			t.Fatalf("register: %v", err)
		}
	}

	port := freeTCPPort(t)
	tlsCfg := selfSignedLoopbackTLSConfig(t)
	s := New(&Config{
		Port:       port,
		TLSEnabled: true,
		TLSConfig:  tlsCfg,
	}, reg)
	for _, n := range netlabSizes {
		s.wsUnauthenticatedAllowset[fmt.Sprintf("netlab:rows_%d:v1:requested", n)] = struct{}{}
	}
	s.wsFrameGzipLevel = netlabEnvInt("NETLAB_GZIP_LEVEL", s.wsFrameGzipLevel)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()

	baseURL := fmt.Sprintf("https://127.0.0.1:%d", port)
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   2 * time.Second,
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := httpClient.Get(baseURL + "/healthz")
		if err == nil {
			alt := resp.Header.Get("Alt-Svc")
			resp.Body.Close()
			if alt != "" {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	}
	defer dialer.Close()

	dialStream := func(query string) *webtransport.Stream {
		_, sess, err := dialer.Dial(ctx, baseURL+"/wt?"+query, nil)
		if err != nil {
			t.Fatalf("wt dial: %v", err)
		}
		t.Cleanup(func() { _ = sess.CloseWithError(0, "done") })
		st, err := sess.AcceptStream(ctx)
		if err != nil {
			t.Fatalf("wt accept stream: %v", err)
		}
		var ackHdr [wtFrameHeaderBytes]byte
		if _, err := io.ReadFull(st, ackHdr[:]); err != nil {
			t.Fatalf("wt ack hdr: %v", err)
		}
		ackBuf := make([]byte, binary.BigEndian.Uint32(ackHdr[1:]))
		if _, err := io.ReadFull(st, ackBuf); err != nil {
			t.Fatalf("wt ack body: %v", err)
		}
		return st
	}

	modes := map[string]*webtransport.Stream{
		"wt-raw":    dialStream("format=binary"),
		"wt-framed": dialStream("format=binary&compression=gzip,deflate"),
	}

	trials := netlabEnvInt("NETLAB_TRIALS", 5)
	idle := time.Duration(netlabEnvInt("NETLAB_IDLE_MS", 1500)) * time.Millisecond
	profile := os.Getenv("NETLAB_PROFILE")
	out := json.NewEncoder(os.Stdout)

	for _, n := range netlabSizes {
		eventType := fmt.Sprintf("netlab:rows_%d:v1:requested", n)
		for _, afterIdle := range []bool{false, true} {
			samples := map[string][]time.Duration{}
			wire := map[string]int{}
			raw := 0
			for range trials {
				for _, mode := range []string{"wt-raw", "wt-framed"} {
					if afterIdle {
						time.Sleep(idle)
					} else {
						_, _, _ = wtNetlabRoundTrip(t, modes[mode], eventType)
					}
					d, w, r := wtNetlabRoundTrip(t, modes[mode], eventType)
					samples[mode] = append(samples[mode], d)
					wire[mode], raw = w, r
				}
			}
			for _, mode := range []string{"wt-raw", "wt-framed"} {
				if err := out.Encode(netlabResult{
					Profile: profile, Records: n, Mode: mode, Idle: afterIdle, WireBytes: wire[mode], RawBytes: raw,
					MedianMS: netlabPercentile(samples[mode], 0.5), P90MS: netlabPercentile(samples[mode], 0.9),
					Trials: trials, IdleMillis: idle.Milliseconds(),
					Congestion: netlabSysctl("tcp_congestion_control"), SlowStart: netlabSysctl("tcp_slow_start_after_idle"),
					GzipLevel: s.wsFrameGzipLevel,
				}); err != nil {
					t.Fatalf("encode result: %v", err)
				}
			}
		}
	}

	if rps := netlabEnvInt("NETLAB_OPEN_LOOP_RPS", 0); rps > 0 {
		openSamples := make([]time.Duration, 0, trials)
		interval := time.Second / time.Duration(rps)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		startAnchor := time.Now()
		for i := 0; i < trials; i++ {
			<-ticker.C
			intended := startAnchor.Add(time.Duration(i+1) * interval)
			_, _, _ = wtNetlabRoundTrip(t, modes["wt-framed"], "netlab:rows_400:v1:requested")
			openSamples = append(openSamples, time.Since(intended))
		}
		_ = out.Encode(netlabResult{
			Profile: profile + "-openloop", Records: 400, Mode: "wt-openloop", Idle: false,
			MedianMS: netlabPercentile(openSamples, 0.5), P90MS: netlabPercentile(openSamples, 0.9),
			Trials: trials, IdleMillis: 0,
			Congestion: netlabSysctl("tcp_congestion_control"), SlowStart: netlabSysctl("tcp_slow_start_after_idle"),
			GzipLevel: s.wsFrameGzipLevel,
		})
	}
}
