package httpapi

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// messageTyper is a handler registration that knows its protobuf messages, such as
// bootstrap.TypedHandlerRegistration.
type messageTyper interface {
	MessageTypes() (request, response proto.Message)
}

// RoutesFromHandlerMap derives deterministic HTTP routes from a service handler
// map keyed by event_type. It is the canonical fallback catalogue for dynamic
// map-based services whose HTTP shape can be inferred from event names. A route
// takes the message types of its handler when the handler is typed, so its
// command travels as protobuf.
func RoutesFromHandlerMap[T any](handlers map[string]T) []registry.HTTPRoute {
	eventTypes := make([]string, 0, len(handlers))
	typers := make(map[string]messageTyper, len(handlers))
	for eventType, handler := range handlers {
		eventType = strings.TrimSpace(eventType)
		if eventType == "" {
			continue
		}
		eventTypes = append(eventTypes, eventType)
		if typer, ok := any(handler).(messageTyper); ok {
			typers[eventType] = typer
		}
	}
	routes := RoutesFromEventTypes(eventTypes)
	for i := range routes {
		if typer, ok := typers[routes[i].EventType]; ok {
			routes[i].RequestType, routes[i].ResponseType = typer.MessageTypes()
		}
	}
	return routes
}

// RoutesFromEventTypes derives deterministic HTTP routes from event_type names.
// Explicit project route catalogues should still be used when a domain needs
// richer typed schemas, custom paths, streaming, raw bodies, or RBAC overrides.
func RoutesFromEventTypes(eventTypes []string) []registry.HTTPRoute {
	eventTypes = append([]string(nil), eventTypes...)
	sort.Strings(eventTypes)

	routes := make([]registry.HTTPRoute, 0, len(eventTypes))
	seen := make(map[string]struct{}, len(eventTypes))
	for _, eventType := range eventTypes {
		eventType = strings.TrimSpace(eventType)
		if eventType == "" {
			continue
		}
		if _, ok := seen[eventType]; ok {
			continue
		}
		seen[eventType] = struct{}{}
		routes = append(routes, RouteFromEventType(eventType))
	}
	return routes
}

// ResolveMessages finds the messages that routes name in RequestSchema and ResponseSchema.
// It looks for <project>.<domain>.v1.<name>, where the domain is the first part of the event_type.
// Use an empty project when the packages have no project name, such as billing.v1.
// The generated packages must be imported. A route keeps the types it has already. A route with its own
// handler, or with a name that is not a message, is not changed.
func ResolveMessages(project string, routes []registry.HTTPRoute) []registry.HTTPRoute {
	out := slices.Clone(routes)
	for i := range out {
		if out[i].Handler != nil {
			continue
		}
		domain, _, _ := strings.Cut(out[i].EventType, ":")
		if out[i].RequestType == nil {
			out[i].RequestType = findMessage(project, domain, out[i].RequestSchema)
		}
		if out[i].ResponseType == nil {
			out[i].ResponseType = findMessage(project, domain, out[i].ResponseSchema)
		}
	}
	return out
}

func findMessage(project, domain, name string) proto.Message {
	if domain == "" || name == "" {
		return nil
	}
	fullName := strings.TrimPrefix(project+"."+domain+".v1."+name, ".")
	found, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(fullName))
	if err != nil {
		return nil
	}
	return found.Zero().Interface()
}

// DerivedRouteSource marks a route whose method and path were inferred from its
// event_type rather than stated by the project. See MergeRoutes.
const DerivedRouteSource = "event_type"

// MergeRoutes reconciles derived routes with the ones a project states by hand,
// so an event_type names exactly one route.
//
// The two are produced independently and both are legitimate. A project lists
// its handlers in one map, from which RoutesFromHandlerMap derives a
// conventional route for every event; separately it states routes for the
// events that need a custom path, their own middleware, or a rate limiter. What
// nothing did was subtract the first from the second, so an event with a stated
// route was published twice — once at the path a client actually calls, once at
// the derived path, which reaches the same handler with none of the wrapping.
//
// Two routes for one event is not a cosmetic redundancy. The generated frontend
// registry (@ovasabi/runtime-transport createRouteRegistry) keys routes by event
// type and refuses to build on a duplicate, so it takes down every dispatch in
// the browser at import — not just its own. On the server it publishes a second
// door to a handler whose stated door was wrapped for a reason.
//
// The stated route wins. It carries the path a client already calls and the
// handler the project chose; the derived route is the convention fallback for
// events nobody gave a path. Routes are identified as derived by the
// route_source metadata RouteFromEventType stamps, so a project that states a
// route never has to say so twice.
//
// Only the fallback is dropped. Two *stated* routes for one event are a
// conflict this cannot resolve — nothing distinguishes them, and picking by
// declaration order would decide a contract by the order of two appends — so
// both survive here and ValidateRouteCatalog reports them. A stated route that
// names no message types takes those of the route it replaces, unless it has its
// own handler, which reads the request itself. Order is otherwise preserved, and routes without an event_type, served directly by their own
// handler, are all kept.
func MergeRoutes(derived []registry.HTTPRoute, stated ...[]registry.HTTPRoute) []registry.HTTPRoute {
	combined := make([]registry.HTTPRoute, 0, len(derived))
	combined = append(combined, derived...)
	for _, routes := range stated {
		combined = append(combined, routes...)
	}

	claimed := make(map[string]struct{}, len(combined))
	for _, route := range combined {
		eventType := strings.TrimSpace(route.EventType)
		if eventType != "" && !isDerivedRoute(route) {
			claimed[eventType] = struct{}{}
		}
	}

	typed := make(map[string]registry.HTTPRoute, len(derived))
	for _, route := range combined {
		if isDerivedRoute(route) && route.RequestType != nil && route.ResponseType != nil {
			typed[strings.TrimSpace(route.EventType)] = route
		}
	}

	merged := make([]registry.HTTPRoute, 0, len(combined))
	for _, route := range combined {
		eventType := strings.TrimSpace(route.EventType)
		if source, ok := typed[eventType]; ok && route.Handler == nil && route.RequestType == nil && route.ResponseType == nil {
			route.RequestType, route.ResponseType = source.RequestType, source.ResponseType
		}
		if eventType != "" && isDerivedRoute(route) {
			if _, stated := claimed[eventType]; stated {
				continue
			}
		}
		merged = append(merged, route)
	}
	return merged
}

// isDerivedRoute reports whether a route's shape was inferred from its event
// name rather than stated by the project.
func isDerivedRoute(route registry.HTTPRoute) bool {
	source, _ := route.Metadata.GetString("route_source")
	return source == DerivedRouteSource
}

// RouteFromEventType derives a conventional REST route from an event_type.
func RouteFromEventType(eventType string) registry.HTTPRoute {
	eventType = strings.TrimSpace(eventType)
	parts := strings.Split(eventType, ":")
	if len(parts) < 4 {
		return MakeEventRoute("POST", "/v1/dispatch", eventType, eventType, "", "")
	}

	domain := strings.TrimSpace(parts[0])
	actionParts := actionPartsFromEvent(parts)
	method := methodForAction(actionParts)
	description := fmt.Sprintf("%s %s.", titleWords(domain), strings.Join(actionParts, " "))
	action := strings.Join(actionParts, ":")
	return MakeEventRoute(
		method,
		"/v1/"+domain+"/"+strings.Join(actionParts, "/"),
		eventType,
		description,
		"",
		"",
		WithTags(domain, actionParts[0]),
		WithMetadataObject(extension.Object{
			"route_source": extension.String("event_type"),
			"domain":       extension.String(domain),
			"action":       extension.String(action),
			"event_type":   extension.String(eventType),
		}),
	)
}

func actionPartsFromEvent(parts []string) []string {
	out := make([]string, 0, len(parts)-3)
	for _, part := range parts[1:] {
		if part == "v1" || part == "requested" {
			break
		}
		part = strings.TrimSpace(strings.ReplaceAll(part, "_", "-"))
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return []string{"dispatch"}
	}
	return out
}

func methodForAction(parts []string) string {
	action := strings.Join(parts, ":")
	switch {
	case strings.HasPrefix(action, "get") || strings.Contains(action, ":get") ||
		strings.HasPrefix(action, "list") || strings.Contains(action, ":list") ||
		strings.Contains(action, "upcoming"):
		return "GET"
	case strings.HasPrefix(action, "delete") || strings.HasPrefix(action, "remove") ||
		strings.Contains(action, "disconnect") || strings.Contains(action, "cancel"):
		return "DELETE"
	case strings.HasPrefix(action, "update") || strings.Contains(action, "update") ||
		strings.HasPrefix(action, "resolve") || strings.HasPrefix(action, "accept") ||
		strings.HasPrefix(action, "reject") || strings.HasPrefix(action, "toggle") ||
		strings.HasPrefix(action, "activate") || strings.HasPrefix(action, "freeze") ||
		strings.HasPrefix(action, "mark") || strings.HasPrefix(action, "decide") ||
		strings.Contains(action, "upsert"):
		return "PATCH"
	default:
		return "POST"
	}
}

func titleWords(value string) string {
	words := strings.Fields(strings.ReplaceAll(value, "_", " "))
	for i, word := range words {
		if word == "" {
			continue
		}
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	return strings.Join(words, " ")
}
