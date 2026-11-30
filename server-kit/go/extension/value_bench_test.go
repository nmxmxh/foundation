package extension

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

func BenchmarkObjectFromMapApplicationPayload(b *testing.B) {
	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	payload := map[string]any{
		"correlation_id": "corr-bench",
		"actor_id":       int64(42),
		"workspace_id":   uint64(7),
		"confidence":     0.97,
		"active":         true,
		"observed_at":    now,
		"metadata": map[string]any{
			"source": "handler",
			"tags":   []string{"strict", "typed", "hotplane"},
		},
		"records": []map[string]any{
			{"id": "a", "status": "active", "score": 1.2},
			{"id": "b", "status": "queued", "score": 0.4},
		},
	}

	b.ReportAllocs()
	for b.Loop() {
		obj := ObjectFromMap(payload)
		if id, ok := obj.GetInt("actor_id"); !ok || id != 42 {
			b.Fatal("typed integer not preserved")
		}
	}
}

// marshalBenchObject is a representative nested document: scalars of each kind,
// a list, and two levels of nested objects. It guards the append-down encoder
// against per-node allocation regressions (optimization_points #73).
func marshalBenchObject() Object {
	return Object{
		"id":     String("rec_12345"),
		"size":   Int(4096),
		"active": Bool(true),
		"score":  Float(0.95),
		"tags":   List([]Value{String("a"), String("b"), String("c")}),
		"meta": ObjectValue(Object{
			"locale": String("en-US"),
			"region": String("us-east-1"),
			"nested": ObjectValue(Object{"k": Int(7)}),
		}),
	}
}

func BenchmarkExtensionMarshalJSON(b *testing.B) {
	o := marshalBenchObject()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := o.MarshalJSON(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExtensionMarshalJSON_Arena(b *testing.B) {
	o := marshalBenchObject()
	arena := scratch.New(4096)
	b.ReportAllocs()
	for b.Loop() {
		arena.Reset()
		if _, err := o.MarshalJSONWithArena(arena); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExtensionMarshalJSONFast(b *testing.B) {
	o := marshalBenchObject()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := o.MarshalJSONFast(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeObjectDirect_vs_Any(b *testing.B) {
	raw := []byte(`{"id":"rec_12345","size":4096,"active":true,"score":0.95,"tags":["a","b","c"],"meta":{"locale":"en-US","region":"us-east-1","nested":{"k":7}}}`)

	b.Run("Direct_ObjectFromJSON", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			obj, err := ObjectFromJSON(raw)
			if err != nil || len(obj) == 0 {
				b.Fatal(err)
			}
		}
	})

	b.Run("Stdlib_UnmarshalAny", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				b.Fatal(err)
			}
			_ = ObjectFromMap(m)
		}
	})
}

func BenchmarkExtensionMarshalJSONFast_Arena(b *testing.B) {
	o := marshalBenchObject()
	arena := scratch.New(4096)
	b.ReportAllocs()
	for b.Loop() {
		arena.Reset()
		if _, err := o.MarshalJSONFastWithArena(arena); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkObjectInterfaceMapObjectList(b *testing.B) {
	obj := Object{
		"items": List([]Value{
			ObjectValue(Object{"id": String("a"), "score": Float(1.2)}),
			ObjectValue(Object{"id": String("b"), "score": Float(0.4)}),
			ObjectValue(Object{"id": String("c"), "score": Float(0.8)}),
		}),
		"total": Int(3),
	}

	b.ReportAllocs()
	for b.Loop() {
		values := obj.InterfaceMap()
		items, ok := values["items"].([]map[string]any)
		if !ok || len(items) != 3 {
			b.Fatal("object list projection not preserved")
		}
	}
}

// decodeBenchJSON is a representative envelope extras document.
// It is used to compare the stdlib pre-scan path with the direct parser.
func decodeBenchJSON(b *testing.B) []byte {
	b.Helper()
	raw, err := marshalBenchObject().MarshalJSON()
	if err != nil {
		b.Fatal(err)
	}
	return raw
}

// BenchmarkObjectDecodeViaStdUnmarshal measures json.Unmarshal into Object.
// The stdlib scans the full input once before it calls Object.UnmarshalJSON.
func BenchmarkObjectDecodeViaStdUnmarshal(b *testing.B) {
	raw := decodeBenchJSON(b)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		var out Object
		if err := json.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkObjectDecodeDirect measures ObjectFromJSON, which parses once.
func BenchmarkObjectDecodeDirect(b *testing.B) {
	raw := decodeBenchJSON(b)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ObjectFromJSON(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExtensionMarshalJSON_StackInto(b *testing.B) {
	o := marshalBenchObject()
	b.Run("Canonical_StackEscapes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var stack [512]byte
			out, err := o.MarshalJSONInto(stack[:0])
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
		}
	})
	b.Run("Fast_StackEscapes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var stack [512]byte
			out, err := o.MarshalJSONFastInto(stack[:0])
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
		}
	})
	b.Run("Canonical_CallerReused", func(b *testing.B) {
		reused := make([]byte, 0, 512)
		b.ReportAllocs()
		for b.Loop() {
			out, err := o.MarshalJSONInto(reused[:0])
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
			reused = out
		}
	})
	b.Run("Fast_CallerReused", func(b *testing.B) {
		reused := make([]byte, 0, 512)
		b.ReportAllocs()
		for b.Loop() {
			out, err := o.MarshalJSONFastInto(reused[:0])
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
			reused = out
		}
	})
}
