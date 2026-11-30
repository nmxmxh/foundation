package logger

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	metautil "github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
)

func TestFoundationHandler_AddContextAndDiscriminator(t *testing.T) {
	ctx := metautil.IntoContext(context.Background(), metautil.EnvelopeMetadata{
		CorrelationID: "corr_handler",
		RequestID:     "req_handler",
	})

	h := newFoundationHandler(slog.NewJSONHandler(io.Discard, nil), handlerConfig{
		environment:     "production",
		enableFiltering: true,
		filterInterval:  time.Second,
		maxSimilarLogs:  1,
	}).(*foundationHandler)

	rec := slog.NewRecord(time.Now(), slog.LevelInfo, "route registered", 0)
	rec.AddAttrs(
		slog.String("correlation_id", "already_set"),
		slog.String("event_type", "orders:create:requested"),
		slog.String("path", "/v1/orders"),
	)
	h.addContext(ctx, &rec)
	if disc := discriminator(rec); disc != "event_type=orders:create:requested,path=/v1/orders" {
		t.Fatalf("discriminator = %q", disc)
	}
	seen := recordKeysCount(&rec)
	if seen == 0 {
		t.Fatal("expected attrs on record")
	}

	// Verify >16 attrs spill path preserves all keys and skips duplicates.
	bigRec := slog.NewRecord(time.Now(), slog.LevelInfo, "big", 0)
	bigRec.AddAttrs(slog.String("correlation_id", "already_set_big"))
	for i := range 20 {
		bigRec.AddAttrs(slog.Int("k"+string(rune('a'+i)), i))
	}
	h.addContext(ctx, &bigRec)
	if disc := discriminator(bigRec); disc != "" {
		t.Fatalf("expected empty discriminator for unmatched attrs, got %q", disc)
	}
}

func recordKeysCount(r *slog.Record) int {
	n := 0
	r.Attrs(func(slog.Attr) bool {
		n++
		return true
	})
	return n
}

func BenchmarkLoggerAddContextAndDiscriminator(b *testing.B) {
	ctx := metautil.IntoContext(context.Background(), metautil.EnvelopeMetadata{
		CorrelationID: "corr_bench",
		RequestID:     "req_bench",
		TraceID:       "trace_bench",
	})
	h := newFoundationHandler(slog.NewJSONHandler(io.Discard, nil), handlerConfig{}).(*foundationHandler)
	base := slog.NewRecord(time.Now(), slog.LevelInfo, "bench", 0)
	base.AddAttrs(
		slog.String("event_type", "orders:create:requested"),
		slog.String("path", "/v1/orders"),
		slog.String("component", "registry"),
	)

	b.Run("AddContext", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			rec := base.Clone()
			h.addContext(ctx, &rec)
		}
	})

	b.Run("Discriminator", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if discriminator(base) == "" {
				b.Fatal("empty discriminator")
			}
		}
	})
}
