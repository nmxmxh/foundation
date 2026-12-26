# Recipe 1: Standard Domain Feature

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture
Default Validation Tier: Tier 2 (escalate to Tier 1 if touching `migrations/`, `auth/`, `policy/`, or `money/`)

Use this recipe for routine product work: adding a domain entity, command, HTTP route, database table, and React feature view.
Production lineage: Ovasabi protobuf-native typed handlers (2026-09-23) and ChooseChow route catalogue discipline.

---

## Step 1: Define The Protobuf Contract

Create `api/protos/<domain>/v1/<domain>.proto`.
Include `foundation.v1.Metadata metadata = 1` on every request and response message.
Put every `NOT NULL` SQL column without a `DEFAULT` in the domain message.
Start domain-specific field numbers at `11`.

```protobuf
syntax = "proto3";

package order.v1;

option go_package = "github.com/ovasabi/<project>/api/protos/order/v1;orderv1";

import "google/protobuf/timestamp.proto";
import "foundation/v1/metadata.proto";

message Order {
  string id = 1;
  string organization_id = 2;
  google.protobuf.Timestamp created_at = 3;
  google.protobuf.Timestamp updated_at = 4;
  string status = 11;
  int64 total_minor = 12;
}

message CreateOrderRequest {
  foundation.v1.Metadata metadata = 1;
  int64 total_minor = 11;
}

message CreateOrderResponse {
  foundation.v1.Metadata metadata = 1;
  Order order = 2;
}
```

Regenerate Go bindings, TypeScript bindings, frontend route metadata, and lifecycle contract tests:

```bash
make communication-contracts
```

---

## Step 2: Add An Expand/Contract Migration (When Adding Tables)

Create paired `up.sql` and `down.sql` files under `migrations/`.

- Use `TIMESTAMPTZ` for all `*_at` columns (never `TEXT` or `BIGINT`).
- Index `organization_id` on every tenant-scoped table.
- Include explicit `created_at` and `updated_at` audit columns.
- Never put destructive `DROP` statements in `up.sql` and never call database-side crypto functions (`crypt`, `gen_salt`, `pgp_sym_encrypt`).

If you touch `migrations/`, treat the change as Tier 1 and verify with `make check-migration-structure` and `make check-database-practices`.

---

## Step 3: Put All SQL In `repository.go`

Create `internal/service/<domain>/repository.go`.

- Use Foundation `server-kit/go/database` executor helpers (`QueryOne`, `QueryAll`, `ExecCommand`, `ExecRowsAffected`, `AtomicLane`).
- Never import `database/sql`.
- Never embed SQL queries inside `service.go`.
- Project explicit column lists (never `SELECT *` or `RETURNING *`).
- Cast SQL parameters used in arithmetic explicitly (for example, `$2::bigint`).

---

## Step 4: Write Protobuf-Native Typed Handlers In `service.go`

Create `internal/service/<domain>/service.go`.
Derive `organization_id` from verified context via `security.GetOrganizationIDFromContext(ctx)` (never trust client-supplied tenant IDs).
Wrap each handler with `foundationbootstrap.ProtoHandler` so the binary and frame lanes avoid `map[string]any` bridges.

```go
package order

import (
	"context"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
	foundationbootstrap "github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	orderv1 "github.com/ovasabi/<project>/api/protos/order/v1"
	"google.golang.org/protobuf/proto"
)

func (s *Service) GetTypedHandlers() foundationbootstrap.TypedServiceHandlers {
	return foundationbootstrap.TypedServiceHandlers{
		"order:create:v1:requested": foundationbootstrap.ProtoHandler(
			&orderv1.CreateOrderRequest{},
			&orderv1.CreateOrderResponse{},
			s.CreateOrderV1,
		),
	}
}

func (s *Service) CreateOrderV1(ctx context.Context, req *orderv1.CreateOrderRequest) (proto.Message, error) {
	orgID := security.GetOrganizationIDFromContext(ctx)
	if orgID == "" {
		return nil, domainerr.Unauthorized("missing organization context")
	}
	if req.GetTotalMinor() <= 0 {
		return nil, domainerr.Validation("total_minor must be positive")
	}
	created, err := s.repo.Create(ctx, orgID, req)
	if err != nil {
		return nil, err
	}
	return &orderv1.CreateOrderResponse{Metadata: req.GetMetadata(), Order: created}, nil
}
```

---

## Step 5: Declare Routes And Wire `internal/bootstrap/services.go`

Create `internal/service/<domain>/routes.go` using `httpapi.MakeEventRoute`:

```go
package order

import (
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

func GetHTTPRoutes() []registry.HTTPRoute {
	return []registry.HTTPRoute{
		httpapi.MakeEventRoute("POST", "/v1/orders", "order:create:v1:requested", "Create an order.", "CreateOrderRequest", "CreateOrderResponse"),
	}
}
```

Wire the new service in `internal/bootstrap/services.go` in three places:

1. Add the service field to `Services`.
2. Merge `s.Order.GetTypedHandlers()` into the typed handler map (never discard `registry.ErrDuplicateEventType`).
3. Return `httpapi.MergeRoutes(httpapi.RoutesFromHandlerMap(s.AllHandlers()), order.GetHTTPRoutes())` from `HTTPRoutes()`. Both `cmd/server` and `cmd/docgen` then read one catalogue, and each route takes the message types of its typed handler. A route without them has no protobuf codec, and `make check-contract-drift` fails.

**CAUTION**: Advertising a route without registering its handler fails server boot. Registering two handlers under one event name returns `registry.ErrDuplicateEventType`.

---

## Step 6: Wire The Frontend Feature Slice

Create `frontend/src/features/<domain>/`:

- Dispatch commands through `createAppRuntime` from `@ovasabi/runtime-transport`, with `createAppRouteRegistry()` and `runtimeCodecs` from `frontend/src/generated/`. Commands travel as protobuf.
- Wrap UI primitives from `@ovasabi/ui-minimal` (`MinimalButton`, `MinimalInput`) and tokens from `@ovasabi/ui-minimal/tokens`.
- Compare timestamps with numeric helpers from `@ovasabi/frontend-kit` (never `created_at.localeCompare(...)`).
- Never construct `MutationObserver` or open raw `new WebSocket(...)` in feature components.

---

## Step 7: Add Tests And Run Fast Verification

1. Add unit tests in `internal/service/<domain>/service_test.go` covering happy paths, invalid input, and missing or cross-tenant context (target 95% statement coverage).
2. Add a contract test reusing `contracttest.VerifyCommandLifecycle` or the generated lifecycle helper.
3. Add a Vitest component/hook test in `frontend/src/features/<domain>/`.
4. Run path-scoped verification:

```bash
make communication-contracts
make check-fast
```

See [Foundation Glossary](../foundation_glossary.md) or [Coding Practices](../coding_practices.md) only if a check flags a rule you need to inspect.
