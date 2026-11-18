# Foundation Product Feature Recipes And Decision Timelines

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture

Use these recipes for routine product delivery in generated Foundation applications.
Each recipe captures proven patterns and production decisions from the four heaviest Foundation applications:
ChooseChow (food and ordering), Trotters (logistics), Ovasabi (3D game and studio), and Pronto (realtime cross-platform communication).

---

## Pick The Right Recipe

| Product Task | Recipe | Default Tier |
| :--- | :--- | :--- |
| Add a domain command, table, typed Go handler, route, and React screen | [Standard Domain Feature](domain_feature.md) | Tier 2 |
| Replace repeated list RPCs with live updates or add a new projection scope | [Hermes Projection And Audience Policy](hermes_projection.md) | Tier 1 (policy) / Tier 2 (UI) |
| Add River background jobs, scheduled sweeps, or payment and payout logic | [Workers, Clocks, And Money Boundaries](workers_and_money.md) | Tier 2 (worker) / Tier 1 (money) |
| Share a domain module across apps or add a bounded Redis read buffer | [Shared Domain Packs And Budgeted Redis](shared_module_and_cache.md) | Tier 2 |
| Offload hot compute to Rust/FFI/SIMD, GPU, or build a high-rate binary realtime stream | [Compute And Realtime Lane Escalation](compute_and_realtime_escalation.md) | Tier 1 (opt-in only) |

Use [Public API Surface Index](../api_surface_index.md) alongside any recipe to find exact Go and TypeScript imports without searching `foundation/`.

---

## Cross-App Decision Timelines

These chronological milestones show why Foundation enforces specific contracts and when an application should graduate to a deeper lane.

### ChooseChow (Food And Ordering Marketplace)

| Date | Decision | Lesson Encoded In Recipes |
| :--- | :--- | :--- |
| 2026-08-12 | Phase 2 migration freeze | Keep migrations additive and reversible; never mutate shipped history. |
| 2026-09-08 | Per-record Hermes audience authorization | Single-tenant marketplaces must enable `AudienceConfig.Strict = true`, declare `AudiencePerRecord`, project explicit field allowlists, and stamp tombstones with audience fields. |
| 2026-09-10 | Scheduled grace-period account deletion | Record deferred deletion state in Postgres and settle through coarse bounded sweeps. |
| 2026-09-16 | Chef verification and tiered badges | Model onboarding reviews as explicit state transitions with audit evidence. |
| 2026-10-02 | Direct Paystack splits and set-off adjustments | Keep chef payout accounts unprojected, enforce bank confirmation at split time with `platform_hold` fallback, and derive owed adjustments via `SUM(amount_minor)`. |
| 2026-11-01 | Meal categories moved onto Hermes projection | Move mount-time picker reads off RPC queues onto projections while keeping legacy commands alive for older clients. |
| 2026-11-02 | Service fees and held payout release | Perform all fee and payout math in checked integer minor units (`money`). |
| 2026-11-03 | Unified GeoNames kitchen city catalogue | Keep reference data in one server contract instead of four disagreeing frontend lists. |

### Trotters (Logistics And Routing)

| Date | Decision | Lesson Encoded In Recipes |
| :--- | :--- | :--- |
| 2026-09-09 | Phase 2 migration freeze | Align logistics migrations with the expand/contract policy from day one. |
| 2026-11-03 | Byte-exact shared logistics scaffold | Upstream shared domain changes into the shared pack before installing across Trotters and ChooseChow; write Postgres first, then Hermes and a budgeted Redis edge buffer (`config/redis_budget.tsv`) that degrades cleanly to misses. |

### Ovasabi (3D Realtime Game And Studio)

| Date | Decision | Lesson Encoded In Recipes |
| :--- | :--- | :--- |
| 2026-08-22 | Phase 2 migration policy | Protect durable studio and world schema evolution with expand/contract migrations. |
| 2026-09-23 | Protobuf-native company surfaces | Wire domain commands directly through `bootstrap.ProtoHandler` with generated protobuf types and contract tests; avoid map bridges. |
| 2026-10-05 | Durable stationary state and recovery | Persist low-frequency authoritative checkpoints in Postgres and recover state through Hermes snapshots. |
| 2026-10-06 | Render lane boundary and `.bab` build assets | Keep rendering boundaries thin and avoid heavyweight engine facades on hot frames. |
| 2026-10-07 | Q16.16 fixed-point deterministic physics | Run deterministic client/server simulation with cheap rollback captures so corrections stay rare. |
| 2026-11-15 | Plane 2 binary realtime envelope | Send causes (inputs, actions, corrections, cell hashes) instead of full per-tick state; cut per-player bandwidth 24x, coalesce per-socket writes, and tier send rates by audience. |

### Pronto (Realtime Cross-Platform Communication And Signals)

| Date | Decision | Lesson Encoded In Recipes |
| :--- | :--- | :--- |
| 2026-07-22 | Phase 2 migration policy | Freeze baseline migrations early and isolate schema rollbacks. |
| 2026-08-10 | Identity, billing, and subscription tiers | Keep billing authority bound to verified account identity rather than client claims. |
| 2026-08-13 | Native lane doorbell per-pool selection | Map shared memory at both ends; use `shm-epoch` (`20us` max sleep) for microsecond pools (`fusion` 6.5us) and `shm` pipe for batch allocating kernels (`rss` 715us); warm up mappings at startup and never benchmark cold right after build. |
| 2026-08-23 | In-memory connector scheduling clock | Do not use River uniqueness inserts as a 10-second cadence clock (caused 300% CPU); gate cadence in memory and restrict River `UniqueOpts` explicitly to non-terminal states. |
| 2026-08-23 | MCP agent surface hardening | Validate external tool inputs at the ingress boundary and isolate public agent traffic in bounded buckets. |
| 2026-09-16 | Agent passes and call credits | Settle metered usage on Foundation ledger and auth lanes with explicit payment validation paths. |
