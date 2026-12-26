# Frontend Command Registry

Status: 0.0.1
Date: 2026-06-24
Owner: Platform Architecture

## Purpose

The client dispatch path — `client → RuntimeEnvelope → createCommandBus →
resolveRoute → :requested → terminal → projection` — needs a per-app
`RuntimeRoute[]` to resolve an `eventType` to a `{method, path, requiredCapability,
permission}` and to gate dispatch with `canDispatch`. The action hook itself
(`createCommandBus`, `createRouteRegistry`, `createHTTPTransport`, the WS
strategy) already ships in `@ovasabi/runtime-transport`. The only missing input
is the route list, and it must not drift from the server.

## Single source of truth

`RuntimeRoute` maps 1:1 to the backend `registry.HTTPRoute`. The derivation of
method/path/capability/permission lives authoritatively in Go
(`server-kit/go/httpapi/catalog.go` + `security.CapabilityFromEvent` /
`PermissionFromEvent`). Re-deriving it in JavaScript would duplicate that logic
and, worse, would **miss hand-registered non-event routes** — for example the
transfer/upload routes, whose custom paths and `HEAD`/`PATCH` verbs are not
derivable from a proto event pair.

So the registry is generated from the routes the server actually registers:

```
bootstrap.RouteCatalog() []registry.HTTPRoute        (app: the authoritative set)
        │  httpapi.MarshalRouteCatalog(...)            (server-kit: stable JSON projection)
        ▼
docs/references/lifecycle/route_catalog.json          (machine artifact, committed)
        │  generate_frontend_commands.mjs              (tooling: pure JSON → TS transform)
        ▼
frontend/src/generated/runtimeRoutes.ts               (RuntimeRoute[] + createAppRouteRegistry)
```

`route_catalog.json` is emitted by `docgen route-catalog` (which reuses the same
`bootstrap.RouteCatalog()` the OpenAPI generator and the live server use), so
there is exactly one place that knows the truth.

## Generated output

`runtimeRoutes.ts` exports:

- `runtimeRoutes: readonly RuntimeRoute[]` — the registry data.
- `createAppRouteRegistry(): RouteRegistry` — wraps `createRouteRegistry`.
- `AppEventType` — a string-literal union of every registered event type, so a
  command's `eventType` is checked at compile time.

A second file, `runtimeCodecs.ts`, exports `runtimeCodecs`: the ts-proto request
and response of each command. See "Payload format".

The app wires it into the bus (matching the "generate data, app wires the bus"
split used by the prototype runtime generator):

Use `createAppRuntime` — the thin facade that wires the registry, transports,
and command bus into one ergonomic `dispatch(eventType, payload)`. It replaces
hand-rolled runtime seams that re-derive method/path from the eventType in TS
(which drifts from `catalog.go`): the bus resolves the real route — custom paths
included — from the generated registry.

```ts
import { createAppRuntime, createHTTPTransport, createWebSocketTransport } from "@ovasabi/runtime-transport";
import { runtimeCodecs } from "@/generated/runtimeCodecs";
import { createAppRouteRegistry } from "@/generated/runtimeRoutes";

export const runtime = createAppRuntime({
  registry: createAppRouteRegistry(),
  codecs: runtimeCodecs, // protobuf in both directions
  strategies: [
    // Actor scope (auth, tenant/edition, role) rides the transport's getHeaders —
    // configured once here, never per command.
    createHTTPTransport({ baseUrl, getHeaders }),
    createWebSocketTransport({ url: wsUrl }),
  ],
  grantedCapabilities, // client UX gate only; the server (CP-20) is the authority
  hasPolicyAccess,
});

// App command namespaces become one-line typed helpers:
export const commands = {
  menu: {
    publishItem: (payload: PublishItemInput) =>
      runtime.dispatch("menu:publish_item:v1:requested", payload),
  },
};
```

The lower-level `createCommandBus` / `createRouteRegistry` remain available for
advanced cases; `createAppRuntime` is the recommended default.

**Templated routes need no call-site plumbing.** When a registered route has
`{param}` segments (for example, `marketplace:get_order` → `/v1/marketplace/orders/{order_id}`),
the HTTP transport resolves each `{param}` from the payload field of the same
name, percent-encodes it, and drops that key from the JSON body / query string so
it is never sent twice — the server re-derives path params from the URL anyway. A
missing or non-scalar path-param value fails fast rather than emitting a broken
URL. So the call site is simply `commands.marketplace.getOrder({ order_id })`.

## Payload format

With `codecs`, a command travels as protobuf in both directions, on HTTP and on
WebSocket. The event type, the request, and the answer are typed. A `GET` puts its
fields in the path and query and asks for a protobuf answer. A JSON answer to such a
command is an error, not a fallback.

**Protobuf is the default, and JSON needs a reason.** `createAppRuntime` does not start
without `codecs`, and it refuses a command that has no codec. A command that must stay
on JSON has a row in `docs/references/lifecycle/command_exceptions.tsv`:

| Column | Value |
| --- | --- |
| `event_type` | The command |
| `format` | `json`, or `own` for a command that the app encodes as protobuf itself |
| `reason` | Why it is an exception |

`make check-contract-drift` fails when a command has no codec and no row. It also fails
when a row is no longer true, so remove the row when you convert its command.

A command has a codec when these three are true:

1. The server can read and write its messages. A typed handler,
   `bootstrap.TypedHandlerRegistration`, does this. For a handler that takes a map, see
   "Convert an app with map handlers".
2. Its route has the message types. `RoutesFromHandlerMap` takes them from the typed
   handler, and `MergeRoutes` gives them to a route that you state yourself. A route
   with its own `Handler` or a raw body has no codec, because it reads the request itself.
3. The generated types have encoders. New projects set `TS_PROTO_OPT` for this in
   `Makefile.local`. An older project adds that line and `@bufbuild/protobuf`.

Each message file loads on first use, so the first page does not pay for every command.

**To adopt the rule in an older project**, run this once after `make communication-contracts`,
and then review the list:

```bash
node scripts/checks/generate_frontend_commands.mjs --accept-json "Not converted yet"
```

### Convert an app with map handlers

A handler that takes a map does not need a rewrite. The registry can decode the request
message to a map and encode the answer.

1. Write the messages. Name them in `RequestSchema` and `ResponseSchema` of each route.
2. Set `TS_PROTO_OPT` in `Makefile.local`. Use `snakeToCamel=false` when the screens read
   snake_case fields, `useDate=string` when times are text, and `forceLong=number` when they
   do arithmetic on whole numbers.
3. Pass the routes through `httpapi.ResolveMessages`, and import the generated Go packages.
4. After the handlers are registered, call `BindRoutes(routes)` on the registry.
5. Set `acceptJsonAnswers` on `createAppRuntime`. An answer that does not fit its message
   arrives as JSON, and the server logs `answer does not fit its protobuf message`. Correct
   the `.proto` file. In a test, `Binding.AnswerDifferences` lists what does not fit.

Follow these rules in the messages:

| Case | Use | Reason |
| --- | --- | --- |
| A single value | `optional` | The handler can tell "empty" from "not sent" |
| **A list where empty means "clear it"** | `google.protobuf.Value` | **Protobuf does not send an empty list. The handler sees no change, and the old values stay.** |
| A number in a request | `double` | A handler gets a whole number as an integer, as from JSON |
| Data with no fixed shape | `google.protobuf.Struct` or `Value` | It stays plain JSON in both formats |
| A nested message that only a command uses | A leading `@no-projection` comment | The generator otherwise makes a live-data store for it |

`BindRoutes` leaves out the `domain`, `event`, and `state` labels that the shared handler
wrapper adds, because the envelope has them.

Test against the real server, not only with a mock. Read each `GET` in both formats and
compare the answers. Send at least one command with a list of objects, an empty list, and
an amount above 1,000,000.

**Check the readers of a map handler.** A whole number is `int64`, and a list of objects is
`[]map[string]any`, not `[]any`. A reader that knows only `float64` or `[]any` finds nothing
and gives no error. This is true for JSON too.

A refused command (400, 409, or 422) throws `CommandRefusedError`, with the message, the
status, and the code of the server. The bus does not try another transport after it.

## Timing and enforcement

Generation runs at contract-generation time, alongside the proto-derived
generators:

- App: `make communication-contracts` runs `frontend-commands` (emit catalog →
  generate `runtimeRoutes.ts`).
- Core: `make generate-contracts` runs `generate_frontend_commands.mjs`, which
  cleanly skips when no catalog is present (Foundation core has no app routes).

The generator supports `--check` (byte-stale detection), wired into the
centralized lint suite as `check-frontend-commands-generator`, so a stale
`runtimeRoutes.ts` fails CI with "run: make generate-contracts" — the same
staleness contract as `lifecycle_contract.json` and `prototypeRuntime.ts`.

## Testing posture

- `server-kit/go/httpapi` `route_catalog_test.go`: projection + sort + dedup,
  incomplete-route skipping, custom non-event route capture (the transfer route),
  and stable/round-trippable marshaling.
- `tests/frontend_commands_generator_test.sh`: generate + idempotent `--check` +
  stale detection, custom-route presence, empty catalog (`AppEventType = never`),
  missing-catalog skip, and invalid-permission rejection.

See also: `foundation_nervous_system.md` (the canonical dispatch path) and
`transfer_lane.md` (a custom route source the proto path cannot derive).
