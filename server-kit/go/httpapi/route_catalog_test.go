package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

func TestBuildRouteCatalog_NamesMessagesOnlyForRegistryRoutes(t *testing.T) {
	t.Parallel()
	typed := func(event string) registry.HTTPRoute {
		route := MakeEventRoute("POST", "/v1/"+event, event+":create:v1:requested", "", "", "")
		route.RequestType, route.ResponseType = &timestamppb.Timestamp{}, &structpb.Struct{}
		return route
	}
	plain, custom, raw, half := typed("a"), typed("b"), typed("c"), typed("d")
	custom.Handler = func(http.ResponseWriter, *http.Request) {}
	raw.IncludeRawBody = true
	half.ResponseType = nil

	entries := BuildRouteCatalog([]registry.HTTPRoute{plain, custom, raw, half}).Routes
	if len(entries) != 4 {
		t.Fatalf("routes=%d want 4", len(entries))
	}
	if got := entries[0].Request; got == nil || *got != (RouteMessage{File: "google/protobuf/timestamp.proto", Name: "Timestamp"}) {
		t.Errorf("request=%+v", got)
	}
	if got := entries[0].Response; got == nil || *got != (RouteMessage{File: "google/protobuf/struct.proto", Name: "Struct"}) {
		t.Errorf("response=%+v", got)
	}
	for _, entry := range entries[1:] {
		if entry.Request != nil || entry.Response != nil {
			t.Errorf("%s must not offer protobuf: %+v %+v", entry.EventType, entry.Request, entry.Response)
		}
	}
}

func TestBuildRouteCatalog_ProjectsAndSorts(t *testing.T) {
	t.Parallel()
	routes := []registry.HTTPRoute{
		MakeEventRoute("POST", "/v1/user/create", "user:create:v1:requested", "", "", ""),
		MakeEventRoute("GET", "/v1/user/list", "user:list_users:v1:requested", "", "", ""),
	}
	catalog := BuildRouteCatalog(routes)

	if catalog.SchemaVersion != RouteCatalogSchemaVersion {
		t.Errorf("schema=%q", catalog.SchemaVersion)
	}
	if len(catalog.Routes) != 2 {
		t.Fatalf("routes=%d want 2", len(catalog.Routes))
	}
	// Sorted by event type: user:create before user:list_users.
	if catalog.Routes[0].EventType != "user:create:v1:requested" {
		t.Errorf("first=%q want user:create", catalog.Routes[0].EventType)
	}
	// Permission projected to the client vocabulary.
	if catalog.Routes[1].Permission != "view" {
		t.Errorf("list permission=%q want view", catalog.Routes[1].Permission)
	}
	if catalog.Routes[0].Permission != "write" {
		t.Errorf("create permission=%q want write", catalog.Routes[0].Permission)
	}
	if catalog.Routes[0].RequiredCapability == "" {
		t.Error("capability should be derived when unset")
	}
}

func TestBuildRouteCatalog_SkipsIncompleteAndDeduplicates(t *testing.T) {
	t.Parallel()
	routes := []registry.HTTPRoute{
		{Method: "POST", Path: "/v1/a/create", EventType: "a:create:v1:requested"},
		{Method: "POST", Path: "/v1/a/create", EventType: "a:create:v1:requested"}, // dup method+path
		{Method: "POST", Path: "", EventType: "b:create:v1:requested"},             // no path
		{Method: "", Path: "/v1/c", EventType: "c:create:v1:requested"},            // no method
		{Method: "POST", Path: "/v1/d", EventType: ""},                             // no event
	}
	catalog := BuildRouteCatalog(routes)
	if len(catalog.Routes) != 1 {
		t.Fatalf("routes=%d want 1 (only the unique complete route)", len(catalog.Routes))
	}
	if catalog.Routes[0].EventType != "a:create:v1:requested" {
		t.Errorf("entry=%+v", catalog.Routes[0])
	}
}

func TestBuildRouteCatalog_IncludesCustomNonEventRoutes(t *testing.T) {
	t.Parallel()
	// A custom route (for example, a transfer upload) carries a path and capability
	// that a proto event pair cannot derive. The catalog must still capture it.
	// The route is built by hand: transferroute imports httpapi, so a test here
	// cannot import transferroute.
	custom := registry.HTTPRoute{
		Method:             "PUT",
		Path:               "/media/upload",
		EventType:          "media:upload:v1:requested",
		IsStreaming:        true,
		RequiredCapability: "media.upload",
	}
	catalog := BuildRouteCatalog([]registry.HTTPRoute{custom})
	if len(catalog.Routes) != 1 {
		t.Fatalf("routes=%d want 1", len(catalog.Routes))
	}
	entry := catalog.Routes[0]
	if entry.Path != "/media/upload" || entry.Method != "PUT" {
		t.Errorf("custom route projection=%+v", entry)
	}
}

func TestMarshalRouteCatalog_StableAndTrailingNewline(t *testing.T) {
	t.Parallel()
	routes := []registry.HTTPRoute{
		MakeEventRoute("POST", "/v1/user/create", "user:create:v1:requested", "", "", ""),
	}
	a, err := MarshalRouteCatalog(routes)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	b, err := MarshalRouteCatalog(routes)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(a) != string(b) {
		t.Error("marshal must be deterministic")
	}
	if len(a) == 0 || a[len(a)-1] != '\n' {
		t.Error("output must end with a trailing newline")
	}
	// Round-trips back into the catalog type.
	var rt RouteCatalog
	if err := json.Unmarshal(a, &rt); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(rt.Routes) != 1 || rt.Routes[0].EventType != "user:create:v1:requested" {
		t.Errorf("round-trip=%+v", rt)
	}
}

// The catalogue must not be able to carry an ambiguity the generated clients
// cannot express. A stated route displaces its derived twin on the way in.
func TestBuildRouteCatalog_StatedRouteDisplacesDerived(t *testing.T) {
	t.Parallel()
	routes := append(
		RoutesFromEventTypes([]string{"identity:login:v1:requested"}),
		MakeEventRoute("POST", "/v1/login", "identity:login:v1:requested", "", "", ""),
	)

	catalog := BuildRouteCatalog(routes)

	if len(catalog.Routes) != 1 {
		t.Fatalf("routes=%d want 1: %+v", len(catalog.Routes), catalog.Routes)
	}
	if catalog.Routes[0].Path != "/v1/login" {
		t.Errorf("path=%q want the stated /v1/login", catalog.Routes[0].Path)
	}
	if err := ValidateRouteCatalog(catalog); err != nil {
		t.Errorf("validate: %v", err)
	}
}

// A conflict between two hand-written routes is the author's to settle, and it
// fails the build that produced the catalogue rather than the browser that
// imports the file generated from it.
func TestMarshalRouteCatalog_RejectsDuplicateEventTypes(t *testing.T) {
	t.Parallel()
	routes := []registry.HTTPRoute{
		MakeEventRoute("POST", "/v1/login", "identity:login:v1:requested", "", "", ""),
		MakeEventRoute("POST", "/v1/session", "identity:login:v1:requested", "", "", ""),
	}

	if _, err := MarshalRouteCatalog(routes); !errors.Is(err, ErrDuplicateRouteEventType) {
		t.Fatalf("err=%v want ErrDuplicateRouteEventType", err)
	}
}
