package httpapi

import (
	"net/http/httptest"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

func TestDispatchRequestEnsureMetadata(t *testing.T) {
	t.Parallel()

	empty := DispatchRequest{}
	if got := empty.EnsureMetadata(); got != nil {
		t.Fatalf("no correlation must leave metadata nil, got %+v", got)
	}

	lazy := DispatchRequest{MetadataEnvelope: metadata.EnvelopeMetadata{CorrelationID: "corr-lazy"}}
	got := lazy.EnsureMetadata()
	if corr, _ := got.GetString("correlation_id"); corr != "corr-lazy" {
		t.Fatalf("materialized metadata=%+v", got)
	}
	if lazy.Metadata == nil {
		t.Fatalf("EnsureMetadata must store the materialized object")
	}

	kept := extension.Object{"marker": extension.String("kept")}
	existing := DispatchRequest{
		Metadata:         kept,
		MetadataEnvelope: metadata.EnvelopeMetadata{CorrelationID: "corr-other"},
	}
	if out := existing.EnsureMetadata(); !hasString(out, "marker", "kept") {
		t.Fatalf("existing metadata must not be replaced, got %+v", out)
	}
}

func TestWithPublicMarksRoutePublic(t *testing.T) {
	t.Parallel()
	route := MakeEventRoute("GET", "/v1/status", "status:read:v1:requested", "", "", "", WithPublic())
	if !route.IsPublic {
		t.Fatalf("WithPublic must mark the route public")
	}
}

func TestWithMetadataObjectSkipsBlankKeysAndClones(t *testing.T) {
	t.Parallel()

	var route registry.HTTPRoute
	WithMetadataObject(nil)(&route)
	if route.Metadata != nil {
		t.Fatalf("nil values must not allocate metadata, got %+v", route.Metadata)
	}

	source := extension.Object{
		" lane ": extension.String("fast"),
		"   ":    extension.String("dropped"),
	}
	WithMetadataObject(source)(&route)
	if len(route.Metadata) != 1 || !hasString(route.Metadata, "lane", "fast") {
		t.Fatalf("metadata=%+v", route.Metadata)
	}
	source[" lane "] = extension.String("changed")
	if !hasString(route.Metadata, "lane", "fast") {
		t.Fatalf("route metadata must be a clone of the option input")
	}
}

func TestBuildDispatchRequestBlankIncludeHeadersYieldsEmptyObject(t *testing.T) {
	t.Parallel()
	route := registry.HTTPRoute{
		Method:         "POST",
		Path:           "/v1/items",
		EventType:      "item:create:v1:requested",
		IncludeHeaders: []string{" ", ""},
	}
	req := httptest.NewRequest("POST", "/v1/items", nil)
	built, err := BuildDispatchRequest(req, route)
	if err != nil {
		t.Fatalf("BuildDispatchRequest: %v", err)
	}
	headers, ok := built.Payload["_request_headers"].ObjectValue()
	if !ok || len(headers) != 0 {
		t.Fatalf("blank header names must produce an empty headers object, got %+v", built.Payload["_request_headers"])
	}
}

func TestHasNonSpace(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{" \n\r\t", false},
		{" \t{}", true},
	}
	for _, tc := range cases {
		if got := hasNonSpace([]byte(tc.in)); got != tc.want {
			t.Fatalf("hasNonSpace(%q)=%v want %v", tc.in, got, tc.want)
		}
	}
}

func hasString(obj extension.Object, key, want string) bool {
	got, ok := obj.GetString(key)
	return ok && got == want
}
