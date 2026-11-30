package grpcx

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/connector"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/grpcsvc"
)

func TestGRPCDriverProbeCallAndCapabilities(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	defer lis.Close()

	srv := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("svc", grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(srv, hs)
	router := grpcsvc.NewRouter()
	_ = router.RegisterFrame("test:ping:v1:requested", func(_ context.Context, frame grpcsvc.Frame) (grpcsvc.Frame, error) {
		return grpcsvc.Frame{
			EventType:     "test:pong:v1:success",
			Payload:       append([]byte("ack:"), frame.Payload...),
			CorrelationID: frame.CorrelationID,
			SchemaVersion: frame.SchemaVersion,
		}, nil
	})
	grpcsvc.RegisterRuntimeService(srv, router)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	if _, err := New(lis.Addr().String(), map[string]any{
		"auth_token":        "tok",
		"max_message_bytes": 1 << 20,
		"dial_timeout":      2 * time.Second,
		"service":           "svc",
	}); err == nil {
		t.Fatal("expected New() without TLS credentials to fail")
	}

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	drv := &Driver{
		conn:    conn,
		client:  grpcsvc.NewClient(conn, grpcsvc.ClientOptions{AuthToken: "tok"}),
		health:  grpc_health_v1.NewHealthClient(conn),
		service: "svc",
	}
	defer drv.Close()

	if drv.Transport() != "grpc" {
		t.Fatalf("Transport() = %q, want grpc", drv.Transport())
	}

	ctx := context.Background()
	if h, err := drv.Probe(ctx); err != nil || h != connector.HealthServing {
		t.Fatalf("Probe(SERVING) = (%v, %v)", h, err)
	}
	hs.SetServingStatus("svc", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	if h, err := drv.Probe(ctx); err != nil || h != connector.HealthNotServing {
		t.Fatalf("Probe(NOT_SERVING) = (%v, %v)", h, err)
	}

	caps, err := drv.Capabilities(ctx)
	if err != nil || caps.Streaming || caps.Transport != "grpc" {
		t.Fatalf("Capabilities() = (%+v, %v)", caps, err)
	}

	resp, err := drv.Call(ctx, connector.Request{
		Operation: "test:ping:v1:requested",
		Body:      []byte("hello"),
		Headers: map[string]string{
			"correlation_id": "c-1",
			"schema_version": "1.0",
		},
	})
	if err != nil || string(resp.Body) != "ack:hello" || resp.Headers["correlation_id"] != "c-1" {
		t.Fatalf("Call() = (%+v, %v)", resp, err)
	}

	if _, err := drv.Stream(ctx, connector.Request{}, ""); err != connector.ErrUnsupported {
		t.Fatalf("Stream() err = %v, want ErrUnsupported", err)
	}
}
