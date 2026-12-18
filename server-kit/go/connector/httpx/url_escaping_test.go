package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/connector"
)

func TestCallEncodesQueryValues(t *testing.T) {
	got := map[string]string{}
	var raw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.RawQuery
		for k := range r.URL.Query() {
			got[k] = r.URL.Query().Get(k)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	drv, err := New(srv.URL, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"query": "FIRST_PDATE:[2026-12-17 TO 2026-12-18]",
		"q":     "a&b=c#d+e",
	}
	resp, err := drv.Call(context.Background(), connector.Request{Operation: "search", Query: want})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("status %d err %v", resp.Status, err)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s decoded as %q, want %q (raw %q)", k, got[k], v, raw)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("a value split into extra parameters: %v", got)
	}
}

func TestURLIsDeterministicAndExtendsExistingQuery(t *testing.T) {
	d := &Driver{base: "https://example.test"}
	r := connector.Request{Operation: "v1/x?fixed=1", Query: map[string]string{"b": "2", "a": "1 2"}}
	want := "https://example.test/v1/x?fixed=1&a=1+2&b=2"
	for i := 0; i < 20; i++ {
		if got := d.url(r); got != want {
			t.Fatalf("url = %q, want %q", got, want)
		}
	}
}
