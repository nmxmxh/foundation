package graphqlx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/connector"
)

func TestGraphQLDriverLifecycleAndCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Custom") != "yes" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req gqlRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Query {
		case "{__typename}":
			_, _ = w.Write([]byte(`{"data":{"__typename":"Query"}}`))
		case `{__schema{queryType{name} mutationType{name} subscriptionType{name}}}`:
			_, _ = w.Write([]byte(`{"data":{"__schema":{"queryType":{"name":"Query"},"mutationType":{"name":"Mutation"},"subscriptionType":{"name":"Subscription"}}}}`))
		case "query Err { fail }":
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"boom"}]}`))
		case "query Server500 { fail }":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
		}
	}))
	defer srv.Close()

	drv, err := New(srv.URL, map[string]any{
		"timeout": 2 * time.Second,
		"headers": map[string]string{"X-Custom": "yes"},
		"client":  srv.Client(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer drv.Close()

	if drv.Transport() != "graphql" {
		t.Fatalf("Transport() = %q, want graphql", drv.Transport())
	}

	ctx := context.Background()
	if h, err := drv.Probe(ctx); err != nil || h != connector.HealthServing {
		t.Fatalf("Probe() = (%v, %v), want HealthServing", h, err)
	}

	caps, err := drv.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities() error = %v", err)
	}
	if len(caps.Features) != 3 {
		t.Fatalf("Capabilities().Features = %v, want 3 features", caps.Features)
	}

	resp, err := drv.Call(ctx, connector.Request{
		Operation: "GetOk",
		Query:     map[string]string{"query": "query GetOk { ok }", "variables": `{"id":1}`},
		Headers:   map[string]string{"X-Trace": "1"},
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("Call() = (%v, %v), want status 200", resp, err)
	}

	rawResp, err := drv.Call(ctx, connector.Request{Body: []byte(`{"query":"{ ok }"}`)})
	if err != nil || rawResp.Status != 200 {
		t.Fatalf("Call(rawBody) = (%v, %v)", rawResp, err)
	}

	if _, err := drv.Call(ctx, connector.Request{Query: map[string]string{"query": "query Err { fail }"}}); err == nil {
		t.Fatal("expected GraphQL error to fail Call()")
	}
	if _, err := drv.Call(ctx, connector.Request{Query: map[string]string{"query": "query Server500 { fail }"}}); err == nil {
		t.Fatal("expected 500 status to fail Call()")
	}
	if _, err := drv.Stream(ctx, connector.Request{}, ""); err != connector.ErrUnsupported {
		t.Fatalf("Stream() err = %v, want ErrUnsupported", err)
	}
}

func TestGraphQLProbeDegradedAndNotServing(t *testing.T) {
	mode := "degraded"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "degraded":
			_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"denied"}]}`))
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	drv, _ := New(srv.URL, map[string]any{"client": srv.Client()})
	defer drv.Close()

	if h, err := drv.Probe(context.Background()); err != nil || h != connector.HealthDegraded {
		t.Fatalf("Probe(degraded) = (%v, %v), want HealthDegraded", h, err)
	}
	mode = "500"
	if h, err := drv.Probe(context.Background()); err == nil || h != connector.HealthNotServing {
		t.Fatalf("Probe(500) = (%v, %v), want HealthNotServing", h, err)
	}
	srv.Close()
	if h, err := drv.Probe(context.Background()); err == nil || h != connector.HealthNotServing {
		t.Fatalf("Probe(closed) = (%v, %v), want HealthNotServing", h, err)
	}
}
