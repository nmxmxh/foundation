package httpapi

import (
	"net/http"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"

	_ "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
)

func TestResolveMessages(t *testing.T) {
	// The messages of package foundation.v1 stand in for those of a domain.
	route := MakeEventRoute("POST", "/v1/x", "foundation:page:v1:requested", "", "PaginationRequest", "PaginationResponse")
	own := route
	own.Handler = func(http.ResponseWriter, *http.Request) {}
	missing := route
	missing.RequestSchema = "NoSuchRequest"

	got := ResolveMessages("", []registry.HTTPRoute{route, own, missing})
	if got[0].RequestType == nil || got[0].RequestType.ProtoReflect().Descriptor().Name() != "PaginationRequest" || got[0].ResponseType == nil {
		t.Errorf("route = %v %v", got[0].RequestType, got[0].ResponseType)
	}
	if got[1].RequestType != nil || got[1].ResponseType != nil {
		t.Error("a route with its own handler was given messages")
	}
	if got[2].RequestType != nil {
		t.Error("an unknown name became a message")
	}
	if route.RequestType != nil {
		t.Error("the input changed")
	}
	if other := ResolveMessages("shop", []registry.HTTPRoute{route}); other[0].RequestType != nil {
		t.Error("the project name was ignored")
	}
}
